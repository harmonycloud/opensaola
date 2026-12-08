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

package watcher

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/middlewarebaseline"
	"github.com/harmonycloud/opensaola/internal/service/middlewareoperatorbaseline"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestStartCRWatcherImpl_UsesHandleGvkAndIsolatesErrors(t *testing.T) {
	origEnsure := ensureCRWatcherFunc
	origSync := syncCustomResourceFunc
	origDelay := startCRWatcherRetryDelay
	startCRWatcherRetryDelay = time.Millisecond
	middlewarebaseline.BaselineCache.Clear()
	middlewareoperatorbaseline.OperatorBaselineCache.Clear()
	t.Cleanup(func() {
		ensureCRWatcherFunc = origEnsure
		syncCustomResourceFunc = origSync
		startCRWatcherRetryDelay = origDelay
		middlewarebaseline.BaselineCache.Clear()
		middlewareoperatorbaseline.OperatorBaselineCache.Clear()
		StopAllCRWatchers()
	})

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	// Register an already healthy unrelated watcher that must survive a per-CR failure.
	existingGVK := schema.GroupVersionKind{Group: "existing.cn", Version: "v1", Kind: "Alive"}
	alive := NewCRWatcher(existingGVK, "alive-ns")
	aliveKey := alive.GetKey()
	CustomResourceWatcherMap.Store(aliveKey, alive)
	if !alive.addMember("alive-mid") {
		t.Fatal("failed to add member to alive watcher")
	}

	mb := &v1.MiddlewareBaseline{
		ObjectMeta: metav1.ObjectMeta{Name: "redis-mb", Labels: map[string]string{v1.LabelPackageName: "pkg-1"}},
		Spec: v1.MiddlewareBaselineSpec{
			OperatorBaseline: v1.OperatorBaseline{Name: "redis-mob", GvkName: "default-kind"},
		},
	}
	mob := &v1.MiddlewareOperatorBaseline{
		ObjectMeta: metav1.ObjectMeta{Name: "redis-mob", Labels: map[string]string{v1.LabelPackageName: "pkg-1"}},
		Spec: v1.MiddlewareOperatorBaselineSpec{
			GVKs: []v1.GVK{
				{Name: "default-kind", Group: "cache.cn", Version: "v1", Kind: "RedisDefault"},
				{Name: "override-kind", Group: "cache.cn", Version: "v1", Kind: "RedisOverride"},
			},
		},
	}

	midBroken := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{Name: "broken-mid", Namespace: "ns-a", Labels: map[string]string{v1.LabelPackageName: "pkg-1"}},
		Spec: v1.MiddlewareSpec{
			Baseline:         "redis-mb",
			OperatorBaseline: v1.OperatorBaseline{GvkName: "override-kind"},
		},
	}
	midHealthy := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{Name: "ok-mid", Namespace: "ns-a", Labels: map[string]string{v1.LabelPackageName: "pkg-1"}},
		Spec: v1.MiddlewareSpec{
			Baseline:         "redis-mb",
			OperatorBaseline: v1.OperatorBaseline{GvkName: "override-kind"},
		},
	}

	crBroken := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cache.cn/v1", "kind": "RedisOverride",
		"metadata": map[string]any{"name": "broken-mid", "namespace": "ns-a"},
	}}
	crHealthy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cache.cn/v1", "kind": "RedisOverride",
		"metadata": map[string]any{"name": "ok-mid", "namespace": "ns-a"},
	}}

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mb, mob, midBroken, midHealthy, crBroken, crHealthy).Build()

	var syncWG sync.WaitGroup
	syncWG.Add(2)
	syncCustomResourceFunc = func(context.Context, client.Client, *unstructured.Unstructured, *v1.Middleware) error {
		syncWG.Done()
		return nil
	}

	var mu sync.Mutex
	seenGVKs := make(map[string]schema.GroupVersionKind)
	ensureCRWatcherFunc = func(_ context.Context, _ client.Client, cr *unstructured.Unstructured, mwName, _ string) (*CustomResourceWatcher, bool, error) {
		mu.Lock()
		seenGVKs[mwName] = cr.GroupVersionKind()
		mu.Unlock()
		if mwName == "broken-mid" {
			return nil, false, errors.New("injected watcher setup failure")
		}
		return nil, true, nil
	}

	if err := startCRWatcherImpl(t.Context(), cli, 0); err != nil {
		t.Fatalf("startCRWatcherImpl() should isolate per-CR watcher failure, got err = %v", err)
	}
	syncWG.Wait()

	wantGVK := schema.GroupVersionKind{Group: "cache.cn", Version: "v1", Kind: "RedisOverride"}
	mu.Lock()
	defer mu.Unlock()
	if seenGVKs["broken-mid"] != wantGVK || seenGVKs["ok-mid"] != wantGVK {
		t.Fatalf("expected overridden GVK %v from HandleGvk for both middlewares, got %#v", wantGVK, seenGVKs)
	}

	if _, ok := CustomResourceWatcherMap.Load(aliveKey); !ok {
		t.Fatal("expected pre-existing healthy watcher entry to remain in CustomResourceWatcherMap")
	}
	select {
	case <-alive.StopChan:
		t.Fatal("expected pre-existing healthy watcher StopChan to remain open")
	default:
	}
}

func TestStartCRWatcherImpl_CanceledContextExitsImmediately(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).Build()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := startCRWatcherImpl(ctx, cli, 0)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("startCRWatcherImpl() err = %v, want context.Canceled", err)
	}
}

func TestStartCRWatcherImpl_RetriesTransientWatcherErrors(t *testing.T) {
	origEnsure := ensureCRWatcherFunc
	origSync := syncCustomResourceFunc
	origDelay := startCRWatcherRetryDelay
	origMaxRetries := startCRWatcherMaxRetries
	startCRWatcherRetryDelay = time.Millisecond
	startCRWatcherMaxRetries = 3
	middlewarebaseline.BaselineCache.Clear()
	middlewareoperatorbaseline.OperatorBaselineCache.Clear()
	t.Cleanup(func() {
		ensureCRWatcherFunc = origEnsure
		syncCustomResourceFunc = origSync
		startCRWatcherRetryDelay = origDelay
		startCRWatcherMaxRetries = origMaxRetries
		middlewarebaseline.BaselineCache.Clear()
		middlewareoperatorbaseline.OperatorBaselineCache.Clear()
		StopAllCRWatchers()
	})

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	mb := &v1.MiddlewareBaseline{
		ObjectMeta: metav1.ObjectMeta{Name: "redis-mb", Labels: map[string]string{v1.LabelPackageName: "pkg-1"}},
		Spec: v1.MiddlewareBaselineSpec{
			OperatorBaseline: v1.OperatorBaseline{Name: "redis-mob", GvkName: "v1"},
		},
	}
	mob := &v1.MiddlewareOperatorBaseline{
		ObjectMeta: metav1.ObjectMeta{Name: "redis-mob", Labels: map[string]string{v1.LabelPackageName: "pkg-1"}},
		Spec: v1.MiddlewareOperatorBaselineSpec{
			GVKs: []v1.GVK{{Name: "v1", Group: "cache.cn", Version: "v1", Kind: "RedisCluster"}},
		},
	}
	mid := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "flaky-mid",
			Namespace: "ns-a",
			Labels:    map[string]string{v1.LabelPackageName: "pkg-1"},
		},
		Spec: v1.MiddlewareSpec{
			Baseline: "redis-mb",
		},
	}
	cr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cache.cn/v1", "kind": "RedisCluster",
		"metadata": map[string]any{"name": "flaky-mid", "namespace": "ns-a"},
	}}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mb, mob, mid, cr).Build()

	var syncWG sync.WaitGroup
	syncWG.Add(1)
	syncCustomResourceFunc = func(context.Context, client.Client, *unstructured.Unstructured, *v1.Middleware) error {
		syncWG.Done()
		return nil
	}
	var ensureCalls atomic.Int32
	ensureCRWatcherFunc = func(_ context.Context, _ client.Client, _ *unstructured.Unstructured, _, _ string) (*CustomResourceWatcher, bool, error) {
		if n := ensureCalls.Add(1); n < 3 {
			return nil, false, errors.New("transient watcher failure")
		}
		return nil, true, nil
	}

	if err := startCRWatcherImpl(t.Context(), cli, 0); err != nil {
		t.Fatalf("startCRWatcherImpl() err = %v", err)
	}
	syncWG.Wait()
	if got := ensureCalls.Load(); got != 3 {
		t.Fatalf("ensureCalls = %d, want 3 (1 initial + 2 retries before recovery)", got)
	}
}
