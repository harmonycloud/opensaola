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
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
	"sigs.k8s.io/structured-merge-diff/v6/schema"
)

// A confirmed history with a new schema is rebased by the caller. Only a
// pending deletion, or an API-version transition, still needs the old topology
// to be proven before its deletion obligations can be recovered.
func (w *ManagedResourceWriter) verifyIntentSchema(ctx context.Context, owner client.Object, c managedfields.TypeConverter, hash string, record *resourceIntent, live, desired *unstructured.Unstructured) error {
	if record == nil || record.matchesSchema(hash) {
		return nil
	}
	if record.Desired.GroupVersionKind() == live.GroupVersionKind() && !intentHasPendingDeletion(record) {
		return nil
	}
	now, ok := c.(*resolvedIntentModel)
	if !ok {
		return managedWriteBlocked("missing discovery field topology for %s (%s)", live.GroupVersionKind(), record.SchemaHash)
	}
	old, err := w.historicalModel(ctx, w.archiveNamespace(owner), record, nil)
	if err != nil {
		return err
	}
	return compareIntentTopology(old, now, record, live, desired)
}

// A schema rebase must preserve the old declaration whenever no deletion is
// waiting for confirmation. Pending withdrawals keep the old topology fence so
// a retry cannot silently reinterpret a partially completed removal.
func intentHasPendingDeletion(record *resourceIntent) bool {
	if record == nil {
		return false
	}
	if record.pendingDeletion {
		return true
	}
	return record.Attempt != nil && (len(record.Attempt.Deletions) > 0 || len(record.Attempt.NamedEmptyLists) > 0 || record.Attempt.AtomicReleaseOperation != "")
}

// Schema rebases may write new granular fields immediately. Replacing an
// existing atomic value would also replace fields whose ownership cannot be
// reconstructed from the old schema, so require an explicit migration when
// the live atomic value differs from the new declaration.
func validateSchemaRebasePlan(converter managedfields.TypeConverter, plan *DeclaredIntentMergeResult, live *unstructured.Unstructured) error {
	if plan == nil || live == nil || len(plan.assertions) == 0 {
		return nil
	}
	if plan.Validate(converter, live) == nil {
		return nil
	}
	parsed, err := parseScopedIntent(converter, live)
	if err != nil {
		return err
	}
	merger := parsed.merger()
	root := intentDeclaredType{ref: merger.root}
	lookup := declaredDeletionLookup{merger: &merger}
	for _, assertion := range plan.assertions {
		atom, opaque, err := merger.resolve(assertion.typ, assertion.path)
		if err != nil {
			return err
		}
		atomic := !opaque && (atom.Map != nil && atom.Map.ElementRelationship == schema.Atomic || atom.List != nil && atom.List.ElementRelationship == schema.Atomic)
		if !atomic {
			continue
		}
		observed, _, err := lookup.find(parsed.scope.Object, root, assertion.path)
		if err != nil {
			return err
		}
		if observed.present && !declaredEqual(assertion.wanted, observed.value, assertion.typ.ref) {
			return managedWriteBlocked("schema rebase requires explicit migration at %s: atomic field would be replaced", safeDeclaredPath(assertion.path))
		}
	}
	return nil
}

func compareIntentTopology(old, now *resolvedIntentModel, record *resourceIntent, live, desired *unstructured.Unstructured) error {
	oldRoot, newRoot := topologyRoot(old), topologyRoot(now)
	for _, obj := range []*unstructured.Unstructured{record.Desired, record.Effective} {
		if obj != nil {
			if err := compareUsedTopology(oldRoot, newRoot, nil, intentMergeScope(obj).Object, nil); err != nil {
				return err
			}
		}
	}
	if record.Attempt != nil {
		paths := slices.Clone(record.Attempt.NamedEmptyLists)
		for _, check := range record.Attempt.Deletions {
			paths = append(paths, check.Segments)
		}
		for _, segments := range paths {
			path, err := decodeFieldSegments(segments)
			if err != nil {
				return err
			}
			if err := compareTopologyPath(oldRoot, newRoot, path); err != nil {
				return err
			}
		}
	}
	// A newly declared path can already contain independent live data, for
	// example inside a previously untyped subtree. Check such ancestors too.
	scoped := intentMergeScope(intentObject(live))
	lookup := &declaredDeletionLookup{merger: newRoot.merger}
	observe := func(path fieldpath.Path) (intentDeclaredValue, error) {
		v, _, err := lookup.find(scoped.Object, newRoot.typ, path)
		return v, err
	}
	return compareUsedTopology(oldRoot, newRoot, nil, intentMergeScope(intentObject(desired)).Object, observe)
}

func compareTopologyPath(left, right topologyNode, path fieldpath.Path) error {
	for i, element := range path {
		if err := compareTopologyNode(left, right, path[:i]); err != nil {
			return err
		}
		if element.Key != nil && !left.opaque {
			keys := identityFieldNames(*element.Key)
			if left.atom.List == nil || !sameIdentityKeys(keys, left.atom.List.Keys) {
				return managedWriteBlocked("recorded list keys do not match field topology at %s", safeDeclaredPath(path[:i]))
			}
		}
		left, right = left.child(element), right.child(element)
	}
	return compareTopologyNode(left, right, path)
}

type topologyNode struct {
	merger *intentDeclaredMerger
	typ    intentDeclaredType
	atom   schema.Atom
	opaque bool
	union  *schema.Union
}

func topologyRoot(m *resolvedIntentModel) topologyNode {
	return resolveTopologyNode(&intentDeclaredMerger{topology: m.topology}, intentDeclaredType{ref: schema.TypeRef{NamedType: &m.root}})
}

func resolveTopologyNode(m *intentDeclaredMerger, t intentDeclaredType) topologyNode {
	atom, opaque, _ := m.resolve(t, nil)
	return topologyNode{merger: m, typ: t, atom: atom, opaque: opaque}
}

func (n topologyNode) child(pe fieldpath.PathElement) topologyNode {
	t, _ := declaredChildType(n.atom, n.opaque, pe)
	child := resolveTopologyNode(n.merger, t)
	if pe.FieldName != nil && n.atom.Map != nil {
		for i := range n.atom.Map.Unions {
			u := &n.atom.Map.Unions[i]
			if u.Discriminator != nil && *u.Discriminator == *pe.FieldName || slices.ContainsFunc(u.Fields, func(f schema.UnionField) bool { return f.FieldName == *pe.FieldName }) {
				child.union = u
				break
			}
		}
	}
	return child
}

// OpenAPI defaults can round-trip through JSON and YAML with different Go
// numeric types. Compare their API representation.
func sameTopologyDefault(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return bytes.Equal(left, right)
}

func compareTopologyNode(a, b topologyNode, path fieldpath.Path) error {
	block := func(why string) error {
		return managedWriteBlocked("incompatible field topology at %s: %s", safeDeclaredPath(path), why)
	}
	if a.atom == (schema.Atom{}) || b.atom == (schema.Atom{}) {
		return block("recorded field is absent from a schema")
	}
	if !reflect.DeepEqual(a.union, b.union) {
		return block("field union changed")
	}
	if a.opaque != b.opaque {
		return block("untyped field merge semantics changed")
	}
	if !reflect.DeepEqual(a.atom.Scalar, b.atom.Scalar) || (a.atom.Map == nil) != (b.atom.Map == nil) || (a.atom.List == nil) != (b.atom.List == nil) {
		return block("field type changed")
	}
	quantity := func(n topologyNode) bool {
		return n.typ.ref.NamedType != nil && *n.typ.ref.NamedType == "io.k8s.apimachinery.pkg.api.resource.Quantity"
	}
	if quantity(a) != quantity(b) || !sameTopologyDefault(a.typ.defaultValue, b.typ.defaultValue) {
		return block("field equality or default changed")
	}
	if a.atom.Map != nil && (a.atom.Map.ElementRelationship == schema.Atomic) != (b.atom.Map.ElementRelationship == schema.Atomic) {
		return block("object changed between atomic and granular")
	}
	if a.atom.List != nil {
		left, right := a.atom.List, b.atom.List
		if left.ElementRelationship != right.ElementRelationship {
			return block(fmt.Sprintf("list relationship changed from %s to %s", left.ElementRelationship, right.ElementRelationship))
		}
		if !sameIdentityKeys(left.Keys, right.Keys) {
			return block(fmt.Sprintf("list identity keys changed from %v to %v", left.Keys, right.Keys))
		}
		for _, key := range left.Keys {
			pe := fieldpath.PathElement{FieldName: &key}
			oldKey, newKey := a.child(fieldpath.PathElement{}).child(pe), b.child(fieldpath.PathElement{}).child(pe)
			if !reflect.DeepEqual(oldKey.atom.Scalar, newKey.atom.Scalar) || !sameTopologyDefault(oldKey.typ.defaultValue, newKey.typ.defaultValue) {
				return block("list identity key type or default changed")
			}
		}
	}
	return nil
}

// List-map identities are sets of key fields; the merger sorts the tuple.
func sameIdentityKeys(a, b []string) bool {
	if slices.Equal(a, b) {
		return true
	}
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// History has already been checked strictly. A positive scalar write or a
// granular overlay on a previously unclaimed map cannot withdraw its siblings.
func safeNewDeclaration(node topologyNode, wanted, live any) bool {
	if node.union != nil {
		return false
	}
	switch actual := live.(type) {
	case map[string]any:
		_, isMap := wanted.(map[string]any)
		return isMap && (len(actual) == 0 || node.atom.Map != nil && node.atom.Map.ElementRelationship != schema.Atomic)
	case []any:
		_, isList := wanted.([]any)
		return isList && len(actual) == 0
	default:
		switch wanted.(type) {
		case map[string]any, []any:
			return false
		}
		return node.atom.Scalar != nil || wanted == nil
	}
}

func compareUsedTopology(a, b topologyNode, path fieldpath.Path, v any, observe func(fieldpath.Path) (intentDeclaredValue, error)) error {
	var live intentDeclaredValue
	if observe != nil {
		var err error
		live, err = observe(path)
		if err != nil || !live.present {
			return err
		}
		if a.atom == (schema.Atom{}) && b.atom != (schema.Atom{}) {
			return nil
		}
	}
	if err := compareTopologyNode(a, b, path); err != nil && !(live.present && safeNewDeclaration(b, v, live.value)) {
		return err
	}
	visit := func(pe fieldpath.PathElement, child any) error {
		return compareUsedTopology(a.child(pe), b.child(pe), appendDeclaredPath(path, pe), child, observe)
	}
	switch x := v.(type) {
	case map[string]any:
		for _, key := range sortedFieldNames(x) {
			pe := fieldpath.PathElement{FieldName: &key}
			if err := visit(pe, x[key]); err != nil {
				return err
			}
		}
	case []any:
		input := intentDeclaredValue{value: x, present: true}
		keys, assoc, err := declaredListKeys(b.atom, b.opaque, path, input)
		if err != nil {
			return err
		}
		if assoc {
			members, err := b.merger.listMembers(input, b.atom, b.opaque, keys, path)
			if err != nil {
				return err
			}
			for _, item := range members {
				if err := visit(item.path, item.value); err != nil {
					return err
				}
			}
		} else {
			for i, item := range x {
				pe := fieldpath.PathElement{Index: &i}
				if err := visit(pe, item); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
