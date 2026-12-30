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
	"errors"
	"strings"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/middlewarebaseline"
	"github.com/harmonycloud/opensaola/internal/service/middlewareoperatorbaseline"
	"github.com/harmonycloud/opensaola/internal/service/watcher"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newConvergenceScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := v1.AddToScheme(s); err != nil {
		t.Fatalf("add v1 scheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	if err := appsv1.AddToScheme(s); err != nil {
		t.Fatalf("add appsv1 scheme: %v", err)
	}
	return s
}

func registerInertCRWatcher(t *testing.T, gvk schema.GroupVersionKind, namespace string) {
	t.Helper()
	cw := watcher.NewCRWatcher(gvk, namespace)
	watcher.CustomResourceWatcherMap.Store(cw.GetKey(), cw)
	t.Cleanup(func() {
		cw.Stop()
		watcher.CustomResourceWatcherMap.CompareAndDelete(cw.GetKey(), cw)
	})
}

func TestMiddlewareReconcile_ConvergesStatusInSingleUpdate(t *testing.T) {
	apply.ConfigureManagedResources(nil)
	apply.ConfigureResourceIntents(controllerPauseTestSchemas{})
	middlewarebaseline.BaselineCache.Clear()
	t.Cleanup(func() {
		apply.ConfigureManagedResources(nil)
		apply.ConfigureResourceIntents(nil)
		middlewarebaseline.BaselineCache.Clear()
	})

	scheme := newConvergenceScheme(t)
	gvk := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	const (
		ns      = "conv-ns"
		pkgName = "pkg-conv-mid"
		mbName  = "mb-conv"
		midName = "mid-conv"
	)
	registerInertCRWatcher(t, gvk, ns)

	mb := &v1.MiddlewareBaseline{
		ObjectMeta: metav1.ObjectMeta{
			Name:   mbName,
			Labels: map[string]string{v1.LabelPackageName: pkgName},
		},
		Spec: v1.MiddlewareBaselineSpec{
			GVK:        v1.GVK{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind},
			Parameters: runtime.RawExtension{Raw: []byte(`{"replicas":1,"selector":{"matchLabels":{"app":"mid-conv"}},"template":{"metadata":{"labels":{"app":"mid-conv"}},"spec":{"containers":[{"name":"app","image":"nginx:1.25"}]}}}`)},
		},
	}
	mid := &v1.Middleware{
		TypeMeta: metav1.TypeMeta{APIVersion: v1.GroupVersion.String(), Kind: "Middleware"},
		ObjectMeta: metav1.ObjectMeta{
			Name:       midName,
			Namespace:  ns,
			UID:        "mid-conv-uid",
			Generation: 1,
			Finalizers: []string{v1.FinalizerMiddleware},
			Labels:     map[string]string{v1.LabelPackageName: pkgName},
		},
		Spec: v1.MiddlewareSpec{
			Baseline:   mbName,
			Necessary:  runtime.RawExtension{Raw: []byte(`{}`)},
			Parameters: runtime.RawExtension{Raw: []byte(`{}`)},
		},
	}
	t.Cleanup(func() {
		k8s.MiddlewareCache.Delete(client.ObjectKeyFromObject(mid).String())
	})

	type statusUpdateObservation struct {
		state v1.State
		phase v1.Phase
	}
	var recordedUpdates []statusUpdateObservation
	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1.Middleware{}).
		WithObjects(mb, mid).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := next.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if _, ok := obj.(*v1.Middleware); ok {
					obj.GetObjectKind().SetGroupVersionKind(v1.GroupVersion.WithKind("Middleware"))
				}
				return nil
			},
			Create: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetObjectKind().GroupVersionKind() == gvk && len((&client.CreateOptions{}).ApplyOptions(opts).DryRun) == 0 && obj.GetUID() == "" {
					obj.SetUID(uuid.NewUUID())
				}
				return next.Create(ctx, obj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, next client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if updatedMid, ok := obj.(*v1.Middleware); ok {
					recordedUpdates = append(recordedUpdates, statusUpdateObservation{
						state: updatedMid.Status.State,
						phase: updatedMid.Status.CustomResources.Phase,
					})
				}
				return next.SubResource(subResourceName).Update(ctx, obj, opts...)
			},
		}).Build()

	r := &MiddlewareReconciler{
		Client:   cli,
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(20),
	}

	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mid)}
	res, err := r.Reconcile(t.Context(), req)
	if err != nil {
		t.Fatalf("first Reconcile() error = %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("expected steady-state fallback RequeueAfter on converged publish, got %+v", res)
	}
	// Publish performs only the immediate Creating phase checkpoint plus one final controller convergence update.
	if len(recordedUpdates) != 2 {
		t.Fatalf("SubResourceUpdate calls = %d (%+v), want 2", len(recordedUpdates), recordedUpdates)
	}
	if recordedUpdates[0].phase != v1.PhaseCreating || recordedUpdates[0].state != "" {
		t.Fatalf("expected call #1 to be Creating seed without State, got %+v", recordedUpdates[0])
	}
	if recordedUpdates[1].state != v1.StateAvailable {
		t.Fatalf("expected call #2 to converge State=Available, got %+v", recordedUpdates[1])
	}

	var stored v1.Middleware
	if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mid), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.State != v1.StateAvailable || stored.Status.ObservedGeneration != 1 {
		t.Fatalf("unexpected persisted status: state=%s observedGen=%d reason=%q", stored.Status.State, stored.Status.ObservedGeneration, stored.Status.Reason)
	}
	for _, condType := range []string{v1.CondTypeChecked, v1.CondTypeTemplateParseWithBaseline, v1.CondTypeBuildExtraResource, v1.CondTypeApplyCluster} {
		cond := meta.FindStatusCondition(stored.Status.Conditions, condType)
		if cond == nil || cond.Status != metav1.ConditionTrue || cond.ObservedGeneration != 1 {
			t.Fatalf("expected %s=True at generation 1, got %#v", condType, cond)
		}
	}

	// Second reconcile at steady state must not emit any redundant status update.
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}
	if len(recordedUpdates) != 2 {
		t.Fatalf("SubResourceUpdate calls after steady-state reconcile = %d, want 2", len(recordedUpdates))
	}
}

func TestMiddlewareOperatorReconcile_ConvergesStatusInSingleUpdateAndRetriesError(t *testing.T) {
	deployJSON := `{"spec":{"replicas":1,"selector":{"matchLabels":{"app":"conv-op"}},"template":{"metadata":{"labels":{"app":"conv-op"}},"spec":{"containers":[{"name":"operator","image":"nginx:1.25"}]}}}}`

	newOperatorFixture := func(t *testing.T, name string, injectFuncs interceptor.Funcs) (*MiddlewareOperatorReconciler, client.Client, *v1.MiddlewareOperator) {
		t.Helper()
		apply.ConfigureManagedResources(nil)
		apply.ConfigureResourceIntents(controllerPauseTestSchemas{})
		middlewareoperatorbaseline.OperatorBaselineCache.Clear()
		t.Cleanup(func() {
			apply.ConfigureManagedResources(nil)
			apply.ConfigureResourceIntents(nil)
			middlewareoperatorbaseline.OperatorBaselineCache.Clear()
		})

		scheme := newConvergenceScheme(t)
		const (
			ns      = "conv-op-ns"
			pkgName = "pkg-conv-mo"
			mobName = "mob-conv"
		)
		mob := &v1.MiddlewareOperatorBaseline{
			ObjectMeta: metav1.ObjectMeta{
				Name:   mobName,
				Labels: map[string]string{v1.LabelPackageName: pkgName},
			},
			Spec: v1.MiddlewareOperatorBaselineSpec{
				GVKs:       []v1.GVK{{Name: "v1", Group: "apps", Version: "v1", Kind: "Deployment"}},
				Deployment: &runtime.RawExtension{Raw: []byte(deployJSON)},
			},
		}
		mo := &v1.MiddlewareOperator{
			TypeMeta: metav1.TypeMeta{APIVersion: v1.GroupVersion.String(), Kind: "MiddlewareOperator"},
			ObjectMeta: metav1.ObjectMeta{
				Name:       name,
				Namespace:  ns,
				UID:        types.UID("mo-conv-uid-" + name),
				Generation: 1,
				Finalizers: []string{v1.FinalizerMiddlewareOperator},
				Labels:     map[string]string{v1.LabelPackageName: pkgName},
			},
			Spec: v1.MiddlewareOperatorSpec{
				Baseline: mobName,
				Globe:    &runtime.RawExtension{Raw: []byte(`{}`)},
			},
		}
		t.Cleanup(func() {
			k8s.MiddlewareOperatorCache.Delete(client.ObjectKeyFromObject(mo).String())
		})

		base := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&v1.MiddlewareOperator{}).
			WithObjects(mob, mo).
			Build()
		cli := interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := next.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if _, ok := obj.(*v1.MiddlewareOperator); ok {
					obj.GetObjectKind().SetGroupVersionKind(v1.GroupVersion.WithKind("MiddlewareOperator"))
				}
				return nil
			},
			Create: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetUID() == "" {
					obj.SetUID(uuid.NewUUID())
				}
				if injectFuncs.Create != nil {
					return injectFuncs.Create(ctx, next, obj, opts...)
				}
				return next.Create(ctx, obj, opts...)
			},
			SubResourcePatch: func(ctx context.Context, next client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
				if injectFuncs.SubResourcePatch != nil {
					return injectFuncs.SubResourcePatch(ctx, next, sub, obj, p, opts...)
				}
				return next.SubResource(sub).Patch(ctx, obj, p, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, next client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if injectFuncs.SubResourceUpdate != nil {
					return injectFuncs.SubResourceUpdate(ctx, next, subResourceName, obj, opts...)
				}
				return next.SubResource(subResourceName).Update(ctx, obj, opts...)
			},
		})
		r := &MiddlewareOperatorReconciler{
			Client:   cli,
			Scheme:   scheme,
			Recorder: record.NewFakeRecorder(20),
		}
		return r, cli, mo
	}

	t.Run("converges publish in single status update", func(t *testing.T) {
		var statusUpdateCalls int
		r, cli, mo := newOperatorFixture(t, "op-single", interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, next client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				statusUpdateCalls++
				return next.SubResource(sub).Update(ctx, obj, opts...)
			},
		})

		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mo)}
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatalf("first Reconcile() error = %v", err)
		}
		if statusUpdateCalls != 1 {
			t.Fatalf("SubResourceUpdate calls = %d, want 1", statusUpdateCalls)
		}

		var stored v1.MiddlewareOperator
		if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &stored); err != nil {
			t.Fatal(err)
		}
		if stored.Status.State != v1.StateAvailable || stored.Status.ObservedGeneration != 1 {
			t.Fatalf("unexpected persisted status: state=%s observedGen=%d reason=%q", stored.Status.State, stored.Status.ObservedGeneration, stored.Status.Reason)
		}
		for _, condType := range []string{v1.CondTypeChecked, v1.CondTypeBuildExtraResource, v1.CondTypeApplyRBAC, v1.CondTypeApplyOperator} {
			cond := meta.FindStatusCondition(stored.Status.Conditions, condType)
			if cond == nil || cond.Status != metav1.ConditionTrue || cond.ObservedGeneration != 1 {
				t.Fatalf("expected %s=True at generation 1, got %#v", condType, cond)
			}
		}
	})

	t.Run("retries on defer status error while preserving configuration patch checkpoint", func(t *testing.T) {
		statusErr := errors.New("status write interrupted")
		failStatus := true
		var statusPatchCalls int
		var statusUpdateCalls int
		r, cli, mo := newOperatorFixture(t, "op-retry", interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, next client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
				statusPatchCalls++
				return next.SubResource(sub).Patch(ctx, obj, p, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, next client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				statusUpdateCalls++
				if failStatus {
					return statusErr
				}
				return next.SubResource(sub).Update(ctx, obj, opts...)
			},
		})

		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mo)}
		if _, err := r.Reconcile(t.Context(), req); !errors.Is(err, statusErr) {
			t.Fatalf("expected Reconcile() to return status error %v, got %v", statusErr, err)
		}
		if statusPatchCalls == 0 {
			t.Fatal("expected SubResourcePatch checkpoint to run before defer status write")
		}
		if statusUpdateCalls != 1 {
			t.Fatalf("SubResourceUpdate calls on failed reconcile = %d, want 1", statusUpdateCalls)
		}
		var midErrStored v1.MiddlewareOperator
		if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &midErrStored); err != nil {
			t.Fatal(err)
		}
		if midErrStored.Status.RenderedConfigurationResourcesGeneration != 1 || midErrStored.Status.ObservedGeneration != 0 {
			t.Fatalf("unexpected status after interrupted status update: %+v", midErrStored.Status)
		}

		failStatus = false
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatalf("retry Reconcile() error = %v", err)
		}
		var converged v1.MiddlewareOperator
		if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &converged); err != nil {
			t.Fatal(err)
		}
		if converged.Status.State != v1.StateAvailable || converged.Status.ObservedGeneration != 1 {
			t.Fatalf("unexpected converged status after retry: %+v", converged.Status)
		}
	})

	t.Run("handleDeployment missing deployment persists status on failure and recovery", func(t *testing.T) {
		failCreate := false
		createErr := errors.New("deployment create denied")
		r, cli, mo := newOperatorFixture(t, "op-regen", interceptor.Funcs{
			Create: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				_, isTypedDep := obj.(*appsv1.Deployment)
				if failCreate && (isTypedDep || obj.GetObjectKind().GroupVersionKind().Kind == "Deployment") {
					return createErr
				}
				return next.Create(ctx, obj, opts...)
			},
		})

		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mo)}
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatalf("initial Reconcile() error = %v", err)
		}
		// Delete the owned Deployment and verify handleDeployment recovers cleanly and updates status.
		dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: mo.Name, Namespace: mo.Namespace}}
		if err := cli.Delete(t.Context(), dep); err != nil {
			t.Fatal(err)
		}
		if err := r.handleDeployment(t.Context(), req); err != nil {
			t.Fatalf("recovery handleDeployment() error = %v", err)
		}
		var recoveredMO v1.MiddlewareOperator
		if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &recoveredMO); err != nil {
			t.Fatal(err)
		}
		cond := meta.FindStatusCondition(recoveredMO.Status.Conditions, v1.CondTypeApplyOperator)
		if cond == nil || cond.Status != metav1.ConditionTrue {
			t.Fatalf("expected ApplyOperator=True persisted on regeneration recovery, got %#v", cond)
		}

		// Delete again with failing Create: handleDeployment must persist ApplyOperator=False while returning the error.
		if err := cli.Delete(t.Context(), dep); err != nil {
			t.Fatal(err)
		}
		failCreate = true
		err := r.handleDeployment(t.Context(), req)
		if err == nil || !strings.Contains(err.Error(), "deployment create denied") {
			t.Fatalf("expected regeneration error containing createErr, got %v", err)
		}
		var failedMO v1.MiddlewareOperator
		if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &failedMO); err != nil {
			t.Fatal(err)
		}
		cond = meta.FindStatusCondition(failedMO.Status.Conditions, v1.CondTypeApplyOperator)
		if cond == nil || cond.Status != metav1.ConditionFalse {
			t.Fatalf("expected ApplyOperator=False persisted on regeneration failure, got %#v", cond)
		}
	})
}
