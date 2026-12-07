//go:build envtest

/*
Copyright 2025 The OpenSaola Authors.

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

package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

func newCRDValidationClient(t *testing.T) (client.Client, string) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	api, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "crd-val-"}}
	if err := api.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = api.Delete(t.Context(), ns)
	})
	return api, ns.Name
}

func expectAPIInvalid(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s unexpectedly accepted by API server", what)
	}
	if !apierrors.IsInvalid(err) {
		t.Fatalf("%s expected Invalid status error, got: %v", what, err)
	}
}

func TestCRDValidation_RejectsInvalidOpenAPIValues(t *testing.T) {
	api, ns := newCRDValidationClient(t)

	expectAPIInvalid(t, "MiddlewareOperator invalid permissionScope", api.Create(t.Context(), &v1.MiddlewareOperator{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "mo-bad-scope-", Namespace: ns},
		Spec:       v1.MiddlewareOperatorSpec{PermissionScope: v1.PermissionScope("Global")},
	}))

	expectAPIInvalid(t, "MiddlewareOperatorBaseline invalid permissionScope", api.Create(t.Context(), &v1.MiddlewareOperatorBaseline{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "mob-bad-scope-"},
		Spec:       v1.MiddlewareOperatorBaselineSpec{PermissionScope: v1.PermissionScope("Global")},
	}))

	expectAPIInvalid(t, "MiddlewareActionBaseline invalid baselineType", api.Create(t.Context(), &v1.MiddlewareActionBaseline{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "mab-bad-type-"},
		Spec:       v1.MiddlewareActionBaselineSpec{BaselineType: v1.BaselineType("InvalidAction"), ActionType: "test", Steps: []v1.Step{}},
	}))

	expectAPIInvalid(t, "MiddlewareActionBaseline empty step name", api.Create(t.Context(), &v1.MiddlewareActionBaseline{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "mab-empty-step-"},
		Spec: v1.MiddlewareActionBaselineSpec{
			BaselineType: v1.WorkflowNormalAction,
			ActionType:   "test",
			Steps:        []v1.Step{{Name: ""}},
		},
	}))

	expectAPIInvalid(t, "MiddlewareActionBaseline invalid step type", api.Create(t.Context(), &v1.MiddlewareActionBaseline{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "mab-bad-steptype-"},
		Spec: v1.MiddlewareActionBaselineSpec{
			BaselineType: v1.WorkflowNormalAction,
			ActionType:   "test",
			Steps:        []v1.Step{{Name: "step-1", Type: "UnknownStep"}},
		},
	}))

	expectAPIInvalid(t, "MiddlewareActionBaseline invalid output type", api.Create(t.Context(), &v1.MiddlewareActionBaseline{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "mab-bad-outputtype-"},
		Spec: v1.MiddlewareActionBaselineSpec{
			BaselineType: v1.WorkflowNormalAction,
			ActionType:   "test",
			Steps:        []v1.Step{{Name: "step-1", Output: v1.Output{Expose: true, Type: "xml"}}},
		},
	}))

	expectAPIInvalid(t, "MiddlewareAction empty baseline", api.Create(t.Context(), &v1.MiddlewareAction{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "ma-empty-baseline-", Namespace: ns},
		Spec:       v1.MiddlewareActionSpec{Baseline: "", MiddlewareName: "demo"},
	}))

	expectAPIInvalid(t, "MiddlewareAction empty middlewareName", api.Create(t.Context(), &v1.MiddlewareAction{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "ma-empty-mid-", Namespace: ns},
		Spec:       v1.MiddlewareActionSpec{Baseline: "demo-action", MiddlewareName: ""},
	}))

	badConfig := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.GroupVersion.String(),
		"kind":       "Middleware",
		"metadata":   map[string]any{"generateName": "mid-empty-cfg-", "namespace": ns},
		"spec": map[string]any{
			"configurations": []any{map[string]any{"name": ""}},
		},
	}}
	expectAPIInvalid(t, "Middleware empty configuration name", api.Create(t.Context(), badConfig))

	badPreAction := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.GroupVersion.String(),
		"kind":       "Middleware",
		"metadata":   map[string]any{"generateName": "mid-empty-pa-", "namespace": ns},
		"spec": map[string]any{
			"preActions": []any{map[string]any{"name": ""}},
		},
	}}
	expectAPIInvalid(t, "Middleware empty preAction name", api.Create(t.Context(), badPreAction))

	mid := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "mid-status-val-", Namespace: ns},
	}
	if err := api.Create(t.Context(), mid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = api.Delete(t.Context(), mid) })

	for _, tc := range []struct {
		name   string
		mutate func(*v1.MiddlewareStatus)
	}{
		{
			name:   "invalid status.state",
			mutate: func(s *v1.MiddlewareStatus) { s.State = v1.State("Broken") },
		},
		{
			name:   "negative observedGeneration",
			mutate: func(s *v1.MiddlewareStatus) { s.ObservedGeneration = -1 },
		},
		{
			name:   "negative renderedConfigurationResourcesGeneration",
			mutate: func(s *v1.MiddlewareStatus) { s.RenderedConfigurationResourcesGeneration = -1 },
		},
		{
			name: "invalid disablePolicy",
			mutate: func(s *v1.MiddlewareStatus) {
				s.RenderedConfigurationResources = []v1.RenderedConfigurationResource{{Name: "cm", DisablePolicy: "drop"}}
			},
		},
		{
			name: "empty pendingConfigurationWrite.id",
			mutate: func(s *v1.MiddlewareStatus) {
				s.PendingConfigurationWrite = &v1.PendingConfigurationWrite{ID: ""}
			},
		},
		{
			name:   "negative customResources.replicas",
			mutate: func(s *v1.MiddlewareStatus) { s.CustomResources.Replicas = -1 },
		},
		{
			name: "out-of-range gossip advertisePort",
			mutate: func(s *v1.MiddlewareStatus) {
				s.CustomResources.Disaster = &v1.Disaster{Gossip: &v1.Gossip{AdvertisePort: 70000}}
			},
		},
		{
			name:   "negative reconcilePause.generation",
			mutate: func(s *v1.MiddlewareStatus) { s.ReconcilePause = &v1.ReconcilePauseStatus{Generation: -1} },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := mid.DeepCopy()
			tc.mutate(&candidate.Status)
			expectAPIInvalid(t, fmt.Sprintf("Middleware %s", tc.name), api.Status().Update(t.Context(), candidate))
		})
	}
}

func TestCRDValidation_AcceptsCompatibleEdgeCasesAndSamples(t *testing.T) {
	api, ns := newCRDValidationClient(t)

	// 1. MiddlewareActionBaseline with OpsAction + empty steps, plus CMD step (zero Http struct marshaling).
	opsEmpty := &v1.MiddlewareActionBaseline{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "mab-ops-empty-"},
		Spec: v1.MiddlewareActionBaselineSpec{
			BaselineType: v1.WorkflowOpsAction,
			ActionType:   "datasecurity",
			Steps:        []v1.Step{},
		},
	}
	if err := api.Create(t.Context(), opsEmpty); err != nil {
		t.Fatalf("create OpsAction empty steps MAB: %v", err)
	}
	t.Cleanup(func() { _ = api.Delete(t.Context(), opsEmpty) })

	cmdStepMAB := &v1.MiddlewareActionBaseline{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "mab-cmd-"},
		Spec: v1.MiddlewareActionBaselineSpec{
			BaselineType: v1.WorkflowPreAction,
			ActionType:   "prepare",
			Steps: []v1.Step{
				{Name: "run", CMD: v1.CMD{Command: []string{"true"}}},
			},
		},
	}
	if err := api.Create(t.Context(), cmdStepMAB); err != nil {
		t.Fatalf("create CMD-step MAB (verifies non-pointer zero Http marshaling): %v", err)
	}
	t.Cleanup(func() { _ = api.Delete(t.Context(), cmdStepMAB) })

	// 2. MiddlewareOperator with NoOperator annotation and omitted baseline/permissionScope.
	noOpMO := &v1.MiddlewareOperator{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "mo-noop-",
			Namespace:    ns,
			Annotations:  map[string]string{v1.LabelNoOperator: "true"},
		},
	}
	if err := api.Create(t.Context(), noOpMO); err != nil {
		t.Fatalf("create NoOperator MiddlewareOperator: %v", err)
	}
	t.Cleanup(func() { _ = api.Delete(t.Context(), noOpMO) })

	// 3. Middleware without operatorBaseline, plus status update with omitted State and custom Phase.
	directMid := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "mid-direct-", Namespace: ns},
		Spec:       v1.MiddlewareSpec{Baseline: "direct-deployment"},
	}
	if err := api.Create(t.Context(), directMid); err != nil {
		t.Fatalf("create Middleware without operatorBaseline: %v", err)
	}
	t.Cleanup(func() { _ = api.Delete(t.Context(), directMid) })

	directMid.Status.CustomResources.Phase = v1.Phase("CustomOperatorReady")
	if err := api.Status().Update(t.Context(), directMid); err != nil {
		t.Fatalf("update Middleware status with omitted State and custom Phase: %v", err)
	}

	// 4. Dry-run create every official sample in config/samples/ against the live envtest API server.
	samples, err := filepath.Glob(filepath.Join("..", "..", "config", "samples", "v1_*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 8 {
		t.Fatalf("expected 8 sample manifests, got %d", len(samples))
	}
	for _, samplePath := range samples {
		raw, err := os.ReadFile(samplePath)
		if err != nil {
			t.Fatalf("read sample %s: %v", samplePath, err)
		}
		var obj unstructured.Unstructured
		if err := yaml.Unmarshal(raw, &obj.Object); err != nil {
			t.Fatalf("unmarshal sample %s: %v", samplePath, err)
		}
		if obj.GetNamespace() != "" {
			obj.SetNamespace(ns)
		}
		if err := api.Create(t.Context(), &obj, client.DryRunAll); err != nil {
			t.Fatalf("dry-run create sample %s (%s): %v", filepath.Base(samplePath), obj.GetKind(), err)
		}
	}
}
