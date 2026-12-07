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

package controller

import (
	"maps"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// metadataChanged reports whether an object's Generation, DeletionTimestamp,
// Annotations, Labels, or Finalizers changed between two UpdateEvent versions.
func metadataChanged(oldObj, newObj client.Object) bool {
	if oldObj.GetGeneration() != newObj.GetGeneration() {
		return true
	}
	if (oldObj.GetDeletionTimestamp() == nil) != (newObj.GetDeletionTimestamp() == nil) {
		return true
	}
	if !maps.Equal(oldObj.GetAnnotations(), newObj.GetAnnotations()) {
		return true
	}
	if !maps.Equal(oldObj.GetLabels(), newObj.GetLabels()) {
		return true
	}
	return !slices.Equal(oldObj.GetFinalizers(), newObj.GetFinalizers())
}

// operatorDeploymentUpdatePredicate skips status-only Deployment updates (handled by
// MiddlewareOperatorRuntimeReconciler) while allowing spec, labels, annotations,
// finalizers, and deletion timestamp transitions through to MiddlewareOperatorReconciler.
func operatorDeploymentUpdatePredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldDep, ok := e.ObjectOld.(*appsv1.Deployment)
			if !ok {
				return true
			}
			newDep, ok := e.ObjectNew.(*appsv1.Deployment)
			if !ok {
				return true
			}
			return metadataChanged(oldDep, newDep) || !equality.Semantic.DeepEqual(oldDep.Spec, newDep.Spec)
		},
	}
}
