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
	"context"
	"errors"
	"strings"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Start each case with a newly created MO. The main reconciler must publish the
// selected baseline and the runtime reconciler must see its Deployment roll out.
func publishReadyOperator(t *testing.T) (*MiddlewareOperatorReconciler, *v1.MiddlewareOperator) {
	t.Helper()
	g := NewWithT(t)
	s := runtime.NewScheme()
	g.Expect(clientgoscheme.AddToScheme(s)).To(Succeed())
	g.Expect(v1.AddToScheme(s)).To(Succeed())
	cli := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(&v1.MiddlewareOperator{}, &v1.MiddlewarePackage{}, &v1.MiddlewareOperatorBaseline{}).WithInterceptorFuncs(interceptor.Funcs{
		// The API server assigns identities to the package, its switch journal
		// and published objects. Owner references and cleanup depend on them.
		Create: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetUID() == "" {
				obj.SetUID(uuid.NewUUID())
			}
			return next.Create(ctx, obj, opts...)
		},
	}).Build()
	r := &MiddlewareOperatorReconciler{Client: cli, Scheme: s, Recorder: record.NewFakeRecorder(64)}
	return r, createReadyOperator(t, r, "Redis", "test")
}

func createReadyOperator(t *testing.T, r *MiddlewareOperatorReconciler, component, namespace string) *v1.MiddlewareOperator {
	t.Helper()
	g := NewWithT(t)
	ctx := t.Context()
	cli := r.Client
	archive := installOperatorTestPackage(t, r, component, "1", false)
	name := strings.ToLower(component)
	mo := &v1.MiddlewareOperator{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name + "-controller", Generation: 1, Labels: map[string]string{
			v1.LabelPackageName: archive.Name, v1.LabelPackageVersion: "1", v1.LabelComponent: component,
		}},
		Spec: v1.MiddlewareOperatorSpec{Baseline: name + "-operator-standard"},
	}
	g.Expect(cli.Create(ctx, mo)).To(Succeed())
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mo)}
	t.Cleanup(func() {
		k8s.MiddlewareOperatorCache.Delete(req.String())
	})
	res, err := r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.Requeue).To(BeTrue())
	g.Expect(cli.Get(ctx, req.NamespacedName, mo)).To(Succeed())
	g.Expect(mo.Finalizers).To(ContainElement(v1.FinalizerMiddlewareOperator))
	dep := &appsv1.Deployment{}
	g.Expect(apierrors.IsNotFound(cli.Get(ctx, req.NamespacedName, dep))).To(BeTrue(), "finalizer must precede child writes")

	_, err = r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cli.Get(ctx, req.NamespacedName, mo)).To(Succeed())
	for _, typ := range []string{v1.CondTypeChecked, v1.CondTypeBuildExtraResource, v1.CondTypeApplyRBAC, v1.CondTypeApplyOperator} {
		condition := meta.FindStatusCondition(mo.Status.Conditions, typ)
		g.Expect(condition).NotTo(BeNil(), typ)
		g.Expect(condition.Status).To(Equal(metav1.ConditionTrue), typ)
		g.Expect(condition.ObservedGeneration).To(Equal(mo.Generation), typ)
	}
	g.Expect(mo.Status.State).To(Equal(v1.StateAvailable))
	g.Expect(mo.Status.ObservedGeneration).To(Equal(mo.Generation))
	g.Expect(cli.Get(ctx, req.NamespacedName, dep)).To(Succeed())
	g.Expect(metav1.IsControlledBy(dep, mo)).To(BeTrue())
	g.Expect(dep.Spec.Template.Spec.Containers).To(HaveLen(1))
	g.Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal("operator:1"))

	// Kubernetes owns Deployment.status. Drive the observed rollout through
	// the same owner mapping used by the controller's Deployment watch.
	rr := &MiddlewareOperatorRuntimeReconciler{Client: cli, Scheme: r.Scheme}
	requests := runtimeDeploymentRequests(ctx, dep)
	g.Expect(requests).To(HaveLen(1))
	_, err = rr.Reconcile(ctx, requests[0])
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cli.Get(ctx, req.NamespacedName, mo)).To(Succeed())
	g.Expect(mo.Status.Ready).To(BeFalse())
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	g.Expect(cli.Status().Update(ctx, dep)).To(Succeed())
	_, err = rr.Reconcile(ctx, requests[0])
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cli.Get(ctx, req.NamespacedName, mo)).To(Succeed())
	g.Expect(mo.Status.Ready).To(BeTrue())
	g.Expect(mo.Status.OperatorAvailable).To(Equal("1/1"))
	g.Expect(mo.Status.Runtime).To(Equal("Ready"))
	return mo
}

// An API interruption during operator cleanup must leave the finalizer in place.
// A later reconciliation finishes deleting the Deployment and cluster-scoped RBAC.
func TestOperatorFinalizerRetriesCleanup(t *testing.T) {
	g := NewWithT(t)
	r, mo := publishReadyOperator(t)
	ctx := t.Context()
	key := client.ObjectKeyFromObject(mo)
	global := client.ObjectKey{Name: mo.Name}
	for _, obj := range []client.Object{&rbacv1.ClusterRole{}, &rbacv1.ClusterRoleBinding{}} {
		g.Expect(r.Get(ctx, global, obj)).To(Succeed())
	}
	g.Expect(r.Get(ctx, key, &corev1.ServiceAccount{})).To(Succeed())

	g.Expect(r.Delete(ctx, mo)).To(Succeed())
	interrupted := errors.New("deployment delete connection interrupted")
	base := r.Client
	watchClient, ok := base.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	r.Client = interceptor.NewClient(watchClient, interceptor.Funcs{
		Delete: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetObjectKind().GroupVersionKind() == appsv1.SchemeGroupVersion.WithKind("Deployment") {
				return interrupted
			}
			return next.Delete(ctx, obj, opts...)
		},
	})
	req := ctrl.Request{NamespacedName: key}
	_, err := r.Reconcile(ctx, req)
	g.Expect(err).To(MatchError(interrupted))
	g.Expect(r.Get(ctx, key, mo)).To(Succeed())
	g.Expect(mo.DeletionTimestamp).NotTo(BeNil())
	g.Expect(mo.Finalizers).To(ContainElement(v1.FinalizerMiddlewareOperator))
	g.Expect(r.Get(ctx, key, &appsv1.Deployment{})).To(Succeed())

	r.Client = base
	_, err = r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	for _, obj := range []client.Object{&v1.MiddlewareOperator{}, &appsv1.Deployment{}, &corev1.ServiceAccount{}} {
		g.Expect(apierrors.IsNotFound(r.Get(ctx, key, obj))).To(BeTrue(), "%T", obj)
	}
	for _, obj := range []client.Object{&rbacv1.ClusterRole{}, &rbacv1.ClusterRoleBinding{}} {
		g.Expect(apierrors.IsNotFound(r.Get(ctx, global, obj))).To(BeTrue(), "%T", obj)
	}
	g.Expect(r.Get(ctx, client.ObjectKey{Name: mo.Spec.Baseline}, &v1.MiddlewareOperatorBaseline{})).To(Succeed())
}

// Losing a delete request after publication must leave the MID available for retry.
func TestMiddlewareFinalizerRetriesPrimaryDeletion(t *testing.T) {
	g := NewWithT(t)
	f := newRebuildFixture(t)
	ctx := f.ctx
	mid, live := f.publishNewInstance(t)
	key := client.ObjectKeyFromObject(mid)
	req := ctrl.Request{NamespacedName: key}
	g.Expect(f.cli.Delete(ctx, mid)).To(Succeed())
	interrupted := errors.New("primary delete connection interrupted")
	watchClient, ok := f.cli.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	f.r.Client = interceptor.NewClient(watchClient, interceptor.Funcs{
		Delete: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetObjectKind().GroupVersionKind() == f.primary.GroupVersionKind() {
				return interrupted
			}
			return next.Delete(ctx, obj, opts...)
		},
	})
	_, err := f.r.Reconcile(ctx, req)
	g.Expect(err).To(MatchError(interrupted))
	g.Expect(f.cli.Get(ctx, key, mid)).To(Succeed())
	g.Expect(mid.DeletionTimestamp).NotTo(BeNil())
	g.Expect(mid.Finalizers).To(ContainElement(v1.FinalizerMiddleware))
	g.Expect(f.cli.Get(ctx, key, live)).To(Succeed())
	g.Expect(metav1.IsControlledBy(live, mid)).To(BeTrue())

	f.r.Client = f.cli
	k8s.MiddlewareCache.Set(key.String(), *mid.DeepCopy())
	t.Cleanup(func() { k8s.MiddlewareCache.Delete(key.String()) })
	_, err = f.r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	_, stillCached := k8s.MiddlewareCache.Get(key.String())
	g.Expect(stillCached).To(BeFalse(), "MiddlewareCache entry should be evicted after deletion")
	g.Expect(apierrors.IsNotFound(f.cli.Get(ctx, key, live))).To(BeTrue(), "primary")
	g.Expect(apierrors.IsNotFound(f.cli.Get(ctx, key, mid))).To(BeTrue(), "owner")
	g.Expect(f.cli.Get(ctx, client.ObjectKeyFromObject(f.baseline), &v1.MiddlewareBaseline{})).To(Succeed())
	g.Expect(f.cli.Get(ctx, client.ObjectKeyFromObject(f.primary), f.primary)).To(Succeed(), "neighbor using the same baseline")
}

// If cleanup loses an update race, its retry must leave a new object with
// the same name alone, even when the replacement has the same finalizer.
func TestFinalizerRetrySkipsReplacement(t *testing.T) {
	for _, operator := range []bool{false, true} {
		finalizer := v1.FinalizerMiddleware
		if operator {
			finalizer = v1.FinalizerMiddlewareOperator
		}
		t.Run(finalizer, func(t *testing.T) {
			g := NewWithT(t)
			now := metav1.Now()
			meta := metav1.ObjectMeta{Name: "recreated", Namespace: "test", UID: "old",
				Finalizers: []string{finalizer}, DeletionTimestamp: &now}
			key := client.ObjectKey{Name: meta.Name, Namespace: meta.Namespace}
			t.Cleanup(func() {
				k8s.MiddlewareCache.Delete(key.String())
				k8s.MiddlewareOperatorCache.Delete(key.String())
			})
			reads, writes := 0, 0
			cli := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, got client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					g.Expect(got).To(Equal(key))
					reads++
					obj.SetFinalizers([]string{finalizer})
					obj.SetUID(meta.UID)
					if reads > 1 {
						obj.SetUID("replacement")
					}
					return nil
				},
				Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
					writes++
					g.Expect(obj.GetUID()).To(Equal(meta.UID))
					g.Expect(obj.GetFinalizers()).NotTo(ContainElement(finalizer))
					return apierrors.NewConflict(v1.GroupVersion.WithResource("owners").GroupResource(), key.Name, errors.New("recreated"))
				},
			}).Build()
			recorder := record.NewFakeRecorder(1)
			if operator {
				meta.Annotations = map[string]string{v1.LabelNoOperator: "true"}
				r := &MiddlewareOperatorReconciler{Client: cli, Recorder: recorder}
				g.Expect(r.deleteMiddlewareOperator(t.Context(), &v1.MiddlewareOperator{ObjectMeta: meta})).To(Succeed())
			} else {
				r := &MiddlewareReconciler{Client: cli, Recorder: recorder}
				g.Expect(r.deleteMiddleware(t.Context(), &v1.Middleware{ObjectMeta: meta})).To(Succeed())
			}
			g.Expect(reads).To(Equal(2))
			g.Expect(writes).To(Equal(1))
		})
	}
}
