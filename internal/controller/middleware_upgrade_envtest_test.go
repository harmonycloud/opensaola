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
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Reject only the first non-dry-run write of the target Deployment field.
// All owner metadata, intent history and PreAction receipts use the real API.
type rejectUpgradePatch struct {
	client.Client
	target client.ObjectKey
	failed bool
}

func (c *rejectUpgradePatch) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if !c.failed && obj.GetObjectKind().GroupVersionKind().Kind == "Deployment" && client.ObjectKeyFromObject(obj) == c.target && len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) == 0 {
		data, err := patch.Data(obj)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte("minReadySeconds")) {
			c.failed = true
			return errors.New("transient target Deployment write failure")
		}
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

var _ = Describe("MID same-baseline upgrade publication", func() {
	It("resumes the real target write after restart with the original command result", func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "upgrade-retry-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })
		name := ns.Name
		oldPkg, newPkg := name+"-old", name+"-new"
		baseline := &v1.MiddlewareBaseline{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1.LabelPackageName: oldPkg}}, Spec: v1.MiddlewareBaselineSpec{GVK: v1.GVK{Group: "apps", Version: "v1", Kind: "Deployment"}}}
		Expect(k8sClient.Create(ctx, baseline)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, baseline) })
		mid := &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: name, Labels: map[string]string{v1.LabelPackageName: oldPkg, v1.LabelPackageVersion: "1", v1.LabelComponent: name}},
			Spec: v1.MiddlewareSpec{Baseline: name, Parameters: runtime.RawExtension{Raw: []byte(`{"replicas":0,"selector":{"matchLabels":{"app":"example"}},"template":{"metadata":{"labels":{"app":"example"}},"spec":{"containers":[{"name":"example","image":"example:1"}]}}}`)}}}
		Expect(k8sClient.Create(ctx, mid)).To(Succeed())
		key := client.ObjectKeyFromObject(mid)
		req := ctrl.Request{NamespacedName: key}
		reconciler := func(cli client.Client) *MiddlewareReconciler {
			return &MiddlewareReconciler{Client: cli, Scheme: cli.Scheme(), Recorder: record.NewFakeRecorder(64)}
		}
		r := reconciler(k8sClient)
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		deploy := new(appsv1.Deployment)
		Expect(k8sClient.Get(ctx, key, deploy)).To(Succeed())
		uid := deploy.UID
		Expect(k8sClient.Get(ctx, key, mid)).To(Succeed())
		gen := mid.Generation
		Expect(mid.Status.ObservedGeneration).To(Equal(gen))

		secret := testPackageSecret(GinkgoT(), newPkg, map[string]string{
			"metadata.yaml":           "name: Redis\nversion: '2'\n",
			"baselines/standard.yaml": fmt.Sprintf("apiVersion: middleware.cn/v1\nkind: MiddlewareBaseline\nmetadata: {name: %s}\n", name),
		})
		secret.Labels = map[string]string{v1.LabelEnabled: "true"}
		pkg := &v1.MiddlewarePackage{ObjectMeta: metav1.ObjectMeta{Name: newPkg, Labels: map[string]string{v1.LabelProject: consts.ProjectOpenSaola, v1.LabelComponent: name, v1.LabelPackageVersion: "2"}}}
		calls := filepath.Join(GinkgoT().TempDir(), "calls")
		GinkgoT().Setenv("OPENSAOLA_UPGRADE_ENVTEST_CALLS", calls)
		action := &v1.MiddlewareActionBaseline{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1.LabelPackageName: newPkg}},
			Spec: v1.MiddlewareActionBaselineSpec{BaselineType: v1.WorkflowPreAction, ActionType: "upgrade-test", Steps: []v1.Step{
				{Name: "prepare", CMD: v1.CMD{Command: []string{`printf x >> "$OPENSAOLA_UPGRADE_ENVTEST_CALLS" && printf saved`}}, Output: v1.Output{Expose: true, Type: "string"}},
				{Name: "stamp", CUE: fmt.Sprintf(`parameters: resource: { apiversion: "middleware.cn/v1", kind: "Middleware", name: %q, namespace: %q }
output: spec: parameters: template: metadata: annotations: { "upgrade-result": "{{ .Step.prepare.output }}" }`, name, name)},
			}}}
		extra := &v1.MiddlewareConfiguration{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1.LabelPackageName: newPkg}},
			Spec: v1.MiddlewareConfigurationSpec{Template: fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: extra, namespace: %s}\ndata: {setting: published}\n", name)}}
		for _, obj := range []client.Object{secret, pkg, action, extra} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, obj) })
		}
		baseline.Labels[v1.LabelPackageName] = newPkg
		baseline.Spec.Parameters = runtime.RawExtension{Raw: []byte(`{"minReadySeconds":7}`)}
		baseline.Spec.PreActions = []v1.PreAction{{Name: name}}
		baseline.Spec.Configurations = []v1.Configuration{{Name: name}}
		Expect(k8sClient.Update(ctx, baseline)).To(Succeed())
		before := mid.DeepCopy()
		mid.Annotations = map[string]string{v1.LabelUpdate: "2"}
		Expect(k8sClient.Patch(ctx, mid, client.MergeFrom(before))).To(Succeed())
		Expect(mid.Generation).To(Equal(gen))
		fail := &rejectUpgradePatch{Client: k8sClient, target: key}
		_, err = reconciler(fail).Reconcile(ctx, req)
		Expect(err).To(MatchError(ContainSubstring("transient target Deployment write failure")))
		Expect(fail.failed).To(BeTrue())
		Expect(k8sClient.Get(ctx, key, mid)).To(Succeed())
		Expect(mid.Generation).To(Equal(gen))
		Expect(mid.Status.ObservedGeneration).To(Equal(gen))
		Expect(mid.Status.State).To(Equal(v1.StateUnavailable))
		Expect(meta.IsStatusConditionFalse(mid.Status.Conditions, v1.CondTypeUpdating)).To(BeTrue())
		Expect(meta.FindStatusCondition(mid.Status.Conditions, v1.CondTypeUpdating).Message).To(ContainSubstring("from 1 to 2"))
		Expect(mid.Annotations[v1.AnnotationPendingUpgrade]).NotTo(BeEmpty())
		Expect(k8sClient.Get(ctx, key, deploy)).To(Succeed())
		Expect(deploy.Spec.MinReadySeconds).To(BeZero())

		config := new(corev1.ConfigMap)
		extraKey := client.ObjectKey{Namespace: name, Name: "extra"}
		Expect(k8sClient.Get(ctx, extraKey, config)).To(Succeed())
		Expect(config.Data).To(HaveKeyWithValue("setting", "published"))
		config.Data["setting"] = "external"
		Expect(k8sClient.Update(ctx, config)).To(Succeed())
		extraRV := config.ResourceVersion

		r = reconciler(k8sClient)
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, mid)).To(Succeed())
		Expect(mid.Generation).To(Equal(gen))
		Expect(mid.Status.State).To(Equal(v1.StateAvailable))
		Expect(mid.Annotations).NotTo(HaveKey(v1.AnnotationPendingUpgrade))
		Expect(meta.IsStatusConditionTrue(mid.Status.Conditions, v1.CondTypeApplyCluster)).To(BeTrue())
		Expect(meta.IsStatusConditionTrue(mid.Status.Conditions, v1.CondTypeUpdating)).To(BeTrue())
		Expect(meta.FindStatusCondition(mid.Status.Conditions, v1.CondTypeUpdating).Message).To(ContainSubstring("from 1 to 2"))
		Expect(k8sClient.Get(ctx, key, deploy)).To(Succeed())
		Expect(deploy.Spec.MinReadySeconds).To(BeEquivalentTo(7))
		Expect(deploy.Spec.Template.Annotations).To(HaveKeyWithValue("upgrade-result", "saved"))
		Expect(deploy.Annotations).NotTo(HaveKey(v1.AnnotationPendingUpgrade))
		Expect(deploy.UID).To(Equal(uid))
		Expect(k8sClient.Get(ctx, extraKey, config)).To(Succeed())
		Expect(config.ResourceVersion).To(Equal(extraRV))
		Expect(config.Data).To(HaveKeyWithValue("setting", "external"))
		rv := deploy.ResourceVersion
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, deploy)).To(Succeed())
		Expect(deploy.ResourceVersion).To(Equal(rv))
		content, err := os.ReadFile(calls)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(content)).To(Equal("x"))
		fmt.Fprintf(GinkgoWriter, "MID generation=%d, Deployment UID=%s, minReadySeconds=0->7, command output=saved, executions=1, completed Configuration preserved, steady resourceVersion=%s\n", gen, uid, rv)
	})
})
