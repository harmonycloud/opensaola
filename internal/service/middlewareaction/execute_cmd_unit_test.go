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

package middlewareaction

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/pkg/tools/ctxkeys"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestExecuteCmdWithRunner(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).Build()

	t.Run("empty command rejected", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		m := &v1.MiddlewareAction{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", Generation: 1}}
		called := false
		err := executeCmdWithRunner(&ctx, cli, v1.Step{Name: "empty"}, m, func(*exec.Cmd) ([]byte, error) {
			called = true
			return nil, nil
		})
		if err == nil || !strings.Contains(err.Error(), "command must not be empty") {
			t.Fatalf("expected empty command error, got %v", err)
		}
		if called {
			t.Fatal("runner must not be called for empty command")
		}
		cond := meta.FindStatusCondition(m.Status.Conditions, "STEP-empty")
		if cond == nil || cond.Status != metav1.ConditionFalse {
			t.Fatalf("expected failed condition, got %#v", cond)
		}
	})

	t.Run("runner failure sets failed condition", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		m := &v1.MiddlewareAction{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", Generation: 2}}
		step := v1.Step{Name: "run", CMD: v1.CMD{Command: []string{"echo hi"}}}
		err := executeCmdWithRunner(&ctx, cli, step, m, func(*exec.Cmd) ([]byte, error) {
			return []byte("exit status detail"), errors.New("exit status 1")
		})
		if err == nil {
			t.Fatal("expected command error")
		}
		cond := meta.FindStatusCondition(m.Status.Conditions, "STEP-run")
		if cond == nil || cond.Status != metav1.ConditionFalse {
			t.Fatalf("expected failed condition, got %#v", cond)
		}
	})

	t.Run("panic in runner recovered as error", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		m := &v1.MiddlewareAction{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", Generation: 3}}
		step := v1.Step{Name: "panic-step", CMD: v1.CMD{Command: []string{"echo hi"}}}
		err := executeCmdWithRunner(&ctx, cli, step, m, func(*exec.Cmd) ([]byte, error) {
			panic("boom")
		})
		if err == nil || !strings.Contains(err.Error(), "panic: boom") {
			t.Fatalf("expected panic error, got %v", err)
		}
		cond := meta.FindStatusCondition(m.Status.Conditions, "STEP-panic-step")
		if cond == nil || cond.Status != metav1.ConditionFalse {
			t.Fatalf("expected failed condition, got %#v", cond)
		}
	})

	t.Run("already succeeded step is skipped without invoking runner", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		m := &v1.MiddlewareAction{
			ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", Generation: 4},
			Status: v1.MiddlewareActionStatus{
				Conditions: []metav1.Condition{{Type: "STEP-done", Status: metav1.ConditionTrue}},
			},
		}
		called := false
		err := executeCmdWithRunner(&ctx, cli, v1.Step{Name: "done", CMD: v1.CMD{Command: []string{"echo hi"}}}, m, func(*exec.Cmd) ([]byte, error) {
			called = true
			return nil, nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if called {
			t.Fatal("already succeeded step should not invoke runner")
		}
	})

	t.Run("exposed string json and yaml outputs stored in context", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			format   string
			raw      string
			wantKey  bool
			checkVal func(*testing.T, any)
			wantErr  bool
		}{
			{
				name:    "string strips newlines",
				format:  "string",
				raw:     "hello\nworld\n",
				wantKey: true,
				checkVal: func(t *testing.T, v any) {
					t.Helper()
					if s, ok := v.(string); !ok || s != "helloworld" {
						t.Fatalf("got %#v, want %q", v, "helloworld")
					}
				},
			},
			{
				name:    "json preserves integers",
				format:  "json",
				raw:     `{"count":42,"ok":true}`,
				wantKey: true,
				checkVal: func(t *testing.T, v any) {
					t.Helper()
					m, ok := v.(map[string]any)
					if !ok || m["count"] != int64(42) || m["ok"] != true {
						t.Fatalf("unexpected decoded json: %#v", v)
					}
				},
			},
			{
				name:    "yaml empty document becomes empty map",
				format:  "yaml",
				raw:     "",
				wantKey: true,
				checkVal: func(t *testing.T, v any) {
					t.Helper()
					m, ok := v.(map[string]any)
					if !ok || m == nil || len(m) != 0 {
						t.Fatalf("expected non-nil empty map, got %#v", v)
					}
				},
			},
			{
				name:    "invalid yaml returns error",
				format:  "yaml",
				raw:     "broken: [",
				wantErr: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				m := &v1.MiddlewareAction{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", Generation: 5}}
				step := v1.Step{
					Name:   "s1",
					CMD:    v1.CMD{Command: []string{"ignored"}},
					Output: v1.Output{Expose: true, Type: tc.format},
				}
				err := executeCmdWithRunner(&ctx, cli, step, m, func(*exec.Cmd) ([]byte, error) {
					return []byte(tc.raw), nil
				})
				if (err != nil) != tc.wantErr {
					t.Fatalf("executeCmdWithRunner() err = %v, wantErr = %t", err, tc.wantErr)
				}
				if tc.wantErr {
					return
				}
				steps := ctxkeys.StepFrom(ctx)
				entry, ok := steps["s1"].(map[string]any)
				if !ok {
					t.Fatalf("expected step output map, got %#v", steps["s1"])
				}
				val, has := entry["output"]
				if has != tc.wantKey {
					t.Fatalf("output key presence = %t, want %t", has, tc.wantKey)
				}
				if tc.checkVal != nil {
					tc.checkVal(t, val)
				}
			})
		}
	})
}

func TestExecuteCmd_TimeoutCancelAndOutputCap(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).Build()

	t.Run("timeout kills sleeping command", func(t *testing.T) {
		origTimeout := cmdStepTimeout
		cmdStepTimeout = 80 * time.Millisecond
		t.Cleanup(func() { cmdStepTimeout = origTimeout })

		ctx := context.Background()
		m := &v1.MiddlewareAction{ObjectMeta: metav1.ObjectMeta{Name: "timeout", Namespace: "ns", Generation: 1}}
		step := v1.Step{Name: "sleep", CMD: v1.CMD{Command: []string{"sleep 5"}}}
		err := executeCmd(&ctx, cli, step, m)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
	})

	t.Run("parent cancellation aborts command", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		m := &v1.MiddlewareAction{ObjectMeta: metav1.ObjectMeta{Name: "cancel", Namespace: "ns", Generation: 1}}
		step := v1.Step{Name: "sleep", CMD: v1.CMD{Command: []string{"sleep 5"}}}
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		err := executeCmd(&ctx, cli, step, m)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("bounded output truncates excess bytes cleanly under concurrency", func(t *testing.T) {
		t.Parallel()
		buf := newCappedBuffer(64)
		var wg sync.WaitGroup
		chunk := bytes.Repeat([]byte("a"), 32)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				n, err := buf.Write(chunk)
				if err != nil || n != len(chunk) {
					t.Errorf("Write() = (%d, %v), want (%d, nil)", n, err, len(chunk))
				}
			}()
		}
		wg.Wait()
		got := string(buf.Bytes())
		if !strings.HasSuffix(got, actionTruncatedSuffix) {
			t.Fatalf("expected truncation marker suffix, got %q", got)
		}
		if len(got) != 64+len(actionTruncatedSuffix) {
			t.Fatalf("expected capped payload length + marker (%d), got %d", 64+len(actionTruncatedSuffix), len(got))
		}
	})

	t.Run("executeCmd real runner caps >1MiB output", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		m := &v1.MiddlewareAction{ObjectMeta: metav1.ObjectMeta{Name: "bigout", Namespace: "ns", Generation: 1}}
		// Produce ~1.2MiB on stdout and verify runner succeeds and command completes without SIGPIPE error.
		step := v1.Step{
			Name:   "big",
			CMD:    v1.CMD{Command: []string{"head -c 1258291 /dev/zero | tr '\\000' 'x'"}},
			Output: v1.Output{Expose: true, Type: "string"},
		}
		if err := executeCmd(&ctx, cli, step, m); err != nil {
			t.Fatalf("executeCmd() unexpected error: %v", err)
		}
		steps := ctxkeys.StepFrom(ctx)
		entry, ok := steps["big"].(map[string]any)
		if !ok {
			t.Fatalf("expected step map, got %#v", steps["big"])
		}
		outStr, ok := entry["output"].(string)
		if !ok || !strings.HasSuffix(outStr, "[output truncated]") || len(outStr) > maxActionCommandOutputBytes+len(actionTruncatedSuffix) {
			t.Fatalf("expected bounded truncated output, ok=%t len=%d", ok, len(outStr))
		}
	})
}

func TestCompletedStepRendersWithoutReplayingCommand(t *testing.T) {
	for _, command := range []string{"already-run", "{{"} {
		ctx := t.Context()
		action := &v1.MiddlewareAction{}
		action.Status.Conditions = []metav1.Condition{{Type: "STEP-done", Status: metav1.ConditionTrue}}
		step := v1.Step{Name: "done", CMD: v1.CMD{Command: []string{command}}}
		err := executeCmdWithRunner(&ctx, nil, step, action, func(*exec.Cmd) ([]byte, error) {
			t.Fatal("replayed completed command")
			return nil, nil
		})
		cond := action.Status.Conditions[0]
		if command == "{{" {
			if err == nil || !strings.Contains(err.Error(), "template parse error") || cond.Status != metav1.ConditionFalse {
				t.Fatalf("template error=%v, condition=%+v", err, cond)
			}
		} else if err != nil || cond.Status != metav1.ConditionTrue {
			t.Fatalf("completed step error=%v, condition=%+v", err, cond)
		}
	}
}
