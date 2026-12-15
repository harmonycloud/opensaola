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

package synchronizer

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/testutil"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestStopAllSyncCustomResourcesAndInformerManagerIdempotent(t *testing.T) {
	StopNsInformerManagerIfCurrent(nil)
	StopAllSyncCustomResources()
	StopAllSyncCustomResources()
}

func TestNsDebounceRegistryLifecycle_NoGoroutineLeak(t *testing.T) {
	before := testutil.CaptureGoroutines()

	reg := &NsDebounceRegistry{debouncers: make(map[string]*Debouncer)}
	var fired atomic.Int32
	done := make(chan struct{})
	d := reg.Register("ns-leak-check", "mid-leak-check", func() {
		if fired.Add(1) == 1 {
			close(done)
		}
	})
	// Speed up window inside test before notifying.
	d.window = 5 * time.Millisecond
	reg.NotifyMiddleware("ns-leak-check", "mid-leak-check")

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("debouncer trigger did not fire")
	}
	if !reg.UnregisterIfCurrent("ns-leak-check", "mid-leak-check", d) {
		t.Fatal("expected UnregisterIfCurrent to remove registered debouncer")
	}

	testutil.VerifyNoGoroutineLeaks(t, before)
}

func TestRecomputeAndUpdateStatus_DisasterAnnotationsCharacterization(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{v1.AddToScheme, corev1.AddToScheme, appsv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("no disaster syncer annotation leaves Disaster zero-initialized without Data", func(t *testing.T) {
		cs := k8sfake.NewSimpleClientset()
		mgr := &NsInformerManager{clientset: cs, rootCtx: t.Context()}
		t.Cleanup(mgr.stopAll)
		if err := mgr.Register(t.Context(), "ns", "ns/mid#1"); err != nil {
			t.Fatal(err)
		}
		// Ensure cache exists (Mark synced by waiting briefly for informer sync).
		deadline := time.Now().Add(3 * time.Second)
		for mgr.GetCache("ns") == nil && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if mgr.GetCache("ns") == nil {
			t.Fatal("fake namespace cache did not sync")
		}

		cr := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]any{
				"name":      "app-dep",
				"namespace": "ns",
			},
			"spec": map[string]any{},
			"status": map[string]any{
				"phase": "Running",
			},
		}}
		dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "app-dep", Namespace: "ns"}}
		mid := &v1.Middleware{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mid",
				Namespace: "ns",
			},
		}
		cli := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(mid, dep).WithStatusSubresource(mid).Build()
		if err := recomputeAndUpdateStatus(context.Background(), cli, cr, mid, mgr, "ns/mid#1"); err != nil {
			t.Fatal(err)
		}

		var got v1.Middleware
		if err := cli.Get(t.Context(), clientKey("ns", "mid"), &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.CustomResources.Disaster == nil {
			t.Fatal("expected Disaster struct to be allocated")
		}
		// Plan A: AnnotationOppositeClusterId safely initializes Disaster.Data when AnnotationDataSyncer is absent.
		if got.Status.CustomResources.Disaster.Data != nil {
			t.Fatalf("expected Disaster.Data nil without both DataSyncer and OppositeClusterId, got %#v", got.Status.CustomResources.Disaster.Data)
		}
	})

	t.Run("opposite cluster id without data syncer initializes Disaster.Data without panic", func(t *testing.T) {
		mgr, cr, dep, gossipSyncer := setupDisasterTestFixtures(t, "ns", "ns/mid#3")
		mid := &v1.Middleware{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mid",
				Namespace: "ns",
				Annotations: map[string]string{
					v1.AnnotationDisasterSyncer:    "disaster.cn/v1alpha1/GossipSyncer/gossip-obj",
					v1.AnnotationOppositeClusterId: "cluster-2",
				},
			},
		}
		cli := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(mid, dep, gossipSyncer).WithStatusSubresource(mid).Build()
		if err := recomputeAndUpdateStatus(context.Background(), cli, cr, mid, mgr, "ns/mid#3"); err != nil {
			t.Fatal(err)
		}

		var got v1.Middleware
		if err := cli.Get(t.Context(), clientKey("ns", "mid"), &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.CustomResources.Disaster == nil || got.Status.CustomResources.Disaster.Data == nil {
			t.Fatalf("expected Disaster and Disaster.Data initialized, got %#v", got.Status.CustomResources.Disaster)
		}
		if got.Status.CustomResources.Disaster.Data.OppositeClusterId != "cluster-2" {
			t.Fatalf("unexpected OppositeClusterId: %q", got.Status.CustomResources.Disaster.Data.OppositeClusterId)
		}
	})

	t.Run("missing data syncer object with opposite cluster id does not panic", func(t *testing.T) {
		mgr, cr, dep, gossipSyncer := setupDisasterTestFixtures(t, "ns", "ns/mid#4")
		mid := &v1.Middleware{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mid",
				Namespace: "ns",
				Annotations: map[string]string{
					v1.AnnotationDisasterSyncer:    "disaster.cn/v1alpha1/GossipSyncer/gossip-obj",
					v1.AnnotationDataSyncer:        "disaster.cn/v1alpha1/DataSyncer/does-not-exist",
					v1.AnnotationOppositeClusterId: "cluster-3",
				},
			},
		}
		cli := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(mid, dep, gossipSyncer).WithStatusSubresource(mid).Build()
		if err := recomputeAndUpdateStatus(context.Background(), cli, cr, mid, mgr, "ns/mid#4"); err != nil {
			t.Fatal(err)
		}

		var got v1.Middleware
		if err := cli.Get(t.Context(), clientKey("ns", "mid"), &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.CustomResources.Disaster == nil || got.Status.CustomResources.Disaster.Data == nil {
			t.Fatalf("expected Disaster and Disaster.Data initialized, got %#v", got.Status.CustomResources.Disaster)
		}
		if got.Status.CustomResources.Disaster.Data.OppositeClusterId != "cluster-3" {
			t.Fatalf("unexpected OppositeClusterId: %q", got.Status.CustomResources.Disaster.Data.OppositeClusterId)
		}
	})

	t.Run("disaster syncer and data syncer annotations populate gossip and data fields", func(t *testing.T) {
		cs := k8sfake.NewSimpleClientset()
		mgr := &NsInformerManager{clientset: cs, rootCtx: t.Context()}
		t.Cleanup(mgr.stopAll)
		if err := mgr.Register(t.Context(), "ns", "ns/mid#2"); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for mgr.GetCache("ns") == nil && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if mgr.GetCache("ns") == nil {
			t.Fatal("fake namespace cache did not sync")
		}

		cr := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": "app-dep", "namespace": "ns"},
		}}
		dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "app-dep", Namespace: "ns"}}
		gossipSyncer := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "disaster.cn/v1alpha1",
			"kind":       "GossipSyncer",
			"metadata":   map[string]any{"name": "gossip-obj", "namespace": "ns"},
			"spec":       map[string]any{"config": map[string]any{"advertiseAddr": "10.0.0.1", "advertisePort": int64(7946)}},
			"status":     map[string]any{"Phase": "Ready"},
		}}
		dataSyncer := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "disaster.cn/v1alpha1",
			"kind":       "DataSyncer",
			"metadata":   map[string]any{"name": "data-obj", "namespace": "ns"},
			"spec": map[string]any{"config": map[string]any{
				"target": map[string]any{"address": "10.0.0.2"},
				"source": map[string]any{"address": "10.0.0.1", "clusterName": "peer-a", "clusterNamespace": "peer-ns"},
			}},
			"status": map[string]any{"phase": "Syncing"},
		}}
		mid := &v1.Middleware{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mid",
				Namespace: "ns",
				Annotations: map[string]string{
					v1.AnnotationDisasterSyncer:    "disaster.cn/v1alpha1/GossipSyncer/gossip-obj",
					v1.AnnotationDataSyncer:        "disaster.cn/v1alpha1/DataSyncer/data-obj",
					v1.AnnotationOppositeClusterId: "cluster-2",
				},
			},
		}
		cli := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(mid, dep, gossipSyncer, dataSyncer).WithStatusSubresource(mid).Build()
		if err := recomputeAndUpdateStatus(context.Background(), cli, cr, mid, mgr, "ns/mid#2"); err != nil {
			t.Fatal(err)
		}

		var got v1.Middleware
		if err := cli.Get(t.Context(), clientKey("ns", "mid"), &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.CustomResources.Disaster == nil || got.Status.CustomResources.Disaster.Gossip == nil || got.Status.CustomResources.Disaster.Data == nil {
			t.Fatalf("expected Disaster Gossip & Data populated, got %#v", got.Status.CustomResources.Disaster)
		}
		if got.Status.CustomResources.Disaster.Gossip.AdvertiseAddress != "10.0.0.1" {
			t.Fatalf("unexpected AdvertiseAddress: %s", got.Status.CustomResources.Disaster.Gossip.AdvertiseAddress)
		}
		if got.Status.CustomResources.Disaster.Data.OppositeClusterId != "cluster-2" {
			t.Fatalf("unexpected OppositeClusterId: %s", got.Status.CustomResources.Disaster.Data.OppositeClusterId)
		}
	})
}

func setupDisasterTestFixtures(t *testing.T, ns, midKey string) (*NsInformerManager, *unstructured.Unstructured, *appsv1.Deployment, *unstructured.Unstructured) {
	t.Helper()
	cs := k8sfake.NewSimpleClientset()
	mgr := &NsInformerManager{clientset: cs, rootCtx: t.Context()}
	t.Cleanup(mgr.stopAll)
	if err := mgr.Register(t.Context(), ns, midKey); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for mgr.GetCache(ns) == nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if mgr.GetCache(ns) == nil {
		t.Fatal("fake namespace cache did not sync")
	}
	cr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": "app-dep", "namespace": ns},
	}}
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "app-dep", Namespace: ns}}
	gossipSyncer := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "disaster.cn/v1alpha1",
		"kind":       "GossipSyncer",
		"metadata":   map[string]any{"name": "gossip-obj", "namespace": ns},
		"spec":       map[string]any{"config": map[string]any{"advertiseAddr": "10.0.0.1", "advertisePort": int64(7946)}},
		"status":     map[string]any{"Phase": "Ready"},
	}}
	return mgr, cr, dep, gossipSyncer
}

func clientKey(ns, name string) (key struct{ Namespace, Name string }) {
	return struct{ Namespace, Name string }{Namespace: ns, Name: name}
}

func TestRecomputeAndUpdateStatus_UsesFreshMiddlewareReaderAndNoExtraWorkloadGet(t *testing.T) {
	k8s.SetStatusAPIReader(nil)
	t.Cleanup(func() { k8s.SetStatusAPIReader(nil) })

	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	mgr, cr, dep, gossipSyncer := setupDisasterTestFixtures(t, "ns", "ns/mid#fresh")
	dep.Spec.Replicas = new(int32(1))
	dep.Status.Replicas = 1
	dep.Status.UpdatedReplicas = 1
	dep.Status.ReadyReplicas = 1
	dep.Status.AvailableReplicas = 1

	staleMid := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{Name: "mid", Namespace: "ns"},
	}
	freshMid := staleMid.DeepCopy()
	freshMid.Annotations = map[string]string{
		v1.AnnotationDisasterSyncer:    "disaster.cn/v1alpha1/GossipSyncer/gossip-obj",
		v1.AnnotationOppositeClusterId: "cluster-fresh",
	}

	backing := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(freshMid, dep, gossipSyncer).WithStatusSubresource(freshMid).Build()
	k8s.SetStatusAPIReader(backing)

	var typedDepGets atomic.Int32
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(staleMid, dep, gossipSyncer).
		WithStatusSubresource(staleMid).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					typedDepGets.Add(1)
				}
				return c.Get(ctx, key, obj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, _ client.Client, _ string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				return backing.Status().Update(ctx, obj, opts...)
			},
		}).
		Build()

	if err := recomputeAndUpdateStatus(t.Context(), cli, cr, staleMid, mgr, "ns/mid#fresh"); err != nil {
		t.Fatalf("recomputeAndUpdateStatus() error = %v", err)
	}
	if typedDepGets.Load() != 0 {
		t.Fatalf("expected 0 extra typed Deployment Get calls, got %d", typedDepGets.Load())
	}

	var stored v1.Middleware
	if err := backing.Get(t.Context(), clientKey("ns", "mid"), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.CustomResources.Disaster == nil || stored.Status.CustomResources.Disaster.Gossip == nil {
		t.Fatalf("expected Disaster.Gossip populated via fresh reader, got %#v", stored.Status.CustomResources.Disaster)
	}
	if stored.Status.CustomResources.Disaster.Data == nil || stored.Status.CustomResources.Disaster.Data.OppositeClusterId != "cluster-fresh" {
		t.Fatalf("expected fresh OppositeClusterId=cluster-fresh, got %#v", stored.Status.CustomResources.Disaster)
	}
}

func TestSyncCustomResourceV2_RetriesTransientErrorWithBoundedBackoff(t *testing.T) {
	origBase := syncRetryBaseDelay
	origMax := syncRetryMaxDelay
	origAttempts := syncMaxRetryAttempts
	syncRetryBaseDelay = 5 * time.Millisecond
	syncRetryMaxDelay = 10 * time.Millisecond
	syncMaxRetryAttempts = 3
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	cs := k8sfake.NewSimpleClientset()
	mgr := &NsInformerManager{clientset: cs, rootCtx: t.Context()}
	mgr.UseStatusDebouncers()
	globalManagerMu.Lock()
	prevMgr := globalManager
	globalManager = mgr
	globalManagerMu.Unlock()
	t.Cleanup(func() {
		syncRetryBaseDelay = origBase
		syncRetryMaxDelay = origMax
		syncMaxRetryAttempts = origAttempts
		StopAllSyncCustomResources()
		StopNsInformerManagerIfCurrent(mgr)
		globalManagerMu.Lock()
		globalManager = prevMgr
		globalManagerMu.Unlock()
	})

	cr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": "app-dep", "namespace": "ns"},
	}}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "app-dep", Namespace: "ns"},
		Spec:       appsv1.DeploymentSpec{Replicas: new(int32(1))},
		Status:     appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1},
	}
	mid := &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "retry-mid", Namespace: "ns"}}

	t.Run("transient failure recovers automatically", func(t *testing.T) {
		var attempts atomic.Int32
		cli := ctrlfake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(mid.DeepCopy(), dep.DeepCopy()).
			WithStatusSubresource(&v1.Middleware{}).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if attempts.Add(1) <= 2 {
						return errors.New("transient status write error")
					}
					return c.Status().Update(ctx, obj, opts...)
				},
			}).
			Build()

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			done <- SyncCustomResourceV2(ctx, cli, cr, mid)
		}()
		t.Cleanup(cancel)

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			var got v1.Middleware
			if err := cli.Get(t.Context(), clientKey("ns", "retry-mid"), &got); err == nil && got.Status.CustomResources.Phase == v1.PhaseRunning {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		var got v1.Middleware
		if err := cli.Get(t.Context(), clientKey("ns", "retry-mid"), &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.CustomResources.Phase != v1.PhaseRunning {
			t.Fatalf("expected recovery to Running, got %q after %d attempts", got.Status.CustomResources.Phase, attempts.Load())
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("SyncCustomResourceV2 exit error = %v", err)
		}
	})

	t.Run("persistent failure stops at bounded attempt count", func(t *testing.T) {
		var attempts atomic.Int32
		cli := ctrlfake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(mid.DeepCopy(), dep.DeepCopy()).
			WithStatusSubresource(&v1.Middleware{}).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					attempts.Add(1)
					return errors.New("persistent status write error")
				},
			}).
			Build()

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			done <- SyncCustomResourceV2(ctx, cli, cr, mid)
		}()
		t.Cleanup(cancel)

		deadline := time.Now().Add(2 * time.Second)
		for attempts.Load() < int32(1+syncMaxRetryAttempts) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(40 * time.Millisecond)
		if got := attempts.Load(); got != int32(1+syncMaxRetryAttempts) {
			t.Fatalf("attempts = %d, want %d (1 initial + %d retries)", got, 1+syncMaxRetryAttempts, syncMaxRetryAttempts)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("SyncCustomResourceV2 exit error = %v", err)
		}
	})
}

func TestSyncRetainsConditionsAndSkipsUnchangedStatus(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{v1.AddToScheme, appsv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	mgr, cr, dep, gossip := setupDisasterTestFixtures(t, "ns", "ns/mid#repeat")
	mid := &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "mid", Namespace: "ns", Annotations: map[string]string{
		v1.AnnotationDisasterSyncer: "disaster.cn/v1alpha1/GossipSyncer/gossip-obj",
		v1.AnnotationDataSyncer:     "disaster.cn/v1alpha1/DataSyncer/peer",
	}}}
	mid.Status.Conditions = []metav1.Condition{{Type: v1.CondTypeChecked, Status: metav1.ConditionTrue, Message: "preserve me"}}
	data := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "disaster.cn/v1alpha1", "kind": "DataSyncer",
		"metadata": map[string]any{"name": "peer", "namespace": "ns"},
		"spec": map[string]any{
			"config":     map[string]any{"source": map[string]any{"address": "original", "clusterName": "peer"}},
			"helmvalues": map[string]any{"config": map[string]any{"source": map[string]any{"address": ""}}},
		},
	}}
	writes := 0
	cli := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(mid, dep, gossip, data).WithStatusSubresource(mid).WithInterceptorFuncs(interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			writes++
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	}).Build()
	for range 2 {
		if err := recomputeAndUpdateStatus(ctx, cli, cr, mid, mgr, "ns/mid#repeat"); err != nil {
			t.Fatal(err)
		}
	}
	var got v1.Middleware
	if err := cli.Get(ctx, clientKey("ns", "mid"), &got); err != nil {
		t.Fatal(err)
	}
	if writes != 1 || len(got.Status.Conditions) != 1 || got.Status.Conditions[0].Message != "preserve me" {
		t.Fatalf("writes=%d, conditions=%v", writes, got.Status.Conditions)
	}
	d := got.Status.CustomResources.Disaster
	if d == nil || d.Data == nil || d.Data.OppositeAddress != "" || d.Data.OppositeClusterName != "peer" {
		t.Fatalf("unexpected replication settings %+v", d)
	}
}
