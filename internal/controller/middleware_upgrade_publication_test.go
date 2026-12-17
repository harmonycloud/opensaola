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
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Switch the live MID through the public upgrade annotation. Old and new
// packages both call the selected baseline "standard".
func requestSameBaselineUpgrade(t *testing.T, f *rebuildFixture) string {
	t.Helper()
	mid := f.current(t)
	mid.Labels[v1.LabelComponent] = "Redis"
	mid.Labels[v1.LabelPackageVersion] = "1"
	mid.Spec.Baseline = "standard"
	mid.Annotations = map[string]string{v1.LabelUpdate: "2", "user.example/keep": "yes"}
	if err := f.cli.Update(f.ctx, mid); err != nil {
		t.Fatal(err)
	}
	secret := lookupPackageSecret(t, "upgrade-retry-target")
	secret.Labels = map[string]string{v1.LabelEnabled: "true"}
	pkg := &v1.MiddlewarePackage{ObjectMeta: metav1.ObjectMeta{Name: secret.Name, Labels: map[string]string{
		v1.LabelProject: consts.ProjectOpenSaola, v1.LabelComponent: "Redis", v1.LabelPackageVersion: "2"}}}
	baseline := f.baseline.DeepCopy()
	baseline.ObjectMeta = metav1.ObjectMeta{Name: "standard", Labels: map[string]string{v1.LabelPackageName: secret.Name}}
	baseline.Spec.Parameters = runtime.RawExtension{Raw: []byte(`{"edition":"target"}`)}
	baseline.Spec.PreActions = []v1.PreAction{{Name: "prepare-upgrade"}}
	commandLog := filepath.Join(t.TempDir(), "calls")
	t.Setenv("OPENSAOLA_UPGRADE_TEST_CALLS", commandLog)
	action := &v1.MiddlewareActionBaseline{ObjectMeta: metav1.ObjectMeta{Name: "prepare-upgrade", Labels: baseline.Labels},
		Spec: v1.MiddlewareActionBaselineSpec{BaselineType: v1.WorkflowPreAction, Steps: []v1.Step{
			{Name: "prepare", CMD: v1.CMD{Command: []string{`printf x >> "$OPENSAOLA_UPGRADE_TEST_CALLS" && printf original-output`}}, Output: v1.Output{Expose: true, Type: "string"}},
			{Name: "project", CUE: `parameters: { resource: { apiversion: "middleware.cn/v1", kind: "Middleware", name: "stable", namespace: "test" } }
output: { spec: parameters: { actionValue: "{{ .Step.prepare.output }}", nonce: "{{ randAlphaNum 16 }}" } }`},
		}}}
	for _, obj := range []client.Object{secret, pkg, baseline, action} {
		if err := f.cli.Create(f.ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	return commandLog
}

func assertUpgradedPrimary(t *testing.T, f *rebuildFixture, calls string) {
	t.Helper()
	obj := f.primary.DeepCopy()
	if err := f.cli.Get(f.ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	for field, want := range map[string]string{"edition": "target", "actionValue": "original-output"} {
		got, _, err := unstructured.NestedString(obj.Object, "spec", field)
		if err != nil || got != want {
			t.Fatalf("primary spec.%s = %q, want %q: %v", field, got, want, err)
		}
	}
	if obj.GetUID() != f.primary.GetUID() || obj.GetAnnotations()[v1.AnnotationPendingUpgrade] != "" {
		t.Fatalf("unexpected primary identity or upgrade annotation: %s %v", obj.GetUID(), obj.GetAnnotations())
	}
	b, err := os.ReadFile(calls)
	if err != nil || string(b) != "x" {
		t.Fatalf("command calls = %q: %v", b, err)
	}
}

func checkUpdating(t *testing.T, conditions []metav1.Condition, generation int64, want metav1.ConditionStatus, reason string, parts ...string) metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(conditions, v1.CondTypeUpdating)
	if c == nil || c.Status != want || c.Reason != reason || c.ObservedGeneration != generation || c.LastTransitionTime.IsZero() {
		t.Fatalf("want Updating=%s (%s), generation %d, got %+v", want, reason, generation, c)
	}
	for _, part := range parts {
		if !strings.Contains(c.Message, part) {
			t.Fatalf("Updating message %q missing %q", c.Message, part)
		}
	}
	return *c
}

func TestMiddlewareRejectedUpgradeRemainsVisibleOnHealthySource(t *testing.T) {
	f := newRebuildFixture(t)
	if meta.FindStatusCondition(f.current(t).Status.Conditions, v1.CondTypeUpdating) != nil {
		t.Fatal("unexpected upgrade before request")
	}
	mid := f.current(t)
	mid.Labels[v1.LabelComponent] = "Redis"
	mid.Labels[v1.LabelPackageVersion] = "1"
	mid.Annotations = map[string]string{v1.LabelUpdate: "2"}
	if err := f.cli.Update(f.ctx, mid); err != nil {
		t.Fatal(err)
	}
	secret := lookupPackageSecret(t, "rejected-target")
	secret.Labels = map[string]string{v1.LabelEnabled: "false"}
	secret.Annotations = map[string]string{v1.AnnotationInstallError: "invalid package definition"}
	mp := &v1.MiddlewarePackage{ObjectMeta: metav1.ObjectMeta{Name: secret.Name, Labels: map[string]string{
		v1.LabelProject: consts.ProjectOpenSaola, v1.LabelComponent: "Redis", v1.LabelPackageVersion: "2"}}}
	if err := f.cli.Create(f.ctx, secret); err != nil {
		t.Fatal(err)
	}
	if err := f.cli.Create(f.ctx, mp); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	mid = f.current(t)
	if mid.Status.State != v1.StateAvailable || mid.Labels[v1.LabelPackageVersion] != "1" || mid.Annotations[v1.LabelUpdate] != "" {
		t.Fatalf("expected healthy source and consumed request: %+v", mid)
	}
	failed := checkUpdating(t, mid.Status.Conditions, mid.Generation, metav1.ConditionFalse, v1.CondReasonUpdatingFailed, "from 1 to 2", "invalid package definition")
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	mid = f.current(t)
	if c := meta.FindStatusCondition(mid.Status.Conditions, v1.CondTypeUpdating); mid.Status.State != v1.StateAvailable || c == nil || *c != failed {
		t.Fatalf("ordinary reconcile changed upgrade failure or health: %+v", mid.Status)
	}

	// A metadata-only retry selects a different target without changing generation.
	mid.Annotations = map[string]string{v1.LabelUpdate: "3"}
	if err := f.cli.Update(f.ctx, mid); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reconcile(t); err == nil {
		t.Fatal("expected missing version")
	}
	mid = f.current(t)
	checkUpdating(t, mid.Status.Conditions, mid.Generation, metav1.ConditionFalse, v1.CondReasonUpdatingFailed, "from 1 to 3", "expected 1 package")
}

func TestMiddlewareUpgradeValidatesTargetFormBeforeSwitch(t *testing.T) {
	f := newRebuildFixture(t)
	calls := requestSameBaselineUpgrade(t, f)
	// Only the live target has the form. The package also contains a baseline
	// named standard, and the source is a separate legacy baseline.
	target := new(v1.MiddlewareBaseline)
	if err := f.cli.Get(f.ctx, client.ObjectKey{Name: "standard"}, target); err != nil {
		t.Fatal(err)
	}
	target.Spec.Necessary.Raw = []byte(`{
		"schema":{"type":"object","required":["password"]},"uiSchema":{},
		"password":{"schema":{"type":"string","pattern":"^[a-z]+$"}}
	}`)
	if err := f.cli.Update(f.ctx, target); err != nil {
		t.Fatal(err)
	}
	mid := f.current(t)
	mid.Spec.Baseline = f.baseline.Name
	mid.Annotations[v1.LabelBaseline] = target.Name
	mid.Spec.Necessary.Raw = []byte(`{"password":"Secret@123"}`)
	if err := f.cli.Update(f.ctx, mid); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	mid = f.current(t)
	failed := checkUpdating(t, mid.Status.Conditions, mid.Generation, metav1.ConditionFalse, v1.CondReasonUpdatingFailed,
		"from 1 to 2", "spec.necessary.password", "pattern")
	if strings.Contains(failed.Message, "Secret@123") || mid.Status.State != v1.StateAvailable ||
		mid.Labels[v1.LabelPackageName] != f.mid.Labels[v1.LabelPackageName] || mid.Labels[v1.LabelPackageVersion] != "1" ||
		mid.Spec.Baseline != f.baseline.Name || mid.Annotations[v1.LabelUpdate] != "" || mid.Annotations[v1.LabelBaseline] != "" ||
		mid.Annotations[v1.AnnotationPendingUpgrade] != "" || mid.Annotations["user.example/keep"] != "yes" {
		t.Fatal("rejected upgrade leaked input or changed the source selection")
	}
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) || f.patches != 0 || f.creates != 0 {
		t.Fatal("failed preflight ran the target pre-action or wrote the primary")
	}
	mid = f.current(t)
	mid.Spec.Necessary.Raw = []byte(`{"password":"corrected"}`)
	mid.Annotations[v1.LabelUpdate], mid.Annotations[v1.LabelBaseline] = "2", target.Name
	if err := f.cli.Update(f.ctx, mid); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	assertUpgradedPrimary(t, f, calls)
	mid = f.current(t)
	checkUpdating(t, mid.Status.Conditions, mid.Generation, metav1.ConditionTrue, v1.CondReasonUpdatingSuccess, "from 1 to 2")
}

func TestRejectedFormUpgradeStillPublishesConcurrentSourceEdit(t *testing.T) {
	f := newRebuildFixture(t)
	// The live baseline belongs to the source. Only the target archive
	// declares a form, under the same name.
	secret := testPackageSecret(t, "upgrade-target-form", map[string]string{
		"metadata.yaml": "name: Redis\nversion: '2'\n",
		"baselines/rebuild.yaml": `apiVersion: middleware.cn/v1
kind: MiddlewareBaseline
metadata: {name: rebuild}
spec:
  necessary:
    schema: {type: object, required: []}
    uiSchema: {}
    version:
      schema: {type: string}
`,
	})
	secret.Labels = map[string]string{v1.LabelEnabled: "true"}
	pkg := &v1.MiddlewarePackage{ObjectMeta: metav1.ObjectMeta{Name: secret.Name, Labels: map[string]string{
		v1.LabelProject: consts.ProjectOpenSaola, v1.LabelComponent: "Redis", v1.LabelPackageVersion: "2"}}}
	for _, object := range []client.Object{secret, pkg} {
		if err := f.cli.Create(f.ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	mid := f.current(t)
	mid.Labels[v1.LabelComponent], mid.Labels[v1.LabelPackageVersion] = "Redis", "1"
	mid.Annotations = map[string]string{v1.LabelUpdate: "2"}
	mid.Generation++
	mid.Spec.Parameters.Raw = []byte(`{"replicas":2}`)
	if err := f.cli.Update(f.ctx, mid); err != nil {
		t.Fatal(err)
	}
	if result, err := f.reconcile(t); err != nil || !result.Requeue {
		t.Fatalf("expected source publication to be rescheduled: %+v, %v", result, err)
	}
	mid = f.current(t)
	if mid.Status.ObservedGeneration == mid.Generation || mid.Labels[v1.LabelPackageVersion] != "1" || f.patches != 0 {
		t.Fatal("rejected upgrade consumed the source edit")
	}
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	mid = f.current(t)
	checkUpdating(t, mid.Status.Conditions, mid.Generation, metav1.ConditionFalse, v1.CondReasonUpdatingFailed, "spec.necessary.version")
	obj := f.primary.DeepCopy()
	if err := f.cli.Get(f.ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	replicas, _, err := unstructured.NestedInt64(obj.Object, "spec", "replicas")
	if err != nil || replicas != 2 || mid.Status.ObservedGeneration != mid.Generation || mid.Status.State != v1.StateAvailable {
		t.Fatalf("source edit was not published: replicas=%d, status=%+v, err=%v", replicas, mid.Status, err)
	}
}

func TestSameBaselineUpgradeResumesPrimaryAfterRestart(t *testing.T) {
	f := newRebuildFixture(t)
	calls := requestSameBaselineUpgrade(t, f)
	f.failNext = true
	if _, err := f.reconcile(t); err == nil || !strings.Contains(err.Error(), "injected primary write failure") {
		t.Fatalf("first reconcile: %v", err)
	}
	mid := f.current(t)
	checkUpdating(t, mid.Status.Conditions, mid.Generation, metav1.ConditionFalse, v1.CondReasonUpdatingFailed, "from 1 to 2", "injected primary write failure")
	apply := meta.FindStatusCondition(mid.Status.Conditions, v1.CondTypeApplyCluster)
	if mid.Status.State != v1.StateUnavailable || mid.Generation != 7 || mid.Generation != mid.Status.ObservedGeneration ||
		mid.Labels[v1.LabelPackageVersion] != "2" || mid.Annotations[v1.AnnotationPendingUpgrade] == "" ||
		apply == nil || apply.Reason != v1.CondReasonApplyClusterFailed || meta.IsStatusConditionTrue(mid.Status.Conditions, v1.CondTypeUpdating) {
		t.Fatalf("lost publication after primary failure: %+v, %v", mid.Status, mid.Annotations)
	}
	obj := f.primary.DeepCopy()
	if err := f.cli.Get(f.ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	if _, present, _ := unstructured.NestedString(obj.Object, "spec", "edition"); present {
		t.Fatal("failed write reached primary")
	}
	f.r = &MiddlewareReconciler{Client: f.cli, Scheme: f.cli.Scheme(), Recorder: f.recorder}
	attempts := f.patches
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	assertUpgradedPrimary(t, f, calls)
	mid = f.current(t)
	if f.patches <= attempts || mid.Status.State != v1.StateAvailable || mid.Generation != 7 || mid.Annotations[v1.AnnotationPendingUpgrade] != "" ||
		mid.Annotations["user.example/keep"] != "yes" || !meta.IsStatusConditionTrue(mid.Status.Conditions, v1.CondTypeApplyCluster) {
		t.Fatalf("upgrade did not converge: %+v, %v", mid.Status, mid.Annotations)
	}
	if strings.Contains(string(mid.Spec.Parameters.Raw), "actionValue") {
		t.Fatal("rendered parameters leaked into MID spec")
	}
	success := checkUpdating(t, mid.Status.Conditions, mid.Generation, metav1.ConditionTrue, v1.CondReasonUpdatingSuccess, "from 1 to 2")
	stable := f.patches
	for i := 0; i < 2; i++ {
		result, err := f.reconcile(t)
		if err != nil || result.RequeueAfter != 5*time.Minute || f.patches != stable {
			t.Fatalf("steady reconcile %d: %+v, %v, writes=%d", i, result, err, f.patches-stable)
		}
	}
	assertUpgradedPrimary(t, f, calls)
	mid = f.current(t)
	if c := meta.FindStatusCondition(mid.Status.Conditions, v1.CondTypeUpdating); c == nil || *c != success {
		t.Fatalf("lost successful upgrade during steady reconcile: %+v", c)
	}
	// A later same-generation primary failure must not look like an interrupted legacy switch.
	meta.SetStatusCondition(&mid.Status.Conditions, metav1.Condition{
		Type: v1.CondTypeApplyCluster, Status: metav1.ConditionFalse, Reason: v1.CondReasonApplyClusterFailed,
		Message: "unrelated rebuild failure", ObservedGeneration: mid.Generation,
	})
	if err := f.cli.Status().Update(f.ctx, mid); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	mid = f.current(t)
	if c := meta.FindStatusCondition(mid.Status.Conditions, v1.CondTypeUpdating); c == nil || *c != success || mid.Annotations[v1.AnnotationPendingUpgrade] != "" || f.patches != stable {
		t.Fatalf("historical success triggered another upgrade: %+v", mid.Status)
	}
	t.Logf("generation=7/7; primary UID=%s; target edition and original command output applied; command executions=1; steady writes=0", obj.GetUID())
}

func TestUpgradeAcknowledgementCanBeRetriedOrSuperseded(t *testing.T) {
	for _, mode := range []string{"ack-write-failed", "ack-response-lost", "newer-request"} {
		t.Run(mode, func(t *testing.T) {
			f := newRebuildFixture(t)
			calls := requestSameBaselineUpgrade(t, f)
			once := true
			watchCli, ok := f.cli.(client.WithWatch)
			if !ok {
				t.Fatalf("expected client.WithWatch, got %T", f.cli)
			}
			f.r.Client = interceptor.NewClient(watchCli, interceptor.Funcs{
				Patch: func(ctx context.Context, next client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*v1.Middleware); ok && once {
						data, err := p.Data(obj)
						if err != nil {
							return err
						}
						var patch struct {
							Metadata struct{ Annotations map[string]*string }
						}
						if err := json.Unmarshal(data, &patch); err != nil {
							return err
						}
						if value, ok := patch.Metadata.Annotations[v1.AnnotationPendingUpgrade]; ok && value == nil {
							once = false
							if mode == "newer-request" {
								current := f.current(t)
								current.Annotations[v1.LabelUpdate] = "3"
								if err := next.Update(ctx, current); err != nil {
									return err
								}
								return next.Patch(ctx, obj, p, opts...)
							}
							if mode == "ack-response-lost" {
								if err := next.Patch(ctx, obj, p, opts...); err != nil {
									return err
								}
							}
							return errors.New("lost acknowledgement")
						}
					}
					return next.Patch(ctx, obj, p, opts...)
				},
			})
			if _, err := f.reconcile(t); err == nil || once {
				t.Fatalf("missing injected failure: %v", err)
			}
			assertUpgradedPrimary(t, f, calls)
			got := f.current(t)
			if (got.Annotations[v1.AnnotationPendingUpgrade] == "") != (mode == "ack-response-lost") {
				t.Fatalf("unexpected stored acknowledgement after %s", mode)
			}
			if mode == "newer-request" {
				if got.Annotations[v1.LabelUpdate] != "3" {
					t.Fatal("newer request was consumed")
				}
				return
			}
			primary := f.primary.DeepCopy()
			if err := f.cli.Get(f.ctx, client.ObjectKeyFromObject(primary), primary); err != nil {
				t.Fatal(err)
			}
			nonce, _, _ := unstructured.NestedString(primary.Object, "spec", "nonce")

			if _, err := f.reconcile(t); err != nil {
				t.Fatal(err)
			}
			assertUpgradedPrimary(t, f, calls)
			if err := f.cli.Get(f.ctx, client.ObjectKeyFromObject(primary), primary); err != nil {
				t.Fatal(err)
			}
			retriedNonce, _, _ := unstructured.NestedString(primary.Object, "spec", "nonce")
			if nonce == "" || nonce != retriedNonce {
				t.Fatal("retry regenerated the confirmed CUE output")
			}

			if f.current(t).Annotations[v1.AnnotationPendingUpgrade] != "" {
				t.Fatal("acknowledgement was not retried")
			}
		})
	}
}

func TestLegacyFailedUpgradeResumesWithoutReexecutingCommand(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		needOutput, uncertain bool
		reason                string
	}{
		{name: "completed command with unused output"},
		{name: "completed command with lost input to CUE", needOutput: true, reason: "no saved command result"},
		{name: "interrupted before writing primary", uncertain: true, reason: "unconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRebuildFixture(t)
			f.baseline.Spec.Parameters = runtime.RawExtension{Raw: []byte(`{"edition":"target"}`)}
			f.baseline.Spec.PreActions = []v1.PreAction{{Name: "legacy"}}
			if err := f.cli.Update(f.ctx, f.baseline); err != nil {
				t.Fatal(err)
			}
			steps := []v1.Step{{Name: "completed", CMD: v1.CMD{Command: []string{"false"}}, Output: v1.Output{Expose: true, Type: "string"}}}
			if tc.needOutput {
				steps = append(steps, v1.Step{Name: "render", CUE: `output: spec: parameters: { value: "{{ .Step.completed.output }}" }`})
			}
			action := &v1.MiddlewareActionBaseline{ObjectMeta: metav1.ObjectMeta{Name: "legacy", Labels: f.mid.Labels},
				Spec: v1.MiddlewareActionBaselineSpec{BaselineType: v1.WorkflowPreAction, Steps: steps}}
			if err := f.cli.Create(f.ctx, action); err != nil {
				t.Fatal(err)
			}
			mid := f.current(t)
			mid.Status.State = v1.StateUpdating
			if !tc.uncertain {
				mid.Status.State = v1.StateUnavailable
				meta.SetStatusCondition(&mid.Status.Conditions, metav1.Condition{Type: v1.CondTypeUpdating, Status: metav1.ConditionTrue, Reason: v1.CondReasonUpdatingSuccess, ObservedGeneration: 7})
				meta.SetStatusCondition(&mid.Status.Conditions, metav1.Condition{Type: v1.CondTypeApplyCluster, Status: metav1.ConditionFalse, Reason: v1.CondReasonApplyClusterFailed, ObservedGeneration: 7})
			}
			if err := f.cli.Status().Update(f.ctx, mid); err != nil {
				t.Fatal(err)
			}
			_, err := f.reconcile(t)
			if tc.reason != "" {
				checkUpdating(t, f.current(t).Status.Conditions, mid.Generation, metav1.ConditionFalse, v1.CondReasonUpdatingFailed, tc.reason)
				if err == nil || !strings.Contains(err.Error(), tc.reason) || !strings.Contains(f.current(t).Status.Reason, tc.reason) {
					t.Fatalf("expected %q: %v", tc.reason, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			obj := f.primary.DeepCopy()
			if err := f.cli.Get(f.ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
				t.Fatal(err)
			}
			if val, _, _ := unstructured.NestedString(obj.Object, "spec", "edition"); val != "target" || f.current(t).Status.State != v1.StateAvailable {
				t.Fatalf("legacy primary: %q", val)
			}
		})
	}
}

func TestUpgradeRecoversCommittedPrimaryWithLostResponse(t *testing.T) {
	f := newRebuildFixture(t)
	calls := requestSameBaselineUpgrade(t, f)
	writes := 0
	watchCli, ok := f.cli.(client.WithWatch)
	if !ok {
		t.Fatalf("expected client.WithWatch, got %T", f.cli)
	}
	f.r.Client = interceptor.NewClient(watchCli, interceptor.Funcs{
		Patch: func(ctx context.Context, next client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			if obj.GetObjectKind().GroupVersionKind() == f.primary.GroupVersionKind() && len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) == 0 {
				data, err := p.Data(obj)
				if err != nil {
					return err
				}
				if strings.Contains(string(data), "edition") {
					if err := next.Patch(ctx, obj, p, opts...); err != nil {
						return err
					}
					writes++
					if writes == 1 {
						return errors.New("lost primary write response")
					}
					return nil
				}
			}
			return next.Patch(ctx, obj, p, opts...)
		},
	})
	if _, err := f.reconcile(t); err == nil || !strings.Contains(err.Error(), "lost primary write response") {
		t.Fatalf("first publication: %v", err)
	}
	assertUpgradedPrimary(t, f, calls)
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	assertUpgradedPrimary(t, f, calls)
	got := f.current(t)
	if writes != 1 || got.Annotations[v1.AnnotationPendingUpgrade] != "" || got.Status.State != v1.StateAvailable {
		t.Fatalf("primary writes=%d, status=%s", writes, got.Status.State)
	}
}

func TestUpgradeCommandReceiptSurvivesRestart(t *testing.T) {
	for _, committed := range []bool{false, true} {
		name := "outcome-unknown"
		if committed {
			name = "result-saved-response-lost"
		}
		t.Run(name, func(t *testing.T) {
			f := newRebuildFixture(t)
			calls := requestSameBaselineUpgrade(t, f)
			failed := false
			watchCli, ok := f.cli.(client.WithWatch)
			if !ok {
				t.Fatalf("expected client.WithWatch, got %T", f.cli)
			}
			f.r.Client = interceptor.NewClient(watchCli, interceptor.Funcs{
				Update: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					secret, ok := obj.(*corev1.Secret)
					if ok && !failed && secret.Type == "middleware.cn/upgrade-pre-actions" && len(secret.Data["running"]) == 0 {
						failed = true
						if committed {
							if err := next.Update(ctx, obj, opts...); err != nil {
								return err
							}
						}
						return errors.New("lost command receipt response")
					}
					return next.Update(ctx, obj, opts...)
				},
			})
			if _, err := f.reconcile(t); err == nil || !failed {
				t.Fatalf("expected receipt fault: %v", err)
			}
			f.r = &MiddlewareReconciler{Client: f.cli, Scheme: f.cli.Scheme(), Recorder: f.recorder}
			_, err := f.reconcile(t)
			if committed {
				if err != nil {
					t.Fatal(err)
				}
				assertUpgradedPrimary(t, f, calls)
			} else {
				if err == nil || !strings.Contains(err.Error(), "unconfirmed") {
					t.Fatalf("expected unconfirmed command outcome: %v", err)
				}
				if !strings.Contains(f.current(t).Status.Reason, "unconfirmed") {
					t.Fatal("missing recovery diagnostic")
				}
				content, err := os.ReadFile(calls)
				if err != nil || string(content) != "x" {
					t.Fatalf("command executions: %q, %v", content, err)
				}
			}
		})
	}
}
