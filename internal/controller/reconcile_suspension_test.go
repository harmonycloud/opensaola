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
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestReconcilePausedConditionLifecycle(t *testing.T) {
	t.Parallel()

	conditions := []metav1.Condition{{Type: v1.CondTypeChecked, Status: metav1.ConditionTrue}}
	if changed := markReconcilePaused(context.Background(), &conditions, 7); !changed {
		t.Fatal("first pause mark should change conditions")
	}
	pauseStartedAt := pausedCondition(t, conditions).LastTransitionTime
	if !hasReconcilePaused(conditions) {
		t.Fatal("pause marker was not recorded")
	}
	if changed := markReconcilePaused(context.Background(), &conditions, 7); changed {
		t.Fatal("identical pause mark should be idempotent")
	}
	// Refreshing the paused generation must not imply the pause began again.
	if changed := markReconcilePaused(context.Background(), &conditions, 8); !changed {
		t.Fatal("new paused generation should refresh the condition")
	}
	if got := pausedCondition(t, conditions).LastTransitionTime; !got.Equal(&pauseStartedAt) {
		t.Fatalf("pause transition time changed from %v to %v", pauseStartedAt, got)
	}
	if removed := removeCondition(&conditions, v1.CondTypeReconcilePaused); !removed {
		t.Fatal("pause marker was not removed")
	}
	if hasReconcilePaused(conditions) {
		t.Fatal("pause marker remained after clearing")
	}
	if len(conditions) != 1 || conditions[0].Type != v1.CondTypeChecked {
		t.Fatalf("unrelated conditions changed: %#v", conditions)
	}
}

func pausedCondition(t *testing.T, conditions []metav1.Condition) *metav1.Condition {
	t.Helper()
	for i := range conditions {
		if conditions[i].Type == v1.CondTypeReconcilePaused {
			return &conditions[i]
		}
	}
	t.Fatalf("%s condition not found", v1.CondTypeReconcilePaused)
	return nil
}

// Maintenance starts only after the controller acknowledges the pause. A
// Deployment edit survives subsequent events until the owner explicitly resumes.
func TestOperatorPauseProtectsDeploymentUntilResume(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	r, mo := publishReadyOperator(t)
	key := client.ObjectKeyFromObject(mo)
	req := ctrl.Request{NamespacedName: key}
	before := mo.DeepCopy()
	mo.Annotations = map[string]string{v1.AnnotationSuspendReconcile: "true"}
	g.Expect(r.Patch(ctx, mo, client.MergeFrom(before))).To(Succeed())
	_, err := r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Get(ctx, key, mo)).To(Succeed())
	g.Expect(meta.IsStatusConditionTrue(mo.Status.Conditions, v1.CondTypeReconcilePaused)).To(BeTrue())

	dep := &appsv1.Deployment{}
	g.Expect(r.Get(ctx, key, dep)).To(Succeed())
	dep.Spec.Template.Spec.Containers[0].Image = "operator:maintenance"
	g.Expect(r.Update(ctx, dep)).To(Succeed())
	_, err = r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Get(ctx, key, dep)).To(Succeed())
	g.Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal("operator:maintenance"))

	before = mo.DeepCopy()
	delete(mo.Annotations, v1.AnnotationSuspendReconcile)
	g.Expect(r.Patch(ctx, mo, client.MergeFrom(before))).To(Succeed())
	_, err = r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Get(ctx, key, mo)).To(Succeed())
	g.Expect(meta.FindStatusCondition(mo.Status.Conditions, v1.CondTypeReconcilePaused)).To(BeNil())
	g.Expect(mo.Status.State).To(Equal(v1.StateAvailable))
	g.Expect(r.Get(ctx, key, dep)).To(Succeed())
	g.Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal("operator:1"))
}
