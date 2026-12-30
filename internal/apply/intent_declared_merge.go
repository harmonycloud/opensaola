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
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/harmonycloud/opensaola/pkg/tools"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
	"sigs.k8s.io/structured-merge-diff/v6/schema"
	"sigs.k8s.io/structured-merge-diff/v6/value"
)

// MergeDeclaredResourceIntent enforces every field in rawDesired, not just the
// difference from before. effectiveDesired may additionally contain previously
// captured API defaults: these participate in deletion history, but are never
// promoted to authoritative declarations. A nil before does not infer deletion
// rights from the live object.
//
// Schema-defined associative/set/atomic relationships remain authoritative.
// Only genuinely untyped fields use the application-level unique-name list
// convention. Such arrays are still submitted as whole API fields, with the
// writer responsible for UID/resourceVersion fencing. External Apply protection
// on an atomic ancestor also protects inferred named members from deletion.
// All inputs remain untouched. Returned paths describe preserved deletions only.
func MergeDeclaredResourceIntent(converter managedfields.TypeConverter, before, live, effectiveDesired, rawDesired *unstructured.Unstructured, protected *fieldpath.Set) (*unstructured.Unstructured, []string, error) {
	plan, err := PlanDeclaredResourceIntent(converter, before, live, effectiveDesired, rawDesired, protected)
	if err != nil {
		return nil, nil, err
	}
	if err := plan.DeletionConflictError(); err != nil {
		return nil, nil, err
	}
	return plan.Object, plan.PreservedExternal, nil
}

// PlanDeclaredResourceIntent distinguishes harmless external leftovers from
// deletions that could not be fulfilled. Callers must reject deletion conflicts
// before preparing a record and validate DeletionChecks against server replies.
func PlanDeclaredResourceIntent(converter managedfields.TypeConverter, before, live, effectiveDesired, rawDesired *unstructured.Unstructured, protected *fieldpath.Set) (*DeclaredIntentMergeResult, error) {
	return planDeclaredResourceIntent(converter, before, live, effectiveDesired, rawDesired, protected, declaredUpdate)
}

// OverlayActionFields uses API list identities for a one-off edit. Within an
// atomic value, preserve the Action overlay contract for unspecified children.
func OverlayActionFields(converter managedfields.TypeConverter, live, edit *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	edit, err := actionWithNativeMountPaths(live, edit)
	if err != nil {
		return nil, err
	}
	plan, err := planDeclaredResourceIntent(converter, nil, live, edit, edit, nil, actionOverlay)
	if err != nil {
		return nil, err
	}
	return plan.Object, nil
}

type declaredMergeMode int

const (
	declaredUpdate declaredMergeMode = iota
	actionOverlay
	retryAfterAtomicRelease
	replayReconcileOverride
)

func planDeclaredResourceIntent(converter managedfields.TypeConverter, before, live, effectiveDesired, rawDesired *unstructured.Unstructured, protected *fieldpath.Set, mode declaredMergeMode) (*DeclaredIntentMergeResult, error) {
	if converter == nil || live == nil || effectiveDesired == nil || rawDesired == nil {
		return nil, fmt.Errorf("declared intent merge requires schema, live, effective and raw desired objects")
	}
	for _, obj := range []*unstructured.Unstructured{before, effectiveDesired, rawDesired} {
		if obj != nil && !sameDeclaredObject(obj, live) {
			return nil, fmt.Errorf("declared intent merge requires matching resource identities")
		}
	}
	if live.GetAPIVersion() == "" || live.GetKind() == "" {
		return nil, fmt.Errorf("declared intent merge requires an explicit apiVersion and kind")
	}
	inputs := []*unstructured.Unstructured{before, live, effectiveDesired, rawDesired}
	objects := make([]intentDeclaredValue, len(inputs))
	var observed scopedIntent
	for i, obj := range inputs {
		if obj == nil {
			continue
		}
		if previous := slices.Index(inputs[:i], obj); previous >= 0 {
			objects[i] = objects[previous]
			continue
		}
		input, err := parseScopedIntent(converter, obj)
		if err != nil {
			return nil, fmt.Errorf("declared intent schema validation failed for input %d", i)
		}
		if obj == live {
			observed = input
		}
		objects[i] = intentDeclaredValue{value: input.scope.Object, present: true}
	}
	merger := observed.merger()
	merger.mode, merger.protected, merger.retained = mode, protected, map[string]struct{}{}
	merged, err := merger.merge(objects[0], objects[1], objects[2], objects[3], intentDeclaredType{ref: merger.root}, nil, false)
	if err != nil {
		return nil, err
	}
	object, ok := merged.value.(map[string]any)
	if !merged.present || !ok {
		return nil, fmt.Errorf("declared intent merge did not produce a resource object")
	}
	result := &unstructured.Unstructured{Object: object}
	if _, err := converter.ObjectToTyped(result); err != nil {
		return nil, fmt.Errorf("merged declarations do not match the resource schema")
	}
	restoreIntentSystemFields(result, live)
	if len(merger.atomicReleases) == 0 && declaredNativeObjectEquivalent(intentMergeScope(result), observed.scope) {
		// Avoid repeated patches for already satisfied native omitempty values.
		// This is semantic equality after merging, never removal of raw intent.
		result = live.DeepCopy()
	}
	paths := sortedFieldNames(merger.retained)
	return &DeclaredIntentMergeResult{Object: result, assertions: merger.assertions, namedEmptyLists: merger.namedEmptyLists, PreservedExternal: paths, BlockedDeletions: merger.blocked, DeletionChecks: compactDeclaredDeletionChecks(merger.checks), atomicReleases: merger.atomicReleases}, nil
}

// ValidateDeclaredResourceIntent checks declaration projection, not whole-object
// equality: unmentioned fields, associative/set members and API defaults may
// legitimately be present. Schema-typed Quantity values compare numerically;
// arbitrary strings are never parsed as quantities. Error messages contain
// paths only, never declared or accepted values.
func ValidateDeclaredResourceIntent(converter managedfields.TypeConverter, rawDesired, actual *unstructured.Unstructured) error {
	plan, err := NewDeclaredValidationPlan(converter, rawDesired, nil)
	if err != nil {
		return err
	}
	return plan.Validate(converter, actual)
}

type intentDeclaredValue struct {
	value   any
	present bool
}

type intentDeclaredType struct {
	ref          schema.TypeRef
	opaque       bool
	defaultValue any
}

type intentDeclaredMerger struct {
	mode            declaredMergeMode
	topology        *schema.Schema
	root            schema.TypeRef
	assertions      []declaredFieldAssertion
	namedEmptyLists [][]string
	forceNamedEmpty *fieldpath.Set
	protected       *fieldpath.Set
	retained        map[string]struct{}
	nativeType      reflect.Type
	blocked         []DeclaredDeletionConflict
	checks          []DeclaredDeletionCheck
	atomicReleases  []DeclaredDeletionCheck
}

func (m *intentDeclaredMerger) resolve(typ intentDeclaredType, path fieldpath.Path) (schema.Atom, bool, error) {
	atom, ok := m.topology.Resolve(typ.ref)
	if !ok {
		return schema.Atom{}, false, fmt.Errorf("cannot resolve declaration schema at %s", intentSafePath(path))
	}
	// kube-openapi deliberately retains this reference for unknown fields. A
	// typed array with untyped *elements* does not have this reference itself.
	// Nor does RawExtension's explicitly atomic untyped reference qualify.
	opaque := typ.opaque || typ.ref.NamedType != nil && *typ.ref.NamedType == "__untyped_deduced_" && typ.ref.ElementRelationship == nil
	return atom, opaque, nil
}

func (m *intentDeclaredMerger) merge(b, l, d, raw intentDeclaredValue, typ intentDeclaredType, path fieldpath.Path, member bool) (intentDeclaredValue, error) {
	if m.mode == replayReconcileOverride {
		return m.replayOverride(b, l, raw, typ, path, member)
	}
	if !raw.present {
		if d.present || !b.present {
			if !d.present && !b.present && l.present {
				m.retain(path)
			}
			return copyDeclaredValue(l), nil
		}
		return m.remove(b, l, typ, path, member)
	}
	if raw.value == nil {
		m.assert(path, typ, raw.value, assertValue)
		return copyDeclaredValue(raw), nil
	}
	atom, opaque, err := m.resolve(typ, path)
	if err != nil {
		return intentDeclaredValue{}, err
	}
	if !l.present && typ.defaultValue != nil && declaredEqual(raw.value, typ.defaultValue, typ.ref) {
		m.assert(path, typ, raw.value, assertValue)
		// A missing schema-defaulted scalar already means the declared value.
		return l, nil
	}
	switch wanted := raw.value.(type) {
	case map[string]any:
		if !granularMap(atom, opaque) {
			if current, ok := l.value.(map[string]any); m.mode == actionOverlay && ok {
				return intentDeclaredValue{value: tools.MergeMap(runtime.DeepCopyJSON(current), runtime.DeepCopyJSON(wanted)), present: true}, nil
			}
			return m.mergeAtomic(b, l, raw, typ, path)
		}
		m.assert(path, typ, raw.value, assertObject)
		return m.mergeMap(b, l, d, raw, atom, opaque, path)
	case []any:
		if atom.List == nil && !opaque {
			return intentDeclaredValue{}, fmt.Errorf("declaration is not a schema list at %s", intentSafePath(path))
		}
		keys, associative, err := declaredListKeys(atom, opaque, path, b, l, d, raw)
		if err != nil {
			return intentDeclaredValue{}, err
		}
		if opaque && len(wanted) == 0 && m.forceNamedEmpty != nil && m.forceNamedEmpty.Has(path) {
			keys, associative = []string{"name"}, true
		}
		if associative {
			if opaque && len(wanted) == 0 {
				segments, err := encodeFieldSegments(path)
				if err != nil {
					return intentDeclaredValue{}, err
				}
				m.namedEmptyLists = append(m.namedEmptyLists, segments)
			}
			m.assert(path, typ, raw.value, assertList)
			return m.mergeList(b, l, d, raw, atom, opaque, keys, path)
		}
		if current, ok := l.value.([]any); m.mode == actionOverlay && ok {
			// MergeArray edits existing entries in place. The final comparison
			// still needs the original live values.
			base, _ := runtime.DeepCopyJSONValue(current).([]any)
			return intentDeclaredValue{value: tools.MergeArray(base, wanted), present: true}, nil
		}
		return m.mergeAtomic(b, l, raw, typ, path)
	default:
		m.assert(path, typ, raw.value, assertValue)
		if l.present && declaredEqual(raw.value, l.value, typ.ref) {
			return copyDeclaredValue(l), nil
		}
		return copyDeclaredValue(raw), nil
	}
}

// Atomic values are written as a whole. A satisfied projection can keep the live
// value, unless it still contains a field withdrawn from the prior declaration.
func (m *intentDeclaredMerger) mergeAtomic(before, live, wanted intentDeclaredValue, typ intentDeclaredType, path fieldpath.Path) (intentDeclaredValue, error) {
	m.assert(path, typ, wanted.value, assertValue)
	satisfied := live.present && m.matchesDeclaredValue(wanted.value, live.value, typ, path)
	if m.mode == retryAfterAtomicRelease && satisfied {
		// The same declaration was already submitted. A retry for another
		// field must preserve the accepted value, including its supplements.
		return copyDeclaredValue(live), nil
	}
	needsRemoval := false
	if before.present && !reflect.DeepEqual(before.value, wanted.value) {
		lookup := declaredDeletionLookup{merger: m}
		err := m.walkAtomicWithdrawals(before.value, wanted.value, typ, path, func(old any, child intentDeclaredType, removed fieldpath.Path) error {
			current, _, err := lookup.find(live.value, typ, removed[len(path):])
			if err != nil {
				return err
			}
			if current.present {
				needsRemoval = true
				// Admission may have filled this key in the preceding write.
				wasReleased := m.mode == retryAfterAtomicRelease && !m.deletionProtected(removed)
				if !wasReleased && !m.canRemoveLeaf(old, current.value, child, removed) {
					return nil
				}
			}
			// Submitting the omission releases this key inside a still-declared
			// atomic unit. Only recovery without a receipt needs proof of absence.
			m.atomicReleases = append(m.atomicReleases, declaredDeletionCheck(removed))
			return nil
		})
		if err != nil {
			return intentDeclaredValue{}, err
		}
	}
	if !needsRemoval && satisfied {
		return copyDeclaredValue(live), nil
	}
	return copyDeclaredValue(wanted), nil
}

func (m *intentDeclaredMerger) remove(b, l intentDeclaredValue, typ intentDeclaredType, path fieldpath.Path, member bool) (intentDeclaredValue, error) {
	if !b.present || !l.present {
		if b.present && !l.present {
			if err := m.checkAbsentDeletion(b, typ, path, member); err != nil {
				return intentDeclaredValue{}, err
			}
		}
		return copyDeclaredValue(l), nil
	}
	atom, opaque, err := m.resolve(typ, path)
	if err != nil {
		return intentDeclaredValue{}, err
	}
	if member {
		if m.isNativeContainer(path) {
			return m.withdrawContainer(b, l, typ, path), nil
		}
		if len(path) > 0 && path[len(path)-1].Key != nil && granularMap(atom, opaque) {
			return m.removeMember(b, l, typ, atom, opaque, path)
		}
		// Set members and atomic map members have no independently removable
		// children, even when their runtime value happens to contain a name.
		return m.removeLeaf(b, l, typ, path), nil
	}
	// Granular collections retain any children that survive the withdrawal.
	// Only an explicitly empty historical collection needs its own absence check.
	var result intentDeclaredValue
	var emptyBefore bool
	var subject string
	switch previous := b.value.(type) {
	case map[string]any:
		if _, ok := l.value.(map[string]any); !ok || !granularMap(atom, opaque) {
			return m.removeLeaf(b, l, typ, path), nil
		}
		result, err = m.mergeMap(b, l, intentDeclaredValue{}, intentDeclaredValue{}, atom, opaque, path)
		if err != nil {
			return intentDeclaredValue{}, err
		}
		values, ok := result.value.(map[string]any)
		if !ok {
			return intentDeclaredValue{}, fmt.Errorf("declaration map merge returned an invalid value at %s", intentSafePath(path))
		}
		if len(values) > 0 {
			return result, nil
		}
		emptyBefore, subject = len(previous) == 0, "field"
	case []any:
		if _, ok := l.value.([]any); !ok {
			return m.removeLeaf(b, l, typ, path), nil
		}
		keys, associative, listErr := declaredListKeys(atom, opaque, path, b, l)
		if listErr != nil {
			m.blockDeletion(path, "list membership is ambiguous")
			return copyDeclaredValue(l), nil
		}
		if !associative {
			return m.removeLeaf(b, l, typ, path), nil
		}
		result, err = m.mergeList(b, l, intentDeclaredValue{}, intentDeclaredValue{}, atom, opaque, keys, path)
		if err != nil {
			return intentDeclaredValue{}, err
		}
		values, ok := result.value.([]any)
		if !ok {
			return intentDeclaredValue{}, fmt.Errorf("declaration list merge returned an invalid value at %s", intentSafePath(path))
		}
		if len(values) > 0 {
			return result, nil
		}
		emptyBefore, subject = len(previous) == 0, "list"
	default:
		return m.removeLeaf(b, l, typ, path), nil
	}
	if m.deletionProtected(path) {
		m.blockDeletion(path, subject+" is protected by another Apply manager")
		return copyDeclaredValue(l), nil
	}
	if emptyBefore {
		m.checkDeletion(path)
	}
	return intentDeclaredValue{}, nil
}

func granularMap(atom schema.Atom, opaque bool) bool {
	return opaque || atom.Map != nil && atom.Map.ElementRelationship != schema.Atomic
}

func (m *intentDeclaredMerger) removeLeaf(b, l intentDeclaredValue, typ intentDeclaredType, path fieldpath.Path) intentDeclaredValue {
	if !m.canRemoveLeaf(b.value, l.value, typ, path) {
		return copyDeclaredValue(l)
	}
	m.checkDeletion(path)
	return intentDeclaredValue{}
}

func (m *intentDeclaredMerger) canRemoveLeaf(before, live any, typ intentDeclaredType, path fieldpath.Path) bool {
	if m.deletionProtected(path) {
		m.blockDeletion(path, "field is protected by another Apply manager")
		return false
	}
	if !m.equivalent(before, live, typ, path) {
		m.blockDeletion(path, changedExternally)
		return false
	}
	return true
}

// Identity keys must survive when a withdrawn member still has external fields.
func memberPayload(fields map[string]any, keys value.FieldList) map[string]any {
	payload := make(map[string]any, len(fields))
	maps.Copy(payload, fields)
	for _, key := range keys {
		delete(payload, key.Name)
	}
	return payload
}

func (m *intentDeclaredMerger) removeMember(b, l intentDeclaredValue, typ intentDeclaredType, atom schema.Atom, opaque bool, path fieldpath.Path) (intentDeclaredValue, error) {
	before, beforeOK := b.value.(map[string]any)
	live, liveOK := l.value.(map[string]any)
	if !beforeOK || !liveOK {
		m.blockDeletion(path, "associative member no longer has its expected shape")
		return copyDeclaredValue(l), nil
	}
	keys := *path[len(path)-1].Key
	beforePayload, livePayload := memberPayload(before, keys), memberPayload(live, keys)
	result, err := m.mergeMap(intentDeclaredValue{value: beforePayload, present: true}, intentDeclaredValue{value: livePayload, present: true}, intentDeclaredValue{}, intentDeclaredValue{}, atom, opaque, path)
	if err != nil {
		return intentDeclaredValue{}, err
	}
	payload, ok := result.value.(map[string]any)
	if !ok {
		return intentDeclaredValue{}, fmt.Errorf("declaration member merge returned an invalid value at %s", intentSafePath(path))
	}
	if len(payload) == 0 {
		if m.deletionProtected(path) {
			m.blockDeletion(path, "member identity is protected by another Apply manager")
			return copyDeclaredValue(l), nil
		}
		m.checkMemberDeletion(path)
		return intentDeclaredValue{}, nil
	}
	// Remaining children are external or blocked historical deletions. Keep the
	// actual identity keys so residual external configuration stays a valid item;
	// the writer rejects the whole result if any historical deletion was blocked.
	for _, key := range keys {
		if val, exists := live[key.Name]; exists {
			payload[key.Name] = runtime.DeepCopyJSONValue(val)
		}
	}
	return result, nil
}

// Merge and withdrawal must visit the same schema edges in the same order,
// including when a field is already absent from the observed object.
func walkDeclaredMap(fields map[string]any, atom schema.Atom, opaque bool, path fieldpath.Path, visit func(string, intentDeclaredType, fieldpath.Path) error) error {
	for _, key := range sortedFieldNames(fields) {
		child, err := declaredMapChildType(atom, opaque, key)
		if err != nil {
			return err
		}
		if err := visit(key, child, appendDeclaredPath(path, fieldpath.PathElement{FieldName: &key})); err != nil {
			return err
		}
	}
	return nil
}

func (m *intentDeclaredMerger) mergeMap(b, l, d, raw intentDeclaredValue, atom schema.Atom, opaque bool, path fieldpath.Path) (intentDeclaredValue, error) {
	// Build the union of keys before merging. Presence and values still come
	// from each input independently so an explicit null stays distinguishable.
	out := map[string]any{}
	for _, input := range []intentDeclaredValue{b, l, d, raw} {
		values, _ := input.value.(map[string]any)
		maps.Copy(out, values)
	}
	err := walkDeclaredMap(out, atom, opaque, path, func(key string, child intentDeclaredType, childPath fieldpath.Path) error {
		merged, err := m.merge(declaredMapValue(b, key), declaredMapValue(l, key), declaredMapValue(d, key), declaredMapValue(raw, key), child, childPath, false)
		if merged.present {
			out[key] = merged.value
		} else {
			delete(out, key)
		}
		return err
	})
	if err != nil {
		return intentDeclaredValue{}, err
	}
	return intentDeclaredValue{value: out, present: true}, nil
}

// A nil key slice denotes a set; a nonempty slice identifies map-list members.
func declaredListKeys(atom schema.Atom, opaque bool, path fieldpath.Path, inputs ...intentDeclaredValue) ([]string, bool, error) {
	if !opaque {
		if atom.List != nil && atom.List.ElementRelationship == schema.Associative {
			return atom.List.Keys, true, nil
		}
		return nil, false, nil
	}
	hasNamed, hasUnnamed := false, false
	for _, input := range inputs {
		items, _ := input.value.([]any)
		seen := make(map[string]bool, len(items))
		for _, item := range items {
			object, _ := item.(map[string]any)
			nameValue, hasName := object["name"]
			if !hasName {
				hasUnnamed = true
				continue
			}
			name, valid := nameValue.(string)
			if !valid || name == "" || seen[name] {
				return nil, false, fmt.Errorf("ambiguous name list at %s: names must be nonempty unique strings", intentSafePath(path))
			}
			seen[name], hasNamed = true, true
		}
	}
	if hasNamed && hasUnnamed {
		return nil, false, fmt.Errorf("ambiguous name list at %s: every member must have a name", intentSafePath(path))
	}
	if hasNamed {
		return []string{"name"}, true, nil
	}
	return nil, false, nil
}

type intentDeclaredMember struct {
	position int
	id       string
	value    any
	path     fieldpath.PathElement
}

// Both list identity and default capture may fill an absent schema key.
// An explicitly present null never receives a default.
func associativeKeyDefault(item schema.Atom, name string) any {
	if item.Map != nil {
		if field, ok := item.Map.FindField(name); ok {
			return field.Default
		}
	}
	return nil
}

func (m *intentDeclaredMerger) listMembers(input intentDeclaredValue, atom schema.Atom, opaque bool, keys []string, path fieldpath.Path) ([]intentDeclaredMember, error) {
	items, _ := input.value.([]any)
	out := make([]intentDeclaredMember, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		var element fieldpath.PathElement
		if len(keys) == 0 {
			v := value.NewValueInterface(item)
			element.Value = &v
		} else {
			object, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("invalid associative member at %s", intentSafePath(path))
			}
			fields := make(value.FieldList, 0, len(keys))
			for _, keyName := range keys {
				keyValue, present := object[keyName]
				if !present && !opaque {
					if itemSchema, ok := m.topology.Resolve(atom.List.ElementType); ok {
						keyValue = associativeKeyDefault(itemSchema, keyName)
					}
				}
				if keyValue == nil {
					return nil, fmt.Errorf("missing associative key at %s", intentSafePath(path))
				}
				if opaque {
					if name, ok := keyValue.(string); !ok || name == "" {
						return nil, fmt.Errorf("invalid associative name at %s", intentSafePath(path))
					}
				}
				fields = append(fields, value.Field{Name: keyName, Value: value.NewValueInterface(keyValue)})
			}
			fields.Sort()
			element.Key = &fields
		}
		id, err := fieldpath.SerializePathElement(element)
		if err != nil {
			return nil, fmt.Errorf("cannot encode associative identity at %s", intentSafePath(path))
		}
		if seen[id] {
			return nil, fmt.Errorf("duplicate associative identity at %s", intentSafePath(path))
		}
		seen[id] = true
		out = append(out, intentDeclaredMember{id: id, value: item, path: element, position: len(out)})
	}
	return out, nil
}

// Both historical topology checks and field protection follow the same
// schema edges. A non-field step needs a list or an opaque subtree.
func declaredChildType(atom schema.Atom, opaque bool, pe fieldpath.PathElement) (intentDeclaredType, error) {
	if pe.FieldName != nil {
		return declaredMapChildType(atom, opaque, *pe.FieldName)
	}
	if !opaque && atom.List == nil {
		return intentDeclaredType{}, fmt.Errorf("path requires a list schema")
	}
	return declaredListChildType(atom, opaque), nil
}

func declaredListChildType(atom schema.Atom, opaque bool) intentDeclaredType {
	if opaque {
		return intentDeclaredType{ref: opaqueDeclaredRef(), opaque: true}
	}
	return intentDeclaredType{ref: atom.List.ElementType}
}

func indexDeclaredMembers(members []intentDeclaredMember) map[string]intentDeclaredMember {
	index := make(map[string]intentDeclaredMember, len(members))
	for _, member := range members {
		index[member.id] = member
	}
	return index
}

func (m *intentDeclaredMerger) mergeList(b, l, d, raw intentDeclaredValue, atom schema.Atom, opaque bool, keys []string, path fieldpath.Path) (intentDeclaredValue, error) {
	// Validate in historical, live, effective and declared order. Each identity
	// holds the four inputs to merge, including explicit nulls and absent slots.
	var ordered [4][]intentDeclaredMember
	for i, input := range []intentDeclaredValue{b, l, d, raw} {
		members, err := m.listMembers(input, atom, opaque, keys, path)
		if err != nil {
			return intentDeclaredValue{}, err
		}
		ordered[i] = members
	}
	pending := make(map[string][4]intentDeclaredValue, max(len(ordered[0]), len(ordered[1]), len(ordered[3])))
	for i, members := range ordered {
		for _, item := range members {
			inputs := pending[item.id]
			inputs[i] = intentDeclaredValue{value: item.value, present: true}
			pending[item.id] = inputs
		}
	}
	// Keep live order, append new declarations, then check historical
	// withdrawals. Effective defaults alone never introduce a member.
	out := make([]any, 0, len(ordered[1]))
	for _, members := range [][]intentDeclaredMember{ordered[1], ordered[3], ordered[0]} {
		for _, item := range members {
			inputs, ok := pending[item.id]
			if !ok {
				continue
			}
			delete(pending, item.id)
			child := declaredListChildType(atom, opaque)
			merged, err := m.merge(inputs[0], inputs[1], inputs[2], inputs[3], child, appendDeclaredPath(path, item.path), true)
			if err != nil {
				return intentDeclaredValue{}, err
			}
			if merged.present {
				out = append(out, merged.value)
			}
		}
	}
	if raw.present && m.ordersNamedMembers(path) {
		wanted, _ := raw.value.([]any)
		if err := OrderDeclaredNamedMembers(out, wanted); err != nil {
			return intentDeclaredValue{}, fmt.Errorf("%s: %w", safeDeclaredPath(path), err)
		}
	}
	if l.present && m.acceptsNullList(out, l.value, path) {
		return l, nil
	}
	return intentDeclaredValue{value: out, present: true}, nil
}

// Keep deterministic field order and a non-nil empty slice for PreservedExternal.
func sortedFieldNames[V any](fields map[string]V) []string {
	names := slices.AppendSeq(make([]string, 0, len(fields)), maps.Keys(fields))
	slices.Sort(names)
	return names
}

func (m *intentDeclaredMerger) retain(path fieldpath.Path) {
	m.retained[intentSafePath(path)] = struct{}{}
}

func declaredMapValue(parent intentDeclaredValue, key string) intentDeclaredValue {
	object, _ := parent.value.(map[string]any)
	v, present := object[key]
	return intentDeclaredValue{value: v, present: present}
}

func copyDeclaredValue(input intentDeclaredValue) intentDeclaredValue {
	if input.present {
		input.value = runtime.DeepCopyJSONValue(input.value)
	}
	return input
}

func appendDeclaredPath(path fieldpath.Path, element fieldpath.PathElement) fieldpath.Path {
	return append(append(fieldpath.Path{}, path...), element)
}

func opaqueDeclaredRef() schema.TypeRef {
	name := "__untyped_deduced_"
	return schema.TypeRef{NamedType: &name}
}

func declaredEqual(a, b any, ref schema.TypeRef) bool {
	if ref.NamedType != nil && *ref.NamedType == "io.k8s.apimachinery.pkg.api.resource.Quantity" {
		x, xOK := a.(string)
		y, yOK := b.(string)
		if xOK && yOK {
			qx, ex := resource.ParseQuantity(x)
			qy, ey := resource.ParseQuantity(y)
			if ex == nil && ey == nil {
				return qx.Cmp(qy) == 0
			}
		}
	}
	return value.Equals(value.NewValueInterface(a), value.NewValueInterface(b))
}

// A historical value authorizes deletion only under the original symmetric
// equality rules. Affirmative validation projects only submitted object keys.
func (m *intentDeclaredMerger) equivalent(a, b any, typ intentDeclaredType, path fieldpath.Path) bool {
	return (declaredValueComparison{intentDeclaredMerger: m}).equal(a, b, typ, path)
}

func (m *intentDeclaredMerger) matchesDeclaredValue(wanted, observed any, typ intentDeclaredType, path fieldpath.Path) bool {
	return (declaredValueComparison{intentDeclaredMerger: m, projectDeclaration: true}).equal(wanted, observed, typ, path)
}

type declaredValueComparison struct {
	*intentDeclaredMerger
	projectDeclaration bool
	withdrawalMismatch *fieldpath.Path
}

func (m declaredValueComparison) mismatch(path fieldpath.Path) bool {
	if m.withdrawalMismatch != nil && len(path) > len(*m.withdrawalMismatch) {
		*m.withdrawalMismatch = path
	}
	return false
}

func (m declaredValueComparison) equal(a, b any, typ intentDeclaredType, path fieldpath.Path) bool {
	if declaredEqual(a, b, typ.ref) {
		return true
	}
	if m.projectDeclaration && m.acceptsNullList(a, b, path) {
		return true
	}
	// Inspect every object key when withdrawing a complete container. Native
	// marshaling alone can omit an independently supplied zero-valued field.
	_, object := a.(map[string]any)
	_, list := a.([]any)
	if native := declaredNativePathType(m.nativeType, path); native != nil && (m.withdrawalMismatch == nil || !object && !list) {
		left, leftOK := canonicalDeclaredNativeValue(a, native)
		right, rightOK := canonicalDeclaredNativeValue(b, native)
		if leftOK && rightOK && reflect.DeepEqual(left, right) {
			return true
		}
	}
	atom, opaque, err := m.resolve(typ, path)
	if err != nil {
		return false
	}
	switch left := a.(type) {
	case map[string]any:
		right, ok := b.(map[string]any)
		return ok && (opaque || atom.Map != nil) && m.equalMap(left, right, atom, opaque, path)
	case []any:
		right, ok := b.([]any)
		return ok && m.equalList(left, right, atom, opaque, path)
	default:
		return false
	}
}

func (m declaredValueComparison) equalMap(wanted, observed map[string]any, atom schema.Atom, opaque bool, path fieldpath.Path) bool {
	for key, expected := range wanted {
		child, _ := declaredMapChildType(atom, opaque, key)
		childPath := appendDeclaredPath(path, fieldpath.PathElement{FieldName: &key})
		actual, found := observed[key]
		if !found {
			if m.projectDeclaration && m.nativeFieldOmittable(childPath, expected) {
				continue
			}
			if child.defaultValue == nil {
				return m.mismatch(childPath)
			}
			actual = child.defaultValue
		}
		if !m.equal(expected, actual, child, childPath) {
			return m.mismatch(childPath)
		}
	}
	if m.projectDeclaration {
		return true
	}
	for key, actual := range observed {
		if _, found := wanted[key]; found {
			continue
		}
		child, _ := declaredMapChildType(atom, opaque, key)
		childPath := appendDeclaredPath(path, fieldpath.PathElement{FieldName: &key})
		if child.defaultValue != nil && m.equivalent(child.defaultValue, actual, child, childPath) {
			continue
		}
		if m.withdrawalMismatch != nil {
			expected, known := nativeCaptureDefault(nativeDefaultParent(m.nativeType, childPath), key, observed)
			if known && declaredEqual(expected, actual, child.ref) {
				continue
			}
		}
		return m.mismatch(childPath)
	}
	return true
}

func (m declaredValueComparison) equalList(al, bl []any, atom schema.Atom, opaque bool, path fieldpath.Path) bool {
	if len(al) != len(bl) || !opaque && atom.List == nil {
		return false
	}
	child := declaredListChildType(atom, opaque)
	// An opaque array reached through an atomic value has no schema key.
	// The named-list overlay is applied only where merge visits the list.
	if !opaque && atom.List.ElementRelationship == schema.Associative {
		keys := atom.List.Keys
		left, leftErr := m.listMembers(intentDeclaredValue{value: al, present: true}, atom, opaque, keys, path)
		right, rightErr := m.listMembers(intentDeclaredValue{value: bl, present: true}, atom, opaque, keys, path)
		if leftErr != nil || rightErr != nil {
			return false
		}
		index := indexDeclaredMembers(right)
		for _, member := range left {
			other, ok := index[member.id]
			if !ok || !m.equal(member.value, other.value, child, appendDeclaredPath(path, member.path)) {
				return false
			}
		}
		return true
	}
	for i := range al {
		if !m.equal(al[i], bl[i], child, appendDeclaredPath(path, fieldpath.PathElement{Index: &i})) {
			return false
		}
	}
	return true
}
