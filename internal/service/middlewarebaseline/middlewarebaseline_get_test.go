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

package middlewarebaseline

import (
	"strings"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestMiddlewareBaselineGetAndCacheIsolation(t *testing.T) {
	BaselineCache.Clear()
	t.Cleanup(BaselineCache.Clear)

	scheme := newScheme()
	mb := &v1.MiddlewareBaseline{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "redis-mb",
			Labels: map[string]string{v1.LabelPackageName: "pkg-redis-1"},
		},
		Spec: v1.MiddlewareBaselineSpec{
			Parameters: runtime.RawExtension{Raw: []byte(`{"port":6379}`)},
		},
	}

	// Cluster hit populates BaselineCache and returns an isolated copy.
	cliWithObj := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mb).Build()
	got, err := Get(t.Context(), cliWithObj, "redis-mb", "pkg-redis-1")
	if err != nil || got.Name != "redis-mb" {
		t.Fatalf("Get() cluster hit failed: got=%#v err=%v", got, err)
	}
	got.Labels[v1.LabelPackageName] = "mutated"
	got.Spec.Parameters.Raw[0] = 'Z'

	// Cluster miss falls back to cache and isolates mutations via deepcopy.
	emptyCli := fake.NewClientBuilder().WithScheme(scheme).Build()
	cached, err := Get(t.Context(), emptyCli, "redis-mb", "pkg-redis-1")
	if err != nil || string(cached.Spec.Parameters.Raw) != `{"port":6379}` || cached.Labels[v1.LabelPackageName] != "pkg-redis-1" {
		t.Fatalf("Get() cache hit failed: got=%#v err=%v", cached, err)
	}
	cached.Spec.Parameters.Raw[0] = 'X'
	again, err := Get(t.Context(), emptyCli, "redis-mb", "pkg-redis-1")
	if err != nil || string(again.Spec.Parameters.Raw) != `{"port":6379}` {
		t.Fatalf("cached deepcopy leaked mutation: %q", string(again.Spec.Parameters.Raw))
	}

	// Missing both cluster and package fails cleanly.
	if _, err := Get(t.Context(), emptyCli, "missing-mb", "missing-pkg"); err == nil || !strings.Contains(err.Error(), "get secret failed") {
		t.Fatalf("expected missing package error, got %v", err)
	}
}
