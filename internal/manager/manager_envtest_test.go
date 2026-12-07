//go:build envtest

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

package manager

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/k8s/kubeclient"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	"github.com/harmonycloud/opensaola/internal/service/synchronizer"
	"github.com/harmonycloud/opensaola/internal/service/watcher"
	"github.com/harmonycloud/opensaola/internal/testutil"
	"github.com/harmonycloud/opensaola/pkg/tools"
	"github.com/spf13/viper"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var sharedEnv *testutil.EnvtestSuite

func TestMain(m *testing.M) {
	var err error
	sharedEnv, err = testutil.StartEnvtest([]string{filepath.Join("..", "..", "config", "crd", "bases")})
	if err != nil {
		panic(err)
	}
	code := m.Run()
	if stopErr := sharedEnv.Stop(); stopErr != nil {
		panic(stopErr)
	}
	os.Exit(code)
}

func TestManagerRuntimeWiringAndSecretTransformEnvtest(t *testing.T) {
	prevCleanup := viper.Get("cache_cleanup_interval")
	prevSync := viper.Get("sync_customresource_interval_seconds")
	viper.Set("cache_cleanup_interval", 1800)
	viper.Set("sync_customresource_interval_seconds", 10)
	prevDataNs := packages.DataNamespace
	t.Cleanup(func() {
		viper.Set("cache_cleanup_interval", prevCleanup)
		viper.Set("sync_customresource_interval_seconds", prevSync)
		packages.SetDataNamespace(prevDataNs)
		packages.SetAPIReader(nil)
		k8s.SetStatusAPIReader(nil)
		apply.ConfigureManagedResources(nil)
		apply.ConfigureIntentSchemaArchive("", nil)
		apply.ConfigureResourceIntents(nil)
		kubeclient.SetRestConfig(nil)
		tools.ResetCapabilitiesCache()
		watcher.StopAllCRWatchers()
		synchronizer.StopAllSyncCustomResources()
	})

	ns := sharedEnv.NewNamespace(t, "mgr-wiring")
	packages.SetDataNamespace(ns)

	cfg := Config{
		MetricsAddr:          "0",
		ProbeAddr:            "0",
		EnableLeaderElection: false,
		KubeQPS:              200,
		KubeBurst:            400,
		KubeTimeout:          15 * time.Second,
	}
	bizCfg, leaderCfg := BuildRESTConfigs(sharedEnv.Config, cfg)
	mgr, err := ctrl.NewManager(bizCfg, BuildManagerOptions(NewScheme(), leaderCfg, cfg))
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	if err := WireRuntimeDependencies(bizCfg, mgr); err != nil {
		t.Fatalf("WireRuntimeDependencies() error = %v", err)
	}
	restCfg, err := kubeclient.GetRestConfig()
	if err != nil {
		t.Fatalf("kubeclient.GetRestConfig() error = %v", err)
	}
	if restCfg.Host != bizCfg.Host || restCfg.QPS != bizCfg.QPS || restCfg.Burst != bizCfg.Burst {
		t.Fatalf("unexpected injected kubeclient config: got (%s, qps=%.0f, burst=%d), want (%s, qps=%.0f, burst=%d)",
			restCfg.Host, restCfg.QPS, restCfg.Burst, bizCfg.Host, bizCfg.QPS, bizCfg.Burst)
	}
	if err := RegisterControllers(mgr); err != nil {
		t.Fatalf("RegisterControllers() error = %v", err)
	}
	if err := AddHealthAndBackgroundRunnables(bizCfg, mgr, nil); err != nil {
		t.Fatalf("AddHealthAndBackgroundRunnables() error = %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	startErr := make(chan error, 1)
	go func() {
		startErr <- mgr.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-startErr:
			if err != nil {
				t.Errorf("mgr.Start() returned error: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("timed out waiting for manager shutdown")
		}
	})

	waitCtx, waitCancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer waitCancel()
	if !mgr.GetCache().WaitForCacheSync(waitCtx) {
		t.Fatal("manager cache failed to sync")
	}

	// Verify Secret informer Transform strips Data from cached reads while
	// APIReader preserves full Secret.Data (the exact production contract).
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pkg-secret-transform",
			Namespace: ns,
			Labels:    map[string]string{v1.LabelProject: consts.ProjectOpenSaola},
		},
		Data: map[string][]byte{packages.Release: []byte("archive-payload")},
	}
	if err := sharedEnv.Client.Create(t.Context(), secret); err != nil {
		t.Fatalf("create test secret: %v", err)
	}

	var cachedSecret corev1.Secret
	err = wait.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
		if err := mgr.GetClient().Get(ctx, client.ObjectKeyFromObject(secret), &cachedSecret); err != nil {
			return false, nil
		}
		return cachedSecret.Labels[v1.LabelProject] == consts.ProjectOpenSaola, nil
	})
	if err != nil {
		t.Fatalf("wait for cached secret: %v", err)
	}
	if len(cachedSecret.Data) != 0 {
		t.Fatalf("expected Secret.Data stripped in manager cache, got keys=%v", len(cachedSecret.Data))
	}

	var directSecret corev1.Secret
	if err := mgr.GetAPIReader().Get(t.Context(), client.ObjectKeyFromObject(secret), &directSecret); err != nil {
		t.Fatalf("APIReader Get secret: %v", err)
	}
	if string(directSecret.Data[packages.Release]) != "archive-payload" {
		t.Fatalf("expected APIReader to preserve Secret.Data, got %q", string(directSecret.Data[packages.Release]))
	}

	// Verify wired controllers actively reconcile a cluster resource.
	mob := &v1.MiddlewareOperatorBaseline{
		ObjectMeta: metav1.ObjectMeta{Name: "mob-real-mgr-test"},
		Spec: v1.MiddlewareOperatorBaselineSpec{
			GVKs: []v1.GVK{{Name: "workload", Group: "apps", Version: "v1", Kind: "Deployment"}},
		},
	}
	if err := sharedEnv.Client.Create(t.Context(), mob); err != nil {
		t.Fatalf("create MOB: %v", err)
	}
	t.Cleanup(func() {
		ctxDel, cancelDel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelDel()
		_ = sharedEnv.Client.Delete(ctxDel, mob)
	})

	err = wait.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
		var got v1.MiddlewareOperatorBaseline
		if err := sharedEnv.Client.Get(ctx, client.ObjectKeyFromObject(mob), &got); err != nil {
			return false, nil
		}
		return got.Status.ObservedGeneration == got.Generation && got.Status.State == v1.StateAvailable, nil
	})
	if err != nil {
		t.Fatalf("MOB did not reconcile through real manager: %v", err)
	}
}
