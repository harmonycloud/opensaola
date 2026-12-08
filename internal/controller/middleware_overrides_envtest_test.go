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

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Simulate a restart after the durable reference is committed and before the
// controller acknowledges the merge or updates the v1.4 compatibility field.
type stopBeforeOverrideMirror struct{ client.Client }

func (c stopBeforeOverrideMirror) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if mid, ok := obj.(*v1.Middleware); ok && mid.Annotations[v1.AnnotationResumePolicy] == "merge" &&
		mid.Annotations[v1.AnnotationSuspendReconcile] == "" {
		return errors.New("interrupted before compatibility write")
	}
	return c.Client.Update(ctx, obj, opts...)
}

var _ = Describe("Persistent MID overrides", func() {
	It("restores literal deletion markers and 64-bit integers through the API server", func() {
		name := "override-raw-" + randomSuffix()
		mid := &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: v1.MiddlewareSpec{ReconcileOverrides: &v1.ReconcileOverrides{
				GVK: v1.GVK{Group: "example.test", Version: "v1", Kind: "Cluster"}, Name: name, Namespace: "default",
				BaseSpec:  runtime.RawExtension{Raw: []byte(`{"remove":"old","offset":9007199254740992}`)},
				SpecPatch: runtime.RawExtension{Raw: []byte(`{"remove":null,"offset":9007199254740993}`)},
			}}}
		Expect(k8sClient.Create(ctx, mid)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mid) })
		Expect(apply.SyncMiddlewareReconcileOverrides(ctx, k8sClient, mid)).To(Succeed())
		ref := mid.Status.ReconcileOverridesSecret
		Expect(ref).NotTo(BeEmpty())
		mid.Spec.ReconcileOverrides = nil
		Expect(k8sClient.Update(ctx, mid)).To(Succeed())
		Expect(apply.SyncMiddlewareReconcileOverrides(ctx, k8sClient, mid)).To(Succeed())
		reloaded := &v1.Middleware{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(mid), reloaded)).To(Succeed())
		Expect(reloaded.Status.ReconcileOverridesSecret).To(Equal(ref))
		Expect(reloaded.Spec.ReconcileOverrides).NotTo(BeNil())
		var patch map[string]json.RawMessage
		Expect(json.Unmarshal(reloaded.Spec.ReconcileOverrides.SpecPatch.Raw, &patch)).To(Succeed())
		Expect(string(patch["offset"])).To(Equal("9007199254740993"))
		Expect(string(patch["remove"])).To(Equal("null"))
	})

	It("imports a v1.4 mirror and preserves replicas across spec replacement, interrupted adoption and withdrawal", func() {
		name := "override-" + randomSuffix()
		labels := map[string]string{v1.LabelPackageName: name}
		base := runtime.RawExtension{Raw: []byte(fmt.Sprintf(`{"replicas":8,"selector":{"matchLabels":{"app":%q}},"template":{"metadata":{"labels":{"app":%q}},"spec":{"containers":[{"name":"main","image":"registry.k8s.io/pause:3.10"}]}}}`, name, name))}
		gvk := v1.GVK{Group: "apps", Version: "v1", Kind: "Deployment"}
		baseline := &v1.MiddlewareBaseline{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
			Spec: v1.MiddlewareBaselineSpec{GVK: gvk, Parameters: base}}
		Expect(k8sClient.Create(ctx, baseline)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, baseline) })
		old := &v1.ReconcileOverrides{Name: name, Namespace: "default", GVK: gvk, BaseSpec: base, SpecPatch: runtime.RawExtension{Raw: []byte(`{"replicas":5}`)}}
		mid := &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: labels, Finalizers: []string{v1.FinalizerMiddleware}},
			Spec: v1.MiddlewareSpec{Baseline: name, Parameters: runtime.RawExtension{Raw: []byte(`{"replicas":8}`)}, ReconcileOverrides: old}}
		Expect(k8sClient.Create(ctx, mid)).To(Succeed())
		key := client.ObjectKeyFromObject(mid)
		readMID := func() *v1.Middleware {
			GinkgoHelper()
			current := &v1.Middleware{}
			Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			return current
		}
		run := func() {
			GinkgoHelper()
			_, err := reconcileMiddleware(name, key.Namespace)
			Expect(err).NotTo(HaveOccurred())
		}
		readPrimary := func() *appsv1.Deployment {
			GinkgoHelper()
			primary := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, primary)).To(Succeed())
			return primary
		}
		run()
		mid = readMID()
		ref := mid.Status.ReconcileOverridesSecret
		Expect(ref).NotTo(BeEmpty())
		Expect(mid.Spec.ReconcileOverrides.SpecPatch.Raw).To(MatchJSON(old.SpecPatch.Raw))
		primary := readPrimary()
		Expect(*primary.Spec.Replicas).To(Equal(int32(5)))
		uid := primary.UID

		// A client that only knows the install form replaces the ENTIRE spec.
		Expect(k8sClient.Patch(ctx, mid, client.RawPatch(types.JSONPatchType, []byte(fmt.Sprintf(
			`[{"op":"replace","path":"/spec","value":{"baseline":%q,"parameters":{"replicas":8}}}]`, name))))).To(Succeed())
		Expect(readMID().Spec.ReconcileOverrides).To(BeNil())
		run()
		mid = readMID()
		Expect(mid.Status.ReconcileOverridesSecret).To(Equal(ref))
		Expect(mid.Spec.ReconcileOverrides.SpecPatch.Raw).To(MatchJSON(old.SpecPatch.Raw))
		Expect(mid.Spec.Parameters.Raw).To(MatchJSON(`{"replicas":8}`))
		Expect(*readPrimary().Spec.Replicas).To(Equal(int32(5)))
		gen, rv := mid.Generation, readPrimary().ResourceVersion
		run()
		Expect(readMID().Generation).To(Equal(gen))
		Expect(readPrimary().ResourceVersion).To(Equal(rv))

		for _, desired := range []int32{6, 8} {
			mid = readMID()
			mid.Annotations = map[string]string{v1.AnnotationSuspendReconcile: "true"}
			Expect(k8sClient.Update(ctx, mid)).To(Succeed())
			run()
			mid = readMID()
			snapshot := mid.Status.ReconcilePause.SnapshotSecret
			Expect(snapshot).NotTo(Equal(mid.Status.ReconcileOverridesSecret))
			primary = readPrimary()
			primary.Spec.Replicas = &desired
			Expect(k8sClient.Update(ctx, primary)).To(Succeed())
			mid.Annotations[v1.AnnotationResumePolicy] = "merge"
			Expect(k8sClient.Update(ctx, mid)).To(Succeed())
			r := &MiddlewareReconciler{Client: stopBeforeOverrideMirror{k8sClient}, Scheme: k8sClient.Scheme(), Recorder: record.NewFakeRecorder(16)}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).To(MatchError(ContainSubstring("interrupted before compatibility write")))
			checkpoint := readMID()
			Expect(checkpoint.Status.ReconcileOverridesSecret).NotTo(Equal(mid.Status.ReconcileOverridesSecret))
			Expect(checkpoint.Status.ReconcilePause.SnapshotSecret).To(Equal(snapshot))
			Expect(checkpoint.Annotations[v1.AnnotationSuspendReconcile]).To(Equal("true"))
			Expect(checkpoint.Spec.ReconcileOverrides.SpecPatch.Raw).To(MatchJSON(mid.Spec.ReconcileOverrides.SpecPatch.Raw))

			run()
			run()
			mid = readMID()
			Expect(mid.Status.ReconcilePause).To(BeNil())
			Expect(mid.Annotations).NotTo(HaveKey(v1.AnnotationResumePolicy))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: snapshot}, &corev1.Secret{}))).To(BeTrue())
			primary = readPrimary()
			Expect(primary.UID).To(Equal(uid))
			Expect(*primary.Spec.Replicas).To(Equal(desired))
			if desired == 8 {
				Expect(mid.Spec.ReconcileOverrides).To(BeNil())
				Expect(mid.Status.ReconcileOverridesSecret).To(BeEmpty())
			} else {
				Expect(mid.Status.ReconcileOverridesSecret).To(Equal(checkpoint.Status.ReconcileOverridesSecret))
				mirror, err := json.Marshal(mid.Spec.ReconcileOverrides)
				Expect(err).NotTo(HaveOccurred())
				Expect(mirror).To(MatchJSON(fmt.Sprintf(`{"name":%q,"namespace":"default","gvk":{"group":"apps","version":"v1","kind":"Deployment"},"baseSpec":%s,"specPatch":{"replicas":6}}`, name, base.Raw)))
			}
		}
	})
})
