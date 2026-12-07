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

package resource

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/resource/logger"
	"github.com/harmonycloud/opensaola/internal/service/middlewareactionbaseline"
	"github.com/harmonycloud/opensaola/internal/service/middlewarebaseline"
	"github.com/harmonycloud/opensaola/internal/service/middlewareconfiguration"
	"github.com/harmonycloud/opensaola/internal/service/middlewareoperatorbaseline"
	"github.com/spf13/viper"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestInitialize_SetsLogger verifies that Initialize sets the global logger.Log.
// 验证 Initialize 能正确设置全局 logger.Log。
func TestInitialize_SetsLogger(t *testing.T) {
	t.Cleanup(func() {
		viper.Reset()
		logger.Log = nil
	})

	// Set log level to info (1 = zerolog.InfoLevel).
	// 设置日志级别为 info（1 = zerolog.InfoLevel）。
	viper.Set("log.level", 1)

	Initialize()

	if logger.Log == nil {
		t.Fatal("expected logger.Log to be non-nil after Initialize")
	}
}

// TestInitialize_DefaultLogLevel verifies Initialize works with default (zero) log level.
// 验证 Initialize 在默认（零值）日志级别下也能正常工作。
func TestInitialize_DefaultLogLevel(t *testing.T) {
	t.Cleanup(func() {
		viper.Reset()
		logger.Log = nil
	})

	// Do not set log.level — viper returns 0 (zerolog.DebugLevel).
	// 不设置 log.level — viper 返回 0（zerolog.DebugLevel）。
	Initialize()

	if logger.Log == nil {
		t.Fatal("expected logger.Log to be non-nil after Initialize with default level")
	}
}

// TestInitCacheCleanupTimer_ContextCancel verifies that InitCacheCleanupTimer
// exits promptly when its context is canceled.
// 验证当 context 被取消时，InitCacheCleanupTimer 能及时退出。
func TestInitCacheCleanupTimer_ContextCancel(t *testing.T) {
	t.Cleanup(func() {
		viper.Reset()
	})

	// Use a very long interval so the ticker does not fire during the test.
	// 使用很长的间隔，确保 ticker 在测试期间不会触发。
	viper.Set("cache_cleanup_interval", 3600)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		InitCacheCleanupTimer(ctx)
		close(done)
	}()

	// Cancel the context and verify the goroutine exits within 1 second.
	// 取消 context 并验证 goroutine 在 1 秒内退出。
	cancel()

	select {
	case <-done:
		// Success: goroutine exited.
		// 成功：goroutine 已退出。
	case <-time.After(1 * time.Second):
		t.Fatal("InitCacheCleanupTimer did not exit within 1 second after context cancel")
	}
}

func TestInitCacheCleanupTimer_ClearsCachesAndExits(t *testing.T) {
	t.Cleanup(func() {
		viper.Reset()
		middlewareconfiguration.ConfigCache.Clear()
		middlewarebaseline.BaselineCache.Clear()
		middlewareoperatorbaseline.OperatorBaselineCache.Clear()
		middlewareactionbaseline.ActionBaselineCache.Clear()
	})

	synctest.Test(t, func(t *testing.T) {
		viper.Set("cache_cleanup_interval", 1)

		middlewareconfiguration.ConfigCache.Set("k1", v1.MiddlewareConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "c1"}})
		middlewarebaseline.BaselineCache.Set("k2", v1.MiddlewareBaseline{ObjectMeta: metav1.ObjectMeta{Name: "b1"}})
		middlewareoperatorbaseline.OperatorBaselineCache.Set("k3", v1.MiddlewareOperatorBaseline{ObjectMeta: metav1.ObjectMeta{Name: "o1"}})
		middlewareactionbaseline.ActionBaselineCache.Set("k4", v1.MiddlewareActionBaseline{ObjectMeta: metav1.ObjectMeta{Name: "a1"}})

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			InitCacheCleanupTimer(ctx)
		}()

		time.Sleep(time.Second)
		synctest.Wait()

		if _, ok := middlewareconfiguration.ConfigCache.Get("k1"); ok {
			t.Fatal("expected ConfigCache to be cleared")
		}
		if _, ok := middlewarebaseline.BaselineCache.Get("k2"); ok {
			t.Fatal("expected BaselineCache to be cleared")
		}
		if _, ok := middlewareoperatorbaseline.OperatorBaselineCache.Get("k3"); ok {
			t.Fatal("expected OperatorBaselineCache to be cleared")
		}
		if _, ok := middlewareactionbaseline.ActionBaselineCache.Get("k4"); ok {
			t.Fatal("expected ActionBaselineCache to be cleared")
		}

		cancel()
		<-done
	})
}

func TestInitActionsCleanupTimer_DeletesOnlyExpiredAndExits(t *testing.T) {
	t.Cleanup(viper.Reset)

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		viper.Set("cache_cleanup_interval", 300)
		now := time.Now()
		expired := &v1.MiddlewareAction{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "expired-action",
				Namespace:         "ns",
				CreationTimestamp: metav1.NewTime(now.Add(-time.Minute)),
			},
		}
		fresh := &v1.MiddlewareAction{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "fresh-action",
				Namespace:         "ns",
				CreationTimestamp: metav1.NewTime(now.Add(9 * time.Minute)),
			},
		}
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(expired, fresh).Build()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			InitActionsCleanupTimer(ctx, cli)
		}()

		// Ticker fires at 600s; expired becomes 11m old (> 5m), fresh is 1m old (< 5m).
		time.Sleep(600 * time.Second)
		synctest.Wait()

		var gotExpired, gotFresh v1.MiddlewareAction
		if err := cli.Get(context.Background(), client.ObjectKeyFromObject(expired), &gotExpired); err == nil {
			t.Fatal("expected expired MiddlewareAction to be deleted")
		}
		if err := cli.Get(context.Background(), client.ObjectKeyFromObject(fresh), &gotFresh); err != nil {
			t.Fatalf("expected fresh MiddlewareAction to remain: %v", err)
		}

		cancel()
		<-done
	})
}

func TestInitCacheCleanupTimer_NonPositiveIntervalFallback(t *testing.T) {
	t.Cleanup(viper.Reset)

	for _, raw := range []int64{0, -10} {
		viper.Set("cache_cleanup_interval", raw)
		if got := cacheCleanupInterval(); got != defaultCacheCleanupInterval {
			t.Fatalf("cacheCleanupInterval() for %d = %v, want %v", raw, got, defaultCacheCleanupInterval)
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			InitCacheCleanupTimer(ctx)
		}()
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatalf("InitCacheCleanupTimer(%d) did not exit after cancel", raw)
		}
	}
}

func TestCleanupExpiredActions_SkipsUpdatingAndUsesFallbackInterval(t *testing.T) {
	t.Cleanup(viper.Reset)

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	updatingExpired := &v1.MiddlewareAction{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "updating-expired",
			Namespace:         "ns",
			CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Hour)),
		},
		Status: v1.MiddlewareActionStatus{State: v1.StateUpdating},
	}
	availableExpired := &v1.MiddlewareAction{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "available-expired",
			Namespace:         "ns",
			CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Hour)),
		},
		Status: v1.MiddlewareActionStatus{State: v1.StateAvailable},
	}
	recentFailed := &v1.MiddlewareAction{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "recent-unavailable",
			Namespace:         "ns",
			CreationTimestamp: metav1.NewTime(now.Add(-10 * time.Minute)),
		},
		Status: v1.MiddlewareActionStatus{State: v1.StateUnavailable},
	}

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(updatingExpired, availableExpired, recentFailed).Build()

	// Unset cache_cleanup_interval (0) falls back to 3600s, so recentFailed (10m) is kept while availableExpired (2h) is deleted; updatingExpired (2h) is skipped.
	viper.Set("cache_cleanup_interval", 0)
	cleanupExpiredActions(t.Context(), cli, cacheCleanupInterval())

	if err := cli.Get(t.Context(), client.ObjectKeyFromObject(updatingExpired), &v1.MiddlewareAction{}); err != nil {
		t.Fatalf("expected updating action to be skipped, got %v", err)
	}
	if err := cli.Get(t.Context(), client.ObjectKeyFromObject(availableExpired), &v1.MiddlewareAction{}); err == nil {
		t.Fatal("expected expired available action to be deleted")
	}
	if err := cli.Get(t.Context(), client.ObjectKeyFromObject(recentFailed), &v1.MiddlewareAction{}); err != nil {
		t.Fatalf("expected recent action within fallback interval to remain, got %v", err)
	}
}
