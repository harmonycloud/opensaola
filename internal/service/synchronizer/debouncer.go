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

// debouncer.go implements a per-Middleware debounce mechanism for informer event-driven status updates.
//
// When a rolling update triggers many Pod events in rapid succession, a plain event handler
// would cause a status write storm. This file provides:
//   - Debouncer     — per-Middleware debounce with configurable window and forced-fire ceiling.
//   - NsDebounceRegistry — namespace-scoped registry that manages all Debouncers.
//   - Package-level singleton helpers for easy use from informer EventHandlers.

import (
	"sync"
	"time"

	"github.com/spf13/viper"
	ctrl "sigs.k8s.io/controller-runtime"
)

func debounceDuration(key string, fallbackMS int) time.Duration {
	ms := viper.GetInt(key)
	if ms <= 0 {
		ms = fallbackMS
	}
	return time.Duration(ms) * time.Millisecond
}

// Debouncer coalesces high-frequency informer events for a single Middleware into
// at most one triggerFn call per debounce window.
//
// Behavior:
//   - If a pending timer already exists, subsequent Notify() calls are silently dropped.
//   - If no timer is pending, a new timer is armed for window duration.
//   - If time since last fire exceeds maxDelay, the trigger fires immediately to prevent
//     status from being stale during sustained high-frequency events.
type Debouncer struct {
	mu        sync.Mutex
	timer     *time.Timer
	window    time.Duration
	maxDelay  time.Duration
	running   bool
	dirty     bool
	stopped   bool
	gen       uint64
	lastFire  time.Time
	triggerFn func()
}

// NewDebouncer creates a Debouncer with the given trigger callback.
// window and maxDelay are read from viper configuration at creation time.
func NewDebouncer(triggerFn func()) *Debouncer {
	return &Debouncer{
		window:    debounceDuration("debounce_window_ms", 200),
		maxDelay:  debounceDuration("debounce_max_delay_ms", 5000),
		triggerFn: triggerFn,
	}
}

// Notify coalesces events until the current timer fires.
func (d *Debouncer) Notify() {
	d.notify(false)
}

// TriggerNow bypasses the debounce window. A running callback still gets
// at most one trailing run, just as it does for an ordinary notification.
func (d *Debouncer) TriggerNow() {
	d.notify(true)
}

func (d *Debouncer) notify(immediate bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return
	}
	if d.running {
		d.dirty = true
		return
	}
	if immediate || (!d.lastFire.IsZero() && time.Since(d.lastFire) >= d.maxDelay) {
		d.cancelTimerLocked()
		d.startRunLocked()
		return
	}
	if d.timer != nil {
		return
	}
	gen := d.gen
	d.timer = time.AfterFunc(d.window, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.stopped || d.gen != gen {
			return
		}
		d.timer = nil
		d.startRunLocked()
	})
}

// Stop can lose a race with a callback already waiting for the mutex.
// Invalidate that callback before starting a run or arming a new timer.
func (d *Debouncer) cancelTimerLocked() {
	if d.timer != nil {
		d.gen++
		d.timer.Stop()
		d.timer = nil
	}
}

func (d *Debouncer) startRunLocked() {
	d.running = true
	d.dirty = false
	d.lastFire = time.Now()
	go d.runLoop()
}

func (d *Debouncer) runLoop() {
	for {
		if d.triggerFn != nil {
			d.triggerFn()
		}
		d.mu.Lock()
		if !d.dirty || d.stopped || d.triggerFn == nil {
			d.running = false
			d.dirty = false
			d.mu.Unlock()
			return
		}
		d.dirty = false
		d.lastFire = time.Now()
		d.mu.Unlock()
	}
}

// Stop cancels any pending timer and clears the debouncer state.
// It is safe to call Stop multiple times.
func (d *Debouncer) Stop() {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.stopped = true
	d.cancelTimerLocked()
	d.dirty = false
}

// ---------------------------------------------------------------------------
// NsDebounceRegistry
// ---------------------------------------------------------------------------

// NsDebounceRegistry is a namespace-scoped registry that manages Debouncers
// keyed by "ns/midName". It is safe for concurrent use.
type NsDebounceRegistry struct {
	mu         sync.RWMutex
	debouncers map[string]*Debouncer
}

// registryKey returns the canonical map key for a given namespace and middleware name.
func registryKey(ns, midName string) string {
	return ns + "/" + midName
}

// Register creates and stores a new Debouncer for the given ns/midName pair.
// If one already exists it is stopped before being replaced. The returned
// pointer is an ownership token for identity-safe cleanup.
func (r *NsDebounceRegistry) Register(ns, midName string, triggerFn func()) *Debouncer {
	key := registryKey(ns, midName)
	debouncer := NewDebouncer(triggerFn)

	r.mu.Lock()
	defer r.mu.Unlock()

	if existing, ok := r.debouncers[key]; ok {
		existing.Stop()
		ctrl.Log.WithName("synchronizer").V(1).Info("debouncer replaced", "key", key)
	}
	r.debouncers[key] = debouncer
	ctrl.Log.WithName("synchronizer").V(1).Info("debouncer registered", "key", key)
	return debouncer
}

// Unregister stops and removes the Debouncer for the given ns/midName.
// It is a no-op if no such Debouncer exists.
func (r *NsDebounceRegistry) Unregister(ns, midName string) {
	r.unregister(registryKey(ns, midName), nil)
}

// UnregisterIfCurrent stops and removes a Debouncer only when it is still the
// instance registered by the caller. This prevents an old SyncV2 cleanup from
// removing a replacement registered during leader re-entry.
func (r *NsDebounceRegistry) UnregisterIfCurrent(ns, midName string, want *Debouncer) bool {
	return want != nil && r.unregister(registryKey(ns, midName), want)
}

func (r *NsDebounceRegistry) unregister(key string, want *Debouncer) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	current := r.debouncers[key]
	if current == nil || (want != nil && current != want) {
		return false
	}
	current.Stop()
	delete(r.debouncers, key)
	ctrl.Log.WithName("synchronizer").V(1).Info("debouncer unregistered", "key", key)
	return true
}

// NotifyNamespace notifies every Debouncer registered under the given namespace.
// It also handles workload events whose targets could not be fully resolved.
func (r *NsDebounceRegistry) NotifyNamespace(ns string) {
	prefix := ns + "/"

	// Use a read lock for iteration; Notify() uses its own per-Debouncer mutex.
	r.mu.RLock()
	defer r.mu.RUnlock()

	for key, d := range r.debouncers {
		if len(key) > len(prefix) && key[:len(prefix)] == prefix {
			d.Notify()
		}
	}
}

// NotifyMiddleware notifies the Debouncer registered for a single Middleware.
// It returns false when no Debouncer is registered for the target.
func (r *NsDebounceRegistry) NotifyMiddleware(ns, midName string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d := r.debouncers[registryKey(ns, midName)]
	if d != nil {
		d.Notify()
	}
	return d != nil
}

// StopAll stops every registered Debouncer and clears the registry.
// Typically called on controller shutdown.
func (r *NsDebounceRegistry) StopAll() {
	r.mu.Lock()
	defer r.mu.Unlock()

	for key, d := range r.debouncers {
		d.Stop()
		delete(r.debouncers, key)
		ctrl.Log.WithName("synchronizer").V(1).Info("debouncer stopped", "key", key)
	}
}

// ---------------------------------------------------------------------------
// Package-level singleton
// ---------------------------------------------------------------------------

// globalDebounceRegistry is the package-level singleton registry.
var globalDebounceRegistry = &NsDebounceRegistry{
	debouncers: make(map[string]*Debouncer),
}

// RegisterDebouncer registers a Debouncer for the given ns/midName in the global registry.
// triggerFn is typically the recomputeAndUpdateStatus callback for that Middleware.
func RegisterDebouncer(ns, midName string, triggerFn func()) *Debouncer {
	return globalDebounceRegistry.Register(ns, midName, triggerFn)
}

// UnregisterDebouncerIfCurrent removes only the Debouncer owned by the caller.
func UnregisterDebouncerIfCurrent(ns, midName string, want *Debouncer) bool {
	return globalDebounceRegistry.UnregisterIfCurrent(ns, midName, want)
}

// NotifyNamespace notifies all Debouncers in the given namespace via the global registry.
func NotifyNamespace(ns string) {
	globalDebounceRegistry.NotifyNamespace(ns)
}

// NotifyMiddleware notifies the Debouncer for a single Middleware.
// It returns false when no Debouncer is registered for the target.
func NotifyMiddleware(ns, midName string) bool {
	return globalDebounceRegistry.NotifyMiddleware(ns, midName)
}
