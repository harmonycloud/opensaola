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

package synchronizer

import (
	"context"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/middlewarebaseline"
	"github.com/harmonycloud/opensaola/internal/service/middlewareoperatorbaseline"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestApplyDeclaredStatusRules_OverridesGenericProjection(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatalf("add OpenSaola API to scheme: %v", err)
	}
	baseline := &v1.MiddlewareOperatorBaseline{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-operator"},
		Spec: v1.MiddlewareOperatorBaselineSpec{GVKs: []v1.GVK{{
			Name:    "v1",
			Group:   "example.io",
			Version: "v1",
			Kind:    "DemoCluster",
			StatusRules: []string{`
				object.status.ready
				  ? dyn({
				      "phase": "Running",
				      "reason": object.status.message,
				      "replicas": int(object.status.members)
				    })
				  : null
			`},
		}}},
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(baseline).Build()
	mid := &v1.Middleware{Spec: v1.MiddlewareSpec{OperatorBaseline: v1.OperatorBaseline{
		Name:    baseline.Name,
		GvkName: "v1",
	}}}
	cr := &unstructured.Unstructured{Object: map[string]interface{}{
		"status": map[string]interface{}{
			"ready":   true,
			"message": "all members ready",
			"members": int64(3),
		},
	}}
	cr.SetGroupVersionKind(schema.GroupVersionKind{Group: "example.io", Version: "v1", Kind: "DemoCluster"})
	target := v1.CustomResources{
		Phase:    v1.PhaseCreating,
		Reason:   "generic reason",
		Replicas: 1,
	}

	declared, err := applyDeclaredStatusRules(context.Background(), cli, mid, cr, v1.CustomResources{Phase: v1.PhaseCreating}, &target)
	if err != nil {
		t.Fatalf("applyDeclaredStatusRules() error = %v", err)
	}
	if !declared {
		t.Fatal("expected declared status rule to take precedence")
	}
	if target.Phase != v1.PhaseRunning || target.Reason != "all members ready" || target.Replicas != 3 {
		t.Fatalf("target = %#v, want CEL projection", target)
	}
}

func TestApplyDeclaredStatusRules_NullKeepsGenericProjection(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatalf("add OpenSaola API to scheme: %v", err)
	}
	baseline := &v1.MiddlewareOperatorBaseline{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-operator"},
		Spec: v1.MiddlewareOperatorBaselineSpec{GVKs: []v1.GVK{{
			Name:        "v1",
			Group:       "example.io",
			Version:     "v1",
			Kind:        "DemoCluster",
			StatusRules: []string{"null"},
		}}},
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(baseline).Build()
	mid := &v1.Middleware{Spec: v1.MiddlewareSpec{OperatorBaseline: v1.OperatorBaseline{
		Name:    baseline.Name,
		GvkName: "v1",
	}}}
	cr := &unstructured.Unstructured{}
	cr.SetGroupVersionKind(schema.GroupVersionKind{Group: "example.io", Version: "v1", Kind: "DemoCluster"})
	target := v1.CustomResources{Phase: v1.PhaseCreating, Reason: "generic reason", Replicas: 1}

	declared, err := applyDeclaredStatusRules(context.Background(), cli, mid, cr, v1.CustomResources{}, &target)
	if err != nil {
		t.Fatalf("applyDeclaredStatusRules() error = %v", err)
	}
	if !declared {
		t.Fatal("expected null rule declaration to suppress legacy projectors")
	}
	if target.Phase != v1.PhaseCreating || target.Reason != "generic reason" || target.Replicas != 1 {
		t.Fatalf("target = %#v, want generic projection to remain unchanged", target)
	}
}

func TestStatusRulesForCustomResource_AbsentRulesFallsBack(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatalf("add OpenSaola API to scheme: %v", err)
	}
	baseline := &v1.MiddlewareOperatorBaseline{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-operator"},
		Spec: v1.MiddlewareOperatorBaselineSpec{GVKs: []v1.GVK{{
			Name: "v1", Group: "example.io", Version: "v1", Kind: "DemoCluster",
		}}},
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(baseline).Build()
	mid := &v1.Middleware{Spec: v1.MiddlewareSpec{OperatorBaseline: v1.OperatorBaseline{
		Name: baseline.Name, GvkName: "v1",
	}}}
	cr := &unstructured.Unstructured{}
	cr.SetGroupVersionKind(schema.GroupVersionKind{Group: "example.io", Version: "v1", Kind: "DemoCluster"})

	rules, declared, err := statusRulesForCustomResource(context.Background(), cli, mid, cr)
	if err != nil {
		t.Fatalf("statusRulesForCustomResource() error = %v", err)
	}
	if declared || len(rules) != 0 {
		t.Fatalf("rules = %#v, declared = %v, want legacy fallback", rules, declared)
	}
}

func TestApplyDeclaredStatusRules_InheritsOperatorBaselineFromMiddlewareBaseline(t *testing.T) {
	middlewarebaseline.BaselineCache.Clear()
	middlewareoperatorbaseline.OperatorBaselineCache.Clear()
	t.Cleanup(func() {
		middlewarebaseline.BaselineCache.Clear()
		middlewareoperatorbaseline.OperatorBaselineCache.Clear()
	})

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatalf("add OpenSaola API to scheme: %v", err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	mb := &v1.MiddlewareBaseline{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "demo-mb",
			Labels: map[string]string{v1.LabelPackageName: "demo-1.0.0"},
		},
		Spec: v1.MiddlewareBaselineSpec{
			OperatorBaseline: v1.OperatorBaseline{
				Name:    "demo-mob",
				GvkName: "v1",
			},
		},
	}
	mob := &v1.MiddlewareOperatorBaseline{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "demo-mob",
			Labels: map[string]string{v1.LabelPackageName: "demo-1.0.0"},
		},
		Spec: v1.MiddlewareOperatorBaselineSpec{
			GVKs: []v1.GVK{{
				Name:    "v1",
				Group:   "example.io",
				Version: "v1",
				Kind:    "DemoCluster",
				StatusRules: []string{`
					object.status.ready
					  ? dyn({"phase": "Running", "reason": object.status.message, "replicas": int(object.status.members)})
					  : null
				`},
			}},
		},
	}
	mid := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo-mid",
			Namespace: "ns-rules",
			Labels:    map[string]string{v1.LabelPackageName: "demo-1.0.0"},
		},
		Spec: v1.MiddlewareSpec{
			Baseline: "demo-mb",
		},
	}
	cr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "example.io/v1",
		"kind":       "DemoCluster",
		"metadata":   map[string]any{"name": "demo-mid", "namespace": "ns-rules"},
		"status": map[string]any{
			"ready":   true,
			"message": "inherited baseline rule ready",
			"members": int64(3),
		},
	}}
	// Include an unready Pod owned by cr so we verify operator ownership via MiddlewareBaseline
	// suppresses applyLocalReadinessDiagnostic from marking the Middleware Failed.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo-mid-0",
			Namespace: "ns-rules",
			Labels:    map[string]string{v1.LabelApp: "demo-mid"},
		},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
			Type:    corev1.PodReady,
			Status:  corev1.ConditionFalse,
			Reason:  "ContainersNotReady",
			Message: "still booting",
		}}},
	}

	mgr, _, _, _ := setupDisasterTestFixtures(t, "ns-rules", "ns-rules/demo-mid#1")
	cs, ok := mgr.clientset.(*k8sfake.Clientset)
	if !ok {
		t.Fatalf("unexpected clientset type %T", mgr.clientset)
	}
	if _, err := cs.CoreV1().Pods("ns-rules").Create(t.Context(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mb, mob, mid, cr).WithStatusSubresource(mid).Build()
	if err := recomputeAndUpdateStatus(t.Context(), cli, cr, mid, mgr, "ns-rules/demo-mid#1"); err != nil {
		t.Fatalf("recomputeAndUpdateStatus() error = %v", err)
	}

	var updated v1.Middleware
	if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mid), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.CustomResources.Phase != v1.PhaseRunning ||
		updated.Status.CustomResources.Reason != "inherited baseline rule ready" ||
		updated.Status.CustomResources.Replicas != 3 {
		t.Fatalf("CustomResources = %#v, want Running / inherited baseline rule ready / replicas=3", updated.Status.CustomResources)
	}
}
