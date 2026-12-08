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

package k8s

import (
	"context"
	"net/http"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestUpdateMiddlewareStatusPreservesCustomResources(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}

	live := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "middleware"},
		Status: v1.MiddlewareStatus{
			CustomResources: v1.CustomResources{
				Phase:    v1.PhaseRunning,
				Replicas: 3,
				Reason:   "all replicas are ready",
			},
			State:  v1.StateUnavailable,
			Reason: "old controller state",
			RenderedConfigurationResources: []v1.RenderedConfigurationResource{{
				ConfigurationName: "old-config",
				Version:           "v1",
				Kind:              "ConfigMap",
				Name:              "old-config",
			}},
			RenderedConfigurationResourcesGeneration: 2,
			PendingConfigurationWrite:                &v1.PendingConfigurationWrite{ID: "started"},
		},
	}
	desired := live.DeepCopy()
	desired.Status.State = v1.StateAvailable
	desired.Status.Reason = "controller reconciliation completed"
	desired.Status.CustomResources = v1.CustomResources{Phase: v1.PhaseCreating}
	desired.Status.RenderedConfigurationResources = []v1.RenderedConfigurationResource{{
		ConfigurationName: "new-config",
		Version:           "v1",
		Kind:              "ConfigMap",
		Name:              "new-config",
	}}
	desired.Status.PendingConfigurationWrite = nil
	// Status can be written by another handler within the same owner generation.
	desired.Status.RenderedConfigurationResourcesGeneration = 2

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1.Middleware{}).
		WithObjects(live).
		Build()

	if err := UpdateMiddlewareStatus(context.Background(), cli, desired); err != nil {
		t.Fatalf("UpdateMiddlewareStatus() error = %v", err)
	}

	var stored v1.Middleware
	if err := cli.Get(context.Background(), client.ObjectKey{Name: live.Name, Namespace: live.Namespace}, &stored); err != nil {
		t.Fatalf("get stored Middleware: %v", err)
	}
	if got := stored.Status.CustomResources.Phase; got != v1.PhaseRunning {
		t.Fatalf("customResources.phase = %q, want %q", got, v1.PhaseRunning)
	}
	if got := stored.Status.CustomResources.Replicas; got != 3 {
		t.Fatalf("customResources.replicas = %d, want 3", got)
	}
	if got := stored.Status.State; got != v1.StateAvailable {
		t.Fatalf("state = %q, want %q", got, v1.StateAvailable)
	}
	if got := stored.Status.Reason; got != "controller reconciliation completed" {
		t.Fatalf("reason = %q, want controller reconciliation completed", got)
	}
	if got := stored.Status.RenderedConfigurationResourcesGeneration; got != 2 {
		t.Fatalf("renderedConfigurationResourcesGeneration = %d, want 2", got)
	}
	if got := stored.Status.RenderedConfigurationResources; len(got) != 1 || got[0].ConfigurationName != "old-config" {
		t.Fatalf("renderedConfigurationResources = %#v, want persisted inventory", got)
	}
	if got := stored.Status.PendingConfigurationWrite; got == nil || got.ID != "started" {
		t.Fatalf("lost pending Configuration write: %#v", got)
	}
}

func TestUpdateMiddlewareStatusPreservesNewerRenderedConfigurationInventory(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	live := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "middleware"},
		Status: v1.MiddlewareStatus{
			RenderedConfigurationResources: []v1.RenderedConfigurationResource{{
				ConfigurationName: "newer-config",
				Version:           "v1",
				Kind:              "ConfigMap",
				Name:              "newer-config",
			}},
			RenderedConfigurationResourcesGeneration: 8,
		},
	}
	desired := live.DeepCopy()
	desired.Status.RenderedConfigurationResources = nil
	desired.Status.RenderedConfigurationResourcesGeneration = 7

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1.Middleware{}).
		WithObjects(live).
		Build()
	if err := UpdateMiddlewareStatus(context.Background(), cli, desired); err != nil {
		t.Fatalf("UpdateMiddlewareStatus() error = %v", err)
	}

	var stored v1.Middleware
	if err := cli.Get(context.Background(), client.ObjectKey{Name: live.Name, Namespace: live.Namespace}, &stored); err != nil {
		t.Fatalf("get stored Middleware: %v", err)
	}
	if got := stored.Status.RenderedConfigurationResourcesGeneration; got != 8 {
		t.Fatalf("renderedConfigurationResourcesGeneration = %d, want 8", got)
	}
	if got := stored.Status.RenderedConfigurationResources; len(got) != 1 || got[0].ConfigurationName != "newer-config" {
		t.Fatalf("renderedConfigurationResources = %#v, want newer live inventory", got)
	}
}

func TestUpdateMiddlewareStatusPreservesCurrentPauseAndOverrideReferences(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	live := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "middleware"},
		Status: v1.MiddlewareStatus{
			ReconcilePause: &v1.ReconcilePauseStatus{
				SnapshotSecret: "pause-snapshot-secret",
				Hash:           "pause-snapshot",
			},
			ReconcileOverridesSecret: "adopted-overrides",
		},
	}
	stale := live.DeepCopy()
	stale.Status.ReconcilePause = nil
	stale.Status.ReconcileOverridesSecret = ""
	stale.Status.State = v1.StateAvailable
	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1.Middleware{}).
		WithObjects(live).
		Build()

	if err := UpdateMiddlewareStatus(context.Background(), cli, stale); err != nil {
		t.Fatalf("UpdateMiddlewareStatus() error = %v", err)
	}
	var stored v1.Middleware
	if err := cli.Get(context.Background(), client.ObjectKey{Name: live.Name, Namespace: live.Namespace}, &stored); err != nil {
		t.Fatalf("get stored Middleware: %v", err)
	}
	if stored.Status.ReconcilePause == nil || stored.Status.ReconcilePause.Hash != "pause-snapshot" {
		t.Fatalf("pause snapshot was lost: %#v", stored.Status.ReconcilePause)
	}
	if stored.Status.ReconcileOverridesSecret != "adopted-overrides" {
		t.Fatalf("override reference was lost: %q", stored.Status.ReconcileOverridesSecret)
	}

	if err := PatchMiddlewareStatusFields(context.Background(), cli, live.Name, live.Namespace, func(status *v1.MiddlewareStatus) {
		status.ReconcilePause = nil
		status.ReconcileOverridesSecret = ""
	}); err != nil {
		t.Fatalf("PatchMiddlewareStatusFields() clear error = %v", err)
	}
	stale.Status.ReconcilePause = stored.Status.ReconcilePause
	stale.Status.ReconcileOverridesSecret = stored.Status.ReconcileOverridesSecret
	if err := UpdateMiddlewareStatus(context.Background(), cli, stale); err != nil {
		t.Fatalf("stale UpdateMiddlewareStatus() error = %v", err)
	}
	stored = v1.Middleware{}
	if err := cli.Get(context.Background(), client.ObjectKey{Name: live.Name, Namespace: live.Namespace}, &stored); err != nil {
		t.Fatalf("get cleared Middleware: %v", err)
	}
	if stored.Status.ReconcilePause != nil {
		t.Fatalf("stale status write restored cleared pause snapshot: %#v", stored.Status.ReconcilePause)
	}
	if stored.Status.ReconcileOverridesSecret != "" {
		t.Fatalf("stale status write restored cleared override reference: %q", stored.Status.ReconcileOverridesSecret)
	}
}

func TestControllerStatusCannotMarkReplacementProcessed(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	meta := metav1.ObjectMeta{Name: "reused", Namespace: "ns", Generation: 1, UID: "replacement"}
	mid := &v1.Middleware{ObjectMeta: meta}
	mo := &v1.MiddlewareOperator{ObjectMeta: meta}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(mid, mo).WithObjects(mid, mo).Build()
	staleMid := mid.DeepCopy()
	staleMid.UID = "old-owner"
	staleMid.Status.ObservedGeneration = 8
	staleMO := mo.DeepCopy()
	staleMO.UID = "old-owner"
	staleMO.Status.ObservedGeneration = 8
	if err := UpdateMiddlewareStatus(t.Context(), c, staleMid); err == nil {
		t.Fatal("stale Middleware status accepted")
	}
	if err := UpdateMiddlewareOperatorStatus(t.Context(), c, staleMO); err == nil {
		t.Fatal("stale MiddlewareOperator status accepted")
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(mid), mid); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(mo), mo); err != nil {
		t.Fatal(err)
	}
	if mid.Status.ObservedGeneration != 0 || mo.Status.ObservedGeneration != 0 {
		t.Fatal("replacement was marked processed")
	}
}

func TestUpdateMiddlewareActionBaselineStatus_UsesStatusAPIReaderOnConflictRetry(t *testing.T) {
	origReader := getStatusAPIReader()
	t.Cleanup(func() {
		SetStatusAPIReader(origReader)
	})

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	live := &v1.MiddlewareActionBaseline{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "mab-retry",
			Generation:      2,
			ResourceVersion: "10",
		},
	}

	// Simulate fresh APIReader reading from the real server store while staleCli's
	// local cache returns rv=10 on Get.
	backing := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1.MiddlewareActionBaseline{}).
		WithObjects(live).
		Build()
	SetStatusAPIReader(backing)

	staleCli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1.MiddlewareActionBaseline{}).
		WithObjects(live).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, _ client.Client, _ string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if obj.GetResourceVersion() == "10" {
					// Simulate another writer advancing rv to 11 on the real server while staleCli's cache stays at rv=10.
					var bump v1.MiddlewareActionBaseline
					if err := backing.Get(ctx, client.ObjectKey{Name: obj.GetName()}, &bump); err == nil {
						bump.Status.State = v1.StateUpdating
						_ = backing.Status().Update(ctx, &bump)
					}
					return apierrors.NewConflict(schema.GroupResource{Group: "middleware.cn", Resource: "middlewareactionbaselines"}, obj.GetName(), http.ErrAbortHandler)
				}
				return backing.Status().Update(ctx, obj, opts...)
			},
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				// Stale informer cache always returns old rv=10.
				if mab, ok := obj.(*v1.MiddlewareActionBaseline); ok {
					live.DeepCopyInto(mab)
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	desired := live.DeepCopy()
	desired.Status.State = v1.StateAvailable
	if err := UpdateMiddlewareActionBaselineStatus(t.Context(), staleCli, desired); err != nil {
		t.Fatalf("UpdateMiddlewareActionBaselineStatus() error = %v", err)
	}

	var stored v1.MiddlewareActionBaseline
	if err := backing.Get(t.Context(), client.ObjectKey{Name: "mab-retry"}, &stored); err != nil {
		t.Fatalf("get updated MiddlewareActionBaseline: %v", err)
	}
	if stored.Status.State != v1.StateAvailable || stored.Status.ObservedGeneration != 2 {
		t.Fatalf("unexpected persisted status after retry: %#v", stored.Status)
	}
}

func TestGetMiddlewareFresh_PrefersStatusAPIReader(t *testing.T) {
	origReader := getStatusAPIReader()
	t.Cleanup(func() {
		SetStatusAPIReader(origReader)
	})

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	freshObj := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "fresh-mid",
			Namespace:       "ns",
			ResourceVersion: "20",
			Annotations:     map[string]string{v1.AnnotationOppositeClusterId: "fresh-cluster"},
		},
	}
	staleObj := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "fresh-mid",
			Namespace:       "ns",
			ResourceVersion: "10",
		},
	}

	backing := fake.NewClientBuilder().WithScheme(scheme).WithObjects(freshObj).Build()
	staleCli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(staleObj).Build()
	SetStatusAPIReader(backing)

	got, err := GetMiddlewareFresh(t.Context(), staleCli, "fresh-mid", "ns")
	if err != nil {
		t.Fatalf("GetMiddlewareFresh() error = %v", err)
	}
	if got.ResourceVersion != "20" || got.Annotations[v1.AnnotationOppositeClusterId] != "fresh-cluster" {
		t.Fatalf("GetMiddlewareFresh() read stale object: rv=%q annotations=%v", got.ResourceVersion, got.Annotations)
	}
}

func TestPatchMiddlewareStatusFields_UsesStatusAPIReaderOnFirstAttempt(t *testing.T) {
	origReader := getStatusAPIReader()
	t.Cleanup(func() {
		SetStatusAPIReader(origReader)
	})

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	live := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "patch-mid",
			Namespace:       "ns",
			ResourceVersion: "11",
		},
	}
	backing := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1.Middleware{}).
		WithObjects(live).
		Build()
	SetStatusAPIReader(backing)

	staleCli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1.Middleware{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				t.Fatalf("unexpected fallback read on stale client for %v", key)
				return nil
			},
			SubResourceUpdate: func(ctx context.Context, _ client.Client, _ string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				return backing.Status().Update(ctx, obj, opts...)
			},
		}).
		Build()

	if err := PatchMiddlewareStatusFields(t.Context(), staleCli, "patch-mid", "ns", func(status *v1.MiddlewareStatus) {
		status.CustomResources.Phase = v1.PhaseRunning
	}); err != nil {
		t.Fatalf("PatchMiddlewareStatusFields() error = %v", err)
	}

	var stored v1.Middleware
	if err := backing.Get(t.Context(), client.ObjectKey{Name: "patch-mid", Namespace: "ns"}, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.CustomResources.Phase != v1.PhaseRunning {
		t.Fatalf("phase = %q, want %q", stored.Status.CustomResources.Phase, v1.PhaseRunning)
	}
}
