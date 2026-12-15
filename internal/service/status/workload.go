/*
Copyright 2026 The OpenSaola Authors.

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

package status

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// WaitingContainer describes the first relevant waiting state, init containers first.
type WaitingContainer struct {
	FieldPath string
	Reason    string
	Details   []string
}

func FirstWaitingContainer(pod *corev1.Pod, skip func(string) bool) *WaitingContainer {
	for _, group := range []struct {
		field      string
		containers []corev1.ContainerStatus
	}{{"initContainerStatuses", pod.Status.InitContainerStatuses}, {"containerStatuses", pod.Status.ContainerStatuses}} {
		for _, c := range group.containers {
			w := c.State.Waiting
			if w == nil || (skip != nil && skip(w.Reason)) {
				continue
			}
			return &WaitingContainer{
				FieldPath: fmt.Sprintf("status.%s[name=%s].state.waiting", group.field, c.Name),
				Reason:    w.Reason,
				Details: []string{
					"container=" + c.Name, "image=" + c.Image,
					DiagnosticValue("nodeName", pod.Spec.NodeName),
					DiagnosticValue("serviceAccountName", pod.Spec.ServiceAccountName),
					"reason=" + w.Reason, "message=" + w.Message,
				},
			}
		}
	}
	return nil
}

func PendingPVCDetails(pvc *corev1.PersistentVolumeClaim) []string {
	var class, requested string
	if pvc.Spec.StorageClassName != nil {
		class = *pvc.Spec.StorageClassName
	}
	if storage := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; !storage.IsZero() {
		requested = storage.String()
	}
	modes := make([]string, len(pvc.Spec.AccessModes))
	for i, mode := range pvc.Spec.AccessModes {
		modes[i] = string(mode)
	}
	return []string{
		"pvc pending", "phase=" + string(pvc.Status.Phase),
		DiagnosticValue("storageClassName", class),
		DiagnosticValue("accessModes", strings.Join(modes, ",")),
		DiagnosticValue("requestedStorage", requested),
	}
}

func RuntimeCause(parts []string) string {
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.TrimSpace(part) != "" {
			out = append(out, part)
		}
	}
	return strings.Join(out, "; ")
}

func DiagnosticValue(key, value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	return key + "=" + value
}
