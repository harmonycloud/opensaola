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

package middlewareoperator

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/middlewareoperatorbaseline"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	"github.com/harmonycloud/opensaola/pkg/tools/ctxkeys"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newOperatorTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		v1.AddToScheme,
		corev1.AddToScheme,
		appsv1.AddToScheme,
		rbacv1.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatalf("add scheme: %v", err)
		}
	}
	return s
}

func buildCompressedPackageData(t *testing.T, pkgName string, files map[string]string) []byte {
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
			t.Fatalf("write tar header %s: %v", path, err)
		}
		if _, err := tw.Write(raw); err != nil {
			t.Fatalf("write tar payload %s: %v", path, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	compressed, _, err := packages.Compress(buf.Bytes())
	if err != nil {
		t.Fatalf("compress package: %v", err)
	}
	return compressed
}

func setupIsolatedOperatorPackageGlobals(t *testing.T, dataNS string) {
	t.Helper()
	prevNS := packages.DataNamespace
	packages.SetDataNamespace(dataNS)
	k8s.SetStatusAPIReader(nil)
	packages.SetAPIReader(nil)
	middlewareoperatorbaseline.OperatorBaselineCache.Clear()
	t.Cleanup(func() {
		packages.SetDataNamespace(prevNS)
		k8s.SetStatusAPIReader(nil)
		packages.SetAPIReader(nil)
		middlewareoperatorbaseline.OperatorBaselineCache.Clear()
	})
}

func TestCheckValidation(t *testing.T) {
	scheme := newOperatorTestScheme(t)
	setupIsolatedOperatorPackageGlobals(t, "default")

	cases := []struct {
		name          string
		mo            *v1.MiddlewareOperator
		wantChecked   metav1.ConditionStatus
		wantState     v1.State
		wantMsgSubstr string
	}{
		{
			name: "empty baseline fails check",
			mo: &v1.MiddlewareOperator{
				ObjectMeta: metav1.ObjectMeta{Name: "mo-empty", Namespace: "ns", Generation: 1},
				Spec:       v1.MiddlewareOperatorSpec{Baseline: ""},
			},
			wantChecked:   metav1.ConditionFalse,
			wantMsgSubstr: "baseline must not be empty",
		},
		{
			name: "non-empty baseline passes check",
			mo: &v1.MiddlewareOperator{
				ObjectMeta: metav1.ObjectMeta{Name: "mo-valid", Namespace: "ns", Generation: 2},
				Spec:       v1.MiddlewareOperatorSpec{Baseline: "redis-operator"},
			},
			wantChecked: metav1.ConditionTrue,
		},
		{
			name: "nooperator annotation marks available and checked",
			mo: &v1.MiddlewareOperator{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "mo-noop",
					Namespace:   "ns",
					Generation:  3,
					Annotations: map[string]string{v1.LabelNoOperator: "true"},
				},
			},
			wantChecked: metav1.ConditionTrue,
			wantState:   v1.StateAvailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tc.mo).
				WithStatusSubresource(tc.mo).
				Build()

			if err := Check(t.Context(), cli, tc.mo); err != nil {
				t.Fatalf("Check() error = %v", err)
			}
			cond := meta.FindStatusCondition(tc.mo.Status.Conditions, v1.CondTypeChecked)
			if cond == nil {
				t.Fatal("expected Checked condition to be set")
			}
			if cond.Status != tc.wantChecked {
				t.Fatalf("Checked status = %s, want %s (msg=%q)", cond.Status, tc.wantChecked, cond.Message)
			}
			if tc.wantMsgSubstr != "" && !strings.Contains(cond.Message, tc.wantMsgSubstr) {
				t.Fatalf("Checked message = %q, want substring %q", cond.Message, tc.wantMsgSubstr)
			}
			if tc.wantState != "" && tc.mo.Status.State != tc.wantState {
				t.Fatalf("State = %s, want %s", tc.mo.Status.State, tc.wantState)
			}
		})
	}
}

func TestReplacePackageCharacterization(t *testing.T) {
	scheme := newOperatorTestScheme(t)

	t.Run("no update annotation is a no-op", func(t *testing.T) {
		setupIsolatedOperatorPackageGlobals(t, "opensaola-data")
		mo := &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "mo", Namespace: "ns"}}
		cli := fake.NewClientBuilder().WithScheme(scheme).Build()
		if err := ReplacePackage(t.Context(), cli, mo); err != nil {
			t.Fatalf("ReplacePackage() error = %v", err)
		}
	})

	t.Run("missing update annotation on cluster object is idempotent no-op", func(t *testing.T) {
		setupIsolatedOperatorPackageGlobals(t, "opensaola-data")
		inMem := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "mo",
				Namespace:   "ns",
				Annotations: map[string]string{v1.LabelUpdate: "2.0.0", "keep": "yes"},
			},
		}
		live := &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "mo", Namespace: "ns"}}
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).Build()
		if err := ReplacePackage(t.Context(), cli, inMem); err != nil {
			t.Fatalf("expected nil on missing cluster upgrade annotation race, got %v", err)
		}
		if _, exists := inMem.Annotations[v1.LabelUpdate]; exists {
			t.Fatalf("expected stale in-memory LabelUpdate cleared, got %v", inMem.Annotations)
		}
		if inMem.Annotations["keep"] != "yes" {
			t.Fatalf("expected unrelated annotations preserved, got %v", inMem.Annotations)
		}
	})

	t.Run("missing target package returns ErrPackageNotReady", func(t *testing.T) {
		setupIsolatedOperatorPackageGlobals(t, "opensaola-data")
		mo := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "mo",
				Namespace:   "ns",
				Generation:  1,
				Labels:      map[string]string{v1.LabelComponent: "redis"},
				Annotations: map[string]string{v1.LabelUpdate: "2.0.0"},
			},
			Spec: v1.MiddlewareOperatorSpec{Baseline: "redis-op"},
			Status: v1.MiddlewareOperatorStatus{
				Conditions: []metav1.Condition{{Type: v1.CondTypeChecked, Status: metav1.ConditionTrue, ObservedGeneration: 1}},
			},
		}
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mo).WithStatusSubresource(mo).Build()
		err := ReplacePackage(t.Context(), cli, mo)
		if !errors.Is(err, consts.ErrPackageNotReady) {
			t.Fatalf("ReplacePackage() error = %v, want ErrPackageNotReady", err)
		}
		cond := meta.FindStatusCondition(mo.Status.Conditions, v1.CondTypeUpdating)
		if cond == nil || cond.Status != metav1.ConditionUnknown {
			t.Fatalf("expected Updating=Unknown, got %#v", cond)
		}
	})

	t.Run("unavailable package past deadline returns ErrPackageUnavailableExceeded and clears annotation", func(t *testing.T) {
		setupIsolatedOperatorPackageGlobals(t, "opensaola-data")
		past := metav1.NewTime(time.Now().Add(-2 * time.Minute))
		mo := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "mo",
				Namespace:   "ns",
				Generation:  1,
				Labels:      map[string]string{v1.LabelComponent: "redis"},
				Annotations: map[string]string{v1.LabelUpdate: "2.0.0"},
			},
			Spec: v1.MiddlewareOperatorSpec{Baseline: "redis-op"},
			Status: v1.MiddlewareOperatorStatus{
				Conditions: []metav1.Condition{
					{Type: v1.CondTypeChecked, Status: metav1.ConditionTrue, ObservedGeneration: 1},
					{
						Type:               v1.CondTypeUpdating,
						Status:             metav1.ConditionUnknown,
						LastTransitionTime: past,
						Message:            "waiting for upgrade target package to be ready: version=2.0.0, reason=old",
					},
				},
			},
		}
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mo).WithStatusSubresource(mo).Build()
		err := ReplacePackage(t.Context(), cli, mo)
		if !errors.Is(err, consts.ErrPackageUnavailableExceeded) {
			t.Fatalf("ReplacePackage() error = %v, want ErrPackageUnavailableExceeded", err)
		}
		var updated v1.MiddlewareOperator
		if getErr := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &updated); getErr != nil {
			t.Fatal(getErr)
		}
		if _, exists := updated.Annotations[v1.LabelUpdate]; exists {
			t.Fatalf("expected LabelUpdate to be cleared on timeout, annotations=%v", updated.Annotations)
		}
	})

	t.Run("package install error returns ErrPackageInstallFailed and clears annotation", func(t *testing.T) {
		setupIsolatedOperatorPackageGlobals(t, "opensaola-data")
		mp := &v1.MiddlewarePackage{
			ObjectMeta: metav1.ObjectMeta{
				Name: "redis-2.0.0",
				Labels: map[string]string{
					v1.LabelProject:        consts.ProjectOpenSaola,
					v1.LabelComponent:      "redis",
					v1.LabelPackageVersion: "2.0.0",
				},
			},
		}
		pkgSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "redis-2.0.0",
				Namespace:   "opensaola-data",
				Annotations: map[string]string{v1.AnnotationInstallError: "bad package name"},
			},
		}
		mo := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "mo",
				Namespace:   "ns",
				Generation:  1,
				Labels:      map[string]string{v1.LabelComponent: "redis"},
				Annotations: map[string]string{v1.LabelUpdate: "2.0.0"},
			},
			Spec: v1.MiddlewareOperatorSpec{Baseline: "redis-op"},
			Status: v1.MiddlewareOperatorStatus{
				Conditions: []metav1.Condition{{Type: v1.CondTypeChecked, Status: metav1.ConditionTrue, ObservedGeneration: 1}},
			},
		}
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mp, pkgSecret, mo).WithStatusSubresource(mo).Build()
		err := ReplacePackage(t.Context(), cli, mo)
		if !errors.Is(err, consts.ErrPackageInstallFailed) {
			t.Fatalf("ReplacePackage() error = %v, want ErrPackageInstallFailed", err)
		}
		var updated v1.MiddlewareOperator
		if getErr := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &updated); getErr != nil {
			t.Fatal(getErr)
		}
		if _, exists := updated.Annotations[v1.LabelUpdate]; exists {
			t.Fatalf("expected LabelUpdate cleared after terminal install failure")
		}
	})

	t.Run("successful upgrade switches baseline labels and clears annotation", func(t *testing.T) {
		setupIsolatedOperatorPackageGlobals(t, "opensaola-data")
		pkgName := "redis-pkg-v2"
		t.Cleanup(func() { packages.InvalidatePackageCache(pkgName) })

		archive := buildCompressedPackageData(t, pkgName, map[string]string{
			"metadata.yaml": "name: redis\nversion: 2.0.0\n",
			"baselines/operator.yaml": "apiVersion: middleware.cn/v1\nkind: MiddlewareOperatorBaseline\n" +
				"metadata:\n  name: redis-op-v2\nspec:\n  gvks:\n  - name: redis\n    group: apps\n    version: v1\n    kind: Deployment\n",
		})
		pkgSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:            pkgName,
				Namespace:       "opensaola-data",
				ResourceVersion: "10",
				Labels: map[string]string{
					v1.LabelProject:        consts.ProjectOpenSaola,
					v1.LabelComponent:      "redis",
					v1.LabelPackageVersion: "2.0.0",
					v1.LabelEnabled:        "true",
				},
			},
			Data: map[string][]byte{packages.Release: archive},
		}
		mp := &v1.MiddlewarePackage{
			ObjectMeta: metav1.ObjectMeta{
				Name: pkgName,
				Labels: map[string]string{
					v1.LabelProject:        consts.ProjectOpenSaola,
					v1.LabelComponent:      "redis",
					v1.LabelPackageVersion: "2.0.0",
				},
			},
		}
		mo := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mo-upgrade",
				Namespace: "app-ns",
				Labels: map[string]string{
					v1.LabelComponent:      "redis",
					v1.LabelPackageName:    "redis-pkg-v1",
					v1.LabelPackageVersion: "1.0.0",
				},
				Annotations: map[string]string{
					v1.LabelUpdate:   "2.0.0",
					v1.LabelBaseline: "redis-op-v2",
				},
			},
			Spec: v1.MiddlewareOperatorSpec{
				Baseline: "redis-op-v1",
				Globe:    &runtime.RawExtension{Raw: []byte(`{"imageRegistry":"example.local"}`)},
			},
			Status: v1.MiddlewareOperatorStatus{
				Conditions: []metav1.Condition{{Type: v1.CondTypeChecked, Status: metav1.ConditionTrue}},
			},
		}

		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pkgSecret, mp, mo).WithStatusSubresource(mo).Build()
		if err := ReplacePackage(t.Context(), cli, mo); err != nil {
			t.Fatalf("ReplacePackage() error = %v", err)
		}

		var got v1.MiddlewareOperator
		if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &got); err != nil {
			t.Fatal(err)
		}
		if got.Spec.Baseline != "redis-op-v2" {
			t.Fatalf("Spec.Baseline = %q, want %q", got.Spec.Baseline, "redis-op-v2")
		}
		if got.Labels[v1.LabelPackageName] != pkgName || got.Labels[v1.LabelPackageVersion] != "2.0.0" {
			t.Fatalf("unexpected updated labels: %v", got.Labels)
		}
		if _, exists := got.Annotations[v1.LabelUpdate]; exists {
			t.Fatalf("expected %s to be removed, got %v", v1.LabelUpdate, got.Annotations)
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, v1.CondTypeUpdating)
		if cond == nil || cond.Status != metav1.ConditionUnknown || cond.Reason != "PublishingResources" {
			t.Fatalf("package selection must wait for Deployment publication, got %#v", cond)
		}
	})

	t.Run("baseline fetch failure keeps Updating=False and propagates error", func(t *testing.T) {
		setupIsolatedOperatorPackageGlobals(t, "opensaola-data")
		pkgName := "redis-pkg-missing-baseline"
		t.Cleanup(func() { packages.InvalidatePackageCache(pkgName) })

		archive := buildCompressedPackageData(t, pkgName, map[string]string{
			"metadata.yaml": "name: redis\nversion: 2.0.0\n",
		})
		pkgSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:            pkgName,
				Namespace:       "opensaola-data",
				ResourceVersion: "1",
				Labels: map[string]string{
					v1.LabelProject:        consts.ProjectOpenSaola,
					v1.LabelComponent:      "redis",
					v1.LabelPackageVersion: "2.0.0",
					v1.LabelEnabled:        "true",
				},
			},
			Data: map[string][]byte{packages.Release: archive},
		}
		mp := &v1.MiddlewarePackage{
			ObjectMeta: metav1.ObjectMeta{
				Name: pkgName,
				Labels: map[string]string{
					v1.LabelProject:        consts.ProjectOpenSaola,
					v1.LabelComponent:      "redis",
					v1.LabelPackageVersion: "2.0.0",
				},
			},
		}
		mo := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mo-baseline-fail",
				Namespace: "app-ns",
				Labels: map[string]string{
					v1.LabelComponent:      "redis",
					v1.LabelPackageName:    "redis-pkg-v1",
					v1.LabelPackageVersion: "1.0.0",
				},
				Annotations: map[string]string{
					v1.LabelUpdate:   "2.0.0",
					v1.LabelBaseline: "does-not-exist",
				},
			},
			Spec: v1.MiddlewareOperatorSpec{Baseline: "redis-op-v1"},
			Status: v1.MiddlewareOperatorStatus{
				Conditions: []metav1.Condition{{Type: v1.CondTypeChecked, Status: metav1.ConditionTrue}},
			},
		}
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pkgSecret, mp, mo).WithStatusSubresource(mo).Build()
		err := ReplacePackage(t.Context(), cli, mo)
		if err == nil {
			t.Fatal("expected ReplacePackage error when baseline is missing from package")
		}
		var got v1.MiddlewareOperator
		if getErr := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &got); getErr != nil {
			t.Fatal(getErr)
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, v1.CondTypeUpdating)
		if cond == nil || cond.Status != metav1.ConditionFalse {
			t.Fatalf("expected Updating=False when baseline fetch fails, got %#v", cond)
		}
	})

	t.Run("defer status update failure is propagated via named return", func(t *testing.T) {
		setupIsolatedOperatorPackageGlobals(t, "opensaola-data")
		pkgName := "redis-pkg-status-err"
		t.Cleanup(func() { packages.InvalidatePackageCache(pkgName) })

		archive := buildCompressedPackageData(t, pkgName, map[string]string{
			"metadata.yaml": "name: redis\nversion: 2.0.0\n",
			"baselines/operator.yaml": "apiVersion: middleware.cn/v1\nkind: MiddlewareOperatorBaseline\n" +
				"metadata:\n  name: redis-op-v2\nspec:\n  gvks: []\n",
		})
		pkgSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:            pkgName,
				Namespace:       "opensaola-data",
				ResourceVersion: "1",
				Labels: map[string]string{
					v1.LabelProject:        consts.ProjectOpenSaola,
					v1.LabelComponent:      "redis",
					v1.LabelPackageVersion: "2.0.0",
					v1.LabelEnabled:        "true",
				},
			},
			Data: map[string][]byte{packages.Release: archive},
		}
		mp := &v1.MiddlewarePackage{
			ObjectMeta: metav1.ObjectMeta{
				Name: pkgName,
				Labels: map[string]string{
					v1.LabelProject:        consts.ProjectOpenSaola,
					v1.LabelComponent:      "redis",
					v1.LabelPackageVersion: "2.0.0",
				},
			},
		}
		mo := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "mo-status-err",
				Namespace:   "app-ns",
				Labels:      map[string]string{v1.LabelComponent: "redis"},
				Annotations: map[string]string{v1.LabelUpdate: "2.0.0", v1.LabelBaseline: "redis-op-v2"},
			},
			Status: v1.MiddlewareOperatorStatus{
				Conditions: []metav1.Condition{{Type: v1.CondTypeChecked, Status: metav1.ConditionTrue}},
			},
		}
		var statusCalls int
		statusBoom := errors.New("status write boom")
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pkgSecret, mp, mo).WithStatusSubresource(mo).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					statusCalls++
					if statusCalls >= 2 {
						return statusBoom
					}
					return c.Status().Update(ctx, obj, opts...)
				},
			}).Build()
		err := ReplacePackage(t.Context(), cli, mo)
		if !errors.Is(err, statusBoom) {
			t.Fatalf("expected defer status error to propagate, got %v", err)
		}
	})
}

func TestOperatorUpgradeLocksPerObjectAndDeferPreservesPrimaryError(t *testing.T) {
	unlockA := lockOperatorUpgrade("ns-a", "op-a")
	acquiredB := make(chan struct{})
	go func() {
		unlockB := lockOperatorUpgrade("ns-b", "op-b")
		close(acquiredB)
		unlockB()
	}()
	select {
	case <-acquiredB:
	case <-time.After(time.Second):
		unlockA()
		t.Fatal("different operator lock key blocked while ns-a/op-a lock was held")
	}

	var wg sync.WaitGroup
	wg.Add(1)
	sameKeyAcquired := make(chan struct{})
	go func() {
		defer wg.Done()
		unlockA2 := lockOperatorUpgrade("ns-a", "op-a")
		close(sameKeyAcquired)
		unlockA2()
	}()
	select {
	case <-sameKeyAcquired:
		unlockA()
		t.Fatal("same operator lock key acquired concurrently before unlock")
	case <-time.After(30 * time.Millisecond):
	}
	unlockA()
	wg.Wait()

	// Defer status write failures in buildDeployment and handleRBAC must not overwrite primary errors.
	scheme := newOperatorTestScheme(t)
	ctx := ctxkeys.WithScheme(t.Context(), scheme)
	statusErr := errors.New("status subresource unavailable")

	t.Run("buildDeployment preserves primary error on status update failure", func(t *testing.T) {
		badDeployMO := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-dep", Namespace: "ns"},
			Spec:       v1.MiddlewareOperatorSpec{Deployment: &runtime.RawExtension{Raw: []byte("{invalid")}},
		}
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(badDeployMO).WithStatusSubresource(badDeployMO).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
					return statusErr
				},
			}).Build()
		err := buildDeployment(ctx, cli, consts.HandleActionPublish, badDeployMO)
		if err == nil || !strings.Contains(err.Error(), "unmarshal deployment error") || errors.Is(err, statusErr) {
			t.Fatalf("expected primary unmarshal error instead of status error, got %v", err)
		}
	})

	t.Run("handleRBAC preserves primary error on status update failure", func(t *testing.T) {
		mo := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-rbac", Namespace: "ns", UID: "bad-rbac-owner"},
			Spec: v1.MiddlewareOperatorSpec{
				Permissions: []v1.Permission{{ServiceAccountName: "op-sa"}},
			},
		}
		saErr := errors.New("sa create denied")
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mo).WithStatusSubresource(mo).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*corev1.ServiceAccount); ok {
						return saErr
					}
					return c.Create(ctx, obj, opts...)
				},
				SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
					return statusErr
				},
			}).Build()
		err := handleRBAC(ctx, cli, consts.HandleActionPublish, mo)
		if err == nil || !strings.Contains(err.Error(), saErr.Error()) || errors.Is(err, statusErr) {
			t.Fatalf("expected primary RBAC error instead of status error, got %v", err)
		}
	})
}

func TestHandleRBACAndDeployment(t *testing.T) {
	scheme := newOperatorTestScheme(t)

	for _, scope := range []v1.PermissionScope{v1.PermissionScopeCluster, v1.PermissionScopeNamespace} {
		t.Run(string(scope), func(t *testing.T) {
			setupIsolatedOperatorPackageGlobals(t, "opensaola-data")
			ctx := ctxkeys.WithScheme(t.Context(), scheme)

			mob := &v1.MiddlewareOperatorBaseline{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "op-baseline",
					Labels: map[string]string{v1.LabelPackageName: "op-pkg"},
				},
				Spec: v1.MiddlewareOperatorBaselineSpec{
					PermissionScope: scope,
					Permissions: []v1.Permission{{
						ServiceAccountName: "op-sa",
						Rules: []rbacv1.PolicyRule{{
							APIGroups: []string{""},
							Resources: []string{"pods"},
							Verbs:     []string{"get", "list"},
						}},
					}},
					Deployment: &runtime.RawExtension{
						Raw: []byte(`{"spec":{"selector":{"matchLabels":{"app":"op"}},"template":{"metadata":{"labels":{"app":"op"}},"spec":{"containers":[{"name":"mgr","image":"example.local/op:1"}]}}}}`),
					},
				},
			}
			mo := &v1.MiddlewareOperator{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "op-instance",
					Namespace:  "op-ns",
					UID:        "mo-uid-1",
					Generation: 1,
					Labels:     map[string]string{v1.LabelPackageName: "op-pkg"},
				},
				Spec: v1.MiddlewareOperatorSpec{
					Baseline:        "op-baseline",
					PermissionScope: scope,
					Permissions:     mob.Spec.Permissions,
					Deployment:      mob.Spec.Deployment.DeepCopy(),
				},
				Status: v1.MiddlewareOperatorStatus{
					Conditions: []metav1.Condition{{Type: v1.CondTypeChecked, Status: metav1.ConditionTrue, ObservedGeneration: 1}},
				},
			}

			cli := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(mob, mo).
				WithStatusSubresource(mo).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						obj.SetUID(uuid.NewUUID())
						return c.Create(ctx, obj, opts...)
					},
				}).
				Build()

			if err := handleRBAC(ctx, cli, consts.HandleActionPublish, mo); err != nil {
				t.Fatalf("handleRBAC(Publish) error = %v", err)
			}
			if err := buildDeployment(ctx, cli, consts.HandleActionPublish, mo); err != nil {
				t.Fatalf("buildDeployment(Publish) error = %v", err)
			}

			// Verify created ServiceAccount, Deployment, and scope-specific Role/ClusterRole + Binding.
			var sa corev1.ServiceAccount
			if err := cli.Get(ctx, client.ObjectKey{Namespace: "op-ns", Name: "op-sa"}, &sa); err != nil {
				t.Fatalf("expected ServiceAccount: %v", err)
			}
			var dep appsv1.Deployment
			if err := cli.Get(ctx, client.ObjectKey{Namespace: "op-ns", Name: "op-instance"}, &dep); err != nil {
				t.Fatalf("expected Deployment: %v", err)
			}
			if scope == v1.PermissionScopeCluster {
				var cr rbacv1.ClusterRole
				var crb rbacv1.ClusterRoleBinding
				if err := cli.Get(ctx, client.ObjectKey{Name: "op-sa"}, &cr); err != nil {
					t.Fatalf("expected ClusterRole: %v", err)
				}
				if err := cli.Get(ctx, client.ObjectKey{Name: "op-sa"}, &crb); err != nil {
					t.Fatalf("expected ClusterRoleBinding: %v", err)
				}
			} else {
				var role rbacv1.Role
				var rb rbacv1.RoleBinding
				if err := cli.Get(ctx, client.ObjectKey{Namespace: "op-ns", Name: "op-sa"}, &role); err != nil {
					t.Fatalf("expected Role: %v", err)
				}
				if err := cli.Get(ctx, client.ObjectKey{Namespace: "op-ns", Name: "op-sa"}, &rb); err != nil {
					t.Fatalf("expected RoleBinding: %v", err)
				}
			}

			// Fake clients do not assign Kubernetes UIDs.
			dep.UID = "operator-deployment"
			if err := cli.Update(ctx, &dep); err != nil {
				t.Fatal(err)
			}
			// Verify Update path.
			if err := handleRBAC(ctx, cli, consts.HandleActionUpdate, mo); err != nil {
				t.Fatalf("handleRBAC(Update) error = %v", err)
			}
			if err := buildDeployment(ctx, cli, consts.HandleActionUpdate, mo); err != nil {
				t.Fatalf("buildDeployment(Update) error = %v", err)
			}

			// Verify HandleResource Delete cleans up created resources.
			if err := HandleResource(ctx, cli, consts.HandleActionDelete, mo); err != nil {
				t.Fatalf("HandleResource(Delete) error = %v", err)
			}
			if err := cli.Get(ctx, client.ObjectKey{Namespace: "op-ns", Name: "op-sa"}, &corev1.ServiceAccount{}); !apierrors.IsNotFound(err) {
				t.Fatalf("expected ServiceAccount deleted, got %v", err)
			}
			if err := cli.Get(ctx, client.ObjectKey{Namespace: "op-ns", Name: "op-instance"}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
				t.Fatalf("expected Deployment deleted, got %v", err)
			}
			if scope == v1.PermissionScopeCluster {
				if err := cli.Get(ctx, client.ObjectKey{Name: "op-sa"}, &rbacv1.ClusterRole{}); !apierrors.IsNotFound(err) {
					t.Fatalf("expected ClusterRole deleted, got %v", err)
				}
			} else {
				if err := cli.Get(ctx, client.ObjectKey{Namespace: "op-ns", Name: "op-sa"}, &rbacv1.Role{}); !apierrors.IsNotFound(err) {
					t.Fatalf("expected Role deleted, got %v", err)
				}
			}
		})
	}

	t.Run("HandleResource guards and invalid deployment JSON", func(t *testing.T) {
		setupIsolatedOperatorPackageGlobals(t, "opensaola-data")
		ctx := ctxkeys.WithScheme(t.Context(), scheme)

		if err := HandleResource(ctx, nil, consts.HandleActionPublish, nil); err == nil {
			t.Fatal("expected error for nil MiddlewareOperator")
		}

		unchecked := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{Name: "unchecked", Namespace: "ns"},
		}
		if err := HandleResource(ctx, fake.NewClientBuilder().WithScheme(scheme).Build(), consts.HandleActionPublish, unchecked); err != nil {
			t.Fatalf("unchecked MO should return nil, got %v", err)
		}

		badDeployMO := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-dep", Namespace: "ns"},
			Spec:       v1.MiddlewareOperatorSpec{Deployment: &runtime.RawExtension{Raw: []byte("{invalid")}},
		}
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(badDeployMO).WithStatusSubresource(badDeployMO).Build()
		if err := buildDeployment(ctx, cli, consts.HandleActionPublish, badDeployMO); err == nil {
			t.Fatal("expected unmarshal error on invalid Deployment JSON")
		}
		cond := meta.FindStatusCondition(badDeployMO.Status.Conditions, v1.CondTypeApplyOperator)
		if cond == nil || cond.Status != metav1.ConditionFalse {
			t.Fatalf("expected %s=False condition, got %#v", v1.CondTypeApplyOperator, cond)
		}
		_ = fmt.Sprintf("verified %s", badDeployMO.Name)
	})

	t.Run("upgrade sets pending receipt, clears LabelBaseline, and acknowledges on completion", func(t *testing.T) {
		setupIsolatedOperatorPackageGlobals(t, "opensaola-data")
		pkgName := "redis-pkg-receipt"
		t.Cleanup(func() { packages.InvalidatePackageCache(pkgName) })

		archive := buildCompressedPackageData(t, pkgName, map[string]string{
			"metadata.yaml": "name: redis\nversion: 2.0.0\n",
			"baselines/operator.yaml": "apiVersion: middleware.cn/v1\nkind: MiddlewareOperatorBaseline\n" +
				"metadata:\n  name: redis-op-v2\nspec:\n  gvks:\n  - name: redis\n    group: apps\n    version: v1\n    kind: Deployment\n",
		})
		pkgSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:            pkgName,
				Namespace:       "opensaola-data",
				ResourceVersion: "10",
				Labels: map[string]string{
					v1.LabelProject:        consts.ProjectOpenSaola,
					v1.LabelComponent:      "redis",
					v1.LabelPackageVersion: "2.0.0",
					v1.LabelEnabled:        "true",
				},
			},
			Data: map[string][]byte{packages.Release: archive},
		}
		mp := &v1.MiddlewarePackage{
			ObjectMeta: metav1.ObjectMeta{
				Name: pkgName,
				Labels: map[string]string{
					v1.LabelProject:        consts.ProjectOpenSaola,
					v1.LabelComponent:      "redis",
					v1.LabelPackageVersion: "2.0.0",
				},
			},
		}
		mo := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mo-receipt",
				Namespace: "app-ns",
				Labels: map[string]string{
					v1.LabelComponent:      "redis",
					v1.LabelPackageName:    "redis-pkg-v1",
					v1.LabelPackageVersion: "1.0.0",
				},
				Annotations: map[string]string{
					v1.LabelUpdate:   "2.0.0",
					v1.LabelBaseline: "redis-op-v2",
					"keep.io/user":   "yes",
				},
			},
			Spec: v1.MiddlewareOperatorSpec{Baseline: "redis-op-v1"},
			Status: v1.MiddlewareOperatorStatus{
				Conditions: []metav1.Condition{{Type: v1.CondTypeChecked, Status: metav1.ConditionTrue}},
			},
		}
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pkgSecret, mp, mo).WithStatusSubresource(mo).Build()
		if err := ReplacePackage(t.Context(), cli, mo); err != nil {
			t.Fatalf("ReplacePackage() error = %v", err)
		}

		var got v1.MiddlewareOperator
		if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &got); err != nil {
			t.Fatal(err)
		}
		if got.Annotations[v1.AnnotationPendingUpgrade] == "" {
			t.Fatalf("expected %s receipt after ReplacePackage", v1.AnnotationPendingUpgrade)
		}
		if _, hasBaseline := got.Annotations[v1.LabelBaseline]; hasBaseline {
			t.Fatalf("expected %s cleared on upgrade start, got %v", v1.LabelBaseline, got.Annotations)
		}
		if got.Annotations["keep.io/user"] != "yes" {
			t.Fatalf("user annotation lost: %v", got.Annotations)
		}

		failed := mo.DeepCopy()
		meta.SetStatusCondition(&failed.Status.Conditions, metav1.Condition{
			Type:               v1.CondTypeApplyOperator,
			Status:             metav1.ConditionFalse,
			Reason:             "Failed",
			ObservedGeneration: failed.Generation,
		})
		if err := CompleteUpgradePublication(t.Context(), cli, failed); err == nil {
			t.Fatal("expected CompleteUpgradePublication to reject clearing receipt when ApplyOperator is False")
		}

		meta.SetStatusCondition(&mo.Status.Conditions, metav1.Condition{
			Type:               v1.CondTypeApplyOperator,
			Status:             metav1.ConditionTrue,
			Reason:             "Ready",
			ObservedGeneration: mo.Generation,
		})
		if err := CompleteUpgradePublication(t.Context(), cli, mo); err != nil {
			t.Fatalf("CompleteUpgradePublication() error = %v", err)
		}
		if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &got); err != nil {
			t.Fatal(err)
		}
		if got.Annotations[v1.AnnotationPendingUpgrade] != "" {
			t.Fatalf("expected %s cleared after completion, got %v", v1.AnnotationPendingUpgrade, got.Annotations)
		}
	})

	t.Run("CompareDeployment renders baseline without mutating caller and RBAC cleanup propagates cluster delete error", func(t *testing.T) {
		setupIsolatedOperatorPackageGlobals(t, "opensaola-data")
		mob := &v1.MiddlewareOperatorBaseline{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "mob-cmp",
				Labels: map[string]string{v1.LabelPackageName: "pkg-cmp"},
			},
			Spec: v1.MiddlewareOperatorBaselineSpec{
				Deployment: &runtime.RawExtension{Raw: []byte(`{"spec":{"replicas":2,"selector":{"matchLabels":{"app":"op"}},"template":{"metadata":{"labels":{"app":"op"}},"spec":{"containers":[{"name":"mgr","image":"op:2"}]}}}}`)},
			},
		}
		mo := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{
				Name: "mo-cmp", UID: "operator-uid",
				Namespace: "op-ns",
				Labels:    map[string]string{v1.LabelPackageName: "pkg-cmp"},
			},
			Spec: v1.MiddlewareOperatorSpec{
				Baseline:        "mob-cmp",
				PermissionScope: v1.PermissionScopeCluster,
				Permissions:     []v1.Permission{{ServiceAccountName: "op-sa"}},
			},
		}
		liveDep := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "mo-cmp", Namespace: "op-ns", UID: "deployment-uid", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(mo, v1.GroupVersion.WithKind("MiddlewareOperator"))}},
			Spec:       appsv1.DeploymentSpec{Replicas: new(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "op"}}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "op"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "mgr", Image: "op:1"}}}}},
		}
		existingCR := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "op-sa", UID: "test-role", Annotations: map[string]string{operatorRBACOwner: string(mo.UID)}}}
		deleteErr := errors.New("clusterrole delete denied")
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mob, mo, liveDep, existingCR).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, isCR := obj.(*rbacv1.ClusterRole); isCR {
						return deleteErr
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()

		if err := CompareDeployment(t.Context(), cli, liveDep, mo); err != nil {
			t.Fatalf("CompareDeployment() error = %v", err)
		}
		if mo.Spec.Deployment != nil {
			t.Fatal("CompareDeployment mutated caller's MiddlewareOperator.Spec.Deployment")
		}
		var updatedDep appsv1.Deployment
		if err := cli.Get(t.Context(), client.ObjectKeyFromObject(liveDep), &updatedDep); err != nil {
			t.Fatal(err)
		}
		if updatedDep.Spec.Replicas == nil || *updatedDep.Spec.Replicas != 2 {
			t.Fatalf("expected drifted replicas reconciled to 2, got %v", updatedDep.Spec.Replicas)
		}

		// Delete RBAC without scheme in context still works and surfaces ClusterRole delete errors.
		plan, err := prepareRBACCleanup(t.Context(), cli, mo, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := plan.remove(t.Context(), cli); !errors.Is(err, deleteErr) {
			t.Fatalf("RBAC cleanup error = %v, want %v", err, deleteErr)
		}
	})
}

func TestReplacePackagePatchFailurePreservesRequest(t *testing.T) {
	setupIsolatedOperatorPackageGlobals(t, "data")
	const pkgName = "operator-patch-failure"
	t.Cleanup(func() { packages.InvalidatePackageCache(pkgName); k8s.MiddlewareOperatorCache.Delete("ns/failure") })
	archive := buildCompressedPackageData(t, pkgName, map[string]string{
		"metadata.yaml":           "name: redis\nversion: 2.0.0\n",
		"baselines/operator.yaml": "apiVersion: middleware.cn/v1\nkind: MiddlewareOperatorBaseline\nmetadata:\n  name: next\n",
	})
	labels := map[string]string{v1.LabelProject: consts.ProjectOpenSaola, v1.LabelComponent: "redis", v1.LabelPackageVersion: "2.0.0", v1.LabelEnabled: "true"}
	mp := &v1.MiddlewarePackage{ObjectMeta: metav1.ObjectMeta{Name: pkgName, Labels: labels}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: pkgName, Namespace: "data", Labels: labels}, Data: map[string][]byte{packages.Release: archive}}
	mo := &v1.MiddlewareOperator{
		ObjectMeta: metav1.ObjectMeta{Name: "failure", Namespace: "ns",
			Labels:      map[string]string{v1.LabelComponent: "redis", v1.LabelPackageName: "previous"},
			Annotations: map[string]string{v1.LabelUpdate: "2.0.0", v1.LabelBaseline: "next"}},
		Spec:   v1.MiddlewareOperatorSpec{Baseline: "original"},
		Status: v1.MiddlewareOperatorStatus{Conditions: []metav1.Condition{{Type: v1.CondTypeChecked, Status: metav1.ConditionTrue}}},
	}
	denied := errors.New("upgrade patch rejected")
	cli := fake.NewClientBuilder().WithScheme(newOperatorTestScheme(t)).WithObjects(mp, secret, mo.DeepCopy()).WithStatusSubresource(mo).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
				return denied
			},
		}).Build()
	if err := ReplacePackage(t.Context(), cli, mo); !errors.Is(err, denied) {
		t.Fatalf("upgrade error = %v", err)
	}
	live := new(v1.MiddlewareOperator)
	if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), live); err != nil {
		t.Fatal(err)
	}
	for _, obj := range []*v1.MiddlewareOperator{mo, live} {
		if obj.Spec.Baseline != "original" || obj.Labels[v1.LabelPackageName] != "previous" || obj.Labels[v1.LabelPackageVersion] != "" ||
			obj.Annotations[v1.LabelUpdate] != "2.0.0" || obj.Annotations[v1.LabelBaseline] != "next" || obj.Annotations[v1.AnnotationPendingUpgrade] != "" {
			t.Fatalf("failed switch changed selection or request: %v %v %q", obj.Labels, obj.Annotations, obj.Spec.Baseline)
		}
	}
}

func TestRenderOperatorBaselinePreActions(t *testing.T) {
	middlewareoperatorbaseline.OperatorBaselineCache.Clear()
	t.Cleanup(middlewareoperatorbaseline.OperatorBaselineCache.Clear)
	labels := map[string]string{v1.LabelPackageName: "preactions"}
	base := &v1.MiddlewareOperatorBaseline{ObjectMeta: metav1.ObjectMeta{Name: "base", Labels: labels}}
	base.Spec.PreActions = []v1.PreAction{
		{Name: "prepare", Fixed: true},
		{Name: "configure", Parameters: runtime.RawExtension{Raw: []byte(`{"name":"{{ .Globe.Name }}"}`)}},
	}
	mo := &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "test", Labels: labels}}
	mo.Spec.Baseline = base.Name
	mo.Spec.PreActions = []v1.PreAction{{Name: "extra"}, {Name: "configure", Exposed: true, Parameters: runtime.RawExtension{Raw: []byte(`{}`)}}}
	cli := fake.NewClientBuilder().WithScheme(newOperatorTestScheme(t)).WithObjects(base).Build()
	if err := renderOperatorWithBaseline(t.Context(), cli, mo); err != nil {
		t.Fatal(err)
	}
	got := mo.Spec.PreActions
	if len(got) != 3 || got[0].Name != "prepare" || !got[0].Fixed || got[1].Name != "configure" ||
		!got[1].Exposed || string(got[1].Parameters.Raw) != `{"name":"demo"}` || got[2].Name != "extra" {
		t.Fatalf("expected merged baseline followed by the operator's extra action, got %+v", got)
	}
}

func TestOperatorPrimaryOwnership(t *testing.T) {
	scheme := newOperatorTestScheme(t)
	ctx := ctxkeys.WithScheme(t.Context(), scheme)
	mo := &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "operator", Namespace: "team", UID: "mo"},
		Spec: v1.MiddlewareOperatorSpec{Deployment: &runtime.RawExtension{Raw: []byte(`{"spec":{"replicas":3,"template":{"spec":{"containers":[{"name":"op","image":"op:v2"}]}}}}`)}}}
	refs := []metav1.OwnerReference{*metav1.NewControllerRef(mo, v1.GroupVersion.WithKind("MiddlewareOperator"))}
	for _, tc := range []struct {
		name  string
		refs  []metav1.OwnerReference
		owned bool
	}{
		{"uncontrolled", nil, false},
		{"other UID", []metav1.OwnerReference{{Controller: new(true), Kind: "MiddlewareOperator", APIVersion: v1.GroupVersion.String(), Name: mo.Name, UID: "other"}}, false},
		{"other kind", []metav1.OwnerReference{*metav1.NewControllerRef(mo, v1.GroupVersion.WithKind("Middleware"))}, false},
		{"ours", refs, true},
	} {
		for _, action := range []consts.HandleAction{consts.HandleActionPublish, consts.HandleActionUpdate} {
			t.Run(fmt.Sprint(tc.name, "/", action), func(t *testing.T) {
				live := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: mo.Name, Namespace: mo.Namespace, UID: "live", OwnerReferences: tc.refs}, Spec: appsv1.DeploymentSpec{Replicas: new(int32(9)), Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "op", Image: "op:v1"}, {Name: "injected", Image: "proxy:v1"}}}}}}
				cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live, mo).Build()
				err := buildDeployment(ctx, cli, action, mo.DeepCopy())
				if (err == nil) != tc.owned {
					t.Errorf("unexpected publish result for owned=%t: %v", tc.owned, err)
				}
				var got appsv1.Deployment
				if err := cli.Get(ctx, client.ObjectKeyFromObject(live), &got); err != nil {
					t.Fatal(err)
				}
				if got.UID != live.UID || len(got.Spec.Template.Spec.Containers) != 2 || got.Spec.Template.Spec.Containers[1].Name != "injected" {
					t.Fatal("replaced object or lost injected sidecar")
				}
				wantReplicas, wantImage := int32(9), "op:v1"
				if tc.owned {
					wantReplicas, wantImage = 3, "op:v2"
				}
				if *got.Spec.Replicas != wantReplicas || got.Spec.Template.Spec.Containers[0].Image != wantImage {
					t.Fatalf("unexpected deployment: %#v", got.Spec)
				}
			})
		}
	}
}

// A failed publish, a retry after a same-name replacement and teardown
// must never acquire an unrelated account, role or binding.
func TestOperatorDoesNotManageForeignPermissions(t *testing.T) {
	scheme := newOperatorTestScheme(t)
	for _, scope := range []v1.PermissionScope{v1.PermissionScopeCluster, v1.PermissionScopeNamespace} {
		t.Run(string(scope), func(t *testing.T) {
			ctx := ctxkeys.WithScheme(t.Context(), scheme)
			mo := &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "operator", Namespace: "ns", UID: "owner"}, Spec: v1.MiddlewareOperatorSpec{PermissionScope: scope, Permissions: []v1.Permission{{ServiceAccountName: "account"}}}}
			meta := metav1.ObjectMeta{Name: "account", Namespace: "ns", UID: "existing"}
			account := &corev1.ServiceAccount{ObjectMeta: meta}
			var role client.Object = &rbacv1.Role{ObjectMeta: meta}
			if scope == v1.PermissionScopeCluster {
				meta.Namespace = ""
				role = &rbacv1.ClusterRole{ObjectMeta: meta}
			}
			for _, foreign := range []client.Object{account, role} {
				cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(foreign).
					WithInterceptorFuncs(interceptor.Funcs{
						Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
							obj.SetUID(uuid.NewUUID())
							return c.Create(ctx, obj, opts...)
						},
					}).Build()
				key := client.ObjectKeyFromObject(foreign)
				if err := cli.Get(ctx, key, foreign); err != nil {
					t.Fatal(err)
				}
				rv := foreign.GetResourceVersion()
				for _, act := range []consts.HandleAction{consts.HandleActionPublish, consts.HandleActionUpdate, consts.HandleActionDelete} {
					if act == consts.HandleActionDelete {
						plan, err := prepareRBACCleanup(ctx, cli, mo, nil)
						if err != nil || !plan.preserved {
							t.Fatalf("expected preserved %T, got %v", foreign, err)
						}
						if err := plan.remove(ctx, cli); err != nil {
							t.Fatal(err)
						}
					} else if err := handleRBAC(ctx, cli, act, mo); err == nil {
						t.Fatalf("%s accepted foreign %T", act, foreign)
					}
					if err := cli.Get(ctx, key, foreign); err != nil || foreign.GetUID() != "existing" || foreign.GetResourceVersion() != rv {
						t.Fatalf("%s changed foreign %T: %v", act, foreign, err)
					}
				}
			}
		})
	}
}
func TestLegacyClusterRolesFollowOwnedDeploymentDuringPackageSwitch(t *testing.T) {
	m := &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "operator", Namespace: "apps", UID: "owner", Labels: map[string]string{v1.LabelPackageName: "target", v1.LabelPackageVersion: "2.0.0", v1.LabelComponent: "db"}}}
	m.Spec.Baseline = "ha"
	m.Status.ObservedGeneration = 1
	ref := *metav1.NewControllerRef(m, v1.GroupVersion.WithKind("MiddlewareOperator"))
	old := metav1.ObjectMeta{Name: "worker", Labels: map[string]string{v1.LabelPackageName: "source", v1.LabelPackageVersion: "1.0.0", v1.LabelComponent: "db"}}
	const receipt = `{"id":"switch","sourceVersion":"1.0.0","target":{"package":"target","version":"2.0.0","baseline":"ha"}}`
	for _, tc := range []string{
		"matching", "other owner", "other package", "other version", "other binding", "missing deployment", "unowned account", "unpublished",
		"pending", "pending wrong source", "pending wrong target", "pending wrong baseline", "pending wrong account",
		"pending missing package", "pending wrong component", "pending wrong package version", "pending foreign subject",
		"pending foreign owner", "pending unpublished", "pending invalid receipt",
	} {
		t.Run(tc, func(t *testing.T) {
			owner := m.DeepCopy()
			sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "apps", OwnerReferences: []metav1.OwnerReference{ref}}}
			dep := &appsv1.Deployment{ObjectMeta: *old.DeepCopy()}
			dep.Name, dep.Namespace, dep.OwnerReferences = owner.Name, owner.Namespace, []metav1.OwnerReference{ref}
			dep.Spec.Template.Spec.ServiceAccountName = sa.Name
			role := &rbacv1.ClusterRole{ObjectMeta: *old.DeepCopy()}
			binding := &rbacv1.ClusterRoleBinding{ObjectMeta: *old.DeepCopy(), Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: "apps", Name: "worker"}}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name}}
			source := &v1.MiddlewarePackage{ObjectMeta: metav1.ObjectMeta{Name: "source"}, Spec: v1.MiddlewarePackageSpec{Name: "db", Version: "1.0.0"}}
			if strings.HasPrefix(tc, "pending") {
				owner.Annotations = map[string]string{v1.AnnotationPendingUpgrade: receipt}
				dep.Labels = m.DeepCopy().Labels
			}
			switch tc {
			case "pending wrong source":
				owner.Annotations[v1.AnnotationPendingUpgrade] = strings.Replace(receipt, "1.0.0", "0.9.0", 1)
			case "pending wrong target":
				owner.Labels[v1.LabelPackageName] = "another"
			case "pending wrong baseline":
				owner.Spec.Baseline = "standard"
			case "pending wrong account":
				dep.Spec.Template.Spec.ServiceAccountName = "another"
			case "pending missing package":
				source.Name = "another"
			case "pending wrong component":
				source.Spec.Name = "another"
			case "pending wrong package version":
				source.Spec.Version = "0.9.0"
			case "pending invalid receipt":
				owner.Annotations[v1.AnnotationPendingUpgrade] = "{"
			case "other owner", "pending foreign owner":
				dep.OwnerReferences[0].UID = "another"
			case "other package":
				dep.Labels[v1.LabelPackageName] = "third"
			case "other version":
				dep.Labels[v1.LabelPackageVersion] = "0.9.0"
			case "other binding", "pending foreign subject":
				binding.Subjects[0].Namespace = "external"
			case "missing deployment":
				dep.Name = "another"
			case "unowned account":
				sa.OwnerReferences = nil
			case "unpublished", "pending unpublished":
				owner.Status.ObservedGeneration = 0
			}
			reader := fake.NewClientBuilder().WithScheme(newOperatorTestScheme(t)).WithObjects(sa, dep, binding, role, source).Build()
			for _, obj := range []client.Object{role, binding} {
				if got, err := classifyRBAC(t.Context(), reader, owner, obj); err != nil || (got == rbacOwned) != (tc == "matching" || tc == "pending") {
					t.Fatalf("%T ownership=%v err=%v", obj, got, err)
				}
			}
		})
	}
}
