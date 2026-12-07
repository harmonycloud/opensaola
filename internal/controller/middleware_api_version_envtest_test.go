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
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/service/middleware"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

var _ = Describe("Primary CR API version", func() {
	It("keeps adopted fields and resumes a pause after the beta API is gone", func() {
		old := schema.GroupVersionKind{Group: "pause.intent.invalid", Version: "v1beta1", Kind: "VersionedDatabase"}
		stable := old
		stable.Version = "v1"
		fields := &ext.CustomResourceValidation{OpenAPIV3Schema: &ext.JSONSchemaProps{Type: "object", Properties: map[string]ext.JSONSchemaProps{
			"spec": {Type: "object", Properties: map[string]ext.JSONSchemaProps{"setting": {Type: "string"}, "replicas": {Type: "integer"}}},
		}}}
		crd := &ext.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "versioneddatabases." + old.Group}, Spec: ext.CustomResourceDefinitionSpec{
			Group: old.Group, Names: ext.CustomResourceDefinitionNames{Kind: old.Kind, Plural: "versioneddatabases"}, Scope: ext.NamespaceScoped,
			Versions: []ext.CustomResourceDefinitionVersion{{Name: stable.Version, Served: true, Storage: true, Schema: fields}, {Name: old.Version, Served: true, Schema: fields}},
		}}
		_, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{CRDs: []*ext.CustomResourceDefinition{crd}})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, crd) })
		for _, gvk := range []schema.GroupVersionKind{old, stable} {
			Eventually(func() error {
				_, _, err := apply.NewManagedResourceWriter(k8sClient).IntentSchemas.Resolve(ctx, gvk)
				return err
			}, 30*time.Second, 100*time.Millisecond).Should(Succeed())
		}
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "pause-version-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })
		labels := map[string]string{v1.LabelPackageName: ns.Name, v1.LabelComponent: ns.Name, v1.LabelPackageVersion: "1"}
		baseline := func(gvk schema.GroupVersionKind) string {
			b := &v1.MiddlewareBaseline{ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-" + gvk.Version, Labels: labels}, Spec: v1.MiddlewareBaselineSpec{GVK: v1.GVK{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind}}}
			Expect(k8sClient.Create(ctx, b)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, b) })
			return b.Name
		}
		oldBaseline, newBaseline := baseline(old), baseline(stable)
		mid := &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "sample", Labels: labels}, Spec: v1.MiddlewareSpec{Baseline: oldBaseline, Parameters: runtime.RawExtension{Raw: []byte(`{"replicas":3,"setting":"initial"}`)}}}
		Expect(k8sClient.Create(ctx, mid)).To(Succeed())
		key := client.ObjectKeyFromObject(mid)
		r := &MiddlewareReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: record.NewFakeRecorder(64)}
		reconcile := func() {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, mid)).To(Succeed())
		}
		get := func(gvk schema.GroupVersionKind) *unstructured.Unstructured {
			live := new(unstructured.Unstructured)
			live.SetGroupVersionKind(gvk)
			Expect(k8sClient.Get(ctx, key, live)).To(Succeed())
			return live
		}
		startPause := func() {
			if mid.Annotations == nil {
				mid.Annotations = map[string]string{}
			}
			mid.Annotations[v1.AnnotationSuspendReconcile] = "true"
			Expect(k8sClient.Update(ctx, mid)).To(Succeed())
			reconcile()
			Expect(mid.Status.ReconcilePause).NotTo(BeNil())
			Expect(mid.Status.ReconcilePause.SnapshotSecret).NotTo(BeEmpty())
		}
		resume := func() {
			mid.Annotations[v1.AnnotationResumePolicy] = "merge"
			Expect(k8sClient.Update(ctx, mid)).To(Succeed())
			reconcile()
			reconcile()
			Expect(mid.Status.ReconcilePause).To(BeNil())
		}
		reconcile()
		reconcile()
		uid := get(old).GetUID()
		startPause()
		live := get(old)
		Expect(unstructured.SetNestedField(live.Object, int64(5), "spec", "replicas")).To(Succeed())
		Expect(k8sClient.Update(ctx, live)).To(Succeed())
		resume()
		Expect(mid.Spec.ReconcileOverrides.GVK.Version).To(Equal(old.Version))
		mid.Spec.Baseline = newBaseline
		mid.Spec.Parameters.Raw = []byte(`{"replicas":3,"setting":"new-declaration"}`)
		Expect(k8sClient.Update(ctx, mid)).To(Succeed())
		// A v1.5.2 controller already attempted this generation and persisted the historical error.
		mid.Status.ObservedGeneration = mid.Generation
		meta.SetStatusCondition(&mid.Status.Conditions, metav1.Condition{Type: v1.CondTypeApplyCluster, Status: metav1.ConditionFalse, Reason: v1.CondReasonApplyClusterFailed, ObservedGeneration: mid.Generation, Message: "managed resource write blocked: invalid field history"})
		Expect(k8sClient.Status().Update(ctx, mid)).To(Succeed())
		reconcile()
		Expect(get(stable).Object["spec"]).To(Equal(map[string]any{"replicas": int64(5), "setting": "new-declaration"}))
		// The published history now uses v1; the persisted override can still be rendered on restart.
		rendered, err := middleware.RenderPrimaryCustomResource(ctx, k8sClient, mid)
		Expect(err).NotTo(HaveOccurred())
		Expect(rendered.GetUID()).To(Equal(uid))
		mid.Spec.Baseline = oldBaseline
		Expect(k8sClient.Update(ctx, mid)).To(Succeed())
		reconcile()
		startPause()
		live = get(old)
		Expect(unstructured.SetNestedField(live.Object, "during-pause", "spec", "setting")).To(Succeed())
		Expect(k8sClient.Update(ctx, live)).To(Succeed())
		mid.Spec.Baseline = newBaseline
		Expect(k8sClient.Update(ctx, mid)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(crd), crd)).To(Succeed())
		crd.Spec.Versions = crd.Spec.Versions[:1]
		Expect(k8sClient.Update(ctx, crd)).To(Succeed())
		Eventually(func() error { return k8sClient.Get(ctx, key, live) }, 20*time.Second, 100*time.Millisecond).Should(HaveOccurred())
		resume()
		live = get(stable)
		Expect(live.GetUID()).To(Equal(uid))
		Expect(live.Object["spec"]).To(Equal(map[string]any{"replicas": int64(5), "setting": "during-pause"}))
		Expect(mid.Spec.ReconcileOverrides.GVK.Version).To(Equal(stable.Version))
		Expect(mid.Status.ObservedGeneration).To(Equal(mid.Generation))
	})
})
