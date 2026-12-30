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
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/harmonycloud/opensaola/internal/apply"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Keep the machine-readable review separate from the ordinary status reason
// and from the result of the most recent upgrade. Emit once per new review.
func updateFieldReview(owner client.Object, conditions *[]metav1.Condition, err error, recorder record.EventRecorder) bool {
	var conflict *apply.FieldConflict
	if !errors.As(err, &conflict) {
		if err == nil {
			meta.RemoveStatusCondition(conditions, apply.FieldConflictCondition)
		}
		return false
	}
	data, marshalErr := json.Marshal(conflict)
	if marshalErr != nil {
		return false
	}
	changed := meta.SetStatusCondition(conditions, metav1.Condition{Type: apply.FieldConflictCondition, Status: metav1.ConditionTrue, Reason: "ReviewRequired", ObservedGeneration: owner.GetGeneration(), Message: string(data)})
	if changed && recorder != nil {
		recorder.Event(owner, "Warning", "FieldConflict", fmt.Sprintf("Review %s for %s %s at %s", conflict.ID, conflict.Kind, conflict.Name, conflict.Path))
	}
	return true
}

// Consume only the exact request observed for this generation, after the
// outcome is durable. A concurrent operator choice must survive cleanup.
func clearFieldChoice(ctx context.Context, cli client.Client, owner client.Object) error {
	request, ok := owner.GetAnnotations()[apply.ResolveConflictAnnotation]
	if !ok {
		return nil
	}
	now, ok := owner.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("unsupported field review owner %T", owner)
	}
	if err := apply.ManagedResourceReader(cli).Get(ctx, client.ObjectKeyFromObject(owner), now); err != nil {
		return client.IgnoreNotFound(err)
	}
	if now.GetUID() != owner.GetUID() || now.GetGeneration() != owner.GetGeneration() || now.GetAnnotations()[apply.ResolveConflictAnnotation] != request || now.GetDeletionTimestamp() != nil {
		return nil
	}
	before, ok := now.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("unsupported field review owner %T", now)
	}
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	delete(now.GetAnnotations(), apply.ResolveConflictAnnotation)
	return cli.Patch(ctx, now, patch)
}
