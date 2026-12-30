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
	"context"
	"errors"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestMiddlewareFinalizerRetriesLegacyConfigurationDeletion(t *testing.T) {
	g := NewWithT(t)
	f := newRebuildFixture(t)
	ctx := f.ctx
	mapper, ok := f.cli.RESTMapper().(*meta.DefaultRESTMapper)
	g.Expect(ok).To(BeTrue())
	mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), meta.RESTScopeNamespace)
	mid := f.current(t)
	cfg := &v1.MiddlewareConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-config", Labels: mid.Labels},
		Spec:       v1.MiddlewareConfigurationSpec{Template: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: legacy-extra\n"},
	}
	g.Expect(f.cli.Create(ctx, cfg)).To(Succeed())
	mid.Spec.Configurations = []v1.Configuration{{Name: cfg.Name}}
	g.Expect(f.cli.Update(ctx, mid)).To(Succeed())
	// Legacy publication left a managed object without inventory or success conditions.
	mid.Status = v1.MiddlewareStatus{}
	g.Expect(f.cli.Status().Update(ctx, mid)).To(Succeed())
	extra := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "legacy-extra", Namespace: mid.Namespace, UID: "extra-1",
		Labels:      map[string]string{v1.LabelApp: mid.Name},
		Annotations: map[string]string{v1.LabelConfigurations: cfg.Name},
	}}
	g.Expect(f.cli.Create(ctx, extra)).To(Succeed())
	g.Expect(f.cli.Delete(ctx, mid)).To(Succeed())

	key := client.ObjectKeyFromObject(extra)
	interrupted := errors.New("configuration delete interrupted")
	attempted := false
	api, ok := f.cli.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	f.r.Client = interceptor.NewClient(api, interceptor.Funcs{
		Delete: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if client.ObjectKeyFromObject(obj) == key {
				attempted = true
				return interrupted
			}
			return next.Delete(ctx, obj, opts...)
		},
	})
	_, err := f.reconcile(t)
	g.Expect(attempted).To(BeTrue(), "legacy ConfigMap was located for deletion")
	g.Expect(err).To(MatchError(interrupted))
	g.Expect(f.current(t).Finalizers).To(ContainElement(v1.FinalizerMiddleware))
	g.Expect(f.cli.Get(ctx, key, extra)).To(Succeed())
	g.Expect(f.cli.Get(ctx, client.ObjectKeyFromObject(mid), f.primary)).To(Succeed())

	f.r.Client = f.cli
	_, err = f.reconcile(t)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(f.cli.Get(ctx, key, extra))).To(BeTrue())
	g.Expect(apierrors.IsNotFound(f.cli.Get(ctx, client.ObjectKeyFromObject(mid), mid))).To(BeTrue())
}
