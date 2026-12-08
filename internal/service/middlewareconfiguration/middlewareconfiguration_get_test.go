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
	"strings"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestMiddlewareConfigurationGetAndCacheIsolation(t *testing.T) {
	ConfigCache.Clear()
	t.Cleanup(ConfigCache.Clear)

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}

	mc := &v1.MiddlewareConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "redis-config",
			Labels:      map[string]string{v1.LabelPackageName: "pkg-redis-1"},
			Annotations: map[string]string{"owner": "pkg"},
		},
		Spec: v1.MiddlewareConfigurationSpec{
			Template: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: demo\n",
		},
	}

	// Cluster hit populates ConfigCache and returns an isolated copy.
	cliWithObj := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mc).Build()
	got, err := Get(t.Context(), cliWithObj, "redis-config", "pkg-redis-1")
	if err != nil || got.Name != "redis-config" {
		t.Fatalf("Get() cluster hit failed: got=%#v err=%v", got, err)
	}
	got.Labels[v1.LabelPackageName] = "mutated-from-cluster-hit"
	got.Annotations["owner"] = "mutated-ann"

	// Cluster miss falls back to cache and isolates mutations via deepcopy.
	emptyCli := fake.NewClientBuilder().WithScheme(scheme).Build()
	cached, err := Get(t.Context(), emptyCli, "redis-config", "pkg-redis-1")
	if err != nil || cached.Labels[v1.LabelPackageName] != "pkg-redis-1" || cached.Annotations["owner"] != "pkg" {
		t.Fatalf("Get() cache hit leaked mutation or failed: got=%#v err=%v", cached, err)
	}
	cached.Labels[v1.LabelPackageName] = "mutated-from-cache-hit"
	cached.Annotations["owner"] = "mutated-cache-ann"

	again, err := Get(t.Context(), emptyCli, "redis-config", "pkg-redis-1")
	if err != nil || again.Labels[v1.LabelPackageName] != "pkg-redis-1" || again.Annotations["owner"] != "pkg" {
		t.Fatalf("cached deepcopy leaked mutation: labels=%v annotations=%v err=%v", again.Labels, again.Annotations, err)
	}

	// Missing cluster, cache, and package returns a package lookup error.
	if _, err := Get(t.Context(), emptyCli, "missing-cfg", "missing-pkg"); err == nil || !strings.Contains(err.Error(), "get secret failed") {
		t.Fatalf("expected missing package error, got %v", err)
	}
}

func TestGetTemplateParsedMiddlewareConfigurations_IsolatesTemplateValuesAcrossConfigs(t *testing.T) {
	ConfigCache.Clear()
	t.Cleanup(ConfigCache.Clear)

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}

	mcFirst := &v1.MiddlewareConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "cfg-mutator",
			Labels: map[string]string{v1.LabelPackageName: "pkg-redis-1"},
		},
		Spec: v1.MiddlewareConfigurationSpec{
			// Sprig `set` mutates .Globe in place during rendering.
			Template: `{{- $_ := set .Globe "Namespace" "poisoned-ns" -}}name: {{ .Globe.Namespace }}`,
		},
	}
	mcSecond := &v1.MiddlewareConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "cfg-reader",
			Labels: map[string]string{v1.LabelPackageName: "pkg-redis-1"},
		},
		Spec: v1.MiddlewareConfigurationSpec{
			Template: `namespace: {{ .Globe.Namespace }}`,
		},
	}
	mid := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "original-ns",
			Labels:    map[string]string{v1.LabelPackageName: "pkg-redis-1"},
		},
		Spec: v1.MiddlewareSpec{
			Configurations: []v1.Configuration{
				{Name: "cfg-mutator"},
				{Name: "cfg-reader"},
			},
		},
	}

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mcFirst, mcSecond).Build()
	rendered, err := GetTemplateParsedMiddlewareConfigurations(t.Context(), cli, consts.HandleActionPublish, mid)
	if err != nil {
		t.Fatalf("GetTemplateParsedMiddlewareConfigurations() error = %v", err)
	}
	if len(rendered) != 2 {
		t.Fatalf("rendered count = %d, want 2", len(rendered))
	}
	if strings.TrimSpace(rendered[1].Spec.Template) != "namespace: original-ns" {
		t.Fatalf("second configuration observed mutated Globe.Namespace: %q", rendered[1].Spec.Template)
	}
}
