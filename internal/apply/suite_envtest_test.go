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

package apply

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/harmonycloud/opensaola/internal/testutil"
)

var (
	sharedK8sEnvOnce sync.Once
	sharedK8sEnv     *testutil.EnvtestSuite
	sharedK8sEnvErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedK8sEnv != nil {
		if err := sharedK8sEnv.Stop(); err != nil {
			panic(err)
		}
	}
	os.Exit(code)
}

func getSharedK8sEnv(t *testing.T) *testutil.EnvtestSuite {
	t.Helper()
	sharedK8sEnvOnce.Do(func() {
		sharedK8sEnv, sharedK8sEnvErr = testutil.StartEnvtest(
			[]string{filepath.Join("..", "..", "config", "crd", "bases")},
		)
	})
	if sharedK8sEnvErr != nil {
		t.Fatalf("start shared k8s envtest: %v", sharedK8sEnvErr)
	}
	return sharedK8sEnv
}
