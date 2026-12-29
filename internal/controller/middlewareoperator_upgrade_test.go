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
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/middlewareoperatorbaseline"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func buildMOTestPackageData(t *testing.T, pkgName string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for path, content := range files {
		raw := []byte(content)
		if err := tw.WriteHeader(&tar.Header{
			Name:     pkgName + "/" + path,
			Size:     int64(len(raw)),
			Typeflag: tar.TypeReg,
			Mode:     0o644,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	compressed, _, err := packages.Compress(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return compressed
}

func TestMiddlewareOperatorUpgradePublicationRecoversSameGenerationFailure(t *testing.T) {
	prevNS := packages.DataNamespace
	packages.SetDataNamespace("opensaola-data")
	k8s.SetStatusAPIReader(nil)
	packages.SetAPIReader(nil)
	middlewareoperatorbaseline.OperatorBaselineCache.Clear()
	const targetPkg = "op-receipt-v2"
	t.Cleanup(func() {
		packages.InvalidatePackageCache(targetPkg)
		packages.SetDataNamespace(prevNS)
		k8s.SetStatusAPIReader(nil)
		packages.SetAPIReader(nil)
		middlewareoperatorbaseline.OperatorBaselineCache.Clear()
		k8s.MiddlewareOperatorCache.Clear()
	})

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{v1.AddToScheme, corev1.AddToScheme, appsv1.AddToScheme, rbacv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}

	archive := buildMOTestPackageData(t, targetPkg, map[string]string{
		"metadata.yaml": "name: demo-op\nversion: 2.0.0\n",
		"baselines/operator.yaml": "apiVersion: middleware.cn/v1\nkind: MiddlewareOperatorBaseline\n" +
			"metadata:\n  name: demo-op-standard\n" +
			"spec:\n  deployment:\n    spec:\n      selector:\n        matchLabels:\n          app: demo-op\n      template:\n        metadata:\n          labels:\n            app: demo-op\n        spec:\n          containers:\n          - name: manager\n            image: operator:2.0.0\n",
	})
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            targetPkg,
			Namespace:       "opensaola-data",
			ResourceVersion: "1",
			Labels:          map[string]string{v1.LabelProject: consts.ProjectOpenSaola, v1.LabelComponent: "demo-op", v1.LabelPackageVersion: "2.0.0", v1.LabelEnabled: "true"},
		},
		Data: map[string][]byte{packages.Release: archive},
	}
	mp := &v1.MiddlewarePackage{
		ObjectMeta: metav1.ObjectMeta{
			Name:   targetPkg,
			Labels: map[string]string{v1.LabelProject: consts.ProjectOpenSaola, v1.LabelComponent: "demo-op", v1.LabelPackageVersion: "2.0.0"},
		},
	}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-op", Namespace: "op-ns"},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "demo-op"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "demo-op"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "manager", Image: "operator:1.0.0"}}},
			},
		},
	}
	mo := &v1.MiddlewareOperator{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "demo-op",
			Namespace:  "op-ns",
			UID:        "mo-uid-1",
			Generation: 3,
			Finalizers: []string{v1.FinalizerMiddlewareOperator},
			Labels:     map[string]string{v1.LabelComponent: "demo-op", v1.LabelPackageName: "op-receipt-v1", v1.LabelPackageVersion: "1.0.0"},
			// Metadata-only upgrade (generation == ObservedGeneration == 3).
			Annotations: map[string]string{v1.LabelUpdate: "2.0.0"},
		},
		Spec: v1.MiddlewareOperatorSpec{Baseline: "demo-op-standard"},
		Status: v1.MiddlewareOperatorStatus{
			State:              v1.StateAvailable,
			ObservedGeneration: 3,
			Conditions:         []metav1.Condition{{Type: v1.CondTypeChecked, Status: metav1.ConditionTrue, ObservedGeneration: 3}},
		},
	}

	dep.UID = "operator-deployment"
	dep.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(mo, v1.GroupVersion.WithKind("MiddlewareOperator"))}
	var failDepUpdate atomic.Bool
	failDepUpdate.Store(true)
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret, mp, dep, mo).WithStatusSubresource(mo).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, isDep := obj.(*appsv1.Deployment); isDep && failDepUpdate.Load() {
					return errors.New("transient deployment update error")
				}
				return c.Update(ctx, obj, opts...)
			},
		}).Build()

	r := &MiddlewareOperatorReconciler{Client: cli, Scheme: scheme, Recorder: record.NewFakeRecorder(16)}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mo)}

	// First reconcile switches package, records AnnotationPendingUpgrade, then fails Deployment update -> StateUnavailable.
	if _, err := r.Reconcile(t.Context(), req); err == nil {
		t.Fatal("expected injected deployment update failure")
	}
	var afterFail v1.MiddlewareOperator
	if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &afterFail); err != nil {
		t.Fatal(err)
	}
	checkUpdating(t, afterFail.Status.Conditions, afterFail.Generation, metav1.ConditionFalse, v1.CondReasonUpdatingFailed, "from 1.0.0 to 2.0.0", "transient deployment update error")
	if afterFail.Status.State != v1.StateUnavailable {
		t.Fatalf("State after failure = %q, want Unavailable", afterFail.Status.State)
	}
	if afterFail.Annotations[v1.LabelUpdate] != "" || afterFail.Annotations[v1.AnnotationPendingUpgrade] == "" {
		t.Fatalf("expected LabelUpdate cleared and AnnotationPendingUpgrade preserved, got %v", afterFail.Annotations)
	}

	// Second reconcile has same generation (3 == ObservedGeneration), no LabelUpdate, and StateUnavailable,
	// yet must still replay HandleResource because AnnotationPendingUpgrade is active.
	failDepUpdate.Store(false)
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("recovery Reconcile() error = %v", err)
	}

	var converged v1.MiddlewareOperator
	if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &converged); err != nil {
		t.Fatal(err)
	}
	checkUpdating(t, converged.Status.Conditions, converged.Generation, metav1.ConditionTrue, v1.CondReasonUpdatingSuccess, "from 1.0.0 to 2.0.0")
	if converged.Status.State != v1.StateAvailable || converged.Annotations[v1.AnnotationPendingUpgrade] != "" {
		t.Fatalf("expected Available with cleared receipt, state=%q annotations=%v", converged.Status.State, converged.Annotations)
	}
	if cond := meta.FindStatusCondition(converged.Status.Conditions, v1.CondTypeApplyOperator); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("expected ApplyOperator=True, got %#v", cond)
	}
	var updatedDep appsv1.Deployment
	if err := cli.Get(t.Context(), client.ObjectKeyFromObject(dep), &updatedDep); err != nil {
		t.Fatal(err)
	}
	if updatedDep.Spec.Template.Spec.Containers[0].Image != "operator:2.0.0" {
		t.Fatalf("Deployment image = %q, want operator:2.0.0 after same-generation recovery", updatedDep.Spec.Template.Spec.Containers[0].Image)
	}
}
