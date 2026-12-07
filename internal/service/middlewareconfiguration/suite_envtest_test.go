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

package middlewareconfiguration

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/harmonycloud/opensaola/internal/testutil"
)

var (
	sharedConfigEnvOnce sync.Once
	sharedConfigEnv     *testutil.EnvtestSuite
	sharedConfigEnvErr  error
)

func TestMain(m *testing.M) {
	restore := testutil.IsolateKubeconfig()
	code := m.Run()
	if sharedConfigEnv != nil {
		if err := sharedConfigEnv.Stop(); err != nil {
			panic(err)
		}
	}
	restore()
	os.Exit(code)
}

func getSharedConfigEnv(t *testing.T) *testutil.EnvtestSuite {
	t.Helper()
	sharedConfigEnvOnce.Do(func() {
		sharedConfigEnv, sharedConfigEnvErr = testutil.StartEnvtest(
			[]string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
		)
	})
	if sharedConfigEnvErr != nil {
		t.Fatalf("start shared envtest: %v", sharedConfigEnvErr)
	}
	return sharedConfigEnv
}
