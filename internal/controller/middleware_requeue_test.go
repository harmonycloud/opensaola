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
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/middlewareoperatorbaseline"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// This small archive exercises the same install, rendering and upgrade code as
// the full Redis package; protocol and operator-specific behavior need a cluster.
func installOperatorTestPackage(t *testing.T, r *MiddlewareOperatorReconciler, component, version string, duplicateBaseline bool) *corev1.Secret {
	t.Helper()
	g := NewWithT(t)
	ctx := t.Context()
	baseName := strings.ToLower(component) + "-operator-standard"
	baseline := fmt.Sprintf(`apiVersion: middleware.cn/v1
kind: MiddlewareOperatorBaseline
metadata:
  name: %s
spec:
  gvks:
  - {name: v1alpha1, group: redis.middleware.hc.cn, version: v1alpha1, kind: RedisCluster}
  permissionScope: Cluster
  permissions:
  - serviceAccountName: '{{ .Globe.Name }}'
    rules: [{apiGroups: [''], resources: [pods], verbs: [get]}]
  deployment:
    spec:
      replicas: 1
      selector: {matchLabels: {app: operator}}
      template:
        metadata: {labels: {app: operator}}
        spec:
          serviceAccountName: '{{ .Globe.Name }}'
          containers: [{name: operator, image: 'operator:%s'}]
`, baseName, version)
	files := map[string]string{"metadata.yaml": fmt.Sprintf("name: %s\nversion: %q\n", component, version), "baselines/operator.yaml": baseline}
	if duplicateBaseline {
		files["baselines/other.yaml"] = baseline
	}
	archive := testPackageSecret(t, strings.ToLower(component)+"-"+version, files)
	archive.Labels = map[string]string{v1.LabelProject: consts.ProjectOpenSaola, v1.LabelComponent: component, v1.LabelPackageVersion: version}
	archive.Annotations = map[string]string{v1.LabelInstall: "true"}
	g.Expect(r.Create(ctx, archive)).To(Succeed())
	installer := &MiddlewarePackageReconciler{Client: r.Client, Scheme: r.Scheme, Recorder: r.Recorder}
	requests := installer.secretToRequests(ctx, archive)
	g.Expect(requests).To(HaveLen(1))
	_, err := installer.Reconcile(ctx, requests[0])
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(archive), archive)).To(Succeed())
	if duplicateBaseline {
		return archive
	}
	g.Expect(archive.Labels).To(HaveKeyWithValue(v1.LabelEnabled, "true"))
	mpKey := client.ObjectKey{Name: archive.Name}
	_, err = installer.Reconcile(ctx, ctrl.Request{NamespacedName: mpKey})
	g.Expect(err).NotTo(HaveOccurred())
	mp := &v1.MiddlewarePackage{}
	g.Expect(r.Get(ctx, mpKey, mp)).To(Succeed())
	g.Expect(meta.IsStatusConditionTrue(mp.Status.Conditions, v1.CondTypeChecked)).To(BeTrue())
	g.Expect(mp.Spec.Catalog.Baselines).To(ConsistOf("operator.yaml"))
	baselineKey := client.ObjectKey{Name: baseName}
	check := &MiddlewareOperatorBaselineReconciler{Client: r.Client, Scheme: r.Scheme, Recorder: r.Recorder}
	_, err = check.Reconcile(ctx, ctrl.Request{NamespacedName: baselineKey})
	g.Expect(err).NotTo(HaveOccurred())
	selected := &v1.MiddlewareOperatorBaseline{}
	g.Expect(r.Get(ctx, baselineKey, selected)).To(Succeed())
	g.Expect(metav1.IsControlledBy(selected, mp)).To(BeTrue())
	g.Expect(meta.IsStatusConditionTrue(selected.Status.Conditions, v1.CondTypeChecked)).To(BeTrue())
	g.Expect(selected.Status.State).To(Equal(v1.StateAvailable))
	t.Cleanup(func() {
		middlewareoperatorbaseline.OperatorBaselineCache.Delete(archive.Name + "/" + baseName)
	})
	return archive
}

func requestOperatorUpgrade(t *testing.T, r *MiddlewareOperatorReconciler, mo *v1.MiddlewareOperator, version string) ctrl.Request {
	t.Helper()
	before := mo.DeepCopy()
	mo.Annotations = map[string]string{v1.LabelUpdate: version, v1.LabelBaseline: mo.Spec.Baseline}
	NewWithT(t).Expect(r.Patch(t.Context(), mo, client.MergeFrom(before))).To(Succeed())
	return ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mo)}
}

// A missing target is transient until a finite waiting period expires. During
// the wait the current image and version stay in service, and the request stays
// visible so a requeue can finish without a new user edit.
func expectOperatorUpgradeWaiting(t *testing.T, r *MiddlewareOperatorReconciler, req ctrl.Request, mo *v1.MiddlewareOperator) {
	t.Helper()
	g := NewWithT(t)
	ctx := t.Context()
	result, err := r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(5 * time.Second))
	g.Expect(r.Get(ctx, req.NamespacedName, mo)).To(Succeed())
	c := meta.FindStatusCondition(mo.Status.Conditions, v1.CondTypeUpdating)
	g.Expect(c).NotTo(BeNil())
	g.Expect(c.Status).To(Equal(metav1.ConditionUnknown))
	g.Expect(mo.Status.State).To(Equal(v1.StateUpdating))
	g.Expect(c.ObservedGeneration).To(Equal(mo.Generation))
	g.Expect(mo.Annotations).To(HaveKeyWithValue(v1.LabelUpdate, "2"))
	g.Expect(mo.Labels).To(HaveKeyWithValue(v1.LabelPackageVersion, "1"))
	dep := &appsv1.Deployment{}
	g.Expect(r.Get(ctx, req.NamespacedName, dep)).To(Succeed())
	g.Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal("operator:1"))
}

func TestOperatorUpgradeRecoversAfterArchiveReadFailure(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	r, mo := publishReadyOperator(t)
	target := installOperatorTestPackage(t, r, mo.Labels[v1.LabelComponent], "2", false)
	g.Expect(target.Labels).To(HaveKeyWithValue(v1.LabelEnabled, "true"))
	req := requestOperatorUpgrade(t, r, mo, "2")

	base := r.Client
	watchClient, ok := base.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	r.Client = interceptor.NewClient(watchClient, interceptor.Funcs{
		Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok && key == client.ObjectKeyFromObject(target) {
				return apierrors.NewServiceUnavailable("temporary archive read failure")
			}
			return next.Get(ctx, key, obj, opts...)
		},
	})
	expectOperatorUpgradeWaiting(t, r, req, mo)
	r.Client = base

	result, err := r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.IsZero()).To(BeTrue())
	g.Expect(r.Get(ctx, req.NamespacedName, mo)).To(Succeed())
	g.Expect(mo.Status.State).To(Equal(v1.StateAvailable))
	g.Expect(mo.Labels).To(HaveKeyWithValue(v1.LabelPackageName, target.Name))
	g.Expect(mo.Labels).To(HaveKeyWithValue(v1.LabelPackageVersion, "2"))
	g.Expect(mo.Annotations).NotTo(HaveKey(v1.LabelUpdate))
	g.Expect(meta.IsStatusConditionTrue(mo.Status.Conditions, v1.CondTypeApplyOperator)).To(BeTrue())
	dep := &appsv1.Deployment{}
	g.Expect(r.Get(ctx, req.NamespacedName, dep)).To(Succeed())
	g.Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal("operator:2"))
}

func TestOperatorUpgradeStopsForUnavailableVersion(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rejected   bool
		wantReason string
	}{
		{name: "package rejected by installer", rejected: true, wantReason: "duplicate"},
		{name: "unknown version exceeds retry window", wantReason: "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, mo := publishReadyOperator(t)
			synctest.Test(t, func(t *testing.T) {
				g := NewWithT(t)
				ctx := t.Context()
				if tc.rejected {
					archive := installOperatorTestPackage(t, r, mo.Labels[v1.LabelComponent], "2", true)
					g.Expect(archive.Annotations[v1.AnnotationInstallError]).To(ContainSubstring(tc.wantReason))
				}
				req := requestOperatorUpgrade(t, r, mo, "2")
				if !tc.rejected {
					expectOperatorUpgradeWaiting(t, r, req, mo)
					time.Sleep(time.Minute) // advances virtual time beyond the retry window
				}
				result, err := r.Reconcile(ctx, req)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(result.IsZero()).To(BeTrue())
				g.Expect(r.Get(ctx, req.NamespacedName, mo)).To(Succeed())
				g.Expect(mo.Annotations).NotTo(HaveKey(v1.LabelUpdate))
				g.Expect(mo.Labels).To(HaveKeyWithValue(v1.LabelPackageVersion, "1"))
				g.Expect(mo.Status.State).To(Equal(v1.StateUnavailable))
				g.Expect(mo.Status.Reason).To(ContainSubstring(tc.wantReason))
				failure := checkUpdating(t, mo.Status.Conditions, mo.Generation, metav1.ConditionFalse, v1.CondReasonUpdatingFailed, "from 1 to 2", tc.wantReason)
				_, err = r.Reconcile(ctx, req)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(r.Get(ctx, req.NamespacedName, mo)).To(Succeed())
				g.Expect(mo.Status.State).To(Equal(v1.StateAvailable))
				g.Expect(meta.FindStatusCondition(mo.Status.Conditions, v1.CondTypeUpdating)).To(Equal(&failure))
				dep := &appsv1.Deployment{}
				g.Expect(r.Get(ctx, req.NamespacedName, dep)).To(Succeed())
				g.Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal("operator:1"))
			})
		})
	}
}
