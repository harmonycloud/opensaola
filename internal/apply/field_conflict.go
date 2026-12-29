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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

const (
	FieldConflictCondition    = "FieldConflict"
	ResolveConflictAnnotation = "middleware.cn/resolve-conflict"
	keepLive                  = "keep-live"
	useDesired                = "use-desired"
)

// FieldConflict is the public, value-free review attached to the owner.
// The binding includes private data, but neither values nor list key values
// are copied into logs, annotations or conditions.
type FieldConflict struct {
	ID            string   `json:"id"`
	APIVersion    string   `json:"apiVersion"`
	Kind          string   `json:"kind"`
	Namespace     string   `json:"namespace,omitempty"`
	Name          string   `json:"name"`
	Configuration string   `json:"configuration,omitempty"`
	Path          string   `json:"path"`
	Location      string   `json:"location,omitempty"`
	Operation     string   `json:"operation"`
	Strategies    []string `json:"strategies"`
	cause         error
	retained      *declaredFieldAssertion
}

func (c *FieldConflict) Error() string {
	return fmt.Sprintf("%v (review %s on %s %s)", c.cause, c.ID, c.Kind, c.Name)
}
func (c *FieldConflict) Unwrap() error { return c.cause }

type conflictReview struct {
	owner                     client.Object
	live, desired             *unstructured.Unstructured
	configuration, schemaHash string
	base                      *resourceIntent
}

// Each accepted write rotates the operation receipt. A status-only change
// must not invalidate a review; the business PATCH still tests UID and RV.
func (r conflictReview) describe(cause error, path, operation string, strategies ...string) *FieldConflict {
	owner, live := r.owner, r.live
	c := &FieldConflict{APIVersion: live.GetAPIVersion(), Kind: live.GetKind(), Namespace: live.GetNamespace(), Name: live.GetName(), Configuration: r.configuration, Path: path, Operation: operation, Strategies: append([]string{}, strategies...), cause: cause}
	if live.GetKind() == "Secret" {
		c.Path = "<redacted>"
		c.Strategies = []string{}
	}
	input := []any{owner.GetUID(), owner.GetGeneration(), owner.GetAnnotations()[v1.AnnotationPendingUpgrade], owner.GetLabels()[v1.LabelPackageName], live.GetUID(), live.GetAnnotations()[AnnotationResourceIntentOperation], r.schemaHash, r.base, r.desired.Object, intentObject(live).Object, c}
	b, err := json.Marshal(input)
	if err != nil {
		c.Strategies = []string{}
		return c
	}
	c.ID = fmt.Sprintf("conflict-%x", sha256.Sum256(b))[:41]
	return c
}

func conflictConditions(owner client.Object) []metav1.Condition {
	switch o := owner.(type) {
	case *v1.Middleware:
		return o.Status.Conditions
	case *v1.MiddlewareOperator:
		return o.Status.Conditions
	}
	return nil
}

// A metadata request alone is never authorization. Require a published,
// current review and reject unknown options even when the ID matches.
func (c *FieldConflict) approval(owner client.Object) string {
	raw := owner.GetAnnotations()[ResolveConflictAnnotation]
	if raw == "" || c.ID == "" {
		return ""
	}
	cond := meta.FindStatusCondition(conflictConditions(owner), FieldConflictCondition)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.ObservedGeneration != owner.GetGeneration() {
		return ""
	}
	var shown FieldConflict
	if json.Unmarshal([]byte(cond.Message), &shown) != nil || shown.ID != c.ID || shown.Path != c.Path || shown.Location != c.Location || shown.Operation != c.Operation || !slices.Equal(shown.Strategies, c.Strategies) {
		return ""
	}
	var request struct {
		ID       string `json:"id"`
		Strategy string `json:"strategy"`
	}
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(new(any)) != io.EOF || request.ID != c.ID || !slices.Contains(c.Strategies, request.Strategy) {
		return ""
	}
	return request.Strategy
}

// Legacy histories can report the same withdrawn keyed member, its
// identity and its value. A second member or a protected path is never
// covered by the first decision.
func oneWithdrawal(conflicts []DeclaredDeletionConflict) bool {
	first := conflicts[0]
	last := first.path[len(first.path)-1]
	if last.FieldName != nil {
		return len(conflicts) == 1 && (first.Reason == changedExternally || first.Reason == changedLegacy)
	}
	if last.Key == nil || first.Reason != changedLegacy {
		return false
	}
	for _, extra := range conflicts[1:] {
		if extra.Reason != changedLegacy || len(extra.path) != len(first.path)+1 || !first.path.Equals(extra.path[:len(first.path)]) {
			return false
		}
	}
	return true
}

func reviewScalar(v any) bool {
	switch v.(type) {
	case string, int64, float64, bool:
		return true
	}
	return false
}

func sameScalarKeys(old, live map[string]any) bool {
	if len(old) == 0 || len(old) != len(live) {
		return false
	}
	for k, v := range old {
		if !reviewScalar(v) || !reviewScalar(live[k]) {
			return false
		}
	}
	return true
}

// Recalculate an omission against a private copy of the last declaration.
// All normal deletion, admission, protected-field and receipt checks run
// again. Nothing modifies the confirmed record before the resource commits.
func (r conflictReview) resolveDeletion(converter managedfields.TypeConverter, before *unstructured.Unstructured, plan *DeclaredIntentMergeResult, cause error) (*unstructured.Unstructured, *FieldConflict, error) {
	conflicts := plan.BlockedDeletions
	if len(conflicts) == 0 {
		return nil, nil, cause
	}
	first := conflicts[0]
	unavailable := func() (*unstructured.Unstructured, *FieldConflict, error) {
		return nil, nil, r.describe(cause, first.Path, "Remove")
	}
	if before == nil || len(first.path) < 2 || r.live.GetKind() == "Secret" || !oneWithdrawal(conflicts) {
		return unavailable()
	}
	adjusted := before.DeepCopy()
	parsed, err := parseScopedIntent(converter, adjusted)
	if err != nil {
		return nil, nil, err
	}
	merger := parsed.merger()
	root := intentDeclaredType{ref: merger.root}
	lookup := declaredDeletionLookup{merger: &merger, location: slices.Clone(first.path)}
	actual, typ, err := lookup.find(r.live.Object, root, first.path)
	if err != nil || !actual.present {
		return unavailable()
	}
	previous := declaredDeletionLookup{merger: &merger}
	member := first.path[len(first.path)-1].Key != nil
	var oldItem, liveItem map[string]any
	if member {
		old, _, err := previous.find(adjusted.Object, root, first.path)
		oldItem, _ = old.value.(map[string]any)
		liveItem, _ = actual.value.(map[string]any)
		if err != nil || !sameScalarKeys(oldItem, liveItem) {
			return unavailable()
		}
	} else if !reviewScalar(actual.value) {
		return unavailable()
	}
	c := r.describe(cause, first.Path, "Remove", keepLive, useDesired)
	c.Location = safeDeclaredPath(lookup.location)
	strategy := c.approval(r.owner)
	if strategy == "" {
		return nil, nil, c
	}
	if strategy == keepLive {
		c.retained = &declaredFieldAssertion{path: first.path, typ: typ, kind: assertValue, wanted: actual.value}
	}
	if member {
		if strategy == useDesired {
			maps.Copy(oldItem, liveItem)
			return adjusted, c, nil
		}
		obj, err := converter.TypedToObject(parsed.typed.RemoveItems(fieldpath.NewSet(first.path)))
		if err != nil {
			return nil, nil, err
		}
		result, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return unavailable()
		}
		return result, c, nil
	}
	parent, _, err := previous.find(adjusted.Object, root, first.path[:len(first.path)-1])
	if err != nil {
		return nil, nil, err
	}
	b, ok := parent.value.(map[string]any)
	if !ok {
		return unavailable()
	}
	key := *first.path[len(first.path)-1].FieldName
	if _, found := b[key]; !found {
		return unavailable()
	}
	if strategy == keepLive {
		delete(b, key)
	} else {
		b[key] = runtime.DeepCopyJSONValue(actual.value)
	}
	return adjusted, c, nil
}

func (w *ManagedResourceWriter) verifyApproval(ctx context.Context, owner client.Object, approval *FieldConflict) error {
	if approval == nil {
		return nil
	}
	now, err := w.freshWriteOwner(ctx, owner)
	if err != nil {
		return err
	}
	if strategy := approval.approval(now); strategy == "" || strategy != approval.approval(owner) {
		return approval
	}
	return nil
}
