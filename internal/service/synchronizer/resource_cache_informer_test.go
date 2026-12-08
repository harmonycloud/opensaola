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

package synchronizer

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
)

func TestNsInformerManager_FinalUnregisterRejectsStaleRegistration(t *testing.T) {
	canceled := make(chan struct{})
	entry := &nsEntry{
		cancel: func() { close(canceled) },
		midKeys: map[string]routeSources{
			"ns/mid#old": {},
		},
		refCount: 1,
	}
	manager := &NsInformerManager{}
	manager.entries.Store("ns", entry)

	manager.Unregister("ns", "ns/mid#old")
	select {
	case <-canceled:
	default:
		t.Fatal("final unregister did not cancel the stale namespace entry")
	}
	if _, ok := manager.entries.Load("ns"); ok {
		t.Fatal("final unregister did not remove the stale namespace entry")
	}

	replacement := &nsEntry{
		cancel:  func() {},
		midKeys: make(map[string]routeSources),
	}
	manager.entries.Store("ns", replacement)
	if added, active, _ := entry.addRegistration("ns/mid#new"); added || active {
		t.Fatal("stopped entry accepted a replacement registration")
	}
	actual, ok := manager.entries.Load("ns")
	if !ok || actual != replacement {
		t.Fatal("stale entry altered the replacement namespace entry")
	}
}

func TestNsInformerManager_RegisterReplacesStoppedEntry(t *testing.T) {
	rootCtx, rootCancel := context.WithCancel(context.Background())
	manager := &NsInformerManager{
		clientset:  fake.NewSimpleClientset(),
		rootCtx:    rootCtx,
		rootCancel: rootCancel,
	}
	t.Cleanup(manager.stopAll)

	stale := &nsEntry{
		stopped:  true,
		cancel:   func() {},
		midKeys:  map[string]routeSources{"ns/mid#old": {}},
		refCount: 1,
	}
	manager.entries.Store("ns", stale)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := manager.Register(ctx, "ns", "ns/mid#new"); err != nil {
		t.Fatalf("Register returned error: %v", err)
	}

	raw, ok := manager.entries.Load("ns")
	if !ok {
		t.Fatal("Register did not install a replacement entry")
	}
	actual, ok := raw.(*nsEntry)
	if !ok || actual == stale {
		t.Fatalf("Register kept stale entry: %#v", raw)
	}
	if actual.isStopped() {
		t.Fatal("replacement entry is stopped")
	}
	actual.mu.Lock()
	_, registered := actual.midKeys["ns/mid#new"]
	actual.mu.Unlock()
	if !registered {
		t.Fatal("replacement entry did not retain the new registration")
	}
}

func TestStopNsInformerManagerIfCurrent_PreservesReplacement(t *testing.T) {
	globalManagerMu.Lock()
	previous := globalManager
	globalManager = &NsInformerManager{}
	replacement := globalManager
	globalManagerMu.Unlock()
	t.Cleanup(func() {
		globalManagerMu.Lock()
		globalManager = previous
		globalManagerMu.Unlock()
	})

	StopNsInformerManagerIfCurrent(&NsInformerManager{})
	if got := GetNsInformerManager(); got != replacement {
		t.Fatalf("global manager = %p, want replacement %p", got, replacement)
	}
}

func TestNamespaceCacheReadyAfterFirstMIDLeaves(t *testing.T) {
	cs := fake.NewSimpleClientset()
	listStarted, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	cs.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		select {
		case <-listStarted:
		default:
			close(listStarted)
		}
		<-release
		return false, nil, nil
	})
	manager := &NsInformerManager{clientset: cs, rootCtx: t.Context()}
	t.Cleanup(manager.stopAll)
	ready := make(chan struct{})
	signalReady := sync.OnceFunc(func() { close(ready) })
	manager.SetEventCallback(func(ns string) {
		if manager.GetCache(ns) != nil {
			signalReady()
		}
	})

	first, cancel := context.WithCancel(t.Context())
	defer cancel()
	registered := make(chan error, 1)
	go func() { registered <- manager.Register(first, "ns", "first") }()
	select {
	case <-listStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("Pod informer did not start")
	}
	if err := manager.Register(t.Context(), "ns", "second"); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-registered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first registration blocked")
	}
	manager.Unregister("ns", "first")
	if manager.GetCache("ns") != nil {
		t.Fatal("incomplete cache exposed after first MID left")
	}
	unblock()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("remaining MID was not notified after the empty Pod list synced")
	}
	manager.Unregister("ns", "second")
	if manager.GetCache("ns") != nil {
		t.Fatal("cache still exposed after last MID left")
	}
}

func TestWatchRestConfig_ClearsTimeoutWithoutMutatingBase(t *testing.T) {
	t.Parallel()
	base := &rest.Config{Host: "https://example.invalid:6443", Timeout: 30 * time.Second}
	got := watchRestConfig(base)
	if got == nil {
		t.Fatal("expected non-nil watch config")
	}
	if base.Timeout != 30*time.Second {
		t.Fatalf("base.Timeout was mutated to %s", base.Timeout)
	}
	if got.Timeout != 0 {
		t.Fatalf("watchRestConfig().Timeout = %s, want 0", got.Timeout)
	}
	if watchRestConfig(nil) != nil {
		t.Fatal("expected nil for nil base config")
	}
}

func TestNsInformerManager_RegisterRejectsStoppedManager(t *testing.T) {
	rootCtx, rootCancel := context.WithCancel(t.Context())
	manager := &NsInformerManager{
		clientset:  fake.NewSimpleClientset(),
		rootCtx:    rootCtx,
		rootCancel: rootCancel,
	}
	manager.stopAll()

	err := manager.Register(t.Context(), "ns-a", "ns-a/mid#1")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Register() after stopAll err = %v, want context.Canceled", err)
	}
	if _, loaded := manager.entries.Load("ns-a"); loaded {
		t.Fatal("stopped manager stored a new namespace entry")
	}
}

func TestStartNsInformerManager_InstallsCallbacksBeforeReturning(t *testing.T) {
	globalManagerMu.Lock()
	previous := globalManager
	globalManager = nil
	globalManagerMu.Unlock()
	t.Cleanup(func() {
		StopNsInformerManager()
		globalManagerMu.Lock()
		globalManager = previous
		globalManagerMu.Unlock()
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	mgr, err := StartNsInformerManager(ctx, &rest.Config{Host: "https://127.0.0.1:6443"})
	if err != nil {
		t.Fatalf("StartNsInformerManager() error = %v", err)
	}

	mgr.callbackMu.RLock()
	hasEventCB := mgr.eventCallback != nil
	hasTargetCB := mgr.targetCallback != nil
	mgr.callbackMu.RUnlock()
	if !hasEventCB || !hasTargetCB {
		t.Fatalf("expected debouncer callbacks configured before returning, got event=%v target=%v", hasEventCB, hasTargetCB)
	}
}
