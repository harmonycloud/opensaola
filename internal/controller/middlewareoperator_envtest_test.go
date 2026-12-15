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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
)

func reconcileMO(namespace, name string) (reconcile.Result, error) {
	r := &MiddlewareOperatorReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	return r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: namespace}})
}

var _ = Describe("MO Envtest", func() {
	It("Envtest_MO_NoOperator_ReconcileAsAvailable", func() {
		name := "mo-no-operator-" + randomSuffix()
		namespace := "default"
		mo := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   namespace,
				Annotations: map[string]string{v1.LabelNoOperator: "true"},
			},
		}
		Expect(k8sClient.Create(ctx, mo)).To(Succeed())

		first, err := reconcileMO(namespace, name)
		Expect(err).NotTo(HaveOccurred())
		Expect(first.Requeue).To(BeTrue())

		second, err := reconcileMO(namespace, name)
		Expect(err).NotTo(HaveOccurred())
		Expect(second.Requeue).To(BeFalse())
		Expect(second.RequeueAfter).To(BeZero())

		got := &v1.MiddlewareOperator{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, got)).To(Succeed())
		Expect(got.Status.State).To(Equal(v1.StateAvailable))
		Expect(got.Status.Reason).To(BeEmpty())
		Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))

		cond := findCondition(got.Status.Conditions, v1.CondTypeChecked)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	})
})

// Reproduce the upgrade of a published MO after a user changed minReadySeconds.
// Switching packages clears the old deployment override. The API server advances
// the MO generation, so a reconcile still working on the previous revision can
// be asked to retry. No user writes after the one upgrade request are needed.
func TestOperatorUpgradeConvergesAfterClearingDeploymentOverride(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	s := runtime.NewScheme()
	g.Expect(clientgoscheme.AddToScheme(s)).To(Succeed())
	g.Expect(v1.AddToScheme(s)).To(Succeed())
	api, err := client.New(cfg, client.Options{Scheme: s})
	g.Expect(err).NotTo(HaveOccurred())
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "redis-upgrade-"}}
	g.Expect(api.Create(ctx, ns)).To(Succeed())
	r := &MiddlewareOperatorReconciler{Client: api, Scheme: s, Recorder: record.NewFakeRecorder(64)}
	mo := createReadyOperator(t, r, ns.Name, ns.Name)
	uid := mo.UID
	key := client.ObjectKeyFromObject(mo)
	before := mo.DeepCopy()
	mo.Spec.Deployment = &runtime.RawExtension{Raw: []byte(`{"spec":{"minReadySeconds":1}}`)}
	g.Expect(api.Patch(ctx, mo, client.MergeFrom(before))).To(Succeed())
	req := reconcile.Request{NamespacedName: key}
	_, err = r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(api.Get(ctx, key, mo)).To(Succeed())
	g.Expect(mo.Status.State).To(Equal(v1.StateAvailable))
	g.Expect(mo.Status.ObservedGeneration).To(Equal(mo.Generation))
	g.Expect(meta.FindStatusCondition(mo.Status.Conditions, v1.CondTypeUpdating)).To(BeNil())
	oldGeneration := mo.Generation
	dep := &appsv1.Deployment{}
	g.Expect(api.Get(ctx, key, dep)).To(Succeed())
	g.Expect(dep.Spec.MinReadySeconds).To(Equal(int32(1)))
	depUID := dep.UID
	target := installOperatorTestPackage(t, r, ns.Name, "2", false)
	req = requestOperatorUpgrade(t, r, mo, "2")
	_, err = r.Reconcile(ctx, req)
	if err != nil {
		g.Expect(err.Error()).To(ContainSubstring("Configuration owner changed; retry"))
		g.Expect(api.Get(ctx, key, mo)).To(Succeed())
		c := meta.FindStatusCondition(mo.Status.Conditions, v1.CondTypeBuildExtraResource)
		g.Expect(c).NotTo(BeNil())
		g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(c.ObservedGeneration).To(Equal(oldGeneration))
		g.Expect(mo.Status.ObservedGeneration).To(Equal(oldGeneration))
		g.Expect(mo.Generation).To(BeNumerically(">", oldGeneration))
		t.Logf("upgrade retry: generation=%d observed=%d BuildExtraResource=False at %d", mo.Generation, mo.Status.ObservedGeneration, c.ObservedGeneration)
		_, err = r.Reconcile(ctx, req)
		g.Expect(err).NotTo(HaveOccurred())
	}
	g.Expect(api.Get(ctx, key, mo)).To(Succeed())
	g.Expect(mo.UID).To(Equal(uid))
	g.Expect(mo.Generation).To(BeNumerically(">", oldGeneration))
	g.Expect(mo.Status.ObservedGeneration).To(Equal(mo.Generation))
	g.Expect(mo.Status.State).To(Equal(v1.StateAvailable))
	g.Expect(mo.Annotations).NotTo(HaveKey(v1.LabelUpdate))
	g.Expect(mo.Labels).To(HaveKeyWithValue(v1.LabelPackageName, target.Name))
	result := checkUpdating(t, mo.Status.Conditions, mo.Generation, metav1.ConditionTrue, v1.CondReasonUpdatingSuccess, "from 1 to 2")
	for _, typ := range []string{v1.CondTypeChecked, v1.CondTypeBuildExtraResource, v1.CondTypeApplyOperator} {
		c := meta.FindStatusCondition(mo.Status.Conditions, typ)
		g.Expect(c).NotTo(BeNil(), typ)
		g.Expect(c.Status).To(Equal(metav1.ConditionTrue), typ)
		g.Expect(c.ObservedGeneration).To(Equal(mo.Generation), typ)
	}
	g.Expect(api.Get(ctx, key, dep)).To(Succeed())
	g.Expect(dep.UID).To(Equal(depUID))
	g.Expect(dep.Spec.MinReadySeconds).To(BeZero())
	g.Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal("operator:2"))
	// A later ordinary spec edit should leave the upgrade at its original generation.
	before = mo.DeepCopy()
	mo.Spec.Deployment = &runtime.RawExtension{Raw: []byte(`{"spec":{"minReadySeconds":2}}`)}
	g.Expect(api.Patch(ctx, mo, client.MergeFrom(before))).To(Succeed())
	_, err = r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(api.Get(ctx, key, mo)).To(Succeed())
	g.Expect(mo.Generation).To(BeNumerically(">", result.ObservedGeneration))
	g.Expect(meta.FindStatusCondition(mo.Status.Conditions, v1.CondTypeUpdating)).To(Equal(&result))
	t.Logf("upgrade complete: generation=%d observed=%d, same owner and Deployment, image=operator:2", mo.Generation, mo.Status.ObservedGeneration)
}
