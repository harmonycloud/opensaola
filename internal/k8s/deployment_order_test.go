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

package k8s

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestDeploymentPackageLabelsOnly(t *testing.T) {
	live := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "operator", Namespace: "ns", Labels: map[string]string{
		v1.LabelPackageName: "old", v1.LabelPackageVersion: "1", "external": "keep",
	}}}
	live.Spec.Template.Spec.Containers = []corev1.Container{{Name: "operator", Image: "same", Args: []string{"injected"}}}
	desired := live.Spec.DeepCopy()
	desired.Template.Spec.Containers[0].Args = nil
	labels := map[string]string{v1.LabelPackageName: "new", v1.LabelPackageVersion: "2", "external": "ignore"}
	cli := fake.NewClientBuilder().WithObjects(live).Build()
	key := client.ObjectKeyFromObject(live)
	original := live.Spec.DeepCopy()
	for i := range 2 {
		if err := cli.Get(t.Context(), key, live); err != nil {
			t.Fatal(err)
		}
		rv := live.ResourceVersion
		if err := ReconcileDeploymentSpec(t.Context(), cli, live, *desired, labels); err != nil {
			t.Fatal(err)
		}
		if err := cli.Get(t.Context(), key, live); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(live.Labels, map[string]string{v1.LabelPackageName: "new", v1.LabelPackageVersion: "2", "external": "keep"}) ||
			!reflect.DeepEqual(&live.Spec, original) || (i == 1 && live.ResourceVersion != rv) {
			t.Fatalf("pass %d: labels=%v spec=%+v resourceVersion=%s -> %s", i, live.Labels, live.Spec, rv, live.ResourceVersion)
		}
	}
}

func TestDeploymentStartupDrift(t *testing.T) {
	desired := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "operator", Namespace: "ns"}}
	pod := &desired.Spec.Template.Spec
	pod.Containers = []corev1.Container{{Name: "operator", Command: []string{"sh", "-c"}, Args: []string{"source", "destination"}}}
	pod.InitContainers = []corev1.Container{{Name: "prepare", Args: []string{"a", "b"}}, {Name: "start"}}

	for _, tc := range []struct {
		name   string
		mutate func(*corev1.PodSpec)
		drift  bool
	}{
		{"defaults and injected init", func(p *corev1.PodSpec) { p.RestartPolicy = corev1.RestartPolicyAlways }, false},
		{"command order", func(p *corev1.PodSpec) { slices.Reverse(p.Containers[0].Command) }, true},
		{"argument order", func(p *corev1.PodSpec) { slices.Reverse(p.Containers[0].Args) }, true},
		{"extra argument", func(p *corev1.PodSpec) { p.Containers[0].Args = append(p.Containers[0].Args, "z") }, true},
		{"init arguments", func(p *corev1.PodSpec) { slices.Reverse(p.InitContainers[0].Args) }, true},
		{"init order", func(p *corev1.PodSpec) { slices.Reverse(p.InitContainers) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := desired.DeepCopy()
			p := &live.Spec.Template.Spec
			injected := corev1.Container{Name: "injected", Image: "helper"}
			p.InitContainers = slices.Insert(p.InitContainers, 1, injected)
			tc.mutate(p)
			cli := fake.NewClientBuilder().WithObjects(live).Build()
			key := client.ObjectKeyFromObject(live)
			if err := cli.Get(t.Context(), key, live); err != nil {
				t.Fatal(err)
			}
			observed := live.ResourceVersion
			if err := ReconcileDeploymentSpec(t.Context(), cli, live, desired.Spec, nil); err != nil {
				t.Fatal(err)
			}
			if err := cli.Get(t.Context(), key, live); err != nil {
				t.Fatal(err)
			}
			if changed := live.ResourceVersion != observed; changed != tc.drift {
				t.Fatalf("wrote Deployment=%t, want drift=%t", changed, tc.drift)
			}
			got := live.Spec.Template.Spec.InitContainers
			if len(got) != 3 || got[1].Name != injected.Name || got[1].Image != injected.Image {
				t.Fatalf("lost injected step: %v", got)
			}
			observed = live.ResourceVersion
			if err := ReconcileDeploymentSpec(t.Context(), cli, live, desired.Spec, nil); err != nil {
				t.Fatal(err)
			}
			if err := cli.Get(t.Context(), key, live); err != nil || live.ResourceVersion != observed {
				t.Fatalf("repair did not converge: version=%s, want %s, err=%v", live.ResourceVersion, observed, err)
			}
		})
	}
}

func TestReconcileDeploymentSpec_PreservesSelectorLabelsAndSidecars(t *testing.T) {
	desired := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "operator", Namespace: "ns"},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "new-desired"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "operator", "version": "2"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "operator",
						Image: "example.local/op:2",
					}},
				},
			},
		},
	}

	buildLiveWithSidecar := func(opImage string) *appsv1.Deployment {
		live := desired.DeepCopy()
		live.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "immutable-live"}}
		live.Spec.Template.Labels = map[string]string{
			"app":                       "operator",
			"version":                   "1",
			"sidecar.istio.io/injected": "true",
		}
		live.Spec.Template.Spec.Containers = []corev1.Container{
			{Name: "operator", Image: opImage},
			{Name: "istio-proxy", Image: "proxy:1.22"},
		}
		return live
	}

	t.Run("matching declared container with injected sidecar triggers no write", func(t *testing.T) {
		live := buildLiveWithSidecar("example.local/op:2")
		live.Spec.Template.Labels["version"] = "2"
		cli := fake.NewClientBuilder().WithObjects(live).Build()
		key := client.ObjectKeyFromObject(live)
		if err := cli.Get(t.Context(), key, live); err != nil {
			t.Fatal(err)
		}
		beforeRV := live.ResourceVersion
		if err := ReconcileDeploymentSpec(t.Context(), cli, live, desired.Spec, nil); err != nil {
			t.Fatalf("ReconcileDeploymentSpec() error = %v", err)
		}
		if err := cli.Get(t.Context(), key, live); err != nil {
			t.Fatal(err)
		}
		if live.ResourceVersion != beforeRV {
			t.Fatalf("expected no update when sidecar is present and declared container matches; RV %s -> %s", beforeRV, live.ResourceVersion)
		}
	})

	t.Run("drifted declared container preserves selector, external template labels, and sidecar", func(t *testing.T) {
		live := buildLiveWithSidecar("example.local/op:1")
		cli := fake.NewClientBuilder().WithObjects(live).Build()
		key := client.ObjectKeyFromObject(live)
		if err := cli.Get(t.Context(), key, live); err != nil {
			t.Fatal(err)
		}
		if err := ReconcileDeploymentSpec(t.Context(), cli, live, desired.Spec, nil); err != nil {
			t.Fatalf("ReconcileDeploymentSpec() error = %v", err)
		}
		if err := cli.Get(t.Context(), key, live); err != nil {
			t.Fatal(err)
		}
		if live.Spec.Selector.MatchLabels["app"] != "immutable-live" {
			t.Fatalf("selector overwritten: %#v", live.Spec.Selector)
		}
		if live.Spec.Template.Labels["sidecar.istio.io/injected"] != "true" || live.Spec.Template.Labels["version"] != "2" {
			t.Fatalf("unexpected template labels after drift repair: %#v", live.Spec.Template.Labels)
		}
		if len(live.Spec.Template.Spec.Containers) != 2 ||
			live.Spec.Template.Spec.Containers[0].Image != "example.local/op:2" ||
			live.Spec.Template.Spec.Containers[1].Name != "istio-proxy" {
			t.Fatalf("expected repaired primary container + preserved sidecar, got %#v", live.Spec.Template.Spec.Containers)
		}
	})
}
