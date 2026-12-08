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

package middlewarepackage

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	"github.com/harmonycloud/opensaola/internal/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	sharedPackageEnvOnce sync.Once
	sharedPackageEnv     *testutil.EnvtestSuite
	sharedPackageEnvErr  error
)

func TestMain(m *testing.M) {
	restore := testutil.IsolateKubeconfig()
	code := m.Run()
	if sharedPackageEnv != nil {
		if err := sharedPackageEnv.Stop(); err != nil {
			panic(err)
		}
	}
	restore()
	os.Exit(code)
}

func getSharedPackageEnv(t *testing.T) *testutil.EnvtestSuite {
	t.Helper()
	sharedPackageEnvOnce.Do(func() {
		sharedPackageEnv, sharedPackageEnvErr = testutil.StartEnvtest(
			[]string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
		)
	})
	if sharedPackageEnvErr != nil {
		t.Fatalf("start shared envtest: %v", sharedPackageEnvErr)
	}
	return sharedPackageEnv
}

func cleanupPackageEnvtestArtifacts(t *testing.T, cli client.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Delete namespaced owners/resources in default and configured DataNamespace first.
	namespaces := []string{"default"}
	if packages.DataNamespace != "" && packages.DataNamespace != "default" {
		namespaces = append(namespaces, packages.DataNamespace)
	}
	for _, ns := range namespaces {
		var mids v1.MiddlewareList
		if err := cli.List(ctx, &mids, client.InNamespace(ns)); err == nil {
			for i := range mids.Items {
				deleteObjIgnoringNotFound(ctx, cli, &mids.Items[i])
			}
		}
		var mos v1.MiddlewareOperatorList
		if err := cli.List(ctx, &mos, client.InNamespace(ns)); err == nil {
			for i := range mos.Items {
				deleteObjIgnoringNotFound(ctx, cli, &mos.Items[i])
			}
		}
		var secrets corev1.SecretList
		if err := cli.List(ctx, &secrets, client.InNamespace(ns)); err == nil {
			for i := range secrets.Items {
				s := &secrets.Items[i]
				if s.Type == corev1.SecretTypeServiceAccountToken {
					continue
				}
				packages.InvalidatePackageCache(s.Name)
				deleteObjIgnoringNotFound(ctx, cli, s)
			}
		}
	}

	var cfgs v1.MiddlewareConfigurationList
	if err := cli.List(ctx, &cfgs); err == nil {
		for i := range cfgs.Items {
			deleteObjIgnoringNotFound(ctx, cli, &cfgs.Items[i])
		}
	}
	var mbs v1.MiddlewareBaselineList
	if err := cli.List(ctx, &mbs); err == nil {
		for i := range mbs.Items {
			deleteObjIgnoringNotFound(ctx, cli, &mbs.Items[i])
		}
	}
	var mobs v1.MiddlewareOperatorBaselineList
	if err := cli.List(ctx, &mobs); err == nil {
		for i := range mobs.Items {
			deleteObjIgnoringNotFound(ctx, cli, &mobs.Items[i])
		}
	}
	var mabs v1.MiddlewareActionBaselineList
	if err := cli.List(ctx, &mabs); err == nil {
		for i := range mabs.Items {
			deleteObjIgnoringNotFound(ctx, cli, &mabs.Items[i])
		}
	}
	var pkgs v1.MiddlewarePackageList
	if err := cli.List(ctx, &pkgs); err == nil {
		for i := range pkgs.Items {
			deleteObjIgnoringNotFound(ctx, cli, &pkgs.Items[i])
		}
	}
}

func deleteObjIgnoringNotFound(ctx context.Context, cli client.Client, obj client.Object) {
	key := client.ObjectKeyFromObject(obj)
	if len(obj.GetFinalizers()) > 0 {
		obj.SetFinalizers(nil)
		_ = cli.Update(ctx, obj)
	}
	err := cli.Delete(ctx, obj)
	if err != nil && !apierrors.IsNotFound(err) {
		return
	}
	// Strip finalizers again if Delete raced with an object still having finalizers.
	if fresh, ok := obj.DeepCopyObject().(client.Object); ok {
		if getErr := cli.Get(ctx, key, fresh); getErr == nil && len(fresh.GetFinalizers()) > 0 {
			fresh.SetFinalizers(nil)
			_ = cli.Update(ctx, fresh)
		}
	}
}
