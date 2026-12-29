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
	"fmt"
	"reflect"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// A field may have to be sent as one value even when the declaration covers
// only part of it. Carry independent data on the submitted object, never on
// the raw declaration used to determine future withdrawals.
func (w *ManagedResourceWriter) preserveAtomicFields(ctx context.Context, owner client.Object, converter managedfields.TypeConverter, plan *DeclaredIntentMergeResult, live *unstructured.Unstructured, record *resourceIntent, rebase bool) error {
	var old *resolvedIntentModel
	var current, proposed declaredDeletionLookup
	var root intentDeclaredType
	for i := range plan.assertions {
		a := &plan.assertions[i]
		if a.kind != assertValue {
			continue
		}
		switch a.wanted.(type) {
		case map[string]any, []any:
		default:
			continue
		}
		if current.merger == nil {
			parsed, err := parseScopedIntent(converter, live)
			if err != nil {
				return err
			}
			m := parsed.merger()
			root.ref = m.root
			current.merger, proposed.merger = &m, &m
		}
		l, _, err := current.find(live.Object, root, a.path)
		if err != nil {
			return err
		}
		if !l.present {
			continue
		}
		d, _, err := proposed.find(plan.Object.Object, root, a.path)
		if err != nil {
			return err
		}
		if !d.present || reflect.DeepEqual(l.value, d.value) {
			continue
		}
		var b any
		if record != nil {
			var ambiguous bool
			b, _, ambiguous = lookupDeclaration(record.Desired, a.path)
			if ambiguous {
				return managedWriteBlocked("schema rebase requires explicit migration at %s: ambiguous historical identity", safeDeclaredPath(a.path))
			}
		}
		edit := atomicEdit{merger: current.merger, rebase: rebase}
		if err := edit.carry(b, l.value, d.value, a.typ, a.path); err != nil {
			return err
		}
		if edit.withdrawn && rebase {
			// On a topology change, omission alone grants no deletion rights.
			// A continuous whole-field policy still permits an explicit replacement.
			if old == nil {
				old, err = w.historicalModel(ctx, w.archiveNamespace(owner), record, nil)
				if err != nil {
					return fmt.Errorf("checking atomic replacement at %s: %w", safeDeclaredPath(a.path), err)
				}
			}
			if err := compareTopologyPath(topologyRoot(old), resolveTopologyNode(current.merger, root), a.path); err != nil {
				return managedWriteBlocked("schema rebase requires explicit migration at %s: atomic replacement could discard live fields", safeDeclaredPath(a.path))
			}
		}
		if edit.carried {
			// Check the supplement on both dry-run and the accepted response. Its
			// value remains external and is deliberately absent from Desired.
			a.wanted = d.value
		}
	}
	return nil
}

type atomicEdit struct {
	merger                     *intentDeclaredMerger
	carried, withdrawn, rebase bool
}

func (e *atomicEdit) carry(before, live, desired any, typ intentDeclaredType, path fieldpath.Path) error {
	if reflect.DeepEqual(live, desired) {
		return nil
	}
	atom, opaque, err := e.merger.resolve(typ, path)
	if err != nil {
		return err
	}
	switch current := live.(type) {
	case map[string]any:
		old, _ := before.(map[string]any)
		target, ok := desired.(map[string]any)
		if !ok {
			return nil
		} // explicit null or type replacement
		return walkDeclaredMap(current, atom, opaque, path, func(k string, child intentDeclaredType, p fieldpath.Path) error {
			prior, owned := old[k]
			if next, kept := target[k]; kept {
				return e.carry(prior, current[k], next, child, p)
			}
			if owned {
				if e.rebase && !e.merger.equivalent(prior, current[k], child, p) {
					return atomicLoss(p)
				}
				e.withdrawn = true
				return nil
			}
			if !e.merger.acceptedDefault(current[k], child, p) {
				value := runtime.DeepCopyJSONValue(current[k])
				if e.merger.omitDerivedLimits(path, target, k, value) {
					return nil
				}
				target[k] = value
				e.carried = true
			}
			return nil
		})
	case []any:
		old, _ := before.([]any)
		after, ok := desired.([]any)
		if !ok || len(current) == 0 {
			return nil
		}
		return e.list(old, current, after, declaredListChildType(atom, opaque), path)
	}
	return nil
}

// Names align supplements. Embedded resource templates use metadata.name.
// Never transfer fields by array index between multiple objects.
func (e *atomicEdit) list(old, live, after []any, child intentDeclaredType, path fieldpath.Path) error {
	complete := reflect.DeepEqual(live, old)
	if !e.rebase && complete && len(after) >= len(live) {
		// A complete baseline and no supplemental keys: an explicit replacement
		// needs no inferred mapping between old and new member identities.
		return nil
	}
	if !containsObject(live) {
		return nil
	} // scalar sequences (e.g. args) are explicit
	if len(live) == 1 && len(after) == 1 && len(old) <= 1 && unnamedObject(live[0]) && unnamedObject(after[0]) {
		var previous any
		if len(old) == 1 && unnamedObject(old[0]) {
			previous = old[0]
		}
		return e.carry(previous, live[0], after[0], child, appendDeclaredPath(path, fieldpath.PathElement{Index: new(0)}))
	}
	prior, oldOK := uniqueMembers(old)
	current, liveOK := uniqueMembers(live)
	target, nextOK := uniqueMembers(after)
	if !oldOK || !liveOK || !nextOK {
		if complete {
			e.withdrawn = true
			return nil
		}
		// A template key only permits carrying fields to the same member.
		// It grants no withdrawal rights, including for legacy opaque lists.
		scopes := make(map[string][]any)
		prior, oldOK = templateMembers(old, scopes)
		current, liveOK = templateMembers(live, scopes)
		target, nextOK = templateMembers(after, scopes)
		if !oldOK || !liveOK || !nextOK {
			return atomicLoss(path)
		}
		for name := range current {
			if _, kept := target[name]; !kept {
				return atomicLoss(path)
			}
		}
	}
	for _, name := range sortedFieldNames(current) {
		item := current[name]
		before, known := prior[name]
		i, kept := target[name]
		if !kept {
			if !known || !reflect.DeepEqual(old[before], live[item]) {
				return atomicLoss(path)
			}
			// A one-for-one replacement of a fully known list is explicit.
			// Never transfer data to a differently named member.
			if len(after) != len(live) || !complete {
				e.withdrawn = true
			}
			continue
		}
		var b any
		if known {
			b = old[before]
		}
		if err := e.carry(b, live[item], after[i], child, appendDeclaredPath(path, fieldpath.PathElement{Index: &i})); err != nil {
			return err
		}
	}
	return nil
}

type atomicFieldLoss struct{ path string }

func (e *atomicFieldLoss) Error() string {
	return "managed resource write blocked: atomic replacement could discard live fields at " + e.path + "; retain the affected configuration explicitly"
}
func atomicLoss(path fieldpath.Path) error { return &atomicFieldLoss{path: safeDeclaredPath(path)} }

func containsObject(items []any) bool {
	for _, v := range items {
		if _, ok := v.(map[string]any); ok {
			return true
		}
	}
	return false
}

func unnamedObject(v any) bool {
	obj, ok := v.(map[string]any)
	_, named := obj["name"]
	metadata, _ := obj["metadata"].(map[string]any)
	_, template := metadata["name"]
	return ok && !named && !template
}

// Use the same key layout and scope across previous, live and proposed
// templates. Mixed layouts or duplicate names cannot prove a match.
func templateMembers(items []any, scopes map[string][]any) (map[string]int, bool) {
	metadata := make([]any, len(items))
	for i, item := range items {
		obj, _ := item.(map[string]any)
		if _, direct := obj["name"]; direct {
			return nil, false
		}
		meta, _ := obj["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		scope := []any{meta["namespace"], meta["uid"], obj["apiVersion"], obj["kind"]}
		if previous, seen := scopes[name]; seen && !reflect.DeepEqual(previous, scope) {
			return nil, false
		}
		scopes[name] = scope
		metadata[i] = meta
	}
	return uniqueMembers(metadata)
}

func uniqueMembers(items []any) (map[string]int, bool) {
	index := make(map[string]int, len(items))
	for i, item := range items {
		o, _ := item.(map[string]any)
		name, ok := o["name"].(string)
		if !ok || name == "" {
			return nil, false
		}
		if _, seen := index[name]; seen {
			return nil, false
		}
		index[name] = i
	}
	return index, true
}
