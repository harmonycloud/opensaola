//go:build envtest

/*
Copyright 2025 The OpenSaola Authors.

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
	"fmt"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("MO field topology recovery", func() {
	It("finishes a failed Configuration update at the same generation", func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "mo-schema-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		labels := map[string]string{v1.LabelPackageName: ns.Name}
		manifest := func(val string) string {
			return fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: target\n  namespace: %s\ndata:\n  setting: %s\n", ns.Name, val)
		}
		cfg := &v1.MiddlewareConfiguration{ObjectMeta: metav1.ObjectMeta{Name: ns.Name, Labels: labels}, Spec: v1.MiddlewareConfigurationSpec{Template: manifest("before")}}
		Expect(k8sClient.Create(ctx, cfg)).To(Succeed())
		baseline := newMOB(ns.Name, nil)
		baseline.Labels = labels
		baseline.Spec.Configurations = []v1.Configuration{{Name: cfg.Name}}
		baseline.Spec.Deployment = &runtime.RawExtension{Raw: []byte(`{"spec":{"replicas":0,"selector":{"matchLabels":{"app":"operator"}},"template":{"metadata":{"labels":{"app":"operator"}},"spec":{"containers":[{"name":"operator","image":"example:1"}]}}}}`)}
		Expect(k8sClient.Create(ctx, baseline)).To(Succeed())
		owner := &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "sample", Namespace: ns.Name, Labels: labels}}
		owner.Spec.Baseline = baseline.Name
		Expect(k8sClient.Create(ctx, owner)).To(Succeed())
		r := MiddlewareOperatorReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: record.NewFakeRecorder(32)}
		update := func() {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(owner)})
			Expect(err).NotTo(HaveOccurred())
		}
		update() // add finalizer
		update()
		target := new(corev1.ConfigMap)
		key := client.ObjectKey{Namespace: ns.Name, Name: "target"}
		Expect(k8sClient.Get(ctx, key, target)).To(Succeed())
		Expect(target.Data).To(HaveKeyWithValue("setting", "before"))
		uid := target.UID
		cfg.Spec.Template = manifest("after")
		Expect(k8sClient.Update(ctx, cfg)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(owner), owner)).To(Succeed())
		gen := owner.Generation
		Expect(owner.Status.ObservedGeneration).To(Equal(gen))
		owner.Status.State = v1.StateUnavailable
		meta.SetStatusCondition(&owner.Status.Conditions, metav1.Condition{Type: v1.CondTypeBuildExtraResource, Status: metav1.ConditionFalse, ObservedGeneration: gen, Reason: v1.CondReasonBuildExtraResourceFailed, Message: "managed resource write blocked: pending field topology changed"})
		Expect(k8sClient.Status().Update(ctx, owner)).To(Succeed())
		update()
		Expect(k8sClient.Get(ctx, key, target)).To(Succeed())
		Expect(target.UID).To(Equal(uid))
		Expect(target.Data).To(HaveKeyWithValue("setting", "after"))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(owner), owner)).To(Succeed())
		Expect(owner.Generation).To(Equal(gen))
		Expect(meta.IsStatusConditionTrue(owner.Status.Conditions, v1.CondTypeBuildExtraResource)).To(BeTrue())
		rv := target.ResourceVersion
		update()
		Expect(k8sClient.Get(ctx, key, target)).To(Succeed())
		Expect(target.ResourceVersion).To(Equal(rv))
	})
})
