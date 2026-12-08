//go:build envtest || integration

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
	"context"
	"fmt"
	"testing"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s/kubeclient"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// EnvtestSuite holds a shared envtest Kubernetes API server instance and client.
type EnvtestSuite struct {
	Env               *envtest.Environment
	Config            *rest.Config
	Scheme            *runtime.Scheme
	Client            client.WithWatch
	restoreKubeconfig func()
}

// StartEnvtest starts an envtest environment with the given CRD directories and extra CRDs.
// KUBECONFIG is isolated and UseExistingCluster is forced to false.
func StartEnvtest(crdDirPaths []string, extraCRDs ...*apiextensionsv1.CustomResourceDefinition) (*EnvtestSuite, error) {
	restore := IsolateKubeconfig()
	env := &envtest.Environment{
		UseExistingCluster:    ptr.To(false),
		CRDDirectoryPaths:     crdDirPaths,
		CRDs:                  extraCRDs,
		ErrorIfCRDPathMissing: len(crdDirPaths) > 0,
	}
	cfg, err := env.Start()
	if err != nil {
		restore()
		return nil, fmt.Errorf("start envtest: %w", err)
	}
	cfg.QPS = 200
	cfg.Burst = 400

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme,
		apiextensionsv1.AddToScheme,
		v1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			_ = env.Stop()
			restore()
			return nil, fmt.Errorf("register scheme: %w", err)
		}
	}

	httpClient, err := rest.HTTPClientFor(cfg)
	if err != nil {
		_ = env.Stop()
		restore()
		return nil, fmt.Errorf("build http client: %w", err)
	}
	mapper, err := kubeclient.NewManagerRESTMapper(cfg, httpClient)
	if err != nil {
		_ = env.Stop()
		restore()
		return nil, fmt.Errorf("build REST mapper: %w", err)
	}
	cli, err := client.NewWithWatch(cfg, client.Options{
		Scheme:     scheme,
		HTTPClient: httpClient,
		Mapper:     mapper,
	})
	if err != nil {
		_ = env.Stop()
		restore()
		return nil, fmt.Errorf("build envtest client: %w", err)
	}

	return &EnvtestSuite{
		Env:               env,
		Config:            cfg,
		Scheme:            scheme,
		Client:            cli,
		restoreKubeconfig: restore,
	}, nil
}

// Stop stops the envtest environment and restores environment variables.
func (s *EnvtestSuite) Stop() error {
	if s == nil {
		return nil
	}
	var err error
	if s.Env != nil {
		err = s.Env.Stop()
	}
	if s.restoreKubeconfig != nil {
		s.restoreKubeconfig()
	}
	return err
}

// NewNamespace creates a unique Namespace and schedules its deletion during tb.Cleanup.
func (s *EnvtestSuite) NewNamespace(tb testing.TB, prefix string) string {
	tb.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: prefix + "-"}}
	if err := s.Client.Create(tb.Context(), ns); err != nil {
		tb.Fatalf("create namespace %q: %v", prefix, err)
	}
	tb.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := s.Client.Delete(ctx, ns)
		if err != nil && !apierrors.IsNotFound(err) {
			tb.Logf("cleanup namespace %s: %v", ns.Name, err)
		}
	})
	return ns.Name
}
