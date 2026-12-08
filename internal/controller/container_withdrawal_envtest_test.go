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

package controller

import (
	"encoding/json"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Optional Redis exporter removal", func() {
	for _, origin := range []string{"adopted", "created"} {
		It("keeps Redis and removes the entire exporter on a Deployment that was "+origin, func() {
			name := "sidecar-" + randomSuffix()
			key := client.ObjectKey{Namespace: "default", Name: name}
			labels := map[string]string{v1.LabelPackageName: name}
			appLabels := map[string]any{"app": name}
			app := map[string]any{"name": "redis", "image": "redis:7.2.7"}
			exporter := map[string]any{"name": "redis-exporter", "image": "oliver006/redis_exporter:v1.68.0"}
			makeBaseline := func(suffix string, containers []any) (*v1.MiddlewareBaseline, map[string]any) {
				spec := map[string]any{
					"replicas": int64(1), "selector": map[string]any{"matchLabels": appLabels},
					"template": map[string]any{"metadata": map[string]any{"labels": appLabels}, "spec": map[string]any{"containers": containers}},
				}
				raw, err := json.Marshal(spec)
				Expect(err).NotTo(HaveOccurred())
				base := &v1.MiddlewareBaseline{
					ObjectMeta: metav1.ObjectMeta{Name: name + suffix, Labels: labels},
					Spec:       v1.MiddlewareBaselineSpec{GVK: v1.GVK{Group: "apps", Version: "v1", Kind: "Deployment"}, Parameters: runtime.RawExtension{Raw: raw}},
				}
				Expect(k8sClient.Create(ctx, base)).To(Succeed())
				return base, spec
			}
			oldBase, oldSpec := makeBaseline("-with-exporter", []any{app, exporter})
			newBase, _ := makeBaseline("-without-exporter", []any{app})
			mid := &v1.Middleware{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: key.Namespace, Labels: labels, Finalizers: []string{v1.FinalizerMiddleware}},
				Spec:       v1.MiddlewareSpec{Baseline: oldBase.Name},
			}
			Expect(k8sClient.Create(ctx, mid)).To(Succeed())
			if origin == "adopted" {
				preexisting := &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": name, "namespace": key.Namespace}, "spec": oldSpec,
				}}
				Expect(ctrl.SetControllerReference(mid, preexisting, k8sClient.Scheme())).To(Succeed())
				Expect(k8sClient.Create(ctx, preexisting, client.FieldOwner("manager"))).To(Succeed())
				Expect(preexisting.GetAnnotations()).NotTo(HaveKey(apply.AnnotationResourceIntent))
			}
			_, err := reconcileMiddleware(name, key.Namespace)
			Expect(err).NotTo(HaveOccurred())
			readDeployment := func() *appsv1.Deployment {
				d := &appsv1.Deployment{}
				Expect(k8sClient.Get(ctx, key, d)).To(Succeed())
				return d
			}
			before := readDeployment()
			Expect(before.Annotations).To(HaveKey(apply.AnnotationResourceIntent))
			Expect(before.Spec.Template.Spec.Containers).To(HaveLen(2))
			Expect(k8sClient.Get(ctx, key, mid)).To(Succeed())
			mid.Spec.Baseline = newBase.Name
			Expect(k8sClient.Update(ctx, mid)).To(Succeed())
			_, err = reconcileMiddleware(name, key.Namespace)
			Expect(err).NotTo(HaveOccurred())
			after := readDeployment()
			Expect(after.UID).To(Equal(before.UID))
			Expect(after.Spec.Template.Spec.Containers).To(HaveLen(1))
			Expect(after.Spec.Template.Spec.Containers[0]).To(Equal(before.Spec.Template.Spec.Containers[0]))
			_, err = reconcileMiddleware(name, key.Namespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(readDeployment().ResourceVersion).To(Equal(after.ResourceVersion))
		})
	}
})
