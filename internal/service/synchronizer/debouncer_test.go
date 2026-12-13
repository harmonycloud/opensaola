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
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestDebouncer_SingleNotify(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fired := make(chan struct{}, 1)
		d := &Debouncer{
			window:    50 * time.Millisecond,
			maxDelay:  5 * time.Second,
			triggerFn: func() { fired <- struct{}{} },
		}
		defer d.Stop()

		d.Notify()
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()

		select {
		case <-fired:
			// success
		default:
			t.Fatal("callback did not fire after debounce window")
		}
	})
}

func TestDebouncer_RapidNotify_Coalesced(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		count := make(chan struct{}, 10)
		d := &Debouncer{
			window:    100 * time.Millisecond,
			maxDelay:  5 * time.Second,
			triggerFn: func() { count <- struct{}{} },
		}
		defer d.Stop()

		// Send multiple rapid notifications.
		for i := 0; i < 5; i++ {
			d.Notify()
		}

		// Advance past debounce window and wait for any pending timer callbacks.
		time.Sleep(300 * time.Millisecond)
		synctest.Wait()

		close(count)
		total := 0
		for range count {
			total++
		}
		if total != 1 {
			t.Errorf("expected exactly 1 callback fire, got %d", total)
		}
	})
}

func TestDebouncer_MaxDelayForcesTrigger(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fired := make(chan struct{}, 5)
		d := &Debouncer{
			window:    100 * time.Millisecond,
			maxDelay:  300 * time.Millisecond,
			triggerFn: func() { fired <- struct{}{} },
		}
		defer d.Stop()

		// First Notify arms the timer; it fires after window (100ms) and sets lastFire.
		d.Notify()
		select {
		case <-fired:
			// Initial fire — expected at 100ms virtual time.
		case <-time.After(500 * time.Millisecond):
			t.Fatal("initial callback did not fire within timeout")
		}

		// Now continuously send Notify every 80ms so the debounce window never
		// expires on its own. The maxDelay ceiling (300ms) should force a fire.
		done := make(chan struct{})
		tickerDone := make(chan struct{})
		go func() {
			defer close(tickerDone)
			ticker := time.NewTicker(80 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					d.Notify()
				case <-done:
					return
				}
			}
		}()

		start := time.Now()
		select {
		case <-fired:
			elapsed := time.Since(start)
			if elapsed > 800*time.Millisecond {
				t.Errorf("maxDelay fire elapsed = %v, expected within 800ms", elapsed)
			}
		case <-time.After(2 * time.Second):
			close(done)
			<-tickerDone
			t.Fatal("maxDelay did not force a callback fire within timeout")
		}

		close(done)
		<-tickerDone
		d.Stop()
		synctest.Wait()
	})
}

func TestDebouncer_Stop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fired := make(chan struct{}, 1)
		d := &Debouncer{
			window:    50 * time.Millisecond,
			maxDelay:  5 * time.Second,
			triggerFn: func() { fired <- struct{}{} },
		}

		d.Notify()
		d.Stop()

		time.Sleep(200 * time.Millisecond)
		synctest.Wait()

		select {
		case <-fired:
			t.Fatal("callback should not fire after Stop")
		default:
			// success — no fire
		}
	})
}

func TestNsDebounceRegistry_NotifyMiddleware(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		targetFired := make(chan struct{}, 1)
		otherFired := make(chan struct{}, 1)
		r := &NsDebounceRegistry{
			debouncers: map[string]*Debouncer{
				registryKey("ns1", "target"): {
					window:    time.Millisecond,
					maxDelay:  time.Second,
					triggerFn: func() { targetFired <- struct{}{} },
				},
				registryKey("ns1", "other"): {
					window:    time.Millisecond,
					maxDelay:  time.Second,
					triggerFn: func() { otherFired <- struct{}{} },
				},
			},
		}
		defer func() {
			r.Unregister("ns1", "target")
			r.Unregister("ns1", "other")
			synctest.Wait()
		}()

		if ok := r.NotifyMiddleware("ns1", "target"); !ok {
			t.Fatal("NotifyMiddleware returned false for registered middleware")
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()

		select {
		case <-targetFired:
		default:
			t.Fatal("target middleware was not notified")
		}
		select {
		case <-otherFired:
			t.Fatal("other middleware should not be notified")
		default:
		}
		if ok := r.NotifyMiddleware("ns1", "missing"); ok {
			t.Fatal("NotifyMiddleware returned true for missing middleware")
		}
	})
}

func TestNsDebounceRegistry_UnregisterIfCurrentPreservesReplacement(t *testing.T) {
	r := &NsDebounceRegistry{debouncers: make(map[string]*Debouncer)}
	old := r.Register("ns1", "mid-a", func() {})
	replacement := r.Register("ns1", "mid-a", func() {})

	if r.UnregisterIfCurrent("ns1", "mid-a", old) {
		t.Fatal("old Debouncer unexpectedly removed its replacement")
	}
	r.mu.RLock()
	current := r.debouncers[registryKey("ns1", "mid-a")]
	r.mu.RUnlock()
	if current != replacement {
		t.Fatalf("registered Debouncer = %p, want replacement %p", current, replacement)
	}

	if !r.UnregisterIfCurrent("ns1", "mid-a", replacement) {
		t.Fatal("replacement Debouncer was not removed by its owner")
	}
	if r.NotifyMiddleware("ns1", "mid-a") {
		t.Fatal("removed Debouncer remained registered")
	}
}

func TestDebouncer_SingleFlightNoOverlap(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var inFlight atomic.Int32
		var maxConcurrent atomic.Int32
		var totalCalls atomic.Int32

		entered := make(chan struct{})
		release := make(chan struct{})
		var enterOnce sync.Once

		d := &Debouncer{
			window:   20 * time.Millisecond,
			maxDelay: 50 * time.Millisecond,
			triggerFn: func() {
				cur := inFlight.Add(1)
				for {
					prev := maxConcurrent.Load()
					if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
						break
					}
				}
				totalCalls.Add(1)
				enterOnce.Do(func() {
					close(entered)
					<-release
				})
				inFlight.Add(-1)
			},
		}
		defer d.Stop()

		d.TriggerNow()
		<-entered

		// Burst Notify calls across maxDelay while triggerFn is blocked.
		for range 5 {
			d.Notify()
			time.Sleep(30 * time.Millisecond)
		}
		d.TriggerNow()

		close(release)
		synctest.Wait()

		if got := maxConcurrent.Load(); got != 1 {
			t.Fatalf("maxConcurrent = %d, want 1", got)
		}
		if got := totalCalls.Load(); got != 2 {
			t.Fatalf("totalCalls = %d, want 2 (initial + single trailing rerun)", got)
		}
	})
}

func TestDebouncer_StopPreventsTrailingRerun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var totalCalls atomic.Int32
		entered := make(chan struct{})
		release := make(chan struct{})
		var enterOnce sync.Once

		d := &Debouncer{
			window:   20 * time.Millisecond,
			maxDelay: 50 * time.Millisecond,
			triggerFn: func() {
				totalCalls.Add(1)
				enterOnce.Do(func() {
					close(entered)
					<-release
				})
			},
		}

		d.TriggerNow()
		<-entered

		d.Notify()
		d.Stop()
		close(release)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()

		if got := totalCalls.Load(); got != 1 {
			t.Fatalf("totalCalls = %d, want 1 (Stop must prevent trailing rerun)", got)
		}
	})
}

func TestDebouncer_TriggerNowResetsWindow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		d := &Debouncer{window: 10 * time.Millisecond, maxDelay: time.Second, triggerFn: func() { calls.Add(1) }}
		defer d.Stop()

		d.Notify()
		time.Sleep(6 * time.Millisecond)
		d.TriggerNow()
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("immediate callback count = %d, want 1", got)
		}

		d.Notify()
		time.Sleep(5 * time.Millisecond) // Past the original deadline, inside the new window.
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("original timer fired during the new window, calls = %d", got)
		}
		time.Sleep(5 * time.Millisecond)
		synctest.Wait()
		if got := calls.Load(); got != 2 {
			t.Fatalf("callback count after second window = %d, want 2", got)
		}
	})
}
