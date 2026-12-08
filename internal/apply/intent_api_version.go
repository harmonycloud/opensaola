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
	"maps"
	"slices"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

func sameIntentResource(from, to schema.GroupVersionKind) bool {
	return from == to || from.Group != "" && from.Version != "" && to.Version != "" && from.Kind != "" && from.GroupKind() == to.GroupKind()
}

// Resolve the served target. The old endpoint may have been removed entirely.
func (w *ManagedResourceWriter) versionCRD(ctx context.Context, from schema.GroupVersionKind, live *unstructured.Unstructured) (*ext.CustomResourceDefinition, error) {
	to := live.GroupVersionKind()
	if !sameIntentResource(from, to) || live.GetUID() == "" {
		return nil, managedWriteBlocked("resource identity changed")
	}
	mapping, err := w.Client.RESTMapper().RESTMapping(to.GroupKind(), to.Version)
	if err != nil {
		return nil, err
	}
	crd := new(ext.CustomResourceDefinition)
	if err := w.Reader.Get(ctx, client.ObjectKey{Name: mapping.Resource.GroupResource().String()}, crd); err != nil {
		return nil, fmt.Errorf("resolve CRD for %s: %w", to, err)
	}
	names := crd.Status.AcceptedNames
	if crd.DeletionTimestamp != nil || mapping.GroupVersionKind != to || mapping.Resource.Group != to.Group || crd.Spec.Group != to.Group ||
		names.Kind != to.Kind || names.Plural != mapping.Resource.Resource ||
		(crd.Spec.Scope == ext.NamespaceScoped) != (live.GetNamespace() != "") ||
		(mapping.Scope.Name() == meta.RESTScopeNameNamespace) != (live.GetNamespace() != "") ||
		!slices.ContainsFunc(crd.Spec.Versions, func(v ext.CustomResourceDefinitionVersion) bool { return v.Name == to.Version && v.Served }) {
		return nil, managedWriteBlocked("CRD resource, scope or served version does not match %s", to)
	}
	if slices.ContainsFunc(crd.Spec.Versions, func(v ext.CustomResourceDefinitionVersion) bool { return v.Name == from.Version && v.Served }) {
		previous, err := w.Client.RESTMapper().RESTMapping(from.GroupKind(), from.Version)
		if err != nil {
			return nil, err
		}
		if previous.GroupVersionKind != from || previous.Resource.GroupResource() != mapping.Resource.GroupResource() || previous.Scope.Name() != mapping.Scope.Name() {
			return nil, managedWriteBlocked("API versions map to different resources or scopes")
		}
	}
	return crd, nil
}

// None conversion preserves field names and values. OpenAPI alone cannot prove what a conversion webhook does.
func verifyVersionConversion(crd *ext.CustomResourceDefinition, path string) error {
	if crd.Spec.Conversion != nil && crd.Spec.Conversion.Strategy != ext.NoneConverter {
		return managedWriteBlocked("cannot verify field values or deletion paths at %s across %s conversion", path, crd.Spec.Conversion.Strategy)
	}
	return nil
}

func (r *resourceIntent) schemaForAPI(version string) string {
	if r == nil {
		return ""
	}
	if r.Desired.GetAPIVersion() != version {
		return r.PreviousSchemas[version]
	}
	if r.Version == 1 {
		return DeclaredResourceIntentSchemaHash(r.SchemaHash)
	}
	return r.SchemaHash
}

func (w *ManagedResourceWriter) verifyVersionFields(ctx context.Context, owner client.Object, c managedfields.TypeConverter, record *resourceIntent, live, desired *unstructured.Unstructured) error {
	from, to := record.Desired.GroupVersionKind(), live.GroupVersionKind()
	crd, err := w.versionCRD(ctx, from, live)
	if err != nil {
		return err
	}
	now, ok := c.(*resolvedIntentModel)
	if !ok || now.gvk != to {
		return managedWriteBlocked("missing discovery field topology for %s", to)
	}
	if record.Effective != nil && (record.Effective.GroupVersionKind() != from || client.ObjectKeyFromObject(record.Effective) != client.ObjectKeyFromObject(record.Desired)) {
		return managedWriteBlocked("effective declaration target differs from its history")
	}
	old, err := w.historicalModel(ctx, w.archiveNamespace(owner), record, crd)
	if err != nil {
		return err
	}
	if err := compareIntentTopology(old, now, record, live, desired); err != nil {
		return err
	}
	if crd.Spec.Conversion == nil || crd.Spec.Conversion.Strategy == ext.NoneConverter {
		return nil
	}
	return verifyVersionConversion(crd, unverifiedFieldPath(record.Desired, live))
}

func unverifiedFieldPath(declared, live *unstructured.Unstructured) string {
	fields, observed := declared.Object, live.Object
	var path fieldpath.Path
	if spec, ok := fields["spec"].(map[string]any); ok {
		fields = spec
		observed, _ = live.Object["spec"].(map[string]any)
		path = fieldpath.MakePathOrDie("spec")
	}
	var first string
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if len(path) == 0 && (key == "apiVersion" || key == "kind" || key == "metadata") {
			continue
		}
		p := safeDeclaredPath(appendDeclaredPath(path, fieldpath.PathElement{FieldName: &key}))
		if _, present := observed[key]; !present {
			return p
		}
		if first == "" {
			first = p
		}
	}
	if first == "" {
		return safeDeclaredPath(path)
	}
	return first
}

func (w *ManagedResourceWriter) historyForVersion(ctx context.Context, owner client.Object, c managedfields.TypeConverter, hash string, record *resourceIntent, live, desired *unstructured.Unstructured) (*resourceIntent, error) {
	if record == nil || record.Desired.GroupVersionKind() == live.GroupVersionKind() {
		return record, nil
	}
	from, to := record.Desired.GroupVersionKind(), live.GroupVersionKind()
	if err := w.verifyVersionFields(ctx, owner, c, record, live, desired); err != nil {
		return nil, fmt.Errorf("field history %s -> %s: %w", from.GroupVersion(), to.GroupVersion(), err)
	}
	projected := *record
	projected.Desired = record.Desired.DeepCopy()
	projected.Desired.SetGroupVersionKind(to)
	if record.Effective != nil {
		projected.Effective = record.Effective.DeepCopy()
		projected.Effective.SetGroupVersionKind(to)
	}
	projected.PreviousSchemas = maps.Clone(record.PreviousSchemas)
	if projected.PreviousSchemas == nil {
		projected.PreviousSchemas = make(map[string]string)
	}
	projected.PreviousSchemas[from.GroupVersion().String()] = record.schemaForAPI(from.GroupVersion().String())
	delete(projected.PreviousSchemas, to.GroupVersion().String())
	projected.SchemaHash = hash
	if record.Version != 1 {
		projected.SchemaHash = DeclaredResourceIntentSchemaHash(hash)
	}
	projected.versionSource = record
	return &projected, nil
}

func (w *ManagedResourceWriter) verifyForeignVersion(ctx context.Context, owner client.Object, live *unstructured.Unstructured, record *resourceIntent, version string, converter managedfields.TypeConverter, fields *fieldpath.Set) error {
	from := schema.FromAPIVersionAndKind(version, live.GetKind())
	crd, err := w.versionCRD(ctx, from, live)
	if err != nil {
		return fmt.Errorf("external Apply fields %s -> %s: %w", version, live.GetAPIVersion(), err)
	}
	if err := verifyVersionConversion(crd, "managedFields"); err != nil {
		return err
	}
	now, ok := converter.(*resolvedIntentModel)
	if !ok {
		return managedWriteBlocked("missing discovery for external Apply fields in %s", version)
	}
	source := intentObject(live)
	source.SetGroupVersionKind(from)
	hash := record.schemaForAPI(version)
	var old *resolvedIntentModel
	if hash != "" {
		old, err = w.historicalModel(ctx, w.archiveNamespace(owner), &resourceIntent{Version: currentResourceIntentVersion, Desired: source, SchemaHash: hash}, crd)
	} else {
		var c managedfields.TypeConverter
		c, _, err = w.IntentSchemas.Resolve(ctx, from)
		old, _ = c.(*resolvedIntentModel)
	}
	if err != nil {
		return fmt.Errorf("external Apply fields in %s: %w", version, err)
	}
	if old == nil {
		return managedWriteBlocked("no field topology for external Apply fields in %s", version)
	}
	left, right := topologyRoot(old), topologyRoot(now)
	fields.Iterate(func(path fieldpath.Path) {
		if err == nil {
			err = compareTopologyPath(left, right, path)
		}
	})
	if err != nil {
		return fmt.Errorf("external Apply fields %s -> %s: %w", version, live.GetAPIVersion(), err)
	}
	return nil
}

// VerifyVersionedSpecs checks old pause or patch data against this target's own history.
// Snapshot callers have additionally checked the UID in the immutable pause Secret.
func (w *ManagedResourceWriter) VerifyVersionedSpecs(ctx context.Context, owner *v1.Middleware, live *unstructured.Unstructured, from schema.GroupVersionKind, sourceHash string, base, changed map[string]any) (err error) {
	to := live.GroupVersionKind()
	if from == to {
		return nil
	}
	defer func() {
		if err != nil {
			err = fmt.Errorf("paused fields %s -> %s: %w", from.GroupVersion(), to.GroupVersion(), err)
		}
	}()
	if err := verifyManagedIdentity(owner, live); err != nil {
		return err
	}
	if sourceHash == "" {
		record, _, err := w.loadResourceIntent(ctx, owner, live, "")
		if err != nil {
			return err
		}
		sourceHash = record.schemaForAPI(from.GroupVersion().String())
		if sourceHash == "" {
			return managedWriteBlocked("no field history for this UID at %s", from.GroupVersion())
		}
	}
	if w.IntentSchemas == nil {
		return managedWriteBlocked("no discovery field topology for %s", to)
	}
	c, _, err := w.IntentSchemas.Resolve(ctx, to)
	if err != nil {
		return err
	}
	before := &unstructured.Unstructured{Object: map[string]any{"spec": base}}
	before.SetGroupVersionKind(from)
	before.SetName(live.GetName())
	before.SetNamespace(live.GetNamespace())
	after := before.DeepCopy()
	after.Object["spec"] = changed
	record := &resourceIntent{Version: currentResourceIntentVersion, SchemaHash: sourceHash, Desired: before, Effective: after}
	return w.verifyVersionFields(ctx, owner, c, record, live, after)
}
