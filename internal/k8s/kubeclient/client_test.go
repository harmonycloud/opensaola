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

package kubeclient

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

// TestGetDynClient_NoKubeconfig verifies that GetDynClient returns a non-nil
// error when no kubeconfig is available.
// 验证在没有 kubeconfig 的情况下，GetDynClient 返回非 nil 的错误。
func TestGetDynClient_NoKubeconfig(t *testing.T) {
	// Ensure no kubeconfig is available by clearing relevant env vars.
	// 通过清除相关环境变量确保没有可用的 kubeconfig。
	t.Setenv("KUBECONFIG", "/nonexistent/kubeconfig")
	t.Setenv("HOME", "/nonexistent/home")
	SetRestConfig(nil)
	t.Cleanup(func() {
		SetRestConfig(nil)
	})

	client, err := GetDynClient()
	if err == nil {
		t.Error("expected error from GetDynClient when no kubeconfig is available, got nil")
	}
	if client != nil {
		t.Errorf("expected nil client when no kubeconfig, got %v", client)
	}
}

// TestGetDiscoveryClient_NoKubeconfig verifies that GetDiscoveryClient returns
// a non-nil error when no kubeconfig is available.
// 验证在没有 kubeconfig 的情况下，GetDiscoveryClient 返回非 nil 的错误。
func TestGetDiscoveryClient_NoKubeconfig(t *testing.T) {
	t.Setenv("KUBECONFIG", "/nonexistent/kubeconfig")
	t.Setenv("HOME", "/nonexistent/home")
	SetRestConfig(nil)
	t.Cleanup(func() {
		SetRestConfig(nil)
	})

	client, err := GetDiscoveryClient()
	if err == nil {
		t.Error("expected error from GetDiscoveryClient when no kubeconfig is available, got nil")
	}
	if client != nil {
		t.Errorf("expected nil client when no kubeconfig, got %v", client)
	}
}

// TestGetClientSet_NoKubeconfig verifies that GetClientSet returns a non-nil
// error when no kubeconfig is available.
// 验证在没有 kubeconfig 的情况下，GetClientSet 返回非 nil 的错误。
func TestGetClientSet_NoKubeconfig(t *testing.T) {
	t.Setenv("KUBECONFIG", "/nonexistent/kubeconfig")
	t.Setenv("HOME", "/nonexistent/home")
	SetRestConfig(nil)
	t.Cleanup(func() {
		SetRestConfig(nil)
	})

	clientset, err := GetClientSet()
	if err == nil {
		t.Error("expected error from GetClientSet when no kubeconfig is available, got nil")
	}
	if clientset != nil {
		t.Errorf("expected nil clientset when no kubeconfig, got %v", clientset)
	}
}

func TestSetAndGetRestConfig_DefaultsCopyAndInvalidation(t *testing.T) {
	origLoader := loadDefaultRestConfig
	t.Cleanup(func() {
		loadDefaultRestConfig = origLoader
		SetRestConfig(nil)
	})

	input := &rest.Config{Host: "https://127.0.0.1:6443"}
	SetRestConfig(input)
	if input.QPS != 0 || input.Burst != 0 || input.Timeout != 0 {
		t.Fatalf("SetRestConfig mutated caller struct: %#v", input)
	}

	got, err := GetRestConfig()
	if err != nil {
		t.Fatalf("GetRestConfig() error = %v", err)
	}
	if got.QPS != defaultKubeQPS || got.Burst != defaultKubeBurst || got.Timeout != defaultKubeTimeout {
		t.Fatalf("expected defaults (%.0f/%d/%v), got (%.0f/%d/%v)", defaultKubeQPS, defaultKubeBurst, defaultKubeTimeout, got.QPS, got.Burst, got.Timeout)
	}

	// Mutating the returned copy must not affect stored config.
	got.Host = "https://mutated.invalid"
	got2, err := GetRestConfig()
	if err != nil {
		t.Fatalf("GetRestConfig() second call error = %v", err)
	}
	if got2.Host != "https://127.0.0.1:6443" {
		t.Fatalf("expected stored Host unchanged, got %q", got2.Host)
	}

	// Explicit values are preserved.
	custom := &rest.Config{Host: "https://10.0.0.1:6443", QPS: 120, Burst: 240, Timeout: 12 * time.Second}
	SetRestConfig(custom)
	gotCustom, err := GetRestConfig()
	if err != nil {
		t.Fatalf("GetRestConfig(custom) error = %v", err)
	}
	if gotCustom.QPS != 120 || gotCustom.Burst != 240 || gotCustom.Timeout != 12*time.Second {
		t.Fatalf("expected custom config preserved, got %#v", gotCustom)
	}

	// Clients are built and invalidated when SetRestConfig replaces the config.
	cs1, err := GetClientSet()
	if err != nil || cs1 == nil {
		t.Fatalf("GetClientSet() error = %v, cs=%v", err, cs1)
	}
	dyn1, err := GetDynClient()
	if err != nil || dyn1 == nil {
		t.Fatalf("GetDynClient() error = %v, dyn=%v", err, dyn1)
	}
	dc1, err := GetDiscoveryClient()
	if err != nil || dc1 == nil {
		t.Fatalf("GetDiscoveryClient() error = %v, dc=%v", err, dc1)
	}
	ae1, err := GetApiextensionsv1Client()
	if err != nil || ae1 == nil {
		t.Fatalf("GetApiextensionsv1Client() error = %v, ae=%v", err, ae1)
	}

	// Cached pointer reused before invalidation.
	cs1Again, err := GetClientSet()
	if err != nil || cs1Again != cs1 {
		t.Fatalf("expected cached clientset pointer reuse, got %p vs %p (err=%v)", cs1Again, cs1, err)
	}

	// Resetting config invalidates cached clients.
	SetRestConfig(&rest.Config{Host: "https://10.0.0.2:6443"})
	cs2, err := GetClientSet()
	if err != nil || cs2 == nil || cs2 == cs1 {
		t.Fatalf("expected new clientset after SetRestConfig, got %p vs %p (err=%v)", cs2, cs1, err)
	}
	dyn2, err := GetDynClient()
	if err != nil || dyn2 == nil || dyn2 == dyn1 {
		t.Fatalf("expected new dynamic client after SetRestConfig")
	}
	dc2, err := GetDiscoveryClient()
	if err != nil || dc2 == nil || dc2 == dc1 {
		t.Fatalf("expected new discovery client after SetRestConfig")
	}
	ae2, err := GetApiextensionsv1Client()
	if err != nil || ae2 == nil || ae2 == ae1 {
		t.Fatalf("expected new apiextensions client after SetRestConfig")
	}
}

func TestGetWatchDynClient_ClearsTimeoutAndPreservesUnaryTimeout(t *testing.T) {
	t.Cleanup(func() {
		SetRestConfig(nil)
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("watch") == "true" {
			time.Sleep(120 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte(`{"type":"BOOKMARK","object":{"apiVersion":"v1","kind":"ConfigMap","metadata":{"resourceVersion":"1"}}}` + "\n"))
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		if r.URL.Path == "/slow-unary" {
			time.Sleep(120 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Status","status":"Success"}`))
	}))
	defer srv.Close()

	SetRestConfig(&rest.Config{Host: srv.URL, Timeout: 50 * time.Millisecond})

	gotCfg, err := GetRestConfig()
	if err != nil {
		t.Fatalf("GetRestConfig() error = %v", err)
	}
	if gotCfg.Timeout != 50*time.Millisecond {
		t.Fatalf("GetRestConfig().Timeout = %s, want 50ms", gotCfg.Timeout)
	}

	watchDyn, err := GetWatchDynClient()
	if err != nil || watchDyn == nil {
		t.Fatalf("GetWatchDynClient() error = %v, client = %v", err, watchDyn)
	}
	watchDynAgain, err := GetWatchDynClient()
	if err != nil || watchDynAgain != watchDyn {
		t.Fatalf("expected cached watch dynamic client reuse, got %p vs %p (err=%v)", watchDynAgain, watchDyn, err)
	}

	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	watcher, err := watchDyn.Resource(gvr).Namespace("default").Watch(t.Context(), metav1.ListOptions{Watch: true})
	if err != nil {
		t.Fatalf("Watch with watchDyn failed after timeout window: %v", err)
	}
	defer watcher.Stop()

	select {
	case ev, ok := <-watcher.ResultChan():
		if !ok || ev.Type != "BOOKMARK" {
			t.Fatalf("unexpected watch event: ok=%v type=%v", ok, ev.Type)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watch event")
	}

	// Unary dynamic client keeps the configured 50ms timeout (verify a single unary List exceeding 50ms fails immediately, without Watch retries).
	unaryCfg, err := GetRestConfig()
	if err != nil {
		t.Fatalf("GetRestConfig() error = %v", err)
	}
	unaryHTTP, err := rest.HTTPClientFor(unaryCfg)
	if err != nil {
		t.Fatalf("rest.HTTPClientFor(unaryCfg) error = %v", err)
	}
	if unaryHTTP.Timeout != 50*time.Millisecond {
		t.Fatalf("unaryHTTP.Timeout = %s, want 50ms", unaryHTTP.Timeout)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/slow-unary", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := unaryHTTP.Do(req)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Fatal("expected unary HTTP client with 50ms timeout to fail slow request")
	}

	// Verify GetDynClient() itself still succeeds (built cleanly alongside GetWatchDynClient).
	if unaryDyn, err := GetDynClient(); err != nil || unaryDyn == nil {
		t.Fatalf("GetDynClient() error = %v, client = %v", err, unaryDyn)
	}

	// SetRestConfig invalidates watchDynClient too.
	SetRestConfig(&rest.Config{Host: srv.URL, Timeout: 50 * time.Millisecond})
	watchDyn2, err := GetWatchDynClient()
	if err != nil || watchDyn2 == nil || watchDyn2 == watchDyn {
		t.Fatalf("expected new watch dynamic client after SetRestConfig, got %p vs %p (err=%v)", watchDyn2, watchDyn, err)
	}
}

func TestGetRestConfig_DoesNotCacheTransientLoaderErrors(t *testing.T) {
	origLoader := loadDefaultRestConfig
	t.Cleanup(func() {
		loadDefaultRestConfig = origLoader
		SetRestConfig(nil)
	})

	SetRestConfig(nil)
	calls := 0
	loadDefaultRestConfig = func() (*rest.Config, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("temporary kubeconfig error")
		}
		return &rest.Config{Host: "https://recovered.local:6443"}, nil
	}

	if _, err := GetRestConfig(); err == nil {
		t.Fatal("expected initial error when loader fails")
	}
	got, err := GetRestConfig()
	if err != nil {
		t.Fatalf("expected subsequent GetRestConfig() to recover instead of caching sticky error, got %v", err)
	}
	if got.Host != "https://recovered.local:6443" {
		t.Fatalf("unexpected Host %q", got.Host)
	}
}
