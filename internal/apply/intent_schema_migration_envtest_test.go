//go:build envtest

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
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	corev1 "k8s.io/api/core/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

var redisSchemaGVK = schema.GroupVersionKind{Group: "redis.audit.invalid", Version: "v1alpha1", Kind: "RedisCluster"}

func opaqueRedisIntentCRD() *ext.CustomResourceDefinition {
	preserve := true
	return &ext.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "redisclusters." + redisSchemaGVK.Group},
		Spec: ext.CustomResourceDefinitionSpec{
			Group: redisSchemaGVK.Group, Scope: ext.NamespaceScoped,
			Names: ext.CustomResourceDefinitionNames{Plural: "redisclusters", Singular: "rediscluster", Kind: redisSchemaGVK.Kind},
			Versions: []ext.CustomResourceDefinitionVersion{{Name: redisSchemaGVK.Version, Served: true, Storage: true, Schema: &ext.CustomResourceValidation{OpenAPIV3Schema: &ext.JSONSchemaProps{Type: "object", Properties: map[string]ext.JSONSchemaProps{
				"spec": {Type: "object", XPreserveUnknownFields: &preserve},
			}}}}},
		},
	}
}

func TestSchemaMigrationOnAPIServer(t *testing.T) {
	crd := typedIntentDeletionCRD()
	redisCRD := opaqueRedisIntentCRD()
	props := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties
	preserve := true
	props["extensions"] = ext.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}
	props["settings"] = ext.JSONSchemaProps{Type: "object", AdditionalProperties: &ext.JSONSchemaPropsOrBool{Allows: true, Schema: &ext.JSONSchemaProps{Type: "string"}}}
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}, CRDs: []*ext.CustomResourceDefinition{crd, redisCRD}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{v1.AddToScheme, corev1.AddToScheme, ext.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	cli, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	resolver, err := NewIntentSchemaResolver(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "upgrade-audit-"}}
	if err := cli.Create(ctx, namespace); err != nil {
		t.Fatal(err)
	}
	hashWhen := func(gvk schema.GroupVersionKind, accept func(string) bool) string {
		t.Helper()
		var result string
		err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
			_, h, err := resolver.Resolve(ctx, gvk)
			if err != nil || !accept(h) {
				return false, nil
			}
			result = h
			return true, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	anyHash := func(s string) bool { return s != "" }
	newCR := func() *deletionAPIFixture {
		f := newDeletionAPIFixture(t, ctx, cli, resolver, typedDeletionGVK, namespace.Name)
		f.publish()
		return f
	}
	updateCRD := func(edit func(*ext.JSONSchemaProps)) {
		t.Helper()
		current := &ext.CustomResourceDefinition{}
		if err := cli.Get(ctx, client.ObjectKey{Name: crd.Name}, current); err != nil {
			t.Fatal(err)
		}
		for i := range current.Spec.Versions {
			edit(current.Spec.Versions[i].Schema.OpenAPIV3Schema)
		}
		if err := cli.Update(ctx, current); err != nil {
			t.Fatal(err)
		}
	}
	updateRedisCRD := func(edit func(*ext.JSONSchemaProps)) {
		t.Helper()
		current := &ext.CustomResourceDefinition{}
		if err := cli.Get(ctx, client.ObjectKey{Name: redisCRD.Name}, current); err != nil {
			t.Fatal(err)
		}
		for i := range current.Spec.Versions {
			edit(current.Spec.Versions[i].Schema.OpenAPIV3Schema)
		}
		if err := cli.Update(ctx, current); err != nil {
			t.Fatal(err)
		}
	}
	requireError := func(err error, contains string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), contains) {
			t.Fatalf("wanted %q, got %v", contains, err)
		}
	}
	base := hashWhen(typedDeletionGVK, anyHash)
	redisBase := hashWhen(redisSchemaGVK, anyHash)
	steady, pending, conflict, noop := newCR(), newCR(), newCR(), newCR()
	pendingDeletion := newCR()
	redis := newDeletionAPIFixture(t, ctx, cli, resolver, redisSchemaGVK, namespace.Name)
	redis.set(redis.desired, []any{map[string]any{"name": "redis", "image": "redis:old"}}, "spec", "pod")
	redis.set(redis.desired, "legacy", "spec", "legacyField")
	redis.publish()
	redisLive := redis.get()
	redis.set(redisLive, "external", "spec", "externalField")
	redis.update(redisLive)
	for _, f := range []*deletionAPIFixture{steady, conflict} {
		f.set(f.desired, map[string]any{"b": "2"}, "spec", "settings")
		f.publish()
		live := f.get()
		f.set(live, "external", "spec", "settings", "x")
		if f == conflict {
			f.set(live, "drift", "spec", "settings", "b")
		}
		f.update(live)
		unstructured.RemoveNestedField(f.desired.Object, "spec", "settings", "b")
	}
	legacy := newCR()
	installLegacySchemaRecord(t, legacy, base)
	uncommitted := newCR()
	uncommitted.set(uncommitted.desired, "delayed", "spec", "setting")
	uncommitted.writer.Client = &intentPolicyFaultClient{Client: cli, targetKind: typedDeletionGVK.Kind, beforeCommit: func(context.Context) error { return errors.New("interrupted before target patch") }}
	requireError(uncommitted.apply(), "interrupted before target patch")
	uncommitted.writer.Client = cli
	if got, _, _ := unstructured.NestedString(uncommitted.get().Object, "spec", "setting"); got != "before" {
		t.Fatal("uncommitted request reached target")
	}
	shared := newCR()
	shared.set(shared.desired, map[string]any{"b": "2"}, "spec", "settings")
	shared.publish()
	coOwner := shared.desired.DeepCopy()
	coOwner.SetOwnerReferences(nil)
	coOwner.Object["spec"] = map[string]any{"settings": map[string]any{"b": "2"}}
	if err := cli.Patch(ctx, coOwner, client.Apply, client.FieldOwner("other-owner")); err != nil {
		t.Fatal(err)
	}
	unstructured.RemoveNestedField(shared.desired.Object, "spec", "settings", "b")
	shared.set(shared.desired, "blocked", "spec", "setting")
	opaque := newCR()
	other := opaque.get()
	opaque.set(other, map[string]any{"flag": true, "options": map[string]any{"external": "keep", "ours": "before"}, "atomicOptions": map[string]any{"external": "keep", "ours": "before"}}, "spec", "extensions")
	opaque.update(other)
	pending.writer.Client = &intentPolicyFaultClient{Client: cli, targetKind: typedDeletionGVK.Kind, committed: func(context.Context, *unstructured.Unstructured) error { return errors.New("lost patch reply") }}
	pending.set(pending.desired, "committed", "spec", "setting")
	requireError(pending.apply(), "lost patch reply")
	pending.writer.Client = cli
	pendingDeletion.set(pendingDeletion.desired, map[string]any{"drop": "old", "keep": "yes"}, "spec", "extensions", "atomicOptions")
	pendingDeletion.publish()
	unstructured.RemoveNestedField(pendingDeletion.desired.Object, "spec", "extensions", "atomicOptions", "drop")
	pendingDeletion.set(pendingDeletion.desired, "pending-deletion", "spec", "setting")
	pendingDeletion.writer.Client = &intentPolicyFaultClient{Client: cli, targetKind: typedDeletionGVK.Kind, committed: func(context.Context, *unstructured.Unstructured) error { return errors.New("lost deletion reply") }}
	requireError(pendingDeletion.apply(), "lost deletion reply")
	pendingDeletion.writer.Client = cli
	pendingDeletionLive := pendingDeletion.get()
	keyed, retired := newCR(), newCR()
	keyed.set(keyed.desired, []any{map[string]any{"name": "r1", "image": "before"}}, "spec", "containers")
	keyed.publish()
	// Store the pre-upgrade OpenAPI exactly as an administrator could have
	// retained it, independently from the controller's archive.
	updateCRD(func(root *ext.JSONSchemaProps) {
		root.Properties["status"] = ext.JSONSchemaProps{Type: "object", Properties: map[string]ext.JSONSchemaProps{"detail": {Type: "string"}}}
		root.Properties["spec"].Properties["c"] = ext.JSONSchemaProps{Type: "string"}
		extensions := root.Properties["spec"].Properties["extensions"]
		textMap := props["settings"]
		atomicMap := textMap
		atomic := "atomic"
		atomicMap.XMapType = &atomic
		extensions.Properties = map[string]ext.JSONSchemaProps{"flag": {Type: "boolean"}, "options": textMap, "atomicOptions": atomicMap}
		root.Properties["spec"].Properties["extensions"] = extensions
	})
	updateRedisCRD(func(root *ext.JSONSchemaProps) {
		preserve := true
		root.Properties["spec"] = ext.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve, Properties: map[string]ext.JSONSchemaProps{
			"pod": {
				Type:  "array",
				Items: &ext.JSONSchemaPropsOrArray{Schema: &ext.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}},
			},
			"sentinel": {Type: "object", XPreserveUnknownFields: &preserve},
		}}
	})
	current := hashWhen(typedDeletionGVK, func(s string) bool { return s != base })
	redisCurrent := hashWhen(redisSchemaGVK, func(s string) bool { return s != redisBase })
	// Recreate the resolver to exercise durable proof and pending recovery after restart.
	restarted, err := NewIntentSchemaResolver(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []*deletionAPIFixture{steady, pending, conflict, noop, legacy, uncommitted, pendingDeletion, redis} {
		f.writer.IntentSchemas = restarted
	}
	for _, f := range []*deletionAPIFixture{steady, conflict} {
		f.set(f.desired, "changed", "spec", "setting")
		f.set(f.desired, "4", "spec", "c")
	}
	pendingDeletion.set(pendingDeletion.desired, "retry-after-schema-change", "spec", "setting")
	requireError(pendingDeletion.apply(), "field topology")
	pendingDeletion.assertUnchanged(pendingDeletionLive)
	unstructured.RemoveNestedField(redis.desired.Object, "spec", "legacyField")
	redis.set(redis.desired, map[string]any{"ssl": map[string]any{"enable": true}}, "spec", "sentinel")
	redis.publish()
	redisAfter := redis.get()
	if got, _, _ := unstructured.NestedString(redisAfter.Object, "spec", "legacyField"); got != "legacy" {
		t.Fatalf("opaque-to-typed schema rebase removed the old field: %q", got)
	}
	if got, _, _ := unstructured.NestedString(redisAfter.Object, "spec", "externalField"); got != "external" {
		t.Fatalf("opaque-to-typed schema rebase removed an external field: %q", got)
	}
	if value, found, err := unstructured.NestedFieldNoCopy(redisAfter.Object, "spec", "sentinel", "ssl"); err != nil || !found || value == nil {
		t.Fatalf("opaque-to-typed schema rebase did not apply the new field: found=%t err=%v", found, err)
	}
	if history, _, err := redis.writer.loadResourceIntent(ctx, redis.owner, redisAfter, ""); err != nil || history == nil || !history.matchesSchema(redisCurrent) || history.Attempt != nil {
		t.Fatalf("opaque-to-typed schema rebase did not confirm current history: %v", err)
	}
	shared.publish()
	if got, _, _ := unstructured.NestedString(shared.get().Object, "spec", "settings", "b"); got != "2" {
		t.Fatalf("schema rebase removed an omitted field owned by another writer: %q", got)
	}
	if got, _, _ := unstructured.NestedString(shared.get().Object, "spec", "setting"); got != "blocked" {
		t.Fatalf("schema rebase did not apply the current declaration: %q", got)
	}
	opaque.set(opaque.desired, map[string]any{"flag": false, "options": map[string]any{"ours": "changed"}, "atomicOptions": map[string]any{"ours": "changed"}}, "spec", "extensions")
	pre := opaque.get()
	requireError(opaque.apply(), "spec.extensions.atomicOptions")
	opaque.assertUnchanged(pre)
	unstructured.RemoveNestedField(opaque.desired.Object, "spec", "extensions", "atomicOptions")
	opaque.publish()
	if got, _, _ := unstructured.NestedString(opaque.get().Object, "spec", "extensions", "options", "external"); got != "keep" {
		t.Fatalf("granular overlay removed external value: %q", got)
	}
	before := conflict.get()
	_, failureHistory, err := conflict.writer.loadResourceIntent(ctx, conflict.owner, before, "")
	if err != nil {
		t.Fatal(err)
	}
	conflict.publish()
	if got, _, _ := unstructured.NestedString(conflict.get().Object, "spec", "settings", "b"); got != "drift" {
		t.Fatalf("schema rebase overwrote an externally changed field: %q", got)
	}
	if got, _, _ := unstructured.NestedString(conflict.get().Object, "spec", "setting"); got != "changed" {
		t.Fatalf("schema rebase did not apply the current declaration: %q", got)
	}
	_, confirmedAfterRebase, err := conflict.writer.loadResourceIntent(ctx, conflict.owner, conflict.get(), "")
	if err != nil || confirmedAfterRebase.ResourceVersion == failureHistory.ResourceVersion || reflect.DeepEqual(confirmedAfterRebase.Data, failureHistory.Data) {
		t.Fatalf("schema rebase did not publish new history: %v", err)
	}
	steady.publish()
	live := steady.get()
	if got, _, _ := unstructured.NestedString(live.Object, "spec", "settings", "b"); got != "2" {
		t.Fatalf("schema rebase removed an omitted historical field: %q", got)
	}
	for field, want := range map[string]string{"setting": "changed", "c": "4"} {
		if got, _, _ := unstructured.NestedString(live.Object, "spec", field); got != want {
			t.Fatalf("spec.%s=%q", field, got)
		}
	}
	if got, _, _ := unstructured.NestedString(live.Object, "spec", "settings", "x"); got != "external" {
		t.Fatalf("external field=%q", got)
	}
	pending.publish()
	legacy.set(legacy.desired, "migrated-v1", "spec", "setting")
	legacy.publish()
	uncommitted.publish()
	if got, _, _ := unstructured.NestedString(uncommitted.get().Object, "spec", "setting"); got != "delayed" {
		t.Fatal("fenced request did not recover")
	}
	noop.publish()
	for _, f := range []*deletionAPIFixture{steady, pending, noop, legacy, uncommitted} {
		h, _, err := f.writer.loadResourceIntent(ctx, f.owner, f.get(), "")
		if err != nil || h == nil || h.Version != currentResourceIntentVersion || !h.matchesSchema(current) || h.Attempt != nil {
			t.Fatalf("history was not migrated: %v", err)
		}
	}
	retired.writer.IntentSchemas = restarted
	retired.set(retired.desired, "resumed", "spec", "setting")
	retired.publish()
	if got, _, _ := unstructured.NestedString(retired.get().Object, "spec", "setting"); got != "resumed" {
		t.Fatalf("schema rebase without a historical archive did not apply: %q", got)
	}
	// Now recover independently from an old package's concrete CRD.
	conflict.writer.HistoricalCRDs = func(_ context.Context, _ client.Client, _ schema.GroupVersionKind, visit func(*ext.CustomResourceDefinition) (bool, error)) error {
		_, err := visit(crd)
		return err
	}
	conflict.publish()
	if got, _, _ := unstructured.NestedString(conflict.get().Object, "spec", "settings", "b"); got != "drift" {
		t.Fatalf("schema rollback rebase changed an external field: %q", got)
	}
	updateCRD(func(root *ext.JSONSchemaProps) {
		delete(root.Properties, "status")
		delete(root.Properties["spec"].Properties, "c")
		root.Properties["spec"].Properties["extensions"] = props["extensions"]
	})
	hashWhen(typedDeletionGVK, func(s string) bool { return s == base })
	pending.publish()
	requireError(steady.apply(), "spec.c")
	updateCRD(func(root *ext.JSONSchemaProps) {
		fields := root.Properties["spec"].Properties
		list := fields["containers"]
		list.XListMapKeys = []string{"name", "zone"}
		list.Items.Schema.Properties["zone"] = ext.JSONSchemaProps{Type: "string", Default: &ext.JSON{Raw: []byte(`"default"`)}}
		fields["containers"] = list
	})
	hashWhen(typedDeletionGVK, func(s string) bool { return s != base })
	keyed.writer.IntentSchemas = restarted
	unstructured.RemoveNestedField(keyed.desired.Object, "spec", "containers")
	keyed.set(keyed.desired, "must-not-land", "spec", "setting")
	keyed.publish()
	if got, _, _ := unstructured.NestedString(keyed.get().Object, "spec", "setting"); got != "must-not-land" {
		t.Fatalf("schema rebase did not apply the current declaration after list identity change: %q", got)
	}
	if value, found, err := unstructured.NestedFieldNoCopy(keyed.get().Object, "spec", "containers"); err != nil || !found || value == nil {
		t.Fatalf("schema rebase deleted an omitted list after its identity changed: found=%t err=%v", found, err)
	}

}

// Reproduce the immutable v1 format emitted before ledger publication existed.
func installLegacySchemaRecord(t *testing.T, f *deletionAPIFixture, hash string) {
	t.Helper()
	live := f.get()
	old, ledger, err := f.writer.loadResourceIntent(f.ctx, f.owner, live, "")
	if err != nil {
		t.Fatal(err)
	}
	old.Version, old.SchemaHash = 1, hash
	legacy, err := buildResourceIntentSecret(f.owner, *old)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.cli.Create(f.ctx, legacy); err != nil {
		t.Fatal(err)
	}
	setIntentPointer(live, legacy.Name)
	f.update(live)
	if err := f.cli.Delete(f.ctx, ledger); err != nil {
		t.Fatal(err)
	}
}
