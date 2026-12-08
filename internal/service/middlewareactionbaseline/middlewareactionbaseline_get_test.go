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

package middlewareactionbaseline

import (
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestMiddlewareActionBaselineGetAndCacheIsolation(t *testing.T) {
	ActionBaselineCache.Clear()
	t.Cleanup(ActionBaselineCache.Clear)

	scheme := newScheme()
	mab := &v1.MiddlewareActionBaseline{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "redis-restart",
			Labels: map[string]string{v1.LabelPackageName: "pkg-redis-1"},
		},
		Spec: v1.MiddlewareActionBaselineSpec{
			Steps: []v1.Step{{Name: "step-1"}},
		},
	}

	cliWithObj := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mab).Build()
	got, err := Get(t.Context(), cliWithObj, "redis-restart", "pkg-redis-1")
	if err != nil || len(got.Spec.Steps) != 1 {
		t.Fatalf("Get() cluster hit failed: got=%#v err=%v", got, err)
	}
	got.Labels[v1.LabelPackageName] = "mutated"
	got.Spec.Steps[0].Name = "mutated-from-cluster-hit"

	emptyCli := fake.NewClientBuilder().WithScheme(scheme).Build()
	cached, err := Get(t.Context(), emptyCli, "redis-restart", "pkg-redis-1")
	if err != nil || len(cached.Spec.Steps) != 1 || cached.Spec.Steps[0].Name != "step-1" || cached.Labels[v1.LabelPackageName] != "pkg-redis-1" {
		t.Fatalf("Get() cache hit failed: got=%#v err=%v", cached, err)
	}
	cached.Spec.Steps[0].Name = "mutated"

	again, err := Get(t.Context(), emptyCli, "redis-restart", "pkg-redis-1")
	if err != nil || again.Spec.Steps[0].Name != "step-1" {
		t.Fatalf("cached deepcopy leaked mutation: %#v", again.Spec.Steps)
	}

	if _, err := Get(t.Context(), emptyCli, "missing-mab", "missing-pkg"); err == nil {
		t.Fatal("expected error for missing action baseline and package")
	}
}
