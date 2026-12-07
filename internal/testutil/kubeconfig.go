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

// Package testutil provides shared helpers for unit and envtest suites.
package testutil

import (
	"os"
	"path/filepath"
	"testing"
)

const (
	envKubeconfig     = "KUBECONFIG"
	envK8sServiceHost = "KUBERNETES_SERVICE_HOST"
	envK8sServicePort = "KUBERNETES_SERVICE_PORT"
)

// NonexistentKubeconfigPath returns a deterministic file path that does not exist,
// preventing unit tests from accidentally reading ~/.kube/config.
func NonexistentKubeconfigPath() string {
	return filepath.Join(os.TempDir(), "opensaola-unit-nonexistent-kubeconfig")
}

// IsolateKubeconfig points KUBECONFIG at a nonexistent path and clears
// in-cluster Kubernetes service env vars for the lifetime of a TestMain run.
// Callers must invoke the returned restore function before returning from TestMain.
func IsolateKubeconfig() func() {
	vars := []string{envKubeconfig, envK8sServiceHost, envK8sServicePort}
	type saved struct {
		val     string
		present bool
	}
	prev := make(map[string]saved, len(vars))
	for _, k := range vars {
		v, ok := os.LookupEnv(k)
		prev[k] = saved{val: v, present: ok}
	}

	_ = os.Setenv(envKubeconfig, NonexistentKubeconfigPath())
	_ = os.Unsetenv(envK8sServiceHost)
	_ = os.Unsetenv(envK8sServicePort)

	return func() {
		for k, s := range prev {
			if s.present {
				_ = os.Setenv(k, s.val)
			} else {
				_ = os.Unsetenv(k)
			}
		}
	}
}

// IsolateKubeconfigForTest isolates KUBECONFIG and in-cluster Kubernetes env vars
// for the duration of tb. Note: do not use concurrently with t.Parallel().
func IsolateKubeconfigForTest(tb testing.TB) {
	tb.Helper()
	tb.Setenv(envKubeconfig, NonexistentKubeconfigPath())
	tb.Setenv(envK8sServiceHost, "")
	tb.Setenv(envK8sServicePort, "")
}
