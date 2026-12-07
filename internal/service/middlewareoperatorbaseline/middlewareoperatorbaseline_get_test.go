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

package middlewareoperatorbaseline

import (
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestMiddlewareOperatorBaselineGetAndCacheIsolation(t *testing.T) {
	OperatorBaselineCache.Clear()
	t.Cleanup(OperatorBaselineCache.Clear)

	scheme := newScheme()
	mob := &v1.MiddlewareOperatorBaseline{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "redis-mob",
			Labels: map[string]string{v1.LabelPackageName: "pkg-redis-1"},
		},
		Spec: v1.MiddlewareOperatorBaselineSpec{
			GVKs: []v1.GVK{{Name: "workload", Group: "apps", Version: "v1", Kind: "Deployment"}},
		},
	}

	cliWithObj := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mob).Build()
	got, err := Get(t.Context(), cliWithObj, "redis-mob", "pkg-redis-1")
	if err != nil || len(got.Spec.GVKs) != 1 {
		t.Fatalf("Get() cluster hit failed: got=%#v err=%v", got, err)
	}
	got.Labels[v1.LabelPackageName] = "mutated"
	got.Spec.GVKs[0].Name = "mutated-from-cluster-hit"

	emptyCli := fake.NewClientBuilder().WithScheme(scheme).Build()
	cached, err := Get(t.Context(), emptyCli, "redis-mob", "pkg-redis-1")
	if err != nil || len(cached.Spec.GVKs) != 1 || cached.Spec.GVKs[0].Name != "workload" || cached.Labels[v1.LabelPackageName] != "pkg-redis-1" {
		t.Fatalf("Get() cache hit failed: got=%#v err=%v", cached, err)
	}
	cached.Spec.GVKs[0].Name = "mutated"

	again, err := Get(t.Context(), emptyCli, "redis-mob", "pkg-redis-1")
	if err != nil || again.Spec.GVKs[0].Name != "workload" {
		t.Fatalf("cached deepcopy leaked mutation: %#v", again.Spec.GVKs)
	}

	if _, err := Get(t.Context(), emptyCli, "missing-mob", "missing-pkg"); err == nil {
		t.Fatal("expected error for missing operator baseline and package")
	}
}
