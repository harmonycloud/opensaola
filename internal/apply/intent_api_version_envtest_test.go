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
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	corev1 "k8s.io/api/core/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestIntentAPIVersion(t *testing.T) {
	crd := typedIntentDeletionCRD()
	beta := crd.Spec.Versions[0].DeepCopy()
	beta.Name, beta.Storage = "v1beta1", false
	crd.Spec.Versions = append(crd.Spec.Versions, *beta)
	dropped := beta.DeepCopy()
	dropped.Name = "v2"
	delete(dropped.Schema.OpenAPIV3Schema.Properties["spec"].Properties, "owned")
	crd.Spec.Versions = append(crd.Spec.Versions, *dropped)
	lossy := crd.DeepCopy()
	lossy.Spec.Group = "conversion.intent.invalid"
	lossy.Name = lossy.Spec.Names.Plural + "." + lossy.Spec.Group
	lossy.Spec.Versions[0].Storage, lossy.Spec.Versions[1].Storage = false, true
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}, CRDs: []*ext.CustomResourceDefinition{crd, lossy}, ErrorIfCRDPathMissing: true}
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
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "version-history-"}}
	if err := cli.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	old, target := typedDeletionGVK, typedDeletionGVK
	old.Version = beta.Name
	init := func(t *testing.T) *deletionAPIFixture {
		t.Helper()
		f := newDeletionAPIFixture(t, ctx, cli, resolver, old, ns.Name)
		f.set(f.desired, "original", "spec", "owned")
		f.publish()
		return f
	}
	read := func(t *testing.T, f *deletionAPIFixture) (*resourceIntent, *corev1.Secret) {
		t.Helper()
		live := f.get()
		s := new(corev1.Secret)
		if err := cli.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: intentLedgerName(f.owner, live, "")}, s); err != nil {
			t.Fatal(err)
		}
		r, err := decodeResourceIntent(s.Data)
		if err != nil {
			t.Fatal(err)
		}
		return r, s
	}
	assertString := func(t *testing.T, f *deletionAPIFixture, value string, path ...string) {
		t.Helper()
		if got, found, err := unstructured.NestedString(f.get().Object, path...); err != nil || !found || got != value {
			t.Fatalf("unexpected %v at %v (%v)", got, path, err)
		}
	}
	t.Run("stable, legacy and foreign ownership", func(t *testing.T) {
		for _, legacy := range []bool{false, true} {
			f := init(t)
			if legacy {
				_, hash, err := resolver.Resolve(ctx, old)
				if err != nil {
					t.Fatal(err)
				}
				installLegacySchemaRecord(t, f, hash)
			}
			uid := f.get().GetUID()
			external := f.desired.DeepCopy()
			external.SetOwnerReferences(nil)
			external.Object["spec"] = map[string]any{"resources": map[string]any{"requests": map[string]any{"cpu": "1"}}}
			if err := cli.Patch(ctx, external, client.Apply, client.FieldOwner("another-controller")); err != nil {
				t.Fatal(err)
			}
			f.desired.SetGroupVersionKind(target)
			f.set(f.desired, "new", "spec", "setting")
			unstructured.RemoveNestedField(f.desired.Object, "spec", "owned")
			f.publish()
			assertString(t, f, "new", "spec", "setting")
			assertString(t, f, "1", "spec", "resources", "requests", "cpu")
			f.assertAbsent(f.get(), "spec", "owned")
			r, s := read(t, f)
			if f.get().GetUID() != uid || r.Desired.GroupVersionKind() != target || r.Attempt != nil || r.schemaForAPI(old.GroupVersion().String()) == "" {
				t.Fatal("missing verified history after switch")
			}
			f.publish()
			_, again := read(t, f)
			if s.ResourceVersion != again.ResourceVersion {
				t.Fatal("repeat changed confirmed history")
			}
		}
	})
	t.Run("immutable pending history from an older writer", func(t *testing.T) {
		f := init(t)
		record, ledger := read(t, f)
		candidate := *record
		candidate.Desired = record.Desired.DeepCopy()
		unstructured.RemoveNestedField(candidate.Desired.Object, "spec", "owned")
		candidate.Effective = nil
		candidate.DeletionBase = record
		legacy, err := buildResourceIntentSecret(f.owner, candidate)
		if err != nil {
			t.Fatal(err)
		}
		if err := cli.Create(ctx, legacy); err != nil {
			t.Fatal(err)
		}
		live := f.get()
		unstructured.RemoveNestedField(live.Object, "spec", "owned")
		setIntentPointer(live, legacy.Name)
		f.update(live)
		if err := cli.Delete(ctx, ledger); err != nil {
			t.Fatal(err)
		}
		f.desired.SetGroupVersionKind(target)
		unstructured.RemoveNestedField(f.desired.Object, "spec", "owned")
		f.set(f.desired, "continued", "spec", "setting")
		f.publish()
		assertString(t, f, "continued", "spec", "setting")
		f.assertAbsent(f.get(), "spec", "owned")
		confirmed, _ := read(t, f)
		if confirmed.DeletionBase != nil || confirmed.Desired.GroupVersionKind() != target {
			t.Fatal("legacy pending history was not confirmed")
		}
	})
	t.Run("pre-archive record matches original CRD version", func(t *testing.T) {
		f := init(t)
		record, _ := read(t, f)
		key := modelArchiveKey(ns.Name, old, record.SchemaHash)
		cm := new(corev1.ConfigMap)
		if err := cli.Get(ctx, key, cm); err != nil {
			t.Fatal(err)
		}
		if err := cli.Delete(ctx, cm); err != nil {
			t.Fatal(err)
		}
		f.desired.SetGroupVersionKind(target)
		f.publish()
		if err := cli.Get(ctx, key, cm); err != nil {
			t.Fatalf("old schema was not recovered: %v", err)
		}
	})
	t.Run("configuration source stays bound", func(t *testing.T) {
		f := newDeletionAPIFixture(t, ctx, cli, resolver, old, ns.Name)
		f.desired.SetAnnotations(map[string]string{v1.LabelConfigurations: "source"})
		if err := f.writer.Reconcile(ctx, f.owner, f.desired, "source"); err != nil {
			t.Fatal(err)
		}
		f.desired.SetGroupVersionKind(target)
		f.set(f.desired, "right-source", "spec", "setting")
		if err := f.writer.Reconcile(ctx, f.owner, f.desired, "source"); err != nil {
			t.Fatal(err)
		}
		before := f.get()
		f.desired.SetAnnotations(map[string]string{v1.LabelConfigurations: "another-source"})
		f.set(f.desired, "wrong-source", "spec", "setting")
		if err := f.writer.Reconcile(ctx, f.owner, f.desired, "another-source"); err == nil {
			t.Fatal("source changed")
		}
		if f.get().GetResourceVersion() != before.GetResourceVersion() {
			t.Fatal("source mismatch changed target")
		}
	})
	t.Run("foreign shared field still prevents withdrawal", func(t *testing.T) {
		f := init(t)
		other := f.desired.DeepCopy()
		other.SetOwnerReferences(nil)
		other.Object["spec"] = map[string]any{"owned": "original"}
		if err := cli.Patch(ctx, other, client.Apply, client.FieldOwner("other-owner")); err != nil {
			t.Fatal(err)
		}
		f.desired.SetGroupVersionKind(target)
		unstructured.RemoveNestedField(f.desired.Object, "spec", "owned")
		before := f.get()
		_, history := read(t, f)
		if err := f.apply(); err == nil || !strings.Contains(err.Error(), "owned") {
			t.Fatalf("expected deletion protection, got %v", err)
		}
		f.assertUnchanged(before)
		_, after := read(t, f)
		if history.ResourceVersion != after.ResourceVersion {
			t.Fatal("advanced conflicting history")
		}
	})
	t.Run("lost reply before and during version switch", func(t *testing.T) {
		for _, cutover := range []bool{false, true} {
			f := init(t)
			if cutover {
				f.desired.SetGroupVersionKind(target)
			}
			f.set(f.desired, "committed", "spec", "setting")
			unstructured.RemoveNestedField(f.desired.Object, "spec", "owned")
			lost := errors.New("lost patch response")
			f.writer.Client = &intentPolicyFaultClient{Client: cli, targetKind: target.Kind, committed: func(context.Context, *unstructured.Unstructured) error { return lost }}
			if err := f.apply(); !errors.Is(err, lost) {
				t.Fatalf("expected lost response, got %v", err)
			}
			r, _ := read(t, f)
			if r.Attempt == nil || r.DeletionBase == nil || r.DeletionBase.Desired.GroupVersionKind() != old {
				t.Fatal("previous confirmed baseline lost")
			}
			done := f.get().GetResourceVersion()
			f.desired.SetGroupVersionKind(target)
			f.writer.Client = cli
			f.publish()
			if done != f.get().GetResourceVersion() {
				t.Fatal("committed patch replayed on retry")
			}
			r, _ = read(t, f)
			if r.Attempt != nil || r.Desired.GroupVersionKind() != target {
				t.Fatal("receipt did not confirm new-version history")
			}
		}
	})
	t.Run("used field is absent in the new schema", func(t *testing.T) {
		f := init(t)
		_, before := read(t, f)
		next := target
		next.Version = "v2"
		f.desired.SetGroupVersionKind(next)
		unstructured.RemoveNestedField(f.desired.Object, "spec", "owned")
		if err := f.apply(); err == nil || !strings.Contains(err.Error(), "spec.owned") || !strings.Contains(err.Error(), "v1beta1") {
			t.Fatalf("expected field diagnostic, got %v", err)
		}
		f.desired.SetGroupVersionKind(old)
		assertString(t, f, "original", "spec", "owned")
		_, after := read(t, f)
		if before.ResourceVersion != after.ResourceVersion {
			t.Fatal("unexpressible field advanced history")
		}
	})
	t.Run("pending cutover fenced before rollback", func(t *testing.T) {
		f := init(t)
		f.desired.SetGroupVersionKind(target)
		unstructured.RemoveNestedField(f.desired.Object, "spec", "owned")
		lost := errors.New("target not reached")
		f.writer.Client = &intentPolicyFaultClient{Client: cli, targetKind: target.Kind, beforeCommit: func(context.Context) error { return lost }}
		if err := f.apply(); !errors.Is(err, lost) {
			t.Fatalf("expected pending transaction, got %v", err)
		}
		f.desired.SetGroupVersionKind(old)
		f.writer.Client = cli
		f.set(f.desired, "rolled-back", "spec", "setting")
		f.set(f.desired, "original", "spec", "owned")
		f.publish()
		assertString(t, f, "original", "spec", "owned")
		assertString(t, f, "rolled-back", "spec", "setting")
		r, _ := read(t, f)
		if r.Attempt != nil || r.Desired.GroupVersionKind() != old {
			t.Fatal("rollback left pending history")
		}
	})
	t.Run("copied pointer on same-name replacement", func(t *testing.T) {
		f := init(t)
		before := f.get()
		if err := cli.Delete(ctx, before); err != nil {
			t.Fatal(err)
		}
		replacement := f.desired.DeepCopy()
		replacement.SetGroupVersionKind(target)
		replacement.SetAnnotations(map[string]string{AnnotationResourceIntent: before.GetAnnotations()[AnnotationResourceIntent]})
		if err := cli.Create(ctx, replacement); err != nil {
			t.Fatal(err)
		}
		f.desired.SetGroupVersionKind(target)
		f.set(f.desired, "unexpected", "spec", "setting")
		if err := f.apply(); err == nil {
			t.Fatal("accepted predecessor history")
		}
		if got := f.get(); got.GetUID() == before.GetUID() || got.GetResourceVersion() != replacement.GetResourceVersion() {
			t.Fatal("modified replacement")
		}
	})
	t.Run("archive after beta endpoint removal", func(t *testing.T) {
		f := init(t)
		current := new(ext.CustomResourceDefinition)
		if err := cli.Get(ctx, client.ObjectKey{Name: crd.Name}, current); err != nil {
			t.Fatal(err)
		}
		current.Spec.Versions = current.Spec.Versions[:1]
		if err := cli.Update(ctx, current); err != nil {
			t.Fatal(err)
		}
		probe := f.desired.DeepCopy()
		if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 20*time.Second, true, func(ctx context.Context) (bool, error) {
			return cli.Get(ctx, client.ObjectKeyFromObject(probe), probe) != nil, nil
		}); err != nil {
			t.Fatal(err)
		}
		f.desired.SetGroupVersionKind(target)
		f.set(f.desired, "after-retirement", "spec", "setting")
		f.publish()
		assertString(t, f, "after-retirement", "spec", "setting")
	})
	t.Run("webhook drops a field with identical schemas", func(t *testing.T) {
		oldWebhook := old
		oldWebhook.Group = lossy.Spec.Group
		f := newDeletionAPIFixture(t, ctx, cli, resolver, oldWebhook, ns.Name)
		f.publish()
		_, before := read(t, f)
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var review ext.ConversionReview
			if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			resp := &ext.ConversionResponse{UID: review.Request.UID, Result: metav1.Status{Status: metav1.StatusSuccess}}
			for _, item := range review.Request.Objects {
				obj := new(unstructured.Unstructured)
				if err := obj.UnmarshalJSON(item.Raw); err != nil {
					http.Error(w, err.Error(), 400)
					return
				}
				obj.SetAPIVersion(review.Request.DesiredAPIVersion)
				unstructured.RemoveNestedField(obj.Object, "spec", "setting")
				resp.ConvertedObjects = append(resp.ConvertedObjects, runtime.RawExtension{Object: obj})
			}
			review.Response, review.Request = resp, nil
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(&review)
		}))
		t.Cleanup(server.Close)
		current := new(ext.CustomResourceDefinition)
		if err := cli.Get(ctx, client.ObjectKey{Name: lossy.Name}, current); err != nil {
			t.Fatal(err)
		}
		current.Spec.Conversion = &ext.CustomResourceConversion{Strategy: ext.WebhookConverter, Webhook: &ext.WebhookConversion{ConversionReviewVersions: []string{"v1"}, ClientConfig: &ext.WebhookClientConfig{URL: &server.URL, CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}}}
		if err := cli.Update(ctx, current); err != nil {
			t.Fatal(err)
		}
		newWebhook := oldWebhook
		newWebhook.Version = target.Version
		f.desired.SetGroupVersionKind(newWebhook)
		if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 20*time.Second, true, func(ctx context.Context) (bool, error) {
			obj := f.desired.DeepCopy()
			if err := cli.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
				return false, err
			}
			_, found, err := unstructured.NestedString(obj.Object, "spec", "setting")
			return !found, err
		}); err != nil {
			t.Fatal(err)
		}
		f.set(f.desired, "unsafe", "spec", "setting")
		err := f.apply()
		if err == nil || !strings.Contains(err.Error(), "Webhook") || !strings.Contains(err.Error(), "spec.setting") || !strings.Contains(err.Error(), "v1beta1") {
			t.Fatalf("missing conversion diagnostic: %v", err)
		}
		_, after := read(t, f)
		if before.ResourceVersion != after.ResourceVersion {
			t.Fatal("unproven conversion changed ledger")
		}
		f.desired.SetGroupVersionKind(oldWebhook)
		assertString(t, f, "before", "spec", "setting")
	})
}
