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

// resource_cache_informer.go provides a namespace-scoped shared informer manager
// that replaces full-List polling of 7 native K8s resource types every 10 seconds.

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// ────────────────────────────────────────────────────────────────────────────
// Public interface
// ────────────────────────────────────────────────────────────────────────────

// NsResourceCache provides local-cache queries for all native resources within a namespace.
type NsResourceCache interface {
	ListStatefulSets(ns string) []appsv1.StatefulSet
	ListDeployments(ns string) []appsv1.Deployment
	ListDaemonSets(ns string) []appsv1.DaemonSet
	ListReplicaSets(ns string) []appsv1.ReplicaSet
	ListPods(ns string) []corev1.Pod
	ListServices(ns string) []corev1.Service
	ListPVCs(ns string) []corev1.PersistentVolumeClaim
}

// ────────────────────────────────────────────────────────────────────────────
// Package-level singleton
// ────────────────────────────────────────────────────────────────────────────

// globalManager is the package-level singleton of NsInformerManager.
var globalManager *NsInformerManager

// globalManagerMu guards init/stop of globalManager.
var globalManagerMu sync.Mutex

// StartNsInformerManager initializes the global NsInformerManager with the provided
// rest.Config and starts its internal goroutines. It is idempotent: calling it
// more than once returns the existing instance without error.
func StartNsInformerManager(ctx context.Context, cfg *rest.Config) (*NsInformerManager, error) {
	globalManagerMu.Lock()
	defer globalManagerMu.Unlock()

	if globalManager != nil {
		select {
		case <-globalManager.rootCtx.Done():
			// A previous leader's manager may still be installed while its
			// asynchronous workers unwind. Do not reuse a canceled root context.
			globalManager.stopAll()
			globalManager = nil
		default:
			return globalManager, nil
		}
	}

	cs, err := kubernetes.NewForConfig(watchRestConfig(cfg))
	if err != nil {
		return nil, fmt.Errorf("NsInformerManager: build clientset: %w", err)
	}

	m := &NsInformerManager{clientset: cs}
	m.UseStatusDebouncers()
	m.rootCtx, m.rootCancel = context.WithCancel(ctx)
	globalManager = m

	log.FromContext(ctx).Info("NsInformerManager started")
	return m, nil
}

func watchRestConfig(cfg *rest.Config) *rest.Config {
	if cfg == nil {
		return nil
	}
	cp := rest.CopyConfig(cfg)
	cp.Timeout = 0
	return cp
}

// StopNsInformerManager shuts down the global NsInformerManager and all its
// namespace-level informers.
func StopNsInformerManager() {
	stopNsInformerManager(nil)
}

// StopNsInformerManagerIfCurrent stops the manager only when it is still the
// caller's instance. This prevents an old leader cleanup from stopping a newer
// leader's replacement manager.
func StopNsInformerManagerIfCurrent(want *NsInformerManager) {
	if want != nil {
		stopNsInformerManager(want)
	}
}

func stopNsInformerManager(want *NsInformerManager) {
	globalManagerMu.Lock()
	defer globalManagerMu.Unlock()
	if globalManager == nil || (want != nil && globalManager != want) {
		return
	}
	globalManager.stopAll()
	globalManager = nil
	ctrl.Log.WithName("synchronizer").Info("NsInformerManager stopped")
}

// GetNsInformerManager returns the global singleton. Returns nil if not yet started.
func GetNsInformerManager() *NsInformerManager {
	globalManagerMu.Lock()
	defer globalManagerMu.Unlock()
	return globalManager
}

// ────────────────────────────────────────────────────────────────────────────
// nsEntry — per-namespace state
// ────────────────────────────────────────────────────────────────────────────

// nsEntry holds all state for a single namespace's informer set.
type nsEntry struct {
	// mu serializes registration and final teardown so a new SyncV2 session
	// cannot attach to an entry that another goroutine is concurrently stopping.
	mu      sync.Mutex
	stopped bool

	// cancel stops this namespace's informer factory.
	cancel context.CancelFunc

	// refCount tracks how many middlewares have registered against this namespace.
	refCount int32

	// midKeys tracks which SyncV2 registrations are active. Session lease keys
	// make leader handover registrations distinct even for the same Middleware.
	midKeys map[string]routeSources
	routing *routeView

	// factory is the shared informer factory scoped to this namespace.
	factory informers.SharedInformerFactory

	// synced becomes true once WaitForCacheSync completes for all 7 informers.
	synced atomic.Bool
}

func (e *nsEntry) addRegistration(midKey string) (added, active bool, refCount int32) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return false, false, e.refCount
	}
	if _, exists := e.midKeys[midKey]; exists {
		return false, true, e.refCount
	}
	e.midKeys[midKey] = routeSources{}
	e.routing = nil
	e.refCount++
	return true, true, e.refCount
}

func (e *nsEntry) removeRegistration(midKey string) (removed, shouldStop bool, refCount int32) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, exists := e.midKeys[midKey]; !exists {
		return false, false, e.refCount
	}
	delete(e.midKeys, midKey)
	e.routing = nil
	e.refCount--
	if e.refCount <= 0 {
		e.refCount = 0
		e.stopped = true
		return true, true, e.refCount
	}
	return true, false, e.refCount
}

func (e *nsEntry) stop() {
	e.mu.Lock()
	e.stopped = true
	e.mu.Unlock()
	e.cancel()
}

func (e *nsEntry) isStopped() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.stopped
}

// ────────────────────────────────────────────────────────────────────────────
// NsInformerManager
// ────────────────────────────────────────────────────────────────────────────

// NsInformerManager manages namespace-scoped shared informer factories.
// Register / Unregister calls maintain reference counts so each namespace's
// informers are started exactly once and torn down when no longer needed.
type NsInformerManager struct {
	clientset kubernetes.Interface

	// entries maps namespace string to *nsEntry.
	entries sync.Map

	// targetCallback handles events whose affected sessions are all known.
	targetCallback func(string, sets.Set[string]) bool
	eventCallback  func(ns string)
	callbackMu     sync.RWMutex

	rootCtx    context.Context
	rootCancel context.CancelFunc
}

// SetEventCallback registers a callback that is invoked whenever any resource
// event fires within a namespace.
func (m *NsInformerManager) SetEventCallback(fn func(ns string)) {
	m.callbackMu.Lock()
	defer m.callbackMu.Unlock()
	m.eventCallback = fn
	m.targetCallback = nil
}

// UseStatusDebouncers routes attributable workload events to the affected sync sessions.
func (m *NsInformerManager) UseStatusDebouncers() {
	m.callbackMu.Lock()
	defer m.callbackMu.Unlock()
	m.eventCallback = globalDebounceRegistry.NotifyNamespace
	m.targetCallback = globalDebounceRegistry.notifyRegisteredMIDs
}

func (m *NsInformerManager) notifyTargets(ns string, targets sets.Set[string]) bool {
	m.callbackMu.RLock()
	fn := m.targetCallback
	m.callbackMu.RUnlock()
	return fn != nil && fn(ns, targets)
}

// notifyNamespace calls the registered event callback for the given namespace.
func (m *NsInformerManager) notifyNamespace(ns string) {
	m.callbackMu.RLock()
	fn := m.eventCallback
	m.callbackMu.RUnlock()

	if fn != nil {
		fn(ns)
	}
}

// Register ensures informers for ns are running and increments the reference count
// for midKey. If this is the first registration for ns, it starts 7 typed informers
// and notifies the namespace once their shared cache is ready.
func (m *NsInformerManager) Register(ctx context.Context, ns, midKey string) error {
	if m.rootCtx != nil && m.rootCtx.Err() != nil {
		return m.rootCtx.Err()
	}
	for {
		raw, hit := m.entries.Load(ns)
		if !hit {
			// Publish a fully claimed entry. A concurrent winner owns the namespace.
			nsCtx, cancel := context.WithCancel(m.rootCtx)
			entry := &nsEntry{
				cancel: cancel, refCount: 1, midKeys: map[string]routeSources{midKey: {}},
				factory: informers.NewSharedInformerFactoryWithOptions(m.clientset, 0, informers.WithNamespace(ns)),
			}
			var loaded bool
			raw, loaded = m.entries.LoadOrStore(ns, entry)
			if !loaded {
				m.startNamespace(ctx, nsCtx, ns, entry)
				return nil
			}
			cancel()
		}
		// Hits and concurrent winners share the lock with final teardown.
		e, ok := raw.(*nsEntry)
		if !ok {
			if !hit {
				return fmt.Errorf("NsInformerManager: raced entry %s has unexpected type %T", ns, raw)
			}
			return fmt.Errorf("NsInformerManager: entry %s has unexpected type %T", ns, raw)
		}
		added, active, count := e.addRegistration(midKey)
		if !active {
			m.entries.CompareAndDelete(ns, e)
			continue
		}
		if added {
			msg := "NsInformerManager: registered"
			if !hit {
				msg += " (raced)"
			}
			log.FromContext(ctx).Info(msg, "ns", ns, "midKey", midKey, "refCount", count)
		}
		return nil
	}
}

func (m *NsInformerManager) startNamespace(ctx, nsCtx context.Context, ns string, entry *nsEntry) {
	m.registerHandlers(ns, entry)
	entry.factory.Start(nsCtx.Done())
	log.FromContext(ctx).Info("NsInformerManager: started informers, waiting for cache sync...", "ns", ns)
	// The cache belongs to the namespace even if the first MID leaves.
	go func() {
		for _, synced := range entry.factory.WaitForCacheSync(nsCtx.Done()) {
			if !synced {
				return
			}
		}
		if nsCtx.Err() == nil {
			entry.synced.Store(true)
			m.notifyNamespace(ns)
		}
	}()
}

func (m *NsInformerManager) entry(ns string) *nsEntry {
	raw, _ := m.entries.Load(ns)
	entry, _ := raw.(*nsEntry)
	return entry
}

// Unregister decrements the reference count for midKey in ns. When the count
// reaches zero all informers for ns are stopped and the entry is removed.
func (m *NsInformerManager) Unregister(ns, midKey string) {
	e := m.entry(ns)
	if e == nil {
		return
	}

	removed, shouldStop, remaining := e.removeRegistration(midKey)
	if !removed {
		return
	}
	ctrl.Log.WithName("synchronizer").Info("NsInformerManager: unregistered", "ns", ns, "midKey", midKey, "refCount", remaining)

	if shouldStop {
		// Stop informers and remove entry.
		e.cancel()
		m.entries.CompareAndDelete(ns, e)
		ctrl.Log.WithName("synchronizer").Info("NsInformerManager: all informers stopped and entry removed", "ns", ns)
	}
}

// GetCache returns the NsResourceCache for ns. Returns nil if ns is not registered
// or its cache has not yet synced.
func (m *NsInformerManager) GetCache(ns string) NsResourceCache {
	e := m.entry(ns)
	if e == nil || e.isStopped() || !e.synced.Load() {
		return nil
	}
	return &nsCache{factory: e.factory, ns: ns}
}

// stopAll cancels all namespace contexts and clears the entries map.
func (m *NsInformerManager) stopAll() {
	if m.rootCancel != nil {
		m.rootCancel()
	}
	m.entries.Range(func(key, value any) bool {
		if e, ok := value.(*nsEntry); ok {
			e.stop()
			m.entries.CompareAndDelete(key, e)
		}
		return true
	})
}

// ────────────────────────────────────────────────────────────────────────────
// Event handler helpers
// ────────────────────────────────────────────────────────────────────────────

// buildHandler constructs a ResourceEventHandlerFuncs that calls notifyNamespace(ns)
// on every Add, Update, and Delete event.
func (m *NsInformerManager) buildHandler(ns string) cache.ResourceEventHandlerFuncs {
	notify := func(_ any) { m.notifyNamespace(ns) }
	return cache.ResourceEventHandlerFuncs{
		AddFunc:    notify,
		UpdateFunc: func(_, newObj any) { m.notifyNamespace(ns) },
		DeleteFunc: notify,
	}
}

func (m *NsInformerManager) registerHandlers(ns string, entry *nsEntry) {
	factory := entry.factory
	handler := m.buildHandler(ns)
	workloads := newWorkloadEventHandler(ns, func() (routeView, bool) {
		m.callbackMu.RLock()
		targeted := m.targetCallback != nil
		m.callbackMu.RUnlock()
		if !targeted {
			return routeView{}, false
		}
		return entry.routeSnapshot(ns)
	}, m.notifyTargets, m.notifyNamespace)
	mustAdd := func(informer cache.SharedIndexInformer, handler cache.ResourceEventHandlerFuncs) {
		if _, err := informer.AddEventHandler(handler); err != nil {
			// Non-fatal: log and continue; cache still works without callback.
			ctrl.Log.WithName("synchronizer").Info("NsInformerManager: AddEventHandler failed", "warning", true, "error", err)
		}
	}

	mustAdd(factory.Apps().V1().StatefulSets().Informer(), handler)
	mustAdd(factory.Apps().V1().Deployments().Informer(), workloads)
	mustAdd(factory.Apps().V1().DaemonSets().Informer(), handler)
	mustAdd(factory.Apps().V1().ReplicaSets().Informer(), workloads)
	mustAdd(factory.Core().V1().Pods().Informer(), workloads)
	mustAdd(factory.Core().V1().Services().Informer(), handler)
	mustAdd(factory.Core().V1().PersistentVolumeClaims().Informer(), handler)
}

// ────────────────────────────────────────────────────────────────────────────
// nsCache — NsResourceCache implementation
// ────────────────────────────────────────────────────────────────────────────

// nsCache wraps a SharedInformerFactory to satisfy NsResourceCache.
type nsCache struct {
	factory informers.SharedInformerFactory
	ns      string
}

// Keep the lister order and return a non-nil empty slice on a successful empty list.
func listCached[T any](ns, method string, list func(labels.Selector) ([]*T, error)) []T {
	items, err := list(labels.Everything())
	if err != nil {
		ctrl.Log.WithName("synchronizer").Info("nsCache."+method+" error", "warning", true, "ns", ns, "error", err)
		return nil
	}
	result := make([]T, len(items))
	for i, item := range items {
		result[i] = *item
	}
	return result
}

func (c *nsCache) ListStatefulSets(ns string) []appsv1.StatefulSet {
	return listCached(ns, "ListStatefulSets", c.factory.Apps().V1().StatefulSets().Lister().StatefulSets(ns).List)
}

func (c *nsCache) ListDeployments(ns string) []appsv1.Deployment {
	return listCached(ns, "ListDeployments", c.factory.Apps().V1().Deployments().Lister().Deployments(ns).List)
}

func (c *nsCache) ListDaemonSets(ns string) []appsv1.DaemonSet {
	return listCached(ns, "ListDaemonSets", c.factory.Apps().V1().DaemonSets().Lister().DaemonSets(ns).List)
}

func (c *nsCache) ListReplicaSets(ns string) []appsv1.ReplicaSet {
	return listCached(ns, "ListReplicaSets", c.factory.Apps().V1().ReplicaSets().Lister().ReplicaSets(ns).List)
}

func (c *nsCache) ListPods(ns string) []corev1.Pod {
	return listCached(ns, "ListPods", c.factory.Core().V1().Pods().Lister().Pods(ns).List)
}

func (c *nsCache) ListServices(ns string) []corev1.Service {
	return listCached(ns, "ListServices", c.factory.Core().V1().Services().Lister().Services(ns).List)
}

func (c *nsCache) ListPVCs(ns string) []corev1.PersistentVolumeClaim {
	return listCached(ns, "ListPVCs", c.factory.Core().V1().PersistentVolumeClaims().Lister().PersistentVolumeClaims(ns).List)
}
