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

package testutil

import (
	"fmt"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

// GoroutineInfo describes one captured goroutine stack.
type GoroutineInfo struct {
	ID    string
	State string
	Stack string
}

// GoroutineSnapshot captures live goroutines indexed by goroutine ID.
type GoroutineSnapshot struct {
	byID map[string]GoroutineInfo
}

// CaptureGoroutines captures a snapshot of all currently running goroutines.
func CaptureGoroutines() GoroutineSnapshot {
	buf := make([]byte, 64*1024)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return GoroutineSnapshot{byID: parseGoroutines(string(buf[:n]))}
		}
		if len(buf) >= 16*1024*1024 {
			return GoroutineSnapshot{byID: parseGoroutines(string(buf[:n]))}
		}
		buf = make([]byte, len(buf)*2)
	}
}

func parseGoroutines(raw string) map[string]GoroutineInfo {
	out := make(map[string]GoroutineInfo)
	blocks := strings.Split(strings.TrimSpace(raw), "\n\n")
	for _, b := range blocks {
		b = strings.TrimSpace(b)
		if !strings.HasPrefix(b, "goroutine ") {
			continue
		}
		firstLine := b
		if idx := strings.IndexByte(b, '\n'); idx >= 0 {
			firstLine = b[:idx]
		}
		// Header format: "goroutine 123 [running]:" or "goroutine 123 [chan receive, 1 minutes]:"
		rest := strings.TrimPrefix(firstLine, "goroutine ")
		sp := strings.IndexByte(rest, ' ')
		if sp <= 0 {
			continue
		}
		id := rest[:sp]
		state := ""
		if lbrack := strings.IndexByte(rest, '['); lbrack >= 0 {
			if rbrack := strings.IndexByte(rest[lbrack+1:], ']'); rbrack >= 0 {
				state = rest[lbrack+1 : lbrack+1+rbrack]
			}
		}
		out[id] = GoroutineInfo{ID: id, State: state, Stack: b}
	}
	return out
}

func isIgnorableGoroutine(g GoroutineInfo) bool {
	ignorableSubstrings := []string{
		"internal/testutil.CaptureGoroutines",
		"k8s.io/klog/",
		"k8s.io/client-go/util/workqueue",
		"net/http.(*persistConn).readLoop",
		"net/http.(*persistConn).writeLoop",
		"net/http.(*Transport).dialConn",
		"os/signal.signal_recv",
		"os/signal.loop",
		"runtime.ensureSigM",
	}
	for _, sub := range ignorableSubstrings {
		if strings.Contains(g.Stack, sub) {
			return true
		}
	}
	return false
}

// FindLeakedGoroutines returns goroutines present in after but not in before,
// excluding known harmless library/runtime background goroutines.
func FindLeakedGoroutines(before, after GoroutineSnapshot) []GoroutineInfo {
	var leaks []GoroutineInfo
	for id, g := range after.byID {
		if _, existed := before.byID[id]; existed {
			continue
		}
		if isIgnorableGoroutine(g) {
			continue
		}
		leaks = append(leaks, g)
	}
	sort.Slice(leaks, func(i, j int) bool {
		return leaks[i].ID < leaks[j].ID
	})
	return leaks
}

// VerifyNoGoroutineLeaks waits briefly for asynchronous goroutines spawned since
// before to exit, and fails tb if unexpected goroutines remain.
// Do not invoke inside concurrent t.Parallel() tests or inside a testing/synctest bubble.
func VerifyNoGoroutineLeaks(tb testing.TB, before GoroutineSnapshot) {
	tb.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	var leaks []GoroutineInfo
	for {
		leaks = FindLeakedGoroutines(before, CaptureGoroutines())
		if len(leaks) == 0 {
			return
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "found %d unexpected goroutine(s):", len(leaks))
	for _, g := range leaks {
		fmt.Fprintf(&b, "\n---\n%s", g.Stack)
	}
	tb.Error(b.String())
}
