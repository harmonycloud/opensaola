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
	"maps"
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
	if delay > syncRetryMaxDelay {
		return syncRetryMaxDelay
	}
	return delay
}

func hasOwnerUID(ownerReferences []metav1.OwnerReference, ownerUID types.UID) bool {
	if ownerUID == "" {
		return false
	}
	for _, ownerReference := range ownerReferences {
		if ownerReference.UID == ownerUID {
			return true
		}
	}
	return false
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

func collectOwnedPods(podList []corev1.Pod, candidates []ownerCandidate, middlewareName string) map[string]corev1.Pod {
	pods := make(map[string]corev1.Pod)
	for _, pod := range podList {
		matched, conflicted := ownerReferencesMatch(pod.OwnerReferences, candidates...)
		if matched {
			pods[pod.Name] = pod
			continue
		}
		if conflicted {
			continue
		}
		for _, key := range GeneralLabelKeys {
			if pod.GetLabels()[key] == middlewareName {
				pods[pod.Name] = pod
				break
			}
		}
	}
	return pods
}

func pvcBelongsToStatefulSet(pvc corev1.PersistentVolumeClaim, sts appsv1.StatefulSet) bool {
	if !pvcNameMatchesStatefulSetClaimTemplate(pvc.Name, sts) {
		return false
	}
	pvcLabels := pvc.GetLabels()
	if len(pvcLabels) == 0 {
		return false
	}
	for _, labelSet := range statefulSetPVCLabelSets(sts) {
		if labelsContainAll(pvcLabels, labelSet) {
			return true
		}
	}
	return false
}

func pvcNameMatchesStatefulSetClaimTemplate(pvcName string, sts appsv1.StatefulSet) bool {
	if pvcName == "" || sts.Name == "" {
		return false
	}
	for _, template := range sts.Spec.VolumeClaimTemplates {
		if template.Name == "" {
			continue
		}
		prefix := fmt.Sprintf("%s-%s-", template.Name, sts.Name)
		ordinal := strings.TrimPrefix(pvcName, prefix)
		if ordinal != pvcName && isStatefulSetPodOrdinal(ordinal) {
			return true
		}
	}
	return false
}

func isStatefulSetPodOrdinal(value string) bool {
	if value == "" {
		return false
	}
	ordinal, err := strconv.Atoi(value)
	return err == nil && ordinal >= 0
}

func statefulSetPVCLabelSets(sts appsv1.StatefulSet) []map[string]string {
	var labelSets []map[string]string
	// StatefulSet-created PVCs inherit selector matchLabels from the StatefulSet controller.
	if sts.Spec.Selector != nil && len(sts.Spec.Selector.MatchLabels) > 0 {
		labelSets = append(labelSets, maps.Clone(sts.Spec.Selector.MatchLabels))
	}
	if len(sts.Spec.Template.Labels) > 0 {
		labelSets = append(labelSets, maps.Clone(sts.Spec.Template.Labels))
	}
	return labelSets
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
	var (
		latest        gjson.Result
		latestTime    time.Time
		found         bool
		latestHasTime bool
	)

	for _, condition := range gjson.GetBytes(status, "conditions").Array() {
		if condition.Get("status").String() != string(metav1.ConditionTrue) {
			continue
		}

		conditionTime, err := time.Parse(time.RFC3339Nano, condition.Get("lastTransitionTime").String())
		conditionHasTime := err == nil
		if !found ||
			(!latestHasTime && conditionHasTime) ||
			(conditionHasTime && latestHasTime && conditionTime.After(latestTime)) {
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
	totalReplicas := int64(0)
	hasReplicaStatus := false
	for _, key := range []string{
		"coreNodesStatus.replicas",
		"replicantNodesStatus.replicas",
	} {
		if replicas := gjson.GetBytes(status, key); replicas.Exists() {
			totalReplicas += replicas.Int()
			hasReplicaStatus = true
		}
	}
	if hasReplicaStatus {
		target.Replicas = int(totalReplicas)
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

// recomputeAndUpdateStatus reads the latest Middleware and CR state, rebuilds
// the full include list from the local informer cache, and writes the result back
// to Middleware.status if anything changed.
func recomputeAndUpdateStatus(ctx context.Context, cli client.Client, cr *unstructured.Unstructured, mid *v1.Middleware, mgr *NsInformerManager, registrationKey string) error {
	var err error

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
	previousPhase := nowMid.Status.CustomResources.Phase
	previousCustomResources := *nowMid.Status.CustomResources.DeepCopy()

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

	nowMid.Status.CustomResources, err = customResourcesFromStatus(nowCrStatusBytes)
	if err != nil {
		log.FromContext(ctx).Error(err, "recomputeAndUpdateStatus: unmarshal cr status error")
		return err
	}

	// Replicas extraction
	var CRReplicasKeys = []string{"replicas", "size"}
	for _, key := range CRReplicasKeys {
		if gjson.GetBytes(nowCrStatusBytes, key).Exists() {
			nowMid.Status.CustomResources.Replicas = int(gjson.GetBytes(nowCrStatusBytes, key).Int())
		}
	}

	// Reason extraction
	var CRReasonKeys = []string{"reason"}
	for _, key := range CRReasonKeys {
		if gjson.GetBytes(nowCrStatusBytes, key).Exists() {
			nowMid.Status.CustomResources.Reason = gjson.GetBytes(nowCrStatusBytes, key).String()
		}
	}

	var (
		statefulsets = make(map[string]appsv1.StatefulSet)
		deployments  = make(map[string]appsv1.Deployment)
		daemonsets   = make(map[string]appsv1.DaemonSet)
		replicaSets  = make(map[string]appsv1.ReplicaSet)
		pods         = make(map[string]corev1.Pod)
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
	rulesDeclared := false
	if operatorOwnsStatus {
		nowMid.Status.CustomResources.Phase = phaseFromGenericStatus(nowCrStatusBytes, previousPhase)
		var ruleErr error
		rulesDeclared, ruleErr = applyDeclaredStatusRules(
			ctx,
			cli,
			nowMid,
			nowCr,
			previousCustomResources,
			&nowMid.Status.CustomResources,
		)
		if ruleErr != nil {
			log.FromContext(ctx).Error(ruleErr, "recomputeAndUpdateStatus: evaluate declared status rules", "middleware", nowMid.Name)
		}
	}
	if rulesDeclared {
		// A declaration is authoritative even when it returns null or fails. The
		// generic value above remains intact; do not combine it with a legacy
		// GVK-specific projector.
	} else if isEMQXV2beta1(nowCr.GroupVersionKind()) {
		projectEMQXV2beta1Status(nowCrStatusBytes, previousPhase, &nowMid.Status.CustomResources)
	} else if operatorOwnsStatus {
		// The generic operator-managed projection was set above.
	} else {
		switch nowCr.GroupVersionKind() {
		case appsv1.SchemeGroupVersion.WithKind("Deployment"):
			dep := new(appsv1.Deployment)
			if convErr := runtime.DefaultUnstructuredConverter.FromUnstructured(nowCr.Object, dep); convErr != nil {
				log.FromContext(ctx).Error(convErr, "recomputeAndUpdateStatus: decode deployment error")
				return convErr
			}
			nowMid.Status.CustomResources.Phase = k8s.DeriveDeploymentPhase(dep, previousPhase)
			deployments[dep.Name] = *dep
		case appsv1.SchemeGroupVersion.WithKind("StatefulSet"):
			sts := new(appsv1.StatefulSet)
			if convErr := runtime.DefaultUnstructuredConverter.FromUnstructured(nowCr.Object, sts); convErr != nil {
				log.FromContext(ctx).Error(convErr, "recomputeAndUpdateStatus: decode statefulset error")
				return convErr
			}
			nowMid.Status.CustomResources.Phase = k8s.DeriveStatefulSetPhase(sts, previousPhase)
			statefulsets[sts.Name] = *sts
		case appsv1.SchemeGroupVersion.WithKind("DaemonSet"):
			ds := new(appsv1.DaemonSet)
			if convErr := runtime.DefaultUnstructuredConverter.FromUnstructured(nowCr.Object, ds); convErr != nil {
				log.FromContext(ctx).Error(convErr, "recomputeAndUpdateStatus: decode daemonset error")
				return convErr
			}
			nowMid.Status.CustomResources.Phase = k8s.DeriveDaemonSetPhase(ds, previousPhase)
			nowMid.Status.CustomResources.Replicas = int(ds.Status.DesiredNumberScheduled)
			daemonsets[ds.Name] = *ds
		default:
			nowMid.Status.CustomResources.Phase = phaseFromGenericStatus(nowCrStatusBytes, previousPhase)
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

	// StatefulSets — list from local cache, filter by ownerRef or label.
	//
	// Must full-list then filter locally: some middleware operators do not set
	// middleware.cn/app labels, so pre-filtering by label would miss resources.
	statefulsetList := cache.ListStatefulSets(nowMid.Namespace)
	for _, statefulset := range statefulsetList {
		matched, conflicted := ownerReferencesMatch(statefulset.OwnerReferences, baseOwnerCandidates...)
		if matched {
			statefulsets[statefulset.Name] = statefulset
			continue
		}
		if conflicted {
			continue
		}
		for _, key := range GeneralLabelKeys {
			if statefulset.GetLabels()[key] == nowMid.Name {
				statefulsets[statefulset.Name] = statefulset
				continue
			}
		}
	}
	nowMid.Status.CustomResources.Include.Statefulsets = []v1.IncludeModel{}
	for key := range statefulsets {
		nowMid.Status.CustomResources.Include.Statefulsets = append(nowMid.Status.CustomResources.Include.Statefulsets, v1.IncludeModel{
			Name: key,
		})
	}

	// Deployments — list from local cache, filter by ownerRef or label.
	deploymentList := cache.ListDeployments(nowMid.Namespace)
	for _, deployment := range deploymentList {
		matched, conflicted := ownerReferencesMatch(deployment.OwnerReferences, baseOwnerCandidates...)
		if matched {
			deployments[deployment.Name] = deployment
			continue
		}
		if conflicted {
			continue
		}
		for _, key := range GeneralLabelKeys {
			if deployment.GetLabels()[key] == nowMid.Name {
				deployments[deployment.Name] = deployment
				continue
			}
		}
	}
	nowMid.Status.CustomResources.Include.Deployments = []v1.IncludeModel{}
	for key := range deployments {
		nowMid.Status.CustomResources.Include.Deployments = append(nowMid.Status.CustomResources.Include.Deployments, v1.IncludeModel{
			Name: key,
		})
	}

	// DaemonSets — list from local cache, filter by ownerRef or label.
	daemonsetList := cache.ListDaemonSets(nowMid.Namespace)
	for _, daemonset := range daemonsetList {
		matched, conflicted := ownerReferencesMatch(daemonset.OwnerReferences, baseOwnerCandidates...)
		if matched {
			daemonsets[daemonset.Name] = daemonset
			continue
		}
		if conflicted {
			continue
		}
		for _, key := range GeneralLabelKeys {
			if daemonset.GetLabels()[key] == nowMid.Name {
				daemonsets[daemonset.Name] = daemonset
				continue
			}
		}
	}
	nowMid.Status.CustomResources.Include.Daemonsets = []v1.IncludeModel{}
	for key := range daemonsets {
		nowMid.Status.CustomResources.Include.Daemonsets = append(nowMid.Status.CustomResources.Include.Daemonsets, v1.IncludeModel{
			Name: key,
		})
	}

	// ReplicaSets — list from local cache, filter by ownerRef to known deployments.
	deploymentOwnerCandidates := make([]ownerCandidate, 0, len(deployments))
	for _, deployment := range deployments {
		deploymentOwnerCandidates = append(deploymentOwnerCandidates, ownerCandidate{
			APIVersion: appsv1.SchemeGroupVersion.String(),
			Kind:       "Deployment",
			Name:       deployment.Name,
			UID:        deployment.UID,
		})
	}
	replicaSetList := cache.ListReplicaSets(nowMid.Namespace)
	for name, replicaSet := range collectOwnedReplicaSets(replicaSetList, deploymentOwnerCandidates) {
		replicaSets[name] = replicaSet
	}

	// Pods — list from local cache, filter by ownerRef or label.
	podOwnerCandidates := append([]ownerCandidate{}, baseOwnerCandidates...)
	for _, replicaSet := range replicaSets {
		podOwnerCandidates = append(podOwnerCandidates, ownerCandidate{
			APIVersion: appsv1.SchemeGroupVersion.String(),
			Kind:       "ReplicaSet",
			Name:       replicaSet.Name,
			UID:        replicaSet.UID,
		})
	}
	for _, statefulset := range statefulsets {
		podOwnerCandidates = append(podOwnerCandidates, ownerCandidate{
			APIVersion: appsv1.SchemeGroupVersion.String(),
			Kind:       "StatefulSet",
			Name:       statefulset.Name,
			UID:        statefulset.UID,
		})
	}
	for _, daemonset := range daemonsets {
		podOwnerCandidates = append(podOwnerCandidates, ownerCandidate{
			APIVersion: appsv1.SchemeGroupVersion.String(),
			Kind:       "DaemonSet",
			Name:       daemonset.Name,
			UID:        daemonset.UID,
		})
	}
	podList := cache.ListPods(nowMid.Namespace)
	for name, pod := range collectOwnedPods(podList, podOwnerCandidates, nowMid.Name) {
		pods[name] = pod
	}
	var podsPvcNameList []string
	nowMid.Status.CustomResources.Include.Pods = []v1.IncludeModel{}
	for key, value := range pods {
		nowMid.Status.CustomResources.Include.Pods = append(nowMid.Status.CustomResources.Include.Pods, v1.IncludeModel{
			Name: key,
		})
		for _, volume := range value.Spec.Volumes {
			if volume.PersistentVolumeClaim != nil && volume.PersistentVolumeClaim.ClaimName != "" {
				podsPvcNameList = append(podsPvcNameList, volume.PersistentVolumeClaim.ClaimName)
			}
		}
	}

	// Services — list from local cache, filter by ownerRef or label.
	serviceList := cache.ListServices(nowMid.Namespace)
	for _, service := range serviceList {
		matched, conflicted := ownerReferencesMatch(service.OwnerReferences, baseOwnerCandidates...)
		if matched {
			services[service.Name] = service
			continue
		}
		if conflicted {
			continue
		}
		for _, key := range GeneralLabelKeys {
			if service.GetLabels()[key] == nowMid.Name {
				services[service.Name] = service
				continue
			}
		}
	}
	nowMid.Status.CustomResources.Include.Services = []v1.IncludeModel{}
	for key, value := range services {
		svc := v1.IncludeModel{
			Name: key,
		}
		if value.GetLabels() != nil {
			svc.Source = value.GetLabels()[v1.LabelSource]
			svc.SourceName = value.GetLabels()[v1.LabelSourceName]
		}
		nowMid.Status.CustomResources.Include.Services = append(nowMid.Status.CustomResources.Include.Services, svc)
	}

	// PVCs — list from local cache, filter by ownerRef, label, StatefulSet claim template labels, or pod volume claim name.
	pvcList := cache.ListPVCs(nowMid.Namespace)
	for _, pvc := range pvcList {
		matched, conflicted := ownerReferencesMatch(pvc.OwnerReferences, baseOwnerCandidates...)
		if matched {
			pvcs[pvc.Name] = pvc
			continue
		}
		if conflicted {
			continue
		}
		for _, key := range GeneralLabelKeys {
			if pvc.GetLabels()[key] == nowMid.Name {
				pvcs[pvc.Name] = pvc
				continue
			}
		}
		for _, statefulset := range statefulsets {
			if pvcBelongsToStatefulSet(pvc, statefulset) {
				pvcs[pvc.Name] = pvc
				break
			}
		}
		for _, podPvcName := range podsPvcNameList {
			if pvc.Name == podPvcName {
				pvcs[pvc.Name] = pvc
				break
			}
		}
	}
	nowMid.Status.CustomResources.Include.Pvcs = []v1.IncludeModel{}
	for key := range pvcs {
		nowMid.Status.CustomResources.Include.Pvcs = append(nowMid.Status.CustomResources.Include.Pvcs, v1.IncludeModel{
			Name: key,
		})
	}
	if !operatorOwnsStatus {
		applyLocalReadinessDiagnostic(nowMid, nowCr, pods, pvcs)
	}

	// Disaster sync — unchanged from V1, still reads from API server via k8s helpers.
	nowMid.Status.CustomResources.Disaster = new(v1.Disaster)
	if _, ok := nowMid.GetAnnotations()[v1.AnnotationDisasterSyncer]; ok {
		split := strings.Split(nowMid.GetAnnotations()[v1.AnnotationDisasterSyncer], "/")
		if len(split) == 4 {
			group := split[0]
			version := split[1]
			kind := split[2]
			name := split[3]
			disasterSyncer, dsErr := k8s.GetCustomResource(ctx, cli, name, nowMid.Namespace, schema.GroupVersionKind{
				Group:   group,
				Version: version,
				Kind:    kind,
			})
			if dsErr != nil && !apiErrors.IsNotFound(dsErr) {
				log.FromContext(ctx).Error(dsErr, "recomputeAndUpdateStatus: get disaster syncer error")
				return dsErr
			}
			if disasterSyncer != nil {
				disasterSyncerBytes, marshalErr := json.Marshal(disasterSyncer)
				if marshalErr != nil {
					log.FromContext(ctx).Error(marshalErr, "recomputeAndUpdateStatus: marshal disaster syncer error")
					return marshalErr
				}
				nowMid.Status.CustomResources.Disaster.Gossip = new(v1.Gossip)
				if gjson.GetBytes(disasterSyncerBytes, "spec.config.advertiseAddr").Exists() {
					nowMid.Status.CustomResources.Disaster.Gossip.AdvertiseAddress = gjson.GetBytes(disasterSyncerBytes, "spec.config.advertiseAddr").String()
				}
				if gjson.GetBytes(disasterSyncerBytes, "spec.config.advertisePort").Exists() {
					nowMid.Status.CustomResources.Disaster.Gossip.AdvertisePort = gjson.GetBytes(disasterSyncerBytes, "spec.config.advertisePort").Int()
				}
				if gjson.GetBytes(disasterSyncerBytes, "status.Phase").Exists() {
					nowMid.Status.CustomResources.Disaster.Gossip.Phase = gjson.GetBytes(disasterSyncerBytes, "status.Phase").String()
				}
				if gjson.GetBytes(disasterSyncerBytes, "status.localClusterStatus.clusterRole").Exists() {
					nowMid.Status.CustomResources.Disaster.Gossip.ClusterRole = gjson.GetBytes(disasterSyncerBytes, "status.localClusterStatus.clusterRole").String()
				}
				if gjson.GetBytes(disasterSyncerBytes, "status.localClusterStatus.clusterPhase").Exists() {
					nowMid.Status.CustomResources.Disaster.Gossip.ClusterPhase = gjson.GetBytes(disasterSyncerBytes, "status.localClusterStatus.clusterPhase").String()
				}
				if gjson.GetBytes(disasterSyncerBytes, "spec.DRCluster.role").Exists() {
					nowMid.Status.CustomResources.Disaster.Gossip.Role = gjson.GetBytes(disasterSyncerBytes, "spec.DRCluster.role").String()
				}
				if gjson.GetBytes(disasterSyncerBytes, "status.GossipPhase").Exists() {
					nowMid.Status.CustomResources.Disaster.Gossip.GossipPhase = gjson.GetBytes(disasterSyncerBytes, "status.GossipPhase").String()
				}
			}
		}

		// DataSyncer annotation — unchanged from V1.
		if _, ok := nowMid.GetAnnotations()[v1.AnnotationDataSyncer]; ok {
			split := strings.Split(nowMid.GetAnnotations()[v1.AnnotationDataSyncer], "/")
			if len(split) == 4 {
				group := split[0]
				version := split[1]
				kind := split[2]
				name := split[3]
				dataSyncer, dtErr := k8s.GetCustomResource(ctx, cli, name, nowMid.Namespace, schema.GroupVersionKind{
					Group:   group,
					Version: version,
					Kind:    kind,
				})
				if dtErr != nil && !apiErrors.IsNotFound(dtErr) {
					log.FromContext(ctx).Error(dtErr, "recomputeAndUpdateStatus: get data syncer error")
					return dtErr
				}
				if dataSyncer != nil {
					dataSyncerBytes, marshalErr := json.Marshal(dataSyncer)
					if marshalErr != nil {
						log.FromContext(ctx).Error(marshalErr, "recomputeAndUpdateStatus: marshal data syncer error")
						return marshalErr
					}
					nowMid.Status.CustomResources.Disaster.Data = new(v1.Data)
					var AddressKeys = []string{"spec.config.target.address", "spec.helmvalues.config.target.address"}
					for _, key := range AddressKeys {
						if gjson.GetBytes(dataSyncerBytes, key).Exists() {
							nowMid.Status.CustomResources.Disaster.Data.Address = gjson.GetBytes(dataSyncerBytes, key).String()
						}
					}
					var OppositeAddress = []string{"spec.config.source.address", "spec.helmvalues.config.source.address"}
					for _, key := range OppositeAddress {
						if gjson.GetBytes(dataSyncerBytes, key).Exists() {
							nowMid.Status.CustomResources.Disaster.Data.OppositeAddress = gjson.GetBytes(dataSyncerBytes, key).String()
						}
					}
					var PhaseKeys = []string{"status.phase"}
					for _, key := range PhaseKeys {
						if gjson.GetBytes(dataSyncerBytes, key).Exists() {
							nowMid.Status.CustomResources.Disaster.Data.Phase = gjson.GetBytes(dataSyncerBytes, key).String()
						}
					}
					var OppositeClusterNameKeys = []string{"spec.config.source.clusterName", "spec.helmvalues.config.source.clusterName"}
					for _, key := range OppositeClusterNameKeys {
						if gjson.GetBytes(dataSyncerBytes, key).Exists() {
							nowMid.Status.CustomResources.Disaster.Data.OppositeClusterName = gjson.GetBytes(dataSyncerBytes, key).String()
						}
					}
					var OppositeClusterNamespaceKeys = []string{"spec.config.source.clusterNamespace", "spec.helmvalues.config.source.clusterNamespace"}
					for _, key := range OppositeClusterNamespaceKeys {
						if gjson.GetBytes(dataSyncerBytes, key).Exists() {
							nowMid.Status.CustomResources.Disaster.Data.OppositeClusterNamespace = gjson.GetBytes(dataSyncerBytes, key).String()
						}
					}
				}
			}
		}

		if oppID, ok := nowMid.GetAnnotations()[v1.AnnotationOppositeClusterId]; ok {
			if nowMid.Status.CustomResources.Disaster.Data == nil {
				nowMid.Status.CustomResources.Disaster.Data = new(v1.Data)
			}
			nowMid.Status.CustomResources.Disaster.Data.OppositeClusterId = oppID
		}
	}

	// Conditions — enrich pod list with role/type from CR status conditions.
	var PodNameKeys = []string{"name", "podName"}
	for _, key := range ConditionKeys {
		if gjson.GetBytes(nowCrStatusBytes, key).Exists() {
		loop1:
			for _, condition := range gjson.GetBytes(nowCrStatusBytes, key).Array() {
				for _, nameKey := range PodNameKeys {
					for idx, pod := range nowMid.Status.CustomResources.Include.Pods {
						if condition.Get(nameKey).String() == pod.Name {
							nowMid.Status.CustomResources.Include.Pods[idx].Type = condition.Get("type").String()
							continue loop1
						}
					}
					if condition.Get(nameKey).String() != "" {
						nowMid.Status.CustomResources.Include.Pods = append(nowMid.Status.CustomResources.Include.Pods, v1.IncludeModel{
							Name: condition.Get(nameKey).String(),
							Type: condition.Get("type").String(),
						})
					}
				}
			}
		}
	}

	nowMid.Status.CustomResources.CreationTimestamp = nowCr.GetCreationTimestamp()

	// Sort all include lists for deterministic comparison.
	sort.Slice(nowMid.Status.CustomResources.Include.Statefulsets, func(i, j int) bool {
		return nowMid.Status.CustomResources.Include.Statefulsets[i].Name < nowMid.Status.CustomResources.Include.Statefulsets[j].Name
	})
	sort.Slice(nowMid.Status.CustomResources.Include.Deployments, func(i, j int) bool {
		return nowMid.Status.CustomResources.Include.Deployments[i].Name < nowMid.Status.CustomResources.Include.Deployments[j].Name
	})
	sort.Slice(nowMid.Status.CustomResources.Include.Daemonsets, func(i, j int) bool {
		return nowMid.Status.CustomResources.Include.Daemonsets[i].Name < nowMid.Status.CustomResources.Include.Daemonsets[j].Name
	})
	sort.Slice(nowMid.Status.CustomResources.Include.Pods, func(i, j int) bool {
		return nowMid.Status.CustomResources.Include.Pods[i].Name < nowMid.Status.CustomResources.Include.Pods[j].Name
	})
	sort.Slice(nowMid.Status.CustomResources.Include.Services, func(i, j int) bool {
		return nowMid.Status.CustomResources.Include.Services[i].Name < nowMid.Status.CustomResources.Include.Services[j].Name
	})
	sort.Slice(nowMid.Status.CustomResources.Include.Pvcs, func(i, j int) bool {
		return nowMid.Status.CustomResources.Include.Pvcs[i].Name < nowMid.Status.CustomResources.Include.Pvcs[j].Name
	})

	// Skip update if status is unchanged.
	if equality.Semantic.DeepEqual(previousCustomResources, nowMid.Status.CustomResources) {
		return nil
	}

	// Only patch customResources field, not full status replacement.
	// SyncV2 runs in a separate goroutine — full replacement would overwrite
	// state/conditions written by the controller's sequential defers.
	computedCR := nowMid.Status.CustomResources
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
	midKey := SyncCustomResourceSessionKey(ns, mid.Name)
	key := midKey
	session, owner, err := acquireSyncCustomResourceSession(ctx, key, cr.GroupVersionKind(), cr.GetName())
	if err != nil {
		return err
	}
	if !owner {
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
	registrationKey := fmt.Sprintf("%s#%d", midKey, session.lease)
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
