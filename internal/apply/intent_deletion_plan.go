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
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
	"sigs.k8s.io/structured-merge-diff/v6/schema"
	"sigs.k8s.io/structured-merge-diff/v6/typed"
	"sigs.k8s.io/structured-merge-diff/v6/value"
)

type DeclaredIntentMergeResult struct {
	Object            *unstructured.Unstructured
	assertions        []declaredFieldAssertion
	namedEmptyLists   [][]string
	PreservedExternal []string
	BlockedDeletions  []DeclaredDeletionConflict
	DeletionChecks    []DeclaredDeletionCheck
	atomicReleases    []DeclaredDeletionCheck // omissions verified on submission, not against defaulted receipts
}

const (
	changedExternally = "historically declared value was changed externally"
	changedLegacy     = changedExternally + " under legacy deletion policy"
)

// Public diagnostics contain only redacted paths and fixed reasons. Actual
// associative keys remain private and must never appear in Events or logs.
type DeclaredDeletionConflict struct {
	path   fieldpath.Path
	Path   string
	Reason string
}

type DeclaredDeletionCheck struct {
	Path                 string
	path                 fieldpath.Path
	allowExternalPayload bool
}

func (p *DeclaredIntentMergeResult) DeletionConflictError() error {
	if p == nil {
		return fmt.Errorf("resource deletion plan is missing")
	}
	if len(p.BlockedDeletions) == 0 {
		return nil
	}
	conflicts := p.BlockedDeletions[:min(8, len(p.BlockedDeletions))]
	parts := make([]string, 0, len(conflicts))
	for _, conflict := range conflicts {
		parts = append(parts, conflict.Path+": "+conflict.Reason)
	}
	return fmt.Errorf("resource intent deletion blocked: %s", strings.Join(parts, "; "))
}

func (m *intentDeclaredMerger) blockDeletion(path fieldpath.Path, reason string) {
	m.blocked = append(m.blocked, DeclaredDeletionConflict{Path: safeDeclaredPath(path), Reason: reason, path: append(fieldpath.Path{}, path...)})
}

func declaredDeletionCheck(path fieldpath.Path) DeclaredDeletionCheck {
	return DeclaredDeletionCheck{Path: safeDeclaredPath(path), path: append(fieldpath.Path{}, path...)}
}

func (m *intentDeclaredMerger) checkDeletion(path fieldpath.Path) {
	m.checks = append(m.checks, declaredDeletionCheck(path))
}

func (m *intentDeclaredMerger) checkMemberDeletion(path fieldpath.Path) {
	m.checks = append(m.checks, DeclaredDeletionCheck{Path: safeDeclaredPath(path), path: append(fieldpath.Path{}, path...), allowExternalPayload: true})
}

// Compare immutable declarations to find keys to omit from an atomic write.
// These paths also allow recovery to verify historical absence when there's no
// operation receipt. Admission supplements never establish historical authority.
func (m *intentDeclaredMerger) walkAtomicWithdrawals(previous, desired any, typ intentDeclaredType, path fieldpath.Path, removed func(any, intentDeclaredType, fieldpath.Path) error) error {
	atom, opaque, err := m.resolve(typ, path)
	if err != nil {
		return err
	}
	switch old := previous.(type) {
	case map[string]any:
		next, ok := desired.(map[string]any)
		if !ok {
			return nil
		}
		return walkDeclaredMap(old, atom, opaque, path, func(key string, child intentDeclaredType, childPath fieldpath.Path) error {
			wanted, kept := next[key]
			if !kept {
				return removed(old[key], child, childPath)
			}
			if reflect.DeepEqual(old[key], wanted) {
				return nil
			}
			return m.walkAtomicWithdrawals(old[key], wanted, child, childPath, removed)
		})
	case []any:
		next, ok := desired.([]any)
		if !ok {
			return nil
		}
		child := declaredListChildType(atom, opaque)
		if !opaque && atom.List.ElementRelationship == schema.Associative {
			keys := atom.List.Keys
			if len(keys) == 0 {
				return nil // set membership is checked by value
			}
			before, err := m.listMembers(intentDeclaredValue{old, true}, atom, opaque, keys, path)
			if err != nil {
				return err
			}
			lookup := declaredDeletionLookup{merger: m}
			after, err := lookup.indexList(next, atom, opaque, keys, path)
			if err != nil {
				return err
			}
			for _, member := range before {
				if wanted, kept := after[member.id]; kept {
					if err := m.walkAtomicWithdrawals(member.value, wanted.value, child, appendDeclaredPath(path, member.path), removed); err != nil {
						return err
					}
				}
			}
			return nil
		}
		positions, err := changedAtomicPositions(old, next)
		if err != nil {
			return err
		}
		for _, i := range positions {
			if err := m.walkAtomicWithdrawals(old[i], next[i], child, appendDeclaredPath(path, fieldpath.PathElement{Index: &i}), removed); err != nil {
				return err
			}
		}
	}
	return nil
}

// An unchanged item may move when another item is inserted or removed. It
// carries exactly the same declaration at its new position. Its predecessor's
// omitted fields must not become deletion checks on that item. Match equal
// declarations one-to-one, preferring their original positions. For the rest,
// an atomic list provides positional semantics and no schema identity.
func changedAtomicPositions(old, next []any) ([]int, error) {
	common := min(len(old), len(next))
	oldMatched, newMatched := make([]bool, len(old)), make([]bool, len(next))
	for i := range common {
		if reflect.DeepEqual(old[i], next[i]) {
			oldMatched[i], newMatched[i] = true, true
		}
	}
	available := make(map[string][]int)
	for i, item := range old {
		if oldMatched[i] {
			continue
		}
		key, err := json.Marshal(item)
		if err != nil {
			return nil, fmt.Errorf("invalid historical atomic list item")
		}
		available[string(key)] = append(available[string(key)], i)
	}
	for i, item := range next {
		if newMatched[i] {
			continue
		}
		key, err := json.Marshal(item)
		if err != nil {
			return nil, fmt.Errorf("invalid declared atomic list item")
		}
		if indexes := available[string(key)]; len(indexes) > 0 {
			newMatched[i], oldMatched[indexes[0]] = true, true
			available[string(key)] = indexes[1:]
		}
	}
	var positions []int
	for i := range common {
		if !oldMatched[i] && !newMatched[i] {
			positions = append(positions, i)
		}
	}
	return positions, nil
}

// A deletion remains an obligation when the field is already absent. This is
// essential when retrying an unconfirmed write: admission must not resurrect a
// historical field merely because the previous attempt already removed it.
// Granular parents are traversed so unrelated future children remain allowed.
func (m *intentDeclaredMerger) checkAbsentDeletion(before intentDeclaredValue, typ intentDeclaredType, path fieldpath.Path, member bool) error {
	if member && m.isNativeContainer(path) {
		m.checkDeletion(path)
		return nil
	}
	atom, opaque, err := m.resolve(typ, path)
	if err != nil {
		return err
	}
	if member {
		if len(path) == 0 || path[len(path)-1].Key == nil || !granularMap(atom, opaque) {
			m.checkDeletion(path)
			return nil
		}
		previous, ok := before.value.(map[string]any)
		if !ok {
			return fmt.Errorf("historical associative member has an invalid shape at %s", safeDeclaredPath(path))
		}
		if payload := memberPayload(previous, *path[len(path)-1].Key); len(payload) > 0 {
			if err := m.checkAbsentDeletion(intentDeclaredValue{value: payload, present: true}, typ, path, false); err != nil {
				return err
			}
		}
		m.checkMemberDeletion(path)
		return nil
	}
	switch previous := before.value.(type) {
	case map[string]any:
		if len(previous) > 0 && granularMap(atom, opaque) {
			return walkDeclaredMap(previous, atom, opaque, path, func(key string, child intentDeclaredType, childPath fieldpath.Path) error {
				return m.checkAbsentDeletion(declaredMapValue(before, key), child, childPath, false)
			})
		}
	case []any:
		keys, associative, listErr := declaredListKeys(atom, opaque, path, before)
		if listErr != nil {
			return listErr
		}
		if associative && len(previous) > 0 {
			members, listErr := m.listMembers(before, atom, opaque, keys, path)
			if listErr != nil {
				return listErr
			}
			child := declaredListChildType(atom, opaque)
			for _, member := range members {
				if err := m.checkAbsentDeletion(intentDeclaredValue{value: member.value, present: true}, child, appendDeclaredPath(path, member.path), true); err != nil {
					return err
				}
			}
			return nil
		}
	}
	m.checkDeletion(path)
	return nil
}

func compactDeclaredDeletionChecks(checks []DeclaredDeletionCheck) []DeclaredDeletionCheck {
	sort.Slice(checks, func(i, j int) bool { return checks[i].path.Compare(checks[j].path) < 0 })
	result := checks[:0]
	for _, check := range checks {
		if len(result) > 0 {
			previous := result[len(result)-1].path
			if !result[len(result)-1].allowExternalPayload && len(previous) <= len(check.path) && previous.Equals(check.path[:len(previous)]) {
				continue
			}
		}
		result = append(result, check)
	}
	return result
}

func safeDeclaredPath(path fieldpath.Path) string {
	if len(path) == 0 {
		return "<root>"
	}
	return intentSafePath(path)
}

// ValidateResourceIntentDeletions validates only paths this plan actually
// removed, allowing unrelated concurrent/defaulted fields in the API response.
// An omitted native zero value or real schema default can be semantically
// absent. The same assumption is never made for a schema-free CR field.
func ValidateResourceIntentDeletions(converter managedfields.TypeConverter, plan *DeclaredIntentMergeResult, actual *unstructured.Unstructured) error {
	if plan == nil {
		return fmt.Errorf("resource deletion plan is missing")
	}
	deletionPlan := *plan
	deletionPlan.assertions = nil
	return deletionPlan.Validate(converter, actual)
}

func (plan *DeclaredIntentMergeResult) validateDeletions(lookup *declaredDeletionLookup, scoped *unstructured.Unstructured, root intentDeclaredType) error {
	merger := lookup.merger
	failed := []string{}
	for _, check := range plan.DeletionChecks {
		found, typ, err := lookup.find(scoped.Object, root, check.path)
		if err != nil {
			return err
		}
		if !found.present {
			continue
		}
		if check.allowExternalPayload {
			// Descendant checks still reject restored managed fields. The member
			// itself may remain only when it carries more than its identity.
			if check.hasPayload(found.value) {
				continue
			}
		} else if merger.acceptedDefault(found.value, typ, check.path) ||
			lookup.nativeDefaultAt(scoped.Object, root, check.path, found.value) ||
			merger.nativeFieldOmittable(check.path, found.value) {
			continue
		}
		if len(failed) < 8 {
			failed = append(failed, check.Path)
		}
	}
	if len(failed) != 0 {
		return fmt.Errorf("resource did not fulfill intended deletions at %s", strings.Join(failed, ", "))
	}
	return nil
}

func identityFieldNames(keys value.FieldList) []string {
	names := make([]string, len(keys))
	for i, f := range keys {
		names[i] = f.Name
	}
	return names
}

func (check DeclaredDeletionCheck) hasPayload(item any) bool {
	obj, ok := item.(map[string]any)
	if !ok || len(check.path) == 0 {
		return false
	}
	keys := check.path[len(check.path)-1].Key
	if keys == nil {
		return false
	}
	for name := range obj {
		if !slices.ContainsFunc(*keys, func(f value.Field) bool { return f.Name == name }) {
			return true
		}
	}
	return false
}

type declaredDeletionLookup struct {
	// Optional private copy of a review path. Replace list keys with
	// their live offsets without disclosing any key values.
	location fieldpath.Path
	merger   *intentDeclaredMerger
	// Logical paths include private key values only in memory, never diagnostics.
	lists map[string]map[string]intentDeclaredMember
}

func (l *declaredDeletionLookup) indexList(current any, atom schema.Atom, opaque bool, keys []string, path fieldpath.Path) (map[string]intentDeclaredMember, error) {
	key, err := fieldCacheKey(path)
	if err != nil {
		return nil, err
	}
	if index, ok := l.lists[key]; ok {
		return index, nil
	}
	members, err := l.merger.listMembers(intentDeclaredValue{value: current, present: true}, atom, opaque, keys, path)
	if err != nil {
		return nil, err
	}
	index := indexDeclaredMembers(members)
	if l.lists == nil {
		l.lists = make(map[string]map[string]intentDeclaredMember)
	}
	l.lists[key] = index
	return index, nil
}

func (l *declaredDeletionLookup) find(root any, rootType intentDeclaredType, path fieldpath.Path) (intentDeclaredValue, intentDeclaredType, error) {
	current, typ := root, rootType
	for i, element := range path {
		atom, opaque, err := l.merger.resolve(typ, path[:i])
		if err != nil {
			return intentDeclaredValue{}, typ, err
		}
		if current == nil && (element.FieldName != nil || element.Index != nil || element.Key != nil || element.Value != nil) {
			return intentDeclaredValue{}, typ, nil
		}
		switch {
		case element.FieldName != nil:
			object, ok := current.(map[string]any)
			if !ok {
				return intentDeclaredValue{}, typ, fmt.Errorf("accepted deletion path has an invalid object shape at %s", safeDeclaredPath(path[:i]))
			}
			key := *element.FieldName
			typ, err = declaredMapChildType(atom, opaque, key)
			if err != nil {
				return intentDeclaredValue{}, typ, err
			}
			var exists bool
			current, exists = object[key]
			if !exists {
				return intentDeclaredValue{}, typ, nil
			}
		case element.Index != nil:
			items, ok := current.([]any)
			if !ok || *element.Index < 0 || (!opaque && (atom.List == nil || atom.List.ElementRelationship == schema.Associative)) {
				return intentDeclaredValue{}, typ, fmt.Errorf("invalid positional deletion path at %s", safeDeclaredPath(path[:i]))
			}
			if *element.Index >= len(items) {
				return intentDeclaredValue{}, typ, nil
			}
			current = items[*element.Index]
			typ = declaredListChildType(atom, opaque)
		case element.Key != nil || element.Value != nil:
			if _, ok := current.([]any); !ok {
				return intentDeclaredValue{}, typ, fmt.Errorf("accepted deletion path has an invalid list shape at %s", safeDeclaredPath(path[:i]))
			}
			var keys []string
			if opaque {
				if element.Key == nil {
					return intentDeclaredValue{}, typ, fmt.Errorf("unsupported opaque deletion membership at %s", safeDeclaredPath(path[:i]))
				}
				keys = identityFieldNames(*element.Key)
			} else if atom.List != nil && atom.List.ElementRelationship == schema.Associative {
				keys = atom.List.Keys
			} else {
				return intentDeclaredValue{}, typ, fmt.Errorf("accepted deletion path no longer has associative topology at %s", safeDeclaredPath(path[:i]))
			}
			index, err := l.indexList(current, atom, opaque, keys, path[:i])
			if err != nil {
				return intentDeclaredValue{}, typ, err
			}
			id, err := fieldpath.SerializePathElement(element)
			if err != nil {
				return intentDeclaredValue{}, typ, err
			}
			member, exists := index[id]
			if !exists {
				return intentDeclaredValue{}, typ, nil
			}
			if l.location != nil {
				l.location[i] = fieldpath.PathElement{Index: &member.position}
			}
			current = member.value
			typ = declaredListChildType(atom, opaque)
		default:
			return intentDeclaredValue{}, typ, fmt.Errorf("unsupported deletion path at %s", safeDeclaredPath(path[:i]))
		}
	}
	return intentDeclaredValue{value: current, present: true}, typ, nil
}

func declaredMapChildType(atom schema.Atom, opaque bool, key string) (intentDeclaredType, error) {
	if opaque {
		return intentDeclaredType{ref: opaqueDeclaredRef(), opaque: true}, nil
	}
	if atom.Map == nil {
		return intentDeclaredType{}, fmt.Errorf("deletion path requires an object schema")
	}
	if field, found := atom.Map.FindField(key); found {
		return intentDeclaredType{ref: field.Type, defaultValue: field.Default}, nil
	}
	return intentDeclaredType{ref: atom.Map.ElementType}, nil
}

// PlanLegacyResourceIntentDeletions applies removals identified by SMD and
// checks withdrawals from modified units that still have atomic topology.
// It never derives name-level deletion authority inside a legacy atomic array.
// Canonical native/default representations are compared semantically, while
// genuine external edits and external Apply protection block the transaction.
func PlanLegacyResourceIntentDeletions(converter managedfields.TypeConverter, before, live, desired *unstructured.Unstructured, protected *fieldpath.Set) (*DeclaredIntentMergeResult, error) {
	return planLegacyResourceIntentDeletions(converter, before, live, desired, protected, declaredUpdate)
}

// V1 owned a whole opaque list. Every old item must still be intact and
// in its original relative order. An inserted item is safe only if it is
// explicitly carried over unchanged. Apply the same proof to nested lists.
func intactLegacyList(before, live, desired any) bool {
	old, ok := before.([]any)
	current, isList := live.([]any)
	next, _ := desired.([]any)
	if !ok || !isList || len(old) == 0 || len(old) > len(current) {
		return false
	}
	previous, oldOK := uniqueMembers(old)
	_, liveOK := uniqueMembers(current)
	target, nextOK := uniqueMembers(next)
	if !oldOK || !liveOK || !nextOK {
		return false
	}
	seen := 0
	for _, raw := range current {
		item, ok := raw.(map[string]any)
		if !ok {
			return false
		}
		name, ok := item["name"].(string)
		if !ok {
			return false
		}
		var kept map[string]any
		if j, present := target[name]; present {
			kept, ok = next[j].(map[string]any)
			if !ok {
				return false
			}
		}
		i, known := previous[name]
		if !known {
			if !reflect.DeepEqual(item, kept) {
				return false
			}
			continue
		}
		if i != seen {
			return false
		}
		seen++
		b, ok := old[i].(map[string]any)
		if !ok {
			return false
		}
		for k, v := range b {
			got, present := item[k]
			if !present || (!reflect.DeepEqual(got, v) && (kept == nil || !intactLegacyList(v, got, kept[k]))) {
				return false
			}
		}
		if kept != nil {
			continue
		}
		// Only empty supplements can be carried when retiring a member.
		for k, v := range item {
			if _, owned := b[k]; owned {
				continue
			}
			if extra, ok := v.(map[string]any); !ok || len(extra) > 0 {
				return false
			}
		}
	}
	return seen == len(old)
}

func legacyCollectionWithdrawal(before, live, wanted any) bool {
	old, _ := before.([]any)
	current, _ := live.([]any)
	next, _ := wanted.([]any)
	for _, item := range old {
		b, _ := item.(map[string]any)
		find := func(items []any) map[string]any {
			for _, v := range items {
				m, _ := v.(map[string]any)
				if m["name"] == b["name"] {
					return m
				}
			}
			return nil
		}
		l, d := find(current), find(next)
		if l == nil || d == nil {
			continue
		}
		for key, v := range b {
			prior, wasList := v.([]any)
			actual, _ := l[key].([]any)
			requested, _ := d[key].([]any)
			if !wasList || len(prior) == 0 || len(actual) == 0 {
				continue
			}
			if len(requested) == 0 {
				return true
			}
			existing, _ := uniqueMembers(actual)
			kept, _ := uniqueMembers(requested)
			names, _ := uniqueMembers(prior)
			for name := range names {
				_, present := existing[name]
				if _, keep := kept[name]; present && !keep {
					return true
				}
			}
		}
	}
	return false
}

func planLegacyResourceIntentDeletions(converter managedfields.TypeConverter, before, live, desired *unstructured.Unstructured, protected *fieldpath.Set, mode declaredMergeMode) (*DeclaredIntentMergeResult, error) {
	if converter == nil || live == nil || desired == nil {
		return nil, fmt.Errorf("legacy deletion planning requires schema and resource inputs")
	}
	if before == nil {
		return &DeclaredIntentMergeResult{Object: live.DeepCopy()}, nil
	}
	for _, object := range []*unstructured.Unstructured{before, desired} {
		if !sameDeclaredObject(object, live) {
			return nil, fmt.Errorf("legacy deletion planning requires matching resource identities")
		}
	}
	historical, err := parseScopedIntent(converter, before)
	if err != nil {
		return nil, fmt.Errorf("previous resource schema validation failed during legacy deletion planning")
	}
	observed := historical
	if live != before {
		observed, err = parseScopedIntent(converter, live)
		if err != nil {
			return nil, fmt.Errorf("live resource schema validation failed during legacy deletion planning")
		}
	}
	requested, err := parseScopedIntent(converter, desired)
	if err != nil {
		return nil, fmt.Errorf("desired resource schema validation failed during legacy deletion planning")
	}
	change, err := historical.typed.Compare(requested.typed)
	if err != nil {
		return nil, fmt.Errorf("cannot compare legacy deletion intent")
	}
	drift, err := historical.typed.Compare(observed.typed)
	if err != nil {
		return nil, fmt.Errorf("cannot compare legacy live resource")
	}
	merger := historical.merger()
	merger.mode, merger.protected, merger.retained = mode, protected, map[string]struct{}{}
	beforeLookup := declaredDeletionLookup{merger: &merger}
	liveLookup := declaredDeletionLookup{merger: &merger}
	root := intentDeclaredType{ref: merger.root}
	type removedTarget struct {
		path         fieldpath.Path
		before, live intentDeclaredValue
		typ          intentDeclaredType
	}
	lookup := func(path fieldpath.Path) (removedTarget, error) {
		previous, typ, err := beforeLookup.find(historical.scope.Object, root, path)
		if err != nil {
			return removedTarget{}, err
		}
		actual, _, err := liveLookup.find(observed.scope.Object, root, path)
		return removedTarget{path: path, before: previous, live: actual, typ: typ}, err
	}
	var targets []removedTarget
	if err := walkIntentPaths(change.Removed, func(path fieldpath.Path) error {
		target, err := lookup(append(fieldpath.Path{}, path...))
		if err == nil {
			targets = append(targets, target)
		}
		return err
	}); err != nil {
		return nil, err
	}
	externalChanges := drift.Added.Union(drift.Modified).Union(drift.Removed)
	remove := fieldpath.NewSet()
	containers := fieldpath.NewSet()
	containerLists := fieldpath.NewSet()
	for _, target := range targets {
		if !merger.isNativeContainer(target.path) {
			continue
		}
		if remaining := merger.withdrawContainer(target.before, target.live, target.typ, target.path); !remaining.present && target.live.present {
			remove.Insert(target.path)
		}
		containers.Insert(target.path)
		containerLists.Insert(target.path[:len(target.path)-1])
	}
	// The member decision already accounts for every child, including native
	// defaults which may be absent from a v1 receipt. SMD may also report
	// removal of the list itself. Removing its marker would drop injected
	// siblings when the final declared init container is withdrawn.
	targets = slices.DeleteFunc(targets, func(target removedTarget) bool {
		return containerLists.Has(target.path) || declaredProtectedAncestor(containers, target.path)
	})
	conflicts := func(t removedTarget) bool {
		return merger.deletionProtected(t.path) || intentPathsOverlap(externalChanges, t.path) &&
			!merger.equivalent(t.before.value, t.live.value, t.typ, t.path)
	}
	// Use the ordinary planner for proven whole-list edits, retaining even
	// empty supplemental objects. Verify their omissions against the API reply.
	type listEdit struct {
		path  fieldpath.Path
		value intentDeclaredValue
	}
	var edits []listEdit
	editList := func(t removedTarget, wanted intentDeclaredValue) (bool, error) {
		if len(t.path) == 0 || t.path[len(t.path)-1].FieldName == nil || merger.deletionProtected(t.path) || !intactLegacyList(t.before.value, t.live.value, wanted.value) {
			return false, nil
		}
		if _, named, err := declaredListKeys(schema.Atom{}, true, t.path, t.before, t.live, wanted); err != nil || !named {
			return false, err
		}
		val, err := merger.merge(t.before, t.live, wanted, wanted, t.typ, t.path, false)
		if err != nil {
			return false, err
		}
		edits = append(edits, listEdit{append(fieldpath.Path{}, t.path...), val})
		return true, nil
	}
	// A conflict on a keyed member also blocks removal of its children.
	blockedItems := fieldpath.NewSet()
	for _, t := range targets {
		if t.live.present && len(t.path) > 0 && t.path[len(t.path)-1].Key != nil && conflicts(t) {
			blockedItems.Insert(t.path)
		}
	}
	for _, target := range targets {
		path := target.path
		atom, opaque, err := merger.resolve(target.typ, path)
		if err != nil {
			return nil, err
		}
		if opaque && !intentPathsOverlap(blockedItems, path) && !reflect.DeepEqual(target.before.value, target.live.value) {
			handled, editErr := editList(target, intentDeclaredValue{})
			if editErr != nil {
				return nil, editErr
			}
			if handled {
				continue
			}
		}
		field := len(path) > 0 && path[len(path)-1].FieldName != nil
		previousMap, wasMap := target.before.value.(map[string]any)
		mapField := field && wasMap && granularMap(atom, opaque)
		if !target.live.present || (!intentPathsOverlap(blockedItems, path) && !conflicts(target)) {
			if target.live.present {
				remove.Insert(path)
			}
			// Nonempty granular parents are checked through their children.
			previousList, _ := target.before.value.([]any)
			listField := field && !opaque && atom.List != nil && atom.List.ElementRelationship == schema.Associative
			if !(mapField && len(previousMap) > 0 || listField && len(previousList) > 0) {
				merger.checkDeletion(path)
			}
			continue
		}
		// An external child can keep a granular map alive, but cannot
		// release a protected field or a keyed member.
		if _, liveMap := target.live.value.(map[string]any); liveMap && mapField && !declaredProtectedAncestor(protected, path) {
			merger.retain(path)
			continue
		}
		reason := changedLegacy
		if merger.deletionProtected(path) {
			reason = "field is protected by another Apply manager"
		}
		merger.blockDeletion(path, reason)
	}
	// V1 recorded changes inside an atomic value as a modification of the
	// whole unit. Only borrow child withdrawal checks if V2 still treats it
	// as atomic. In particular, never infer old ownership of named CR items.
	replace := fieldpath.NewSet()
	desiredLookup := declaredDeletionLookup{merger: &merger}
	if err := walkIntentPaths(change.Modified, func(path fieldpath.Path) error {
		wanted, typ, err := desiredLookup.find(requested.scope.Object, root, path)
		if err != nil {
			return err
		}
		atom, opaque, err := merger.resolve(typ, path)
		if err != nil {
			return err
		}
		switch wanted.value.(type) {
		case map[string]any:
			if opaque || atom.Map == nil || atom.Map.ElementRelationship != schema.Atomic {
				return nil
			}
		case []any:
			if !opaque && (atom.List == nil || atom.List.ElementRelationship == schema.Associative) {
				return nil
			}
		default:
			return nil
		}
		target, err := lookup(path)
		if err != nil {
			return err
		}
		if opaque {
			if _, named, err := declaredListKeys(atom, true, path, target.live, wanted); err != nil {
				return err
			} else if named {
				edited, editErr := editList(target, wanted)
				if editErr != nil || edited {
					return editErr
				}
				// A plain overlay would leave withdrawn child lists in place while
				// other fields (for example a referenced volume) are deleted.
				if legacyCollectionWithdrawal(target.before.value, target.live.value, wanted.value) {
					merger.blockDeletion(path, "legacy list changed before a collection withdrawal")
				}
				return nil
			}
			// Ambiguous v1 names grant no authority over individual items.
			if _, named, err := declaredListKeys(atom, true, path, target.before); named || err != nil {
				return nil
			}
		}
		start := len(merger.atomicReleases)
		merged, err := merger.mergeAtomic(target.before, target.live, wanted, typ, path)
		if len(merger.atomicReleases) > start && !reflect.DeepEqual(merged, target.live) {
			replace.Insert(path)
		}
		return err
	}); err != nil {
		return nil, err
	}
	resultTyped := observed.typed.RemoveItems(remove)
	if !replace.Empty() {
		resultTyped, err = resultTyped.Merge(requested.typed.ExtractItems(replace, typed.WithAppendKeyFields()))
		if err != nil {
			return nil, fmt.Errorf("cannot apply legacy atomic withdrawal")
		}
	}
	object, err := converter.TypedToObject(resultTyped)
	if err != nil {
		return nil, fmt.Errorf("cannot decode legacy deletion result")
	}
	result, ok := object.(*unstructured.Unstructured)
	if !ok {
		return nil, fmt.Errorf("schema converter returned unsupported legacy deletion result")
	}
	result = result.DeepCopy()
	updated := declaredDeletionLookup{merger: &merger}
	for _, edit := range edits {
		parent, _, err := updated.find(result.Object, root, edit.path[:len(edit.path)-1])
		if err != nil {
			return nil, err
		}
		m, ok := parent.value.(map[string]any)
		if !ok {
			if !edit.value.present {
				continue
			}
			return nil, fmt.Errorf("cannot retain legacy member at %s", safeDeclaredPath(edit.path))
		}
		field := *edit.path[len(edit.path)-1].FieldName
		if edit.value.present {
			m[field] = edit.value.value
		} else {
			delete(m, field)
		}
	}
	restoreIntentSystemFields(result, live)
	preserved := sortedFieldNames(merger.retained)
	return &DeclaredIntentMergeResult{Object: result, PreservedExternal: preserved, BlockedDeletions: merger.blocked, DeletionChecks: compactDeclaredDeletionChecks(merger.checks), atomicReleases: merger.atomicReleases}, nil
}
