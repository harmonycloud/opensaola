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
	"fmt"
	"sort"
	"strings"
	"time"

	zeusv1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// initialReadinessGracePeriod leaves room for a freshly published workload to
// create its PVCs and report its first Pod status. It is intentionally bounded:
// after this window a still-pending PVC or an unready Pod is reported as a
// runtime failure as before.
const initialReadinessGracePeriod = 2 * time.Minute

func deriveMiddlewareReadinessDiagnostic(
	mid *zeusv1.Middleware,
	cr *unstructured.Unstructured,
	pods map[string]corev1.Pod,
	pvcs map[string]corev1.PersistentVolumeClaim,
) string {
	return deriveMiddlewareReadinessDiagnosticAt(mid, cr, pods, pvcs, time.Now())
}

func deriveMiddlewareReadinessDiagnosticAt(
	mid *zeusv1.Middleware,
	cr *unstructured.Unstructured,
	pods map[string]corev1.Pod,
	pvcs map[string]corev1.PersistentVolumeClaim,
	now time.Time,
) string {
	withinInitialGrace := isWithinInitialReadinessGrace(mid, cr, now)

	if diagnostic := middlewarePodWaitingDiagnostic(mid, cr, pods); diagnostic != "" {
		return diagnostic
	}
	if diagnostic := middlewarePodConditionDiagnostic(mid, cr, pods, withinInitialGrace); diagnostic != "" {
		return diagnostic
	}
	if diagnostic := middlewarePVCPendingDiagnostic(mid, cr, pvcs, withinInitialGrace); diagnostic != "" {
		return diagnostic
	}
	return ""
}

// initialReadinessDeadline returns the bounded first-start deadline for a
// first-generation primary CR. The primary CR timestamp is used rather than
// the Middleware timestamp so lengthy pre-actions do not consume the window.
func initialReadinessDeadline(cr *unstructured.Unstructured) (time.Time, bool) {
	if cr == nil || cr.GetGeneration() != 1 {
		return time.Time{}, false
	}
	createdAt := cr.GetCreationTimestamp()
	if createdAt.IsZero() {
		return time.Time{}, false
	}
	return createdAt.Add(initialReadinessGracePeriod), true
}

func initialReadinessGraceDeadline(mid *zeusv1.Middleware, cr *unstructured.Unstructured) (time.Time, bool) {
	if mid == nil || mid.Status.CustomResources.Phase != zeusv1.PhaseCreating {
		return time.Time{}, false
	}
	return initialReadinessDeadline(cr)
}

func isWithinInitialReadinessGrace(mid *zeusv1.Middleware, cr *unstructured.Unstructured, now time.Time) bool {
	deadline, ok := initialReadinessGraceDeadline(mid, cr)
	if !ok {
		return false
	}
	createdAt := cr.GetCreationTimestamp()
	return !now.Before(createdAt.Time) && now.Before(deadline)
}

func middlewarePodConditionDiagnostic(mid *zeusv1.Middleware, cr *unstructured.Unstructured, pods map[string]corev1.Pod, withinInitialGrace bool) string {
	podNames := sortedMapKeys(pods)
	for _, podName := range podNames {
		pod := pods[podName]
		for _, condition := range pod.Status.Conditions {
			if condition.Status != corev1.ConditionFalse && condition.Status != corev1.ConditionUnknown {
				continue
			}
			if condition.Type != corev1.PodScheduled && condition.Type != corev1.ContainersReady && condition.Type != corev1.PodReady {
				continue
			}
			if condition.Type != corev1.PodScheduled && (hasTransientMiddlewareWaitingContainer(pod) || withinInitialGrace) {
				continue
			}
			if withinInitialGrace && isInitialPVCBindingPendingCondition(condition) {
				continue
			}
			return middlewareRuntimeDiagnostic(mid, cr, status.Diagnostic{
				Phase:              status.PhaseWorkloadReadiness,
				FailedObject:       status.ObjectRef{APIVersion: "v1", Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name},
				Owner:              objectRefFromUnstructured(cr),
				FieldPath:          fmt.Sprintf("status.conditions[type=%s]", condition.Type),
				Expected:           "pod condition True",
				Actual:             string(condition.Status),
				Generation:         mid.Generation,
				ObservedGeneration: mid.Status.ObservedGeneration,
				Next:               fmt.Sprintf("kubectl describe pod %s -n %s; kubectl get events -n %s --field-selector involvedObject.name=%s --sort-by=.lastTimestamp", pod.Name, pod.Namespace, pod.Namespace, pod.Name),
				Cause: fmt.Errorf("%s", status.RuntimeCause([]string{
					fmt.Sprintf("podCondition=%s", condition.Type),
					status.DiagnosticValue("nodeName", pod.Spec.NodeName),
					status.DiagnosticValue("serviceAccountName", pod.Spec.ServiceAccountName),
					fmt.Sprintf("reason=%s", condition.Reason),
					fmt.Sprintf("message=%s", condition.Message),
				})),
			})
		}
	}
	return ""
}

// isInitialPVCBindingPendingCondition identifies the scheduler's normal
// first-start response while a volumeClaimTemplate is still being provisioned.
// Keep this narrow so CPU, affinity, taint, and other scheduling failures stay
// immediately actionable even during the initial readiness window.
func isInitialPVCBindingPendingCondition(condition corev1.PodCondition) bool {
	if condition.Type != corev1.PodScheduled || condition.Reason != "Unschedulable" {
		return false
	}
	message := strings.ToLower(strings.TrimSpace(condition.Message))
	const pvcBindingReason = "pod has unbound immediate persistentvolumeclaims"
	if !strings.Contains(message, pvcBindingReason) {
		return false
	}

	// Scheduler messages can aggregate causes, e.g. "Insufficient cpu, pod has
	// unbound immediate PersistentVolumeClaims". Only suppress the canonical
	// PVC-binding-only portion; any other cause must remain immediately visible.
	if _, reasons, found := strings.Cut(message, ":"); found {
		message = reasons
	}
	if reasons, _, found := strings.Cut(message, ". preemption:"); found {
		message = reasons
	}
	hasPVCBindingReason := false
	for _, reason := range strings.FieldsFunc(message, func(r rune) bool {
		return r == ',' || r == ';'
	}) {
		if !strings.Contains(reason, pvcBindingReason) {
			return false
		}
		hasPVCBindingReason = true
	}
	return hasPVCBindingReason
}

func middlewarePodWaitingDiagnostic(mid *zeusv1.Middleware, cr *unstructured.Unstructured, pods map[string]corev1.Pod) string {
	podNames := sortedMapKeys(pods)
	for _, podName := range podNames {
		pod := pods[podName]
		if waiting := status.FirstWaitingContainer(&pod, isTransientMiddlewareWaitingReason); waiting != nil {
			return middlewareRuntimeDiagnostic(mid, cr, status.Diagnostic{
				Phase:              status.PhaseWorkloadReadiness,
				FailedObject:       status.ObjectRef{APIVersion: "v1", Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name},
				Owner:              objectRefFromUnstructured(cr),
				FieldPath:          waiting.FieldPath,
				Expected:           "container ready",
				Actual:             waiting.Reason,
				Generation:         mid.Generation,
				ObservedGeneration: mid.Status.ObservedGeneration,
				Next:               fmt.Sprintf("kubectl describe pod %s -n %s; kubectl get events -n %s --field-selector involvedObject.name=%s --sort-by=.lastTimestamp", pod.Name, pod.Namespace, pod.Namespace, pod.Name),
				Cause:              fmt.Errorf("%s", status.RuntimeCause(waiting.Details)),
			})
		}
	}
	return ""
}

func middlewarePVCPendingDiagnostic(mid *zeusv1.Middleware, cr *unstructured.Unstructured, pvcs map[string]corev1.PersistentVolumeClaim, withinInitialGrace bool) string {
	pvcNames := sortedMapKeys(pvcs)
	for _, pvcName := range pvcNames {
		pvc := pvcs[pvcName]
		if pvc.Status.Phase != corev1.ClaimPending {
			continue
		}
		if withinInitialGrace {
			continue
		}
		return middlewareRuntimeDiagnostic(mid, cr, status.Diagnostic{
			Phase:              status.PhaseWorkloadReadiness,
			FailedObject:       status.ObjectRef{APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: pvc.Namespace, Name: pvc.Name},
			Owner:              objectRefFromUnstructured(cr),
			FieldPath:          "status.phase",
			Expected:           string(corev1.ClaimBound),
			Actual:             string(pvc.Status.Phase),
			Generation:         mid.Generation,
			ObservedGeneration: mid.Status.ObservedGeneration,
			Next:               fmt.Sprintf("kubectl describe pvc %s -n %s; kubectl get events -n %s --field-selector involvedObject.name=%s --sort-by=.lastTimestamp", pvc.Name, pvc.Namespace, pvc.Namespace, pvc.Name),
			Cause:              fmt.Errorf("%s", status.RuntimeCause(status.PendingPVCDetails(&pvc))),
		})
	}
	return ""
}

func middlewareRuntimeDiagnostic(mid *zeusv1.Middleware, cr *unstructured.Unstructured, diagnostic status.Diagnostic) string {
	diagnostic.Controller = "middleware-synchronizer"
	diagnostic.Resource = status.ObjectRef{
		APIVersion: "middleware.cn/v1",
		Kind:       "Middleware",
		Namespace:  mid.Namespace,
		Name:       mid.Name,
	}
	if diagnostic.Owner.Kind == "" && cr != nil {
		diagnostic.Owner = objectRefFromUnstructured(cr)
	}
	return diagnostic.Message()
}

func hasTransientMiddlewareWaitingContainer(pod corev1.Pod) bool {
	for _, container := range pod.Status.InitContainerStatuses {
		if container.State.Waiting != nil && isTransientMiddlewareWaitingReason(container.State.Waiting.Reason) {
			return true
		}
	}
	for _, container := range pod.Status.ContainerStatuses {
		if container.State.Waiting != nil && isTransientMiddlewareWaitingReason(container.State.Waiting.Reason) {
			return true
		}
	}
	return false
}

func isTransientMiddlewareWaitingReason(reason string) bool {
	switch reason {
	case "ContainerCreating", "PodInitializing":
		return true
	default:
		return false
	}
}

func objectRefFromUnstructured(obj *unstructured.Unstructured) status.ObjectRef {
	if obj == nil {
		return status.ObjectRef{}
	}
	return status.ObjectRef{
		APIVersion: obj.GetAPIVersion(),
		Kind:       obj.GetKind(),
		Namespace:  obj.GetNamespace(),
		Name:       obj.GetName(),
	}
}

func sortedMapKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
