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

package apply

import (
	"context"
	"reflect"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// isImmutableResource checks whether a resource is immutable.
func isImmutableResource(obj *unstructured.Unstructured) bool {
	gvk := obj.GroupVersionKind()

	// Define the list of immutable resource types
	immutableResources := map[string][]string{
		"batch/v1":      {"Job"},
		"batch/v1beta1": {"CronJob"}, // Some versions of CronJob also have immutable fields
		// Add more immutable resource types as needed
	}

	groupVersion := gvk.GroupVersion().String()
	if kinds, exists := immutableResources[groupVersion]; exists {
		for _, kind := range kinds {
			if gvk.Kind == kind {
				return true
			}
		}
	}

	return false
}

// ValidateActionMetadata protects history both on its business target and
// when a one-off Action explicitly addresses the history Secret as its target.
func ValidateActionMetadata(live, after *unstructured.Unstructured) error {
	for _, obj := range []*unstructured.Unstructured{live, after} {
		if obj != nil && obj.GetAPIVersion() == "v1" && obj.GetKind() == "Secret" {
			labels := obj.GetLabels()
			_, record := labels[intentRecordLabel]
			_, ledger := labels[labelIntentLedger]
			if record || ledger {
				return managedWriteBlocked("action cannot edit resource history Secrets")
			}
		}
	}
	if live == nil {
		live = &unstructured.Unstructured{}
	}
	for _, key := range []string{AnnotationResourceIntent, AnnotationResourceIntentOperation} {
		before, had := live.GetAnnotations()[key]
		next, has := after.GetAnnotations()[key]
		if had != has || before != next {
			return managedWriteBlocked("action edit cannot change field-management annotations")
		}
	}
	before, had := live.GetLabels()[LabelResourceIntentGCFence]
	next, has := after.GetLabels()[LabelResourceIntentGCFence]
	if had != has || before != next || !reflect.DeepEqual(live.GetManagedFields(), after.GetManagedFields()) {
		return managedWriteBlocked("action edit cannot change field-management metadata")
	}
	return nil
}

// PatchActionResource sends only the difference produced by a one-off action.
// UID and resourceVersion tests fence edits to stale or replaced objects.
func PatchActionResource(ctx context.Context, cli client.Client, live, after *unstructured.Unstructured) error {
	if isImmutableResource(live) {
		return nil
	}
	if live.GetUID() == "" || live.GetResourceVersion() == "" || live.GetUID() != after.GetUID() || live.GetResourceVersion() != after.GetResourceVersion() ||
		live.GroupVersionKind() != after.GroupVersionKind() || client.ObjectKeyFromObject(live) != client.ObjectKeyFromObject(after) {
		return managedWriteBlocked("action edit requires the original target identity and resourceVersion")
	}
	if err := ValidateActionMetadata(live, after); err != nil {
		return err
	}
	if reflect.DeepEqual(live.Object, after.Object) {
		return nil
	}
	patch, err := intentPatch(live, after)
	if err != nil {
		return err
	}
	return cli.Patch(ctx, after, patch, client.FieldOwner("opensaola-action"))
}
