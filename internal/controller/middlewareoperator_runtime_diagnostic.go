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

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/harmonycloud/opensaola/internal/service/status"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type runtimeObjectSnapshot struct {
	replicaSets []appsv1.ReplicaSet
	pods        []corev1.Pod
	pvcs        []corev1.PersistentVolumeClaim
	events      []corev1.Event
	err         error
}

// Empty and invalid selectors neither restrict list operations nor match objects.
func runtimeSelector(deployment *appsv1.Deployment) labels.Selector {
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if deployment.Spec.Selector == nil || err != nil || selector.Empty() {
		return nil
	}
	return selector
}

func deploymentNeedsPVCList(deployment *appsv1.Deployment, pods []corev1.Pod, podListErr error) bool {
	hasClaim := func(vol corev1.Volume) bool {
		return vol.PersistentVolumeClaim != nil && vol.PersistentVolumeClaim.ClaimName != ""
	}
	return podListErr != nil || slices.ContainsFunc(deployment.Spec.Template.Spec.Volumes, hasClaim) ||
		slices.ContainsFunc(pods, func(pod corev1.Pod) bool { return slices.ContainsFunc(pod.Spec.Volumes, hasClaim) })
}

func (r *MiddlewareOperatorRuntimeReconciler) collectRuntimeObjects(ctx context.Context, reader client.Reader, deployment *appsv1.Deployment) runtimeObjectSnapshot {
	if reader == nil {
		reader = r.Client
	}
	var snapshot runtimeObjectSnapshot
	logger := log.FromContext(ctx).WithValues(
		"deploymentNamespace", deployment.Namespace,
		"deploymentName", deployment.Name,
	)

	list := func(kind string, dst client.ObjectList, opts ...client.ListOption) error {
		err := reader.List(ctx, dst, opts...)
		if err != nil {
			logger.Error(err, "list "+kind+" for runtime diagnostics failed")
			snapshot.err = errors.Join(snapshot.err, fmt.Errorf("list %s for runtime diagnostics: %w", kind, err))
		}
		return err
	}
	namespace := client.InNamespace(deployment.Namespace)
	scoped := []client.ListOption{namespace}
	if selector := runtimeSelector(deployment); selector != nil {
		scoped = append(scoped, client.MatchingLabelsSelector{Selector: selector})
	}
	var replicaSets appsv1.ReplicaSetList
	if list("ReplicaSets", &replicaSets, scoped...) == nil {
		snapshot.replicaSets = replicaSets.Items
	}
	var pods corev1.PodList
	podErr := list("Pods", &pods, scoped...)
	if podErr == nil {
		snapshot.pods = pods.Items
	}

	related := filterRuntimeReplicaSets(deployment, snapshot.replicaSets)
	if deploymentNeedsPVCList(deployment, filterRuntimePods(deployment, related, snapshot.pods), podErr) {
		var pvcs corev1.PersistentVolumeClaimList
		if list("PVCs", &pvcs, namespace) == nil {
			snapshot.pvcs = pvcs.Items
		}
	}
	var events corev1.EventList
	if list("Events", &events, namespace) == nil {
		snapshot.events = events.Items
	}
	return snapshot
}

func deriveRuntimeDiagnostic(
	moName string,
	deployment *appsv1.Deployment,
	replicaSets []appsv1.ReplicaSet,
	pods []corev1.Pod,
	pvcs []corev1.PersistentVolumeClaim,
	events []corev1.Event,
	collectionErrors ...error,
) string {
	relatedReplicaSets := filterRuntimeReplicaSets(deployment, replicaSets)
	relatedPods := filterRuntimePods(deployment, relatedReplicaSets, pods)
	relatedPVCs := filterRuntimePVCs(deployment, relatedPods, pvcs)
	relatedEvents := filterRuntimeEvents(deployment, relatedReplicaSets, relatedPods, relatedPVCs, events)
	collectionErr := errors.Join(collectionErrors...)

	if deploymentRuntimeReady(deployment) {
		return "Ready"
	}
	if diagnostic := podWaitingDiagnostic(moName, deployment, relatedPods, relatedEvents); diagnostic != "" {
		return diagnostic
	}
	if diagnostic := pvcPendingDiagnostic(moName, deployment, relatedPVCs, relatedEvents); diagnostic != "" {
		return diagnostic
	}
	if deployment.Status.ObservedGeneration > 0 && deployment.Generation > 0 && deployment.Status.ObservedGeneration < deployment.Generation {
		return runtimeDiagnostic(moName, deployment, status.Diagnostic{
			Phase:        status.PhaseRuntimeReconcile,
			FailedObject: deploymentObjectRef(deployment),
			Cause:        fmt.Errorf("deployment status is stale"),
			Next:         fmt.Sprintf("kubectl rollout status deployment/%s -n %s; kubectl describe deployment/%s -n %s", deployment.Name, deployment.Namespace, deployment.Name, deployment.Namespace),
		})
	}
	if collectionErr != nil {
		return runtimeDiagnostic(moName, deployment, status.Diagnostic{
			Phase:        status.PhaseRuntimeReconcile,
			FailedObject: deploymentObjectRef(deployment),
			FieldPath:    "runtimeObjectSnapshot",
			Expected:     "list ReplicaSets, Pods, PVCs and Events",
			Actual:       "list failed",
			Cause:        collectionErr,
			Next:         fmt.Sprintf("check operator RBAC for apps/replicasets and core pods,persistentvolumeclaims,events; kubectl auth can-i list pods -n %s --as=<operator-service-account>", deployment.Namespace),
		})
	}
	if diagnostic := warningEventDiagnostic(moName, deployment, relatedEvents); diagnostic != "" {
		return diagnostic
	}
	if diagnostic := deploymentNotReadyDiagnostic(moName, deployment); diagnostic != "" {
		return diagnostic
	}

	return deriveRuntimePhase(&deployment.Status)
}

func deploymentNotReadyDiagnostic(moName string, deployment *appsv1.Deployment) string {
	if deploymentRuntimeReady(deployment) || deploymentScaledToZero(deployment) {
		return ""
	}

	condition := deploymentFailureCondition(deployment.Status.Conditions)
	causeParts := []string{
		fmt.Sprintf("replicas=%d", deployment.Status.Replicas),
		fmt.Sprintf("updatedReplicas=%d", deployment.Status.UpdatedReplicas),
		fmt.Sprintf("readyReplicas=%d", deployment.Status.ReadyReplicas),
		fmt.Sprintf("availableReplicas=%d", deployment.Status.AvailableReplicas),
		fmt.Sprintf("unavailableReplicas=%d", deployment.Status.UnavailableReplicas),
	}
	actual := status.RuntimeCause(causeParts)
	if condition != nil {
		causeParts = append(causeParts,
			fmt.Sprintf("deploymentCondition=%s", condition.Type),
			fmt.Sprintf("conditionStatus=%s", condition.Status),
			status.DiagnosticValue("reason", condition.Reason),
			status.DiagnosticValue("message", condition.Message),
		)
		if condition.Reason != "" {
			actual = condition.Reason
		}
	}

	return runtimeDiagnostic(moName, deployment, status.Diagnostic{
		Phase:        status.PhaseWorkloadReadiness,
		FailedObject: deploymentObjectRef(deployment),
		FieldPath:    "status",
		Expected:     "observedGeneration>=generation, updatedReplicas==replicas, readyReplicas==replicas, availableReplicas==replicas, unavailableReplicas=0",
		Actual:       actual,
		Next:         fmt.Sprintf("kubectl describe deployment %s -n %s; kubectl rollout status deployment/%s -n %s", deployment.Name, deployment.Namespace, deployment.Name, deployment.Namespace),
		Cause:        fmt.Errorf("%s", status.RuntimeCause(causeParts)),
	})
}

func deploymentFailureCondition(conditions []appsv1.DeploymentCondition) *appsv1.DeploymentCondition {
	// Priority is independent of the API's condition order.
	for _, want := range []appsv1.DeploymentCondition{
		{Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue},
		{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse},
		{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionFalse},
	} {
		for i, c := range conditions {
			if c.Type == want.Type && c.Status == want.Status {
				return &conditions[i]
			}
		}
	}
	return nil
}

func podWaitingDiagnostic(moName string, deployment *appsv1.Deployment, pods []corev1.Pod, events []corev1.Event) string {
	sort.Slice(pods, func(i, j int) bool {
		return pods[i].Name < pods[j].Name
	})
	for _, pod := range pods {
		if waiting := status.FirstWaitingContainer(&pod, nil); waiting != nil {
			event := latestEventForObject(events, "Pod", pod.Name)
			cause := status.RuntimeCause(append(waiting.Details, eventDetails(event)...))
			return runtimeDiagnostic(moName, deployment, status.Diagnostic{
				Phase:        status.PhaseWorkloadReadiness,
				FailedObject: podObjectRef(&pod),
				FieldPath:    waiting.FieldPath,
				Expected:     "container ready",
				Actual:       waiting.Reason,
				Next:         fmt.Sprintf("kubectl describe pod %s -n %s; kubectl get events -n %s --field-selector involvedObject.name=%s --sort-by=.lastTimestamp", pod.Name, pod.Namespace, pod.Namespace, pod.Name),
				Cause:        fmt.Errorf("%s", cause),
			})
		}
		if diagnostic := podConditionDiagnostic(moName, deployment, &pod, events); diagnostic != "" {
			return diagnostic
		}
	}
	return ""
}

func podConditionDiagnostic(moName string, deployment *appsv1.Deployment, pod *corev1.Pod, events []corev1.Event) string {
	for _, condition := range pod.Status.Conditions {
		if condition.Status != corev1.ConditionFalse && condition.Status != corev1.ConditionUnknown {
			continue
		}
		if condition.Type != corev1.PodScheduled && condition.Type != corev1.ContainersReady && condition.Type != corev1.PodReady {
			continue
		}
		event := latestEventForObject(events, "Pod", pod.Name)
		causeParts := []string{
			fmt.Sprintf("podCondition=%s", condition.Type),
			status.DiagnosticValue("nodeName", pod.Spec.NodeName),
			status.DiagnosticValue("serviceAccountName", pod.Spec.ServiceAccountName),
			fmt.Sprintf("reason=%s", condition.Reason),
			fmt.Sprintf("message=%s", condition.Message),
		}
		causeParts = append(causeParts, eventDetails(event)...)
		cause := status.RuntimeCause(causeParts)
		return runtimeDiagnostic(moName, deployment, status.Diagnostic{
			Phase:        status.PhaseWorkloadReadiness,
			FailedObject: podObjectRef(pod),
			FieldPath:    fmt.Sprintf("status.conditions[type=%s]", condition.Type),
			Expected:     "pod condition True",
			Actual:       string(condition.Status),
			Next:         fmt.Sprintf("kubectl describe pod %s -n %s; kubectl get events -n %s --field-selector involvedObject.name=%s --sort-by=.lastTimestamp", pod.Name, pod.Namespace, pod.Namespace, pod.Name),
			Cause:        fmt.Errorf("%s", cause),
		})
	}
	return ""
}

func pvcPendingDiagnostic(moName string, deployment *appsv1.Deployment, pvcs []corev1.PersistentVolumeClaim, events []corev1.Event) string {
	sort.Slice(pvcs, func(i, j int) bool {
		return pvcs[i].Name < pvcs[j].Name
	})
	for _, pvc := range pvcs {
		if pvc.Status.Phase != corev1.ClaimPending {
			continue
		}
		event := latestEventForObject(events, "PersistentVolumeClaim", pvc.Name)
		cause := status.RuntimeCause(append(status.PendingPVCDetails(&pvc), eventDetails(event)...))
		return runtimeDiagnostic(moName, deployment, status.Diagnostic{
			Phase:        status.PhaseWorkloadReadiness,
			FailedObject: pvcObjectRef(&pvc),
			FieldPath:    "status.phase",
			Expected:     string(corev1.ClaimBound),
			Actual:       string(pvc.Status.Phase),
			Next:         fmt.Sprintf("kubectl describe pvc %s -n %s; kubectl get events -n %s --field-selector involvedObject.name=%s --sort-by=.lastTimestamp", pvc.Name, pvc.Namespace, pvc.Namespace, pvc.Name),
			Cause:        fmt.Errorf("%s", cause),
		})
	}
	return ""
}

func warningEventDiagnostic(moName string, deployment *appsv1.Deployment, events []corev1.Event) string {
	event := latestRuntimeEvent(events, func(event *corev1.Event) bool { return isInterestingEvent(*event) })
	if event == nil {
		return ""
	}
	return runtimeDiagnostic(moName, deployment, status.Diagnostic{
		Phase:        status.PhaseWorkloadReadiness,
		FailedObject: eventObjectRef(event),
		FieldPath:    "events",
		Expected:     "no Warning events",
		Actual:       event.Reason,
		Next:         fmt.Sprintf("kubectl describe %s %s -n %s; kubectl get events -n %s --field-selector involvedObject.name=%s --sort-by=.lastTimestamp", strings.ToLower(event.InvolvedObject.Kind), event.InvolvedObject.Name, event.Namespace, event.Namespace, event.InvolvedObject.Name),
		Cause:        fmt.Errorf("%s", status.RuntimeCause(eventDetails(event))),
	})
}

func deploymentScaledToZero(deployment *appsv1.Deployment) bool {
	return deployment != nil &&
		deployment.Spec.Replicas != nil &&
		*deployment.Spec.Replicas == 0 &&
		deployment.Status.Replicas == 0
}

func deploymentRuntimeReady(deployment *appsv1.Deployment) bool {
	if deployment == nil {
		return false
	}
	desired := ptr.Deref(deployment.Spec.Replicas, 1)
	status := deployment.Status
	return desired > 0 && status.ObservedGeneration >= deployment.Generation && status.Replicas >= desired &&
		status.ReadyReplicas == status.Replicas &&
		status.AvailableReplicas == status.Replicas &&
		status.UpdatedReplicas == status.Replicas &&
		status.UnavailableReplicas == 0
}

func runtimeDiagnostic(moName string, deployment *appsv1.Deployment, diagnostic status.Diagnostic) string {
	diagnostic.Controller = "middlewareoperator-runtime"
	diagnostic.Owner = deploymentObjectRef(deployment)
	diagnostic.Generation = deployment.Generation
	diagnostic.ObservedGeneration = deployment.Status.ObservedGeneration
	diagnostic.Resource = status.ObjectRef{
		APIVersion: "middleware.cn/v1",
		Kind:       "MiddlewareOperator",
		Namespace:  deployment.Namespace,
		Name:       moName,
	}
	return diagnostic.Message()
}

func filterRuntimeReplicaSets(deployment *appsv1.Deployment, replicaSets []appsv1.ReplicaSet) []appsv1.ReplicaSet {
	filtered := make([]appsv1.ReplicaSet, 0, len(replicaSets))
	for _, replicaSet := range replicaSets {
		if ownedByDeployment(replicaSet.OwnerReferences, deployment.Name) {
			filtered = append(filtered, replicaSet)
		}
	}
	return filtered
}

func filterRuntimePods(deployment *appsv1.Deployment, replicaSets []appsv1.ReplicaSet, pods []corev1.Pod) []corev1.Pod {
	replicaSetNames := make(map[string]bool, len(replicaSets))
	for _, rs := range replicaSets {
		replicaSetNames[rs.Name] = true
	}
	ownedByReplicaSet := func(ref metav1.OwnerReference) bool { return ref.Kind == "ReplicaSet" && replicaSetNames[ref.Name] }
	selector := runtimeSelector(deployment)
	filtered := make([]corev1.Pod, 0, len(pods))
	for _, pod := range pods {
		if pod.Namespace == deployment.Namespace && (ownedByDeployment(pod.OwnerReferences, deployment.Name) ||
			selector != nil && selector.Matches(labels.Set(pod.Labels)) || slices.ContainsFunc(pod.OwnerReferences, ownedByReplicaSet)) {
			filtered = append(filtered, pod)
		}
	}
	return filtered
}

func filterRuntimePVCs(deployment *appsv1.Deployment, pods []corev1.Pod, pvcs []corev1.PersistentVolumeClaim) []corev1.PersistentVolumeClaim {
	claimNames := make(map[string]struct{})
	for _, pod := range pods {
		for _, volume := range pod.Spec.Volumes {
			if volume.PersistentVolumeClaim == nil || volume.PersistentVolumeClaim.ClaimName == "" {
				continue
			}
			claimNames[fmt.Sprintf("%s/%s", pod.Namespace, volume.PersistentVolumeClaim.ClaimName)] = struct{}{}
		}
	}

	selector := runtimeSelector(deployment)
	filtered := make([]corev1.PersistentVolumeClaim, 0, len(pvcs))
	for _, pvc := range pvcs {
		_, claimed := claimNames[pvc.Namespace+"/"+pvc.Name]
		if pvc.Namespace == deployment.Namespace && (claimed || ownedByDeployment(pvc.OwnerReferences, deployment.Name) ||
			selector != nil && selector.Matches(labels.Set(pvc.Labels))) {
			filtered = append(filtered, pvc)
		}
	}
	return filtered
}

func filterRuntimeEvents(
	deployment *appsv1.Deployment,
	replicaSets []appsv1.ReplicaSet,
	pods []corev1.Pod,
	pvcs []corev1.PersistentVolumeClaim,
	events []corev1.Event,
) []corev1.Event {
	related := map[string]bool{eventKey("Deployment", deployment.Name): true}
	for _, rs := range replicaSets {
		related[eventKey("ReplicaSet", rs.Name)] = true
	}
	for _, pod := range pods {
		related[eventKey("Pod", pod.Name)] = true
	}
	for _, pvc := range pvcs {
		related[eventKey("PersistentVolumeClaim", pvc.Name)] = true
	}
	filtered := make([]corev1.Event, 0, len(events))
	for _, event := range events {
		ref := event.InvolvedObject
		if event.Namespace == deployment.Namespace && related[eventKey(ref.Kind, ref.Name)] && isInterestingEvent(event) {
			filtered = append(filtered, event)
		}
	}
	return filtered
}

func latestRuntimeEvent(events []corev1.Event, match func(*corev1.Event) bool) *corev1.Event {
	var latest *corev1.Event
	for i := range events {
		event := &events[i]
		if match(event) && (latest == nil || eventTimestamp(event).After(eventTimestamp(latest))) {
			latest = event
		}
	}
	return latest
}

func latestEventForObject(events []corev1.Event, kind, name string) *corev1.Event {
	return latestRuntimeEvent(events, func(event *corev1.Event) bool {
		return event.InvolvedObject.Kind == kind && event.InvolvedObject.Name == name
	})
}

func isInterestingEvent(event corev1.Event) bool {
	if event.Type == corev1.EventTypeWarning {
		return true
	}
	switch event.Reason {
	case "BackOff", "ErrImagePull", "Failed", "FailedAttachVolume", "FailedBinding", "FailedCreate", "FailedMount", "FailedPull", "FailedScheduling", "ImagePullBackOff", "Unhealthy":
		return true
	default:
		return false
	}
}

func eventTimestamp(event *corev1.Event) time.Time {
	switch {
	case !event.EventTime.IsZero():
		return event.EventTime.Time
	case !event.LastTimestamp.IsZero():
		return event.LastTimestamp.Time
	case !event.FirstTimestamp.IsZero():
		return event.FirstTimestamp.Time
	default:
		return event.CreationTimestamp.Time
	}
}

func eventDetails(event *corev1.Event) []string {
	if event == nil {
		return nil
	}
	return []string{
		status.DiagnosticValue("eventType", event.Type),
		status.DiagnosticValue("eventReason", event.Reason),
		status.DiagnosticValue("eventMessage", event.Message),
		status.DiagnosticValue("eventCount", fmt.Sprintf("%d", event.Count)),
		status.DiagnosticValue("eventFirstTimestamp", formatEventTime(event.FirstTimestamp.Time)),
		status.DiagnosticValue("eventLastTimestamp", formatEventTime(eventTimestamp(event))),
		status.DiagnosticValue("eventSource", event.Source.Component),
		status.DiagnosticValue("reportingController", event.ReportingController),
	}
}

func formatEventTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func ownedByDeployment(refs []metav1.OwnerReference, name string) bool {
	return slices.ContainsFunc(refs, func(ref metav1.OwnerReference) bool {
		return ref.Kind == "Deployment" && ref.Name == name && (ref.APIVersion == "" || ref.APIVersion == "apps/v1")
	})
}

func eventKey(kind, name string) string {
	return kind + "/" + name
}

func deploymentObjectRef(deployment *appsv1.Deployment) status.ObjectRef {
	return status.ObjectRef{APIVersion: "apps/v1", Kind: "Deployment", Namespace: deployment.Namespace, Name: deployment.Name}
}

func podObjectRef(pod *corev1.Pod) status.ObjectRef {
	return status.ObjectRef{APIVersion: "v1", Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name}
}

func pvcObjectRef(pvc *corev1.PersistentVolumeClaim) status.ObjectRef {
	return status.ObjectRef{APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: pvc.Namespace, Name: pvc.Name}
}

func eventObjectRef(event *corev1.Event) status.ObjectRef {
	return status.ObjectRef{APIVersion: event.InvolvedObject.APIVersion, Kind: event.InvolvedObject.Kind, Namespace: event.Namespace, Name: event.InvolvedObject.Name}
}
