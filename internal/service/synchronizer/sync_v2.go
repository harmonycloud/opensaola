/*
Copyright 2025 The OpenSaola Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package synchronizer

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/tidwall/gjson"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var (
	syncRetryBaseDelay   = 200 * time.Millisecond
	syncRetryMaxDelay    = 5 * time.Second
	syncMaxRetryAttempts = 5
)

func nextSyncRetryDelay(attempt int) time.Duration {
	delay := syncRetryBaseDelay
	for i := 1; i < attempt; i++ {
		if delay >= syncRetryMaxDelay/2 {
			return syncRetryMaxDelay
		}
		delay *= 2
	}
	return min(delay, syncRetryMaxDelay)
}

func hasOwnerUID(ownerReferences []metav1.OwnerReference, ownerUID types.UID) bool {
	return ownerUID != "" && slices.ContainsFunc(ownerReferences, func(ref metav1.OwnerReference) bool { return ref.UID == ownerUID })
}

type ownerCandidate struct {
	APIVersion string
	Kind       string
	Name       string
	UID        types.UID
}

func ownerReferencesMatch(ownerReferences []metav1.OwnerReference, candidates ...ownerCandidate) (matched, conflicted bool) {
	for _, candidate := range candidates {
		if hasOwnerUID(ownerReferences, candidate.UID) {
			return true, false
		}
	}
	for _, ownerReference := range ownerReferences {
		for _, candidate := range candidates {
			if candidate.UID == "" || ownerReference.UID == "" || ownerReference.UID == candidate.UID {
				continue
			}
			if ownerReference.APIVersion == candidate.APIVersion && ownerReference.Kind == candidate.Kind && ownerReference.Name == candidate.Name {
				return false, true
			}
		}
	}
	return false, false
}

func collectOwnedReplicaSets(replicaSetList []appsv1.ReplicaSet, candidates []ownerCandidate) map[string]appsv1.ReplicaSet {
	replicaSets := make(map[string]appsv1.ReplicaSet)
	for _, replicaSet := range replicaSetList {
		if matched, _ := ownerReferencesMatch(replicaSet.OwnerReferences, candidates...); matched {
			replicaSets[replicaSet.Name] = replicaSet
		}
	}
	return replicaSets
}

// A matching UID wins. A stale owner of the same identity must block
// label-based adoption, even when a replacement has the same name.
func matchesMiddlewareLabel(labels map[string]string, name string) bool {
	return slices.ContainsFunc(GeneralLabelKeys, func(key string) bool { return labels[key] == name })
}

type cachedObject[T any] interface {
	*T
	metav1.Object
}

// Keep any primary workload already decoded directly from the API.
func collectOwned[T any, P cachedObject[T]](out map[string]T, items []T, candidates []ownerCandidate, name string) {
	for i := range items {
		obj := P(&items[i])
		matched, conflict := ownerReferencesMatch(obj.GetOwnerReferences(), candidates...)
		if matched || (!conflict && matchesMiddlewareLabel(obj.GetLabels(), name)) {
			out[obj.GetName()] = items[i]
		}
	}
}

func collectOwnedPods(items []corev1.Pod, candidates []ownerCandidate, name string) map[string]corev1.Pod {
	pods := make(map[string]corev1.Pod)
	collectOwned(pods, items, candidates, name)
	return pods
}

func appendOwners[T any, P cachedObject[T]](owners []ownerCandidate, kind string, items map[string]T) []ownerCandidate {
	for _, item := range items {
		obj := P(&item)
		owners = append(owners, ownerCandidate{APIVersion: appsv1.SchemeGroupVersion.String(), Kind: kind, Name: obj.GetName(), UID: obj.GetUID()})
	}
	return owners
}

func includeNames[T any](items map[string]T) []v1.IncludeModel {
	names := make([]v1.IncludeModel, 0, len(items))
	for name := range items {
		names = append(names, v1.IncludeModel{Name: name})
	}
	return names
}

func pvcBelongsToStatefulSet(pvc corev1.PersistentVolumeClaim, sts appsv1.StatefulSet) bool {
	if sts.Name == "" || len(pvc.Labels) == 0 {
		return false
	}
	for _, template := range sts.Spec.VolumeClaimTemplates {
		if template.Name == "" {
			continue
		}
		suffix, ok := strings.CutPrefix(pvc.Name, template.Name+"-"+sts.Name+"-")
		if !ok {
			continue
		}
		if ordinal, err := strconv.Atoi(suffix); err == nil && ordinal >= 0 {
			// The controller may use either selector or pod template labels.
			selector := sts.Spec.Selector
			return selector != nil && labelsContainAll(pvc.Labels, selector.MatchLabels) || labelsContainAll(pvc.Labels, sts.Spec.Template.Labels)
		}
	}
	return false
}

func labelsContainAll(labels map[string]string, expected map[string]string) bool {
	if len(labels) == 0 || len(expected) == 0 {
		return false
	}
	for key, value := range expected {
		if value == "" || labels[key] != value {
			return false
		}
	}
	return true
}

func customResourcesFromStatus(status []byte) (v1.CustomResources, error) {
	var customResources v1.CustomResources
	if err := json.Unmarshal(status, &customResources); err != nil {
		return v1.CustomResources{}, err
	}
	return customResources, nil
}

func phaseFromGenericStatus(status []byte, fallback v1.Phase) v1.Phase {
	phase := fallback
	for _, key := range []string{"phase", "state"} {
		if value := strings.TrimSpace(gjson.GetBytes(status, key).String()); value != "" {
			phase = v1.Phase(value)
		}
	}
	return phase
}

var emqxV2beta1GVK = schema.GroupVersionKind{
	Group:   "apps.emqx.io",
	Version: "v2beta1",
	Kind:    "EMQX",
}

func isEMQXV2beta1(gvk schema.GroupVersionKind) bool {
	return gvk == emqxV2beta1GVK
}

// latestTrueEMQXCondition follows the EMQX v2beta1 operator's status-machine
// convention. The operator retains prior True conditions and orders them by
// lastTransitionTime, so the newest True condition is the current lifecycle
// state. In particular, a historical CoreNodesProgressing=True must not
// override a later Ready=True.
func latestTrueEMQXCondition(status []byte) (gjson.Result, bool) {
	var latest gjson.Result
	var latestTime time.Time
	var found, latestHasTime bool

	for _, condition := range gjson.GetBytes(status, "conditions").Array() {
		if condition.Get("status").String() != string(metav1.ConditionTrue) {
			continue
		}

		conditionTime, err := time.Parse(time.RFC3339Nano, condition.Get("lastTransitionTime").String())
		conditionHasTime := err == nil
		if !found || conditionHasTime && (!latestHasTime || conditionTime.After(latestTime)) {
			latest = condition
			latestTime = conditionTime
			latestHasTime = conditionHasTime
			found = true
		}
	}

	return latest, found
}

func emqxProgressingPhase(previous v1.Phase) v1.Phase {
	switch previous {
	case v1.PhaseUnknown, v1.PhaseCreating, v1.PhaseChecking, v1.PhaseChecked:
		return v1.PhaseCreating
	default:
		return v1.PhaseUpdating
	}
}

// projectEMQXV2beta1Status projects the EMQX v2beta1 status machine into the
// existing CustomResources compatibility fields. It intentionally leaves
// top-level Middleware state and conditions to the main controller.
func projectEMQXV2beta1Status(status []byte, previous v1.Phase, target *v1.CustomResources) {
	if target == nil {
		return
	}

	// The generic synchronizer only recognizes top-level replicas/size. EMQX
	// reports core and optional replicant replica groups separately.
	core := gjson.GetBytes(status, "coreNodesStatus.replicas")
	replicants := gjson.GetBytes(status, "replicantNodesStatus.replicas")
	if core.Exists() || replicants.Exists() {
		target.Replicas = int(core.Int() + replicants.Int())
	}

	condition, ok := latestTrueEMQXCondition(status)
	if !ok {
		// status is intentionally rebuilt on every sync. Preserve the prior
		// lifecycle phase when EMQX has not yet published a condition.
		target.Phase = previous
		return
	}

	if message := strings.TrimSpace(condition.Get("message").String()); message != "" {
		target.Reason = message
	} else {
		target.Reason = strings.TrimSpace(condition.Get("reason").String())
	}

	switch condition.Get("type").String() {
	case "Ready":
		target.Phase = v1.PhaseRunning
	case "Initialized", "CoreNodesProgressing", "CoreNodesReady", "ReplicantNodesProgressing", "ReplicantNodesReady", "Available":
		target.Phase = emqxProgressingPhase(previous)
	default:
		// Do not invent a phase for future EMQX condition types. The source
		// status remains visible through Reason and the last known phase is safe.
		target.Phase = previous
	}
}

// operatorOwnsCustomResourceStatus reports whether the primary custom resource
// is managed by an external middleware operator. Its status is authoritative for
// the Middleware lifecycle and must not be replaced by inferred Pod/PVC status.
//
// A partially populated reference is still treated as operator-managed here.
// Validation handles the malformed reference separately; falling through to the
// no-operator status path would make a legacy or malformed object report a
// synthetic runtime state instead of the state published by its primary CR.
func operatorOwnsCustomResourceStatus(mid *v1.Middleware) bool {
	if mid == nil {
		return false
	}
	return strings.TrimSpace(mid.Spec.OperatorBaseline.Name) != "" ||
		strings.TrimSpace(mid.Spec.OperatorBaseline.GvkName) != ""
}

// applyLocalReadinessDiagnostic applies Pod/PVC-derived runtime status only to
// no-operator middleware. For operator-managed middleware, the primary CR owns
// phase and reason; child resources are still discovered for Include but cannot
// overwrite the CR's lifecycle state.
func applyLocalReadinessDiagnostic(
	mid *v1.Middleware,
	cr *unstructured.Unstructured,
	pods map[string]corev1.Pod,
	pvcs map[string]corev1.PersistentVolumeClaim,
) {
	if mid == nil || operatorOwnsCustomResourceStatus(mid) {
		return
	}
	if diagnostic := deriveMiddlewareReadinessDiagnostic(mid, cr, pods, pvcs); diagnostic != "" {
		mid.Status.CustomResources.Phase = v1.PhaseFailed
		mid.Status.CustomResources.Reason = diagnostic
	}
}

func readSyncer(ctx context.Context, cli client.Client, ns, reference, description string) ([]byte, error) {
	parts := strings.Split(reference, "/")
	if len(parts) != 4 {
		return nil, nil
	}
	gvk := schema.GroupVersionKind{Group: parts[0], Version: parts[1], Kind: parts[2]}
	obj, err := k8s.GetCustomResource(ctx, cli, parts[3], ns, gvk)
	if err != nil && !apiErrors.IsNotFound(err) {
		log.FromContext(ctx).Error(err, "recomputeAndUpdateStatus: get "+description+" syncer error")
		return nil, err
	}
	if obj == nil {
		return nil, nil
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		log.FromContext(ctx).Error(err, "recomputeAndUpdateStatus: marshal "+description+" syncer error")
	}
	return raw, err
}

func disasterStatus(ctx context.Context, cli client.Client, mid *v1.Middleware) (*v1.Disaster, error) {
	result := new(v1.Disaster)
	ref, ok := mid.Annotations[v1.AnnotationDisasterSyncer]
	if !ok {
		return result, nil
	}
	gossip, err := readSyncer(ctx, cli, mid.Namespace, ref, "disaster")
	if err != nil {
		return nil, err
	}
	if gossip != nil {
		result.Gossip = &v1.Gossip{
			AdvertiseAddress: gjson.GetBytes(gossip, "spec.config.advertiseAddr").String(),
			AdvertisePort:    gjson.GetBytes(gossip, "spec.config.advertisePort").Int(),
			Phase:            gjson.GetBytes(gossip, "status.Phase").String(),
			ClusterRole:      gjson.GetBytes(gossip, "status.localClusterStatus.clusterRole").String(),
			ClusterPhase:     gjson.GetBytes(gossip, "status.localClusterStatus.clusterPhase").String(),
			Role:             gjson.GetBytes(gossip, "spec.DRCluster.role").String(),
			GossipPhase:      gjson.GetBytes(gossip, "status.GossipPhase").String(),
		}
	}
	data, err := readSyncer(ctx, cli, mid.Namespace, mid.Annotations[v1.AnnotationDataSyncer], "data")
	if err != nil {
		return nil, err
	}
	if data != nil {
		// A present helmvalues field wins even when explicitly empty or null.
		config := func(path string) string {
			if v := gjson.GetBytes(data, "spec.helmvalues.config."+path); v.Exists() {
				return v.String()
			}
			return gjson.GetBytes(data, "spec.config."+path).String()
		}
		result.Data = &v1.Data{
			Address:                  config("target.address"),
			OppositeAddress:          config("source.address"),
			OppositeClusterName:      config("source.clusterName"),
			OppositeClusterNamespace: config("source.clusterNamespace"),
			Phase:                    gjson.GetBytes(data, "status.phase").String(),
		}
	}
	if id, ok := mid.Annotations[v1.AnnotationOppositeClusterId]; ok {
		if result.Data == nil {
			result.Data = new(v1.Data)
		}
		result.Data.OppositeClusterId = id
	}
	return result, nil
}

// Read the primary even if the namespace cache has not observed it yet.
func primaryWorkload[T any, P cachedObject[T]](cr *unstructured.Unstructured, items map[string]T, status *v1.CustomResources, previous v1.Phase, derive func(P, v1.Phase) v1.Phase) error {
	item := new(T)
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(cr.Object, item); err != nil {
		return err
	}
	status.Phase = derive(item, previous)
	items[P(item).GetName()] = *item
	return nil
}

// A condition can list two names. Append each new name, but stop after
// updating the first already known pod, in the original name/podName order.
func applyPodRoles(pods []v1.IncludeModel, raw []byte) []v1.IncludeModel {
	for _, key := range ConditionKeys {
		for _, cond := range gjson.GetBytes(raw, key).Array() {
			role := cond.Get("type").String()
			for _, field := range []string{"name", "podName"} {
				name := cond.Get(field).String()
				if i := slices.IndexFunc(pods, func(p v1.IncludeModel) bool { return p.Name == name }); i >= 0 {
					pods[i].Type = role
					break
				}
				if name != "" {
					pods = append(pods, v1.IncludeModel{Name: name, Type: role})
				}
			}
		}
	}
	return pods
}

// recomputeAndUpdateStatus reads the latest Middleware and CR state, rebuilds
// the full include list from the local informer cache, and writes the result back
// to Middleware.status if anything changed.
func recomputeAndUpdateStatus(ctx context.Context, cli client.Client, cr *unstructured.Unstructured, mid *v1.Middleware, mgr *NsInformerManager, registrationKey string) error {
	readStarted := time.Now()
	nowMid, err := k8s.GetMiddlewareFresh(ctx, cli, mid.Name, mid.Namespace)
	if err != nil {
		// Middleware has been deleted; nothing to do.
		if apiErrors.IsNotFound(err) {
			log.FromContext(ctx).Info("recomputeAndUpdateStatus: middleware not found, skip", "namespace", mid.Namespace, "name", mid.Name)
			return nil
		}
		log.FromContext(ctx).Error(err, "recomputeAndUpdateStatus: get middleware error")
		return err
	}
	status := &nowMid.Status.CustomResources
	previous := *status.DeepCopy()

	nowCr, err := k8s.GetCustomResource(ctx, cli, cr.GetName(), cr.GetNamespace(), cr.GroupVersionKind())
	if err != nil {
		// CR has been deleted; stop.
		if apiErrors.IsNotFound(err) {
			log.FromContext(ctx).Info("recomputeAndUpdateStatus: cr not found, skip",
				"gvk", cr.GroupVersionKind().String(), "namespace", cr.GetNamespace(), "name", cr.GetName())
			return nil
		}
		log.FromContext(ctx).Error(err, "recomputeAndUpdateStatus: get custom resource error")
		return err
	}

	sources := routeSources{
		primary:        ownerCandidate{APIVersion: nowCr.GetAPIVersion(), Kind: nowCr.GetKind(), Name: nowCr.GetName(), UID: nowCr.GetUID()},
		mid:            ownerCandidate{APIVersion: v1.GroupVersion.String(), Kind: "Middleware", Name: nowMid.Name, UID: nowMid.UID},
		disasterSyncer: routedReference(nowMid.Annotations[v1.AnnotationDisasterSyncer]),
		dataSyncer:     routedReference(nowMid.Annotations[v1.AnnotationDataSyncer]),
		readStarted:    readStarted,
	}
	if mgr != nil {
		mgr.recordRouteSources(nowMid.Namespace, registrationKey, sources)
	}

	nowCrStatusBytes, err := json.Marshal(nowCr.Object["status"])
	if err != nil {
		log.FromContext(ctx).Error(err, "recomputeAndUpdateStatus: marshal cr status error")
		return err
	}

	*status, err = customResourcesFromStatus(nowCrStatusBytes)
	if err != nil {
		log.FromContext(ctx).Error(err, "recomputeAndUpdateStatus: unmarshal cr status error")
		return err
	}

	// For CRs providing both fields, size takes precedence over replicas.
	for _, key := range []string{"replicas", "size"} {
		if value := gjson.GetBytes(nowCrStatusBytes, key); value.Exists() {
			status.Replicas = int(value.Int())
		}
	}
	if value := gjson.GetBytes(nowCrStatusBytes, "reason"); value.Exists() {
		status.Reason = value.String()
	}

	var (
		statefulsets = make(map[string]appsv1.StatefulSet)
		deployments  = make(map[string]appsv1.Deployment)
		daemonsets   = make(map[string]appsv1.DaemonSet)
		services     = make(map[string]corev1.Service)
		pvcs         = make(map[string]corev1.PersistentVolumeClaim)
	)
	baseOwnerCandidates := []ownerCandidate{sources.primary, sources.mid}

	// Operator-managed Middleware mirrors the primary CR lifecycle directly,
	// regardless of the CR's GVK. A declared CEL status rule takes precedence
	// over the generic projection. Native workload derivation is reserved for
	// no-operator Middleware, whose primary resource has no external controller
	// status to own the lifecycle.
	operatorOwnsStatus := operatorOwnsCustomResourceStatus(nowMid)
	if !operatorOwnsStatus {
		if ref, hasOp, opErr := resolveOperatorBaselineRef(ctx, cli, nowMid); opErr != nil {
			log.FromContext(ctx).Error(opErr, "recomputeAndUpdateStatus: resolve operator baseline", "middleware", nowMid.Name)
		} else if hasOp && (strings.TrimSpace(ref.Name) != "" || strings.TrimSpace(ref.GvkName) != "") {
			operatorOwnsStatus = true
		}
	}
	gvk := nowCr.GroupVersionKind()
	rulesDeclared := false
	if operatorOwnsStatus {
		status.Phase = phaseFromGenericStatus(nowCrStatusBytes, previous.Phase)
		rulesDeclared, err = applyDeclaredStatusRules(ctx, cli, nowMid, nowCr, previous, status)
		if err != nil {
			log.FromContext(ctx).Error(err, "recomputeAndUpdateStatus: evaluate declared status rules", "middleware", nowMid.Name)
		}
	}
	// A declared rule suppresses legacy projection even on a null result or evaluation error.
	if !rulesDeclared && isEMQXV2beta1(gvk) {
		projectEMQXV2beta1Status(nowCrStatusBytes, previous.Phase, status)
	} else if !operatorOwnsStatus {
		switch gvk {
		case appsv1.SchemeGroupVersion.WithKind("Deployment"):
			err = primaryWorkload(nowCr, deployments, status, previous.Phase, k8s.DeriveDeploymentPhase)
		case appsv1.SchemeGroupVersion.WithKind("StatefulSet"):
			err = primaryWorkload(nowCr, statefulsets, status, previous.Phase, k8s.DeriveStatefulSetPhase)
		case appsv1.SchemeGroupVersion.WithKind("DaemonSet"):
			err = primaryWorkload(nowCr, daemonsets, status, previous.Phase, k8s.DeriveDaemonSetPhase)
			if err == nil {
				status.Replicas = int(daemonsets[nowCr.GetName()].Status.DesiredNumberScheduled)
			}
		default:
			status.Phase = phaseFromGenericStatus(nowCrStatusBytes, previous.Phase)
		}
		if err != nil {
			log.FromContext(ctx).Error(err, "recomputeAndUpdateStatus: decode "+strings.ToLower(gvk.Kind)+" error")
			return err
		}
	}

	// Obtain the namespace cache from the manager that registered this SyncV2
	// session. A stale trigger must not pick up a replacement manager after a
	// leader handover.
	if mgr == nil {
		log.FromContext(ctx).Info("recomputeAndUpdateStatus: informer manager unavailable, skip", "warning", true, "namespace", nowMid.Namespace)
		return nil
	}
	cache := mgr.GetCache(nowMid.Namespace)
	if cache == nil {
		log.FromContext(ctx).Info("recomputeAndUpdateStatus: cache not ready, skip", "warning", true, "namespace", nowMid.Namespace)
		return nil
	}

	// Full lists retain unlabeled resources owned by the primary CR or MID.
	ns, name := nowMid.Namespace, nowMid.Name
	collectOwned(statefulsets, cache.ListStatefulSets(ns), baseOwnerCandidates, name)
	collectOwned(deployments, cache.ListDeployments(ns), baseOwnerCandidates, name)
	collectOwned(daemonsets, cache.ListDaemonSets(ns), baseOwnerCandidates, name)
	include := &status.Include
	include.Statefulsets = includeNames(statefulsets)
	include.Deployments = includeNames(deployments)
	include.Daemonsets = includeNames(daemonsets)

	deploymentOwners := appendOwners(nil, "Deployment", deployments)
	replicaSets := collectOwnedReplicaSets(cache.ListReplicaSets(ns), deploymentOwners)
	podOwners := appendOwners(baseOwnerCandidates, "ReplicaSet", replicaSets)
	podOwners = appendOwners(podOwners, "StatefulSet", statefulsets)
	podOwners = appendOwners(podOwners, "DaemonSet", daemonsets)
	pods := collectOwnedPods(cache.ListPods(ns), podOwners, name)
	include.Pods = includeNames(pods)
	claims := make(map[string]bool)
	for _, pod := range pods {
		for _, vol := range pod.Spec.Volumes {
			if claim := vol.PersistentVolumeClaim; claim != nil && claim.ClaimName != "" {
				claims[claim.ClaimName] = true
			}
		}
	}

	collectOwned(services, cache.ListServices(ns), baseOwnerCandidates, name)
	include.Services = []v1.IncludeModel{}
	for key, svc := range services {
		include.Services = append(include.Services, v1.IncludeModel{Name: key, Source: svc.Labels[v1.LabelSource], SourceName: svc.Labels[v1.LabelSourceName]})
	}

	for _, pvc := range cache.ListPVCs(ns) {
		matched, conflicted := ownerReferencesMatch(pvc.OwnerReferences, baseOwnerCandidates...)
		if conflicted {
			continue
		}
		if matched || matchesMiddlewareLabel(pvc.Labels, name) || claims[pvc.Name] {
			pvcs[pvc.Name] = pvc
			continue
		}
		for _, sts := range statefulsets {
			if pvcBelongsToStatefulSet(pvc, sts) {
				pvcs[pvc.Name] = pvc
				break
			}
		}
	}
	include.Pvcs = includeNames(pvcs)
	if !operatorOwnsStatus {
		applyLocalReadinessDiagnostic(nowMid, nowCr, pods, pvcs)
	}

	disaster, err := disasterStatus(ctx, cli, nowMid)
	if err != nil {
		return err
	}
	status.Disaster = disaster

	include.Pods = applyPodRoles(include.Pods, nowCrStatusBytes)
	status.CreationTimestamp = nowCr.GetCreationTimestamp()

	// Sort all include lists for deterministic comparison.
	for _, list := range [][]v1.IncludeModel{include.Statefulsets, include.Deployments, include.Daemonsets, include.Pods, include.Services, include.Pvcs} {
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	}

	// Skip update if status is unchanged.
	if equality.Semantic.DeepEqual(previous, *status) {
		return nil
	}

	// Only patch customResources field, not full status replacement.
	// SyncV2 runs in a separate goroutine — full replacement would overwrite
	// state/conditions written by the controller's sequential defers.
	computedCR := *status
	if updateErr := k8s.PatchMiddlewareStatusFields(ctx, cli, nowMid.Name, nowMid.Namespace, func(s *v1.MiddlewareStatus) {
		s.CustomResources = computedCR
	}); updateErr != nil {
		if apiErrors.IsNotFound(updateErr) {
			log.FromContext(ctx).Info("recomputeAndUpdateStatus: middleware not found on status update, skip", "namespace", nowMid.Namespace, "name", nowMid.Name)
			return nil
		}
		log.FromContext(ctx).Error(updateErr, "recomputeAndUpdateStatus: update middleware status error")
		return updateErr
	}
	return nil
}

// initialReadinessRecheckDeadline resolves the deadline from a fresh primary
// custom resource. The caller may hold the desired object from publish, which
// does not reliably carry API server-assigned creation metadata.
func initialReadinessRecheckDeadline(ctx context.Context, cli client.Client, cr *unstructured.Unstructured) (time.Time, bool) {
	if cr == nil {
		return time.Time{}, false
	}

	nowCr, err := k8s.GetCustomResource(ctx, cli, cr.GetName(), cr.GetNamespace(), cr.GroupVersionKind())
	if err != nil {
		log.FromContext(ctx).Info("initial readiness recheck: get custom resource skipped", "warning", true,
			"gvk", cr.GroupVersionKind().String(), "namespace", cr.GetNamespace(), "name", cr.GetName(), "err", err)
		return time.Time{}, false
	}
	return initialReadinessDeadline(nowCr)
}

// scheduleInitialReadinessRecheck wakes the event-driven synchronizer once the
// first-start grace period ends. Informers intentionally have no periodic
// resync, so without this one-shot timer a silent Pending PVC could otherwise
// remain in Creating indefinitely. Its owner stop channel cancels it on delete.
func scheduleInitialReadinessRecheck(ctx context.Context, stop <-chan struct{}, deadline time.Time, trigger func()) {
	delay := time.Until(deadline)
	if delay <= 0 {
		return
	}

	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()

		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-timer.C:
			// stop may become ready at the same instant as the timer. Prefer
			// cancellation so a deleted Middleware cannot trigger a stale read.
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			default:
			}
			trigger()
		}
	}()
}

// SyncCustomResourceV2 is an event-driven replacement for SyncCustomResource.
// Instead of a fixed ticker, it registers the namespace with NsInformerManager and
// registers a per-Middleware Debouncer that fires recomputeAndUpdateStatus on any
// relevant resource change in the namespace.
func SyncCustomResourceV2(ctx context.Context, cli client.Client, cr *unstructured.Unstructured, mid *v1.Middleware) error {
	if cr == nil {
		return fmt.Errorf("cr is nil")
	}
	if mid == nil {
		return fmt.Errorf("mid is nil")
	}

	ns := mid.Namespace
	key := SyncCustomResourceSessionKey(ns, mid.Name)
	session, owner, err := acquireSyncCustomResourceSession(ctx, key, cr.GroupVersionKind(), cr.GetName())
	if err != nil {
		return err
	}
	if !owner {
		// A package or baseline switch can change status rules without changing
		// the primary CR. Reuse the existing subscription and recompute from the
		// latest Middleware. Before registration, TriggerNow covers this join.
		NotifyMiddleware(ns, mid.Name)
		log.FromContext(ctx).Info("SyncCustomResourceV2 already running", "key", key, "gvk", cr.GroupVersionKind().String(), "cr", cr.GetName())
		return nil
	}
	defer session.release(key)

	// 1. Ensure NsInformerManager is available.
	mgr := GetNsInformerManager()
	if mgr == nil {
		return fmt.Errorf("NsInformerManager not started")
	}

	// 2. Register namespace informers. The session lease makes an old cleanup
	// distinct from a replacement session for the same Middleware.
	registrationKey := fmt.Sprintf("%s#%d", key, session.lease)
	if err := mgr.Register(session.ctx, ns, registrationKey); err != nil {
		if session.ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("register informer for ns %s: %w", ns, err)
	}
	defer mgr.Unregister(ns, registrationKey)

	// 3. Register the debouncer for this Middleware.
	var (
		debouncerPtr atomic.Pointer[Debouncer]
		retryMu      sync.Mutex
		retryTimer   *time.Timer
		retryCount   int
		retryGen     uint64
		retryFired   bool
		retryStopped bool
	)
	stopRetry := func() {
		retryMu.Lock()
		retryStopped = true
		retryFired = false
		retryGen++
		if retryTimer != nil {
			retryTimer.Stop()
			retryTimer = nil
		}
		retryMu.Unlock()
	}
	defer stopRetry()

	triggerFn := func() {
		select {
		case <-session.ctx.Done():
			return
		case <-session.stopCh:
			return
		default:
		}
		retryMu.Lock()
		if retryTimer != nil {
			retryTimer.Stop()
			retryTimer = nil
		}
		if !retryFired {
			retryCount = 0
		}
		retryFired = false
		retryGen++
		myGen := retryGen
		retryMu.Unlock()

		if recomputeErr := recomputeAndUpdateStatus(session.ctx, cli, cr, mid, mgr, registrationKey); recomputeErr != nil {
			retryMu.Lock()
			defer retryMu.Unlock()
			if retryStopped || session.ctx.Err() != nil {
				return
			}
			select {
			case <-session.stopCh:
				return
			default:
			}
			if retryGen != myGen || retryCount >= syncMaxRetryAttempts {
				return
			}
			retryCount++
			delay := nextSyncRetryDelay(retryCount)
			retryTimer = time.AfterFunc(delay, func() {
				retryMu.Lock()
				active := !retryStopped && retryGen == myGen && session.ctx.Err() == nil
				if active {
					retryFired = true
				}
				retryMu.Unlock()
				if !active {
					return
				}
				select {
				case <-session.stopCh:
					return
				default:
				}
				if d := debouncerPtr.Load(); d != nil {
					d.TriggerNow()
				} else {
					NotifyMiddleware(ns, mid.Name)
				}
			})
			return
		}

		retryMu.Lock()
		retryCount = 0
		retryFired = false
		retryMu.Unlock()
	}
	var debouncer *Debouncer
	if !session.registerIfActive(func() {
		debouncer = RegisterDebouncer(ns, mid.Name, triggerFn)
		debouncerPtr.Store(debouncer)
	}) {
		return nil
	}
	defer UnregisterDebouncerIfCurrent(ns, mid.Name, debouncer)

	// 4. Fire once immediately through the single-flight debouncer so initial
	// status computation never overlaps with subsequent events.
	debouncer.TriggerNow()

	// 5. Schedule any initial readiness recheck against this session's stop
	// channel so a replacement cannot inherit an old timer.
	if deadline, hasDeadline := initialReadinessRecheckDeadline(session.ctx, cli, cr); hasDeadline {
		scheduleInitialReadinessRecheck(session.ctx, session.stopCh, deadline, debouncer.TriggerNow)
	}

	// 6. Block until context is canceled or stop is signaled externally.
	select {
	case <-session.ctx.Done():
		return nil
	case <-session.stopCh:
		log.FromContext(ctx).Info("SyncCustomResourceV2 stop", "gvk", cr.GroupVersionKind().String(), "namespace", cr.GetNamespace(), "name", cr.GetName())
		return nil
	}
}
