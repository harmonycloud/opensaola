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

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/synchronizer"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// metadataChanged reports whether an object's Generation, DeletionTimestamp,
// Annotations, Labels, or Finalizers changed between two UpdateEvent versions.
func metadataChanged(oldObj, newObj client.Object) bool {
	return oldObj.GetGeneration() != newObj.GetGeneration() ||
		(oldObj.GetDeletionTimestamp() == nil) != (newObj.GetDeletionTimestamp() == nil) ||
		!maps.Equal(oldObj.GetAnnotations(), newObj.GetAnnotations()) ||
		!maps.Equal(oldObj.GetLabels(), newObj.GetLabels()) ||
		!slices.Equal(oldObj.GetFinalizers(), newObj.GetFinalizers())
}

// Unknown event types must still be delivered to the controller.
func updatePredicate[T client.Object](accept func(T, T) bool) predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		oldObj, oldOK := e.ObjectOld.(T)
		newObj, newOK := e.ObjectNew.(T)
		return !oldOK || !newOK || accept(oldObj, newObj)
	}}
}

// MID and MO skip status-only updates. Annotation-only upgrade requests and
// resync events (including unchanged status) must reach the reconciler.
func middlewareUpdatePredicate() predicate.Predicate {
	return updatePredicate(func(oldObj, newObj *v1.Middleware) bool {
		// Refresh a previous owner even if this event also carries a status change.
		synchronizer.NotifyWorkloadReferenceChange(oldObj, newObj)
		return metadataChanged(oldObj, newObj) || !equality.Semantic.DeepEqual(oldObj.Spec, newObj.Spec) ||
			equality.Semantic.DeepEqual(oldObj.Status, newObj.Status)
	})
}

func middlewareOperatorUpdatePredicate() predicate.Predicate {
	return updatePredicate(func(oldObj, newObj *v1.MiddlewareOperator) bool {
		return metadataChanged(oldObj, newObj) || !equality.Semantic.DeepEqual(oldObj.Spec, newObj.Spec) ||
			equality.Semantic.DeepEqual(oldObj.Status, newObj.Status)
	})
}

// Deployment status has its own runtime controller.
func operatorDeploymentUpdatePredicate() predicate.Predicate {
	return updatePredicate(func(oldDep, newDep *appsv1.Deployment) bool {
		return metadataChanged(oldDep, newDep) || !equality.Semantic.DeepEqual(oldDep.Spec, newDep.Spec)
	})
}
