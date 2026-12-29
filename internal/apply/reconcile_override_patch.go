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
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
	smd "sigs.k8s.io/structured-merge-diff/v6/schema"
)

// ReconcileOverridePatch filters a stored JSON merge patch against the latest
// rendered spec. Only overlapping list edits require the resource schema.
func (w *ManagedResourceWriter) ReconcileOverridePatch(ctx context.Context, gvk schema.GroupVersionKind, base, current, patch map[string]any) (map[string]any, error) {
	root := sync.OnceValues(func() (topologyNode, error) {
		if w.IntentSchemas == nil {
			return topologyNode{}, fmt.Errorf("replaying a changed list requires the schema for %s", gvk)
		}
		converter, _, err := w.IntentSchemas.Resolve(ctx, gvk)
		if err != nil {
			return topologyNode{}, err
		}
		shell := &unstructured.Unstructured{}
		shell.SetGroupVersionKind(gvk)
		obj, err := converter.ObjectToTyped(shell)
		if err != nil {
			return topologyNode{}, fmt.Errorf("resolve override target type %s: %w", gvk, err)
		}
		m := &intentDeclaredMerger{mode: replayReconcileOverride, topology: obj.Schema()}
		return resolveTopologyNode(m, intentDeclaredType{ref: obj.TypeRef()}), nil
	})
	return filterOverridePatch(base, current, patch, fieldpath.MakePathOrDie("spec"), root)
}

func filterOverridePatch(base, current, patch map[string]any, path fieldpath.Path, root func() (topologyNode, error)) (map[string]any, error) {
	out := make(map[string]any)
	for key, edit := range patch {
		before, hadBefore := base[key]
		now, hasNow := current[key]
		if hadBefore == hasNow && reflect.DeepEqual(before, now) {
			out[key] = edit
			continue
		}
		childPath := appendDeclaredPath(path, fieldpath.PathElement{FieldName: &key})
		switch edit := edit.(type) {
		case map[string]any:
			b, oldObject := before.(map[string]any)
			c, newObject := now.(map[string]any)
			if !oldObject || !newObject {
				continue
			}
			children, err := filterOverridePatch(b, c, edit, childPath, root)
			if err != nil {
				return nil, err
			}
			if len(children) != 0 {
				out[key] = children
			}
		case []any:
			_, wasList := before.([]any)
			if _, isList := now.([]any); !isList || (hadBefore && !wasList) {
				continue
			}
			if reflect.DeepEqual(edit, now) || reflect.DeepEqual(edit, before) {
				continue
			}
			node, err := root()
			if err != nil {
				return nil, err
			}
			node, associative := overrideListAt(node, childPath)
			if !associative {
				if combined, ok := composeListAdditions(before, edit, now); ok && !reflect.DeepEqual(combined, now) {
					out[key] = combined
				}
				continue
			}
			// The stored array is the complete adopted list, including values
			// which never changed. Compare its members to the original render.
			merged, err := node.merger.replayOverride(intentDeclaredValue{before, hadBefore}, intentDeclaredValue{now, true}, intentDeclaredValue{edit, true}, node.typ, childPath, false)
			if err != nil {
				return nil, err
			}
			if !reflect.DeepEqual(merged.value, now) {
				out[key] = merged.value
			}
		}
	}
	return out, nil
}

func overrideListAt(node topologyNode, path fieldpath.Path) (topologyNode, bool) {
	for _, field := range path {
		if node.opaque || node.atom.Map == nil || node.atom.Map.ElementRelationship == smd.Atomic {
			return topologyNode{}, false
		}
		node = node.child(field)
	}
	return node, !node.opaque && node.atom.List != nil && node.atom.List.ElementRelationship == smd.Associative
}

// Within a replacement array, base, current and adopted are complete values.
// A later deletion wins over an old member edit; a later edit to a member wins
// over an old deletion. Independent edits inside a surviving member compose.
func (m *intentDeclaredMerger) replayOverride(base, current, adopted intentDeclaredValue, typ intentDeclaredType, path fieldpath.Path, member bool) (intentDeclaredValue, error) {
	if reflect.DeepEqual(base, adopted) || reflect.DeepEqual(current, adopted) {
		return current, nil
	}
	if reflect.DeepEqual(base, current) {
		return adopted, nil
	}
	if !current.present || !adopted.present || (member && !base.present) {
		return current, nil
	}
	atom, opaque, err := m.resolve(typ, path)
	if err != nil {
		return intentDeclaredValue{}, err
	}
	switch adopted.value.(type) {
	case map[string]any:
		_, wasMap := base.value.(map[string]any)
		if _, isMap := current.value.(map[string]any); isMap && (!base.present || wasMap) && (opaque || (atom.Map != nil && atom.Map.ElementRelationship != smd.Atomic)) {
			return m.mergeMap(base, current, adopted, adopted, atom, opaque, path)
		}
	case []any:
		_, wasList := base.value.([]any)
		if _, isList := current.value.([]any); isList && (!base.present || wasList) && !opaque && atom.List != nil && atom.List.ElementRelationship == smd.Associative {
			return m.mergeList(base, current, adopted, adopted, atom, false, atom.List.Keys, path)
		}
	default:
		if base.present && declaredEqual(base.value, current.value, typ.ref) {
			return adopted, nil
		}
	}
	return current, nil
}

// When a list became atomic, an earlier adoption can contain the old
// image alongside a new annotation. Only compose provably additive changes
// on the same objects. Never infer a move, deletion or positional match.
func composeListAdditions(base, adopted, render any) ([]any, bool) {
	b, _ := base.([]any)
	a, _ := adopted.([]any)
	d, _ := render.([]any)
	if len(b) == 0 || len(b) != len(a) || len(b) != len(d) {
		return nil, false
	}
	if len(b) != 1 || !unnamedObject(b[0]) || !unnamedObject(a[0]) || !unnamedObject(d[0]) {
		bi, bok := uniqueMembers(b)
		ai, aok := uniqueMembers(a)
		di, dok := uniqueMembers(d)
		if !bok || !aok || !dok || !reflect.DeepEqual(bi, ai) || !reflect.DeepEqual(bi, di) {
			return nil, false
		}
	}
	out, ok := runtime.DeepCopyJSONValue(d).([]any)
	if !ok {
		return nil, false
	}
	for i := range b {
		if !composeAdditions(b[i], a[i], out[i]) {
			return nil, false
		}
	}
	return out, true
}

func composeAdditions(before, after, destination any) bool {
	if reflect.DeepEqual(before, after) {
		return true
	}
	b, bok := before.(map[string]any)
	a, aok := after.(map[string]any)
	target, tok := destination.(map[string]any)
	if !bok || !aok || !tok {
		return false
	}
	for k, v := range b {
		next, present := a[k]
		if !present || !composeAdditions(v, next, target[k]) {
			return false
		}
	}
	for k, v := range a {
		if _, exists := b[k]; exists {
			continue
		}
		if current, exists := target[k]; !exists {
			target[k] = runtime.DeepCopyJSONValue(v)
		} else if _, ok := v.(map[string]any); ok {
			if !composeAdditions(map[string]any{}, v, current) {
				return false
			}
		}
	}
	return true
}
