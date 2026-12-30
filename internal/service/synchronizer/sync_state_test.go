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
	"testing"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestSyncCustomResourceSession_OldReleasePreservesReplacement(t *testing.T) {
	gvk := schema.GroupVersionKind{Group: "test.io", Version: "v1", Kind: "Demo"}
	key := t.Name()
	t.Cleanup(func() {
		StopSyncCustomResource(key)
	})

	first, owner, err := acquireSyncCustomResourceSession(context.Background(), key, gvk, "demo-cr")
	if err != nil || !owner {
		t.Fatalf("first acquire = owner:%v err:%v, want owner", owner, err)
	}

	StopSyncCustomResource(key)
	second, owner, err := acquireSyncCustomResourceSession(context.Background(), key, gvk, "demo-cr")
	if err != nil || !owner {
		t.Fatalf("replacement acquire = owner:%v err:%v, want owner", owner, err)
	}
	if first.lease == second.lease {
		t.Fatal("replacement session reused the old lease")
	}

	first.release(key)
	actual, ok := SyncCustomResourceStopChanMap.Load(key)
	if !ok || actual != second {
		t.Fatalf("session registry = %#v, want replacement session", actual)
	}

	second.release(key)
	if _, ok := SyncCustomResourceStopChanMap.Load(key); ok {
		t.Fatal("released replacement session remained in registry")
	}
	select {
	case <-first.done:
	default:
		t.Fatal("first session did not report completion")
	}
	select {
	case <-second.done:
	default:
		t.Fatal("replacement session did not report completion")
	}
}

func TestStopAllSyncCustomResources_StopsAndRemovesSessions(t *testing.T) {
	key := t.Name()
	t.Cleanup(func() {
		StopSyncCustomResource(key)
	})

	session, owner, err := acquireSyncCustomResourceSession(context.Background(), key, schema.GroupVersionKind{Group: "test.io", Version: "v1", Kind: "Demo"}, "demo-cr")
	if err != nil || !owner {
		t.Fatalf("acquire = owner:%v err:%v, want owner", owner, err)
	}

	StopAllSyncCustomResources()
	select {
	case <-session.stopCh:
	default:
		t.Fatal("StopAllSyncCustomResources did not stop the active session")
	}
	if _, ok := SyncCustomResourceStopChanMap.Load(key); ok {
		t.Fatal("StopAllSyncCustomResources left the stopped session in registry")
	}
	session.release(key)
}

func TestSyncCustomResourceSession_RegisterIfActiveRejectsStoppedSession(t *testing.T) {
	session := newSyncCustomResourceSession(context.Background(), schema.GroupVersionKind{Group: "test.io", Version: "v1", Kind: "Demo"}, "demo-cr")
	t.Cleanup(func() {
		session.release(t.Name())
	})

	called := false
	if !session.registerIfActive(func() { called = true }) {
		t.Fatal("active session rejected registration")
	}
	if !called {
		t.Fatal("active session did not execute registration")
	}

	session.stop()
	called = false
	if session.registerIfActive(func() { called = true }) {
		t.Fatal("stopped session accepted registration")
	}
	if called {
		t.Fatal("stopped session executed registration")
	}
}

func TestAcquireSyncCustomResourceSession_ReplacesStoppedEntry(t *testing.T) {
	key := t.Name()
	t.Cleanup(func() {
		StopSyncCustomResource(key)
	})

	gvk := schema.GroupVersionKind{Group: "test.io", Version: "v1", Kind: "Demo"}
	stopped, owner, err := acquireSyncCustomResourceSession(context.Background(), key, gvk, "demo-cr")
	if err != nil || !owner {
		t.Fatalf("first acquire = owner:%v err:%v, want owner", owner, err)
	}
	// Deliberately leave the stopped session in the map to model the handover
	// window between Stop signaling and registry cleanup.
	stopped.stop()

	replacement, owner, err := acquireSyncCustomResourceSession(context.Background(), key, gvk, "demo-cr")
	if err != nil || !owner {
		t.Fatalf("replacement acquire = owner:%v err:%v, want owner", owner, err)
	}
	if replacement == stopped {
		t.Fatal("acquire reused a stopped session")
	}
	actual, ok := SyncCustomResourceStopChanMap.Load(key)
	if !ok || actual != replacement {
		t.Fatalf("session registry = %#v, want replacement session", actual)
	}
}

func TestAcquireSyncCustomResourceSession_GVKHandover(t *testing.T) {
	key := SyncCustomResourceSessionKey("ns-handover", "mid-a")
	t.Cleanup(func() {
		StopSyncCustomResource(key)
	})

	oldGVK := schema.GroupVersionKind{Group: "apps.io", Version: "v1alpha1", Kind: "DemoCluster"}
	newGVK := schema.GroupVersionKind{Group: "apps.io", Version: "v1", Kind: "DemoCluster"}

	first, owner, err := acquireSyncCustomResourceSession(context.Background(), key, oldGVK, "demo-a")
	if err != nil || !owner {
		t.Fatalf("first acquire = owner:%v err:%v, want owner", owner, err)
	}

	// Same Middleware + same GVK + same CR name reuses the existing active session.
	reused, owner, err := acquireSyncCustomResourceSession(context.Background(), key, oldGVK, "demo-a")
	if err != nil || owner || reused != first {
		t.Fatalf("same-target acquire = owner:%v same:%v err:%v, want reused existing session", owner, reused == first, err)
	}

	// Same Middleware + new GVK stops old session and takes ownership cleanly.
	second, owner, err := acquireSyncCustomResourceSession(context.Background(), key, newGVK, "demo-a")
	if err != nil || !owner {
		t.Fatalf("handover acquire = owner:%v err:%v, want new owner", owner, err)
	}
	if !first.isStopped() {
		t.Fatal("superseded GVK session was not stopped on handover")
	}
	select {
	case <-first.stopCh:
	default:
		t.Fatal("superseded GVK session stopCh was not closed")
	}

	// Old goroutine deferred cleanup must not remove the replacement session.
	first.release(key)
	actual, ok := SyncCustomResourceStopChanMap.Load(key)
	if !ok || actual != second {
		t.Fatalf("session registry = %#v, want replacement session after old release", actual)
	}
	second.release(key)
}

func TestPublicationJoinRefreshesOnlyItsExistingSubscription(t *testing.T) {
	mid := new(v1.Middleware)
	mid.Namespace, mid.Name = "projection-test", "primary"
	cr := new(unstructured.Unstructured)
	cr.SetGroupVersionKind(schema.GroupVersionKind{Group: "example.org", Version: "v1", Kind: "Broker"})
	cr.SetName(mid.Name)
	key := SyncCustomResourceSessionKey(mid.Namespace, mid.Name)
	s, owner, err := acquireSyncCustomResourceSession(t.Context(), key, cr.GroupVersionKind(), cr.GetName())
	if err != nil || !owner {
		t.Fatalf("session setup: %v", err)
	}
	defer s.release(key)
	events := make(chan string, 4)
	for _, name := range []string{mid.Name, "unrelated"} {
		d := RegisterDebouncer(mid.Namespace, name, func() { events <- name })
		defer UnregisterDebouncerIfCurrent(mid.Namespace, name, d)
	}
	if err := SyncCustomResourceV2(t.Context(), nil, cr, mid); err != nil {
		t.Fatal(err)
	}
	select {
	case name := <-events:
		if name != mid.Name || s.isStopped() {
			t.Fatalf("unexpected subscription change: %s", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("new status rules had to wait for a Pod event")
	}
}
