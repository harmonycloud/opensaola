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

package middlewarepackage

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// ---------------------------------------------------------------------------
// packageReleaseDigest
// ---------------------------------------------------------------------------

func TestPackageReleaseDigest_NilSecret(t *testing.T) {
	t.Parallel()
	// packageReleaseDigest(nil) should return empty string.
	// nil Secret 应该返回空字符串。
	got := packageReleaseDigest(nil)
	if got != "" {
		t.Errorf("expected empty string for nil secret, got %q", got)
	}
}

func TestPackageReleaseDigest_EmptyData(t *testing.T) {
	t.Parallel()
	// Secret with nil Data map should return empty string.
	// Data 为 nil 的 Secret 应返回空字符串。
	secret := &corev1.Secret{}
	got := packageReleaseDigest(secret)
	if got != "" {
		t.Errorf("expected empty string for secret with nil Data, got %q", got)
	}
}

func TestPackageReleaseDigest_MissingReleaseKey(t *testing.T) {
	t.Parallel()
	// Secret with Data that does not contain the Release key should return empty string.
	// Data 中不包含 Release key 时应返回空字符串。
	secret := &corev1.Secret{
		Data: map[string][]byte{
			"other-key": []byte("some-value"),
		},
	}
	got := packageReleaseDigest(secret)
	if got != "" {
		t.Errorf("expected empty string when Release key is missing, got %q", got)
	}
}

func TestPackageReleaseDigest_EmptyReleaseValue(t *testing.T) {
	t.Parallel()
	// Secret with empty byte slice for Release key should return empty string.
	// Release key 对应空 []byte 时应返回空字符串。
	secret := &corev1.Secret{
		Data: map[string][]byte{
			packages.Release: {},
		},
	}
	got := packageReleaseDigest(secret)
	if got != "" {
		t.Errorf("expected empty string for empty Release value, got %q", got)
	}
}

func TestPackageReleaseDigest_ValidData(t *testing.T) {
	t.Parallel()
	// A secret with valid Release data should return a 64-char hex SHA256 digest.
	// 有效 Release 数据应返回 64 字符的十六进制 SHA256 摘要。
	secret := &corev1.Secret{
		Data: map[string][]byte{
			packages.Release: []byte("hello world"),
		},
	}
	got := packageReleaseDigest(secret)
	if len(got) != 64 {
		t.Fatalf("expected 64-char hex string, got %d chars: %q", len(got), got)
	}

	// Verify deterministic: same input produces same output.
	// 验证确定性：相同输入产生相同输出。
	got2 := packageReleaseDigest(secret)
	if got != got2 {
		t.Errorf("digest is not deterministic: %q != %q", got, got2)
	}
}

func TestPackageReleaseDigest_DifferentData(t *testing.T) {
	t.Parallel()
	// Different Release data must produce different digests.
	// 不同 Release 数据必须产生不同摘要。
	s1 := &corev1.Secret{
		Data: map[string][]byte{packages.Release: []byte("data-a")},
	}
	s2 := &corev1.Secret{
		Data: map[string][]byte{packages.Release: []byte("data-b")},
	}
	d1 := packageReleaseDigest(s1)
	d2 := packageReleaseDigest(s2)
	if d1 == d2 {
		t.Errorf("different inputs produced the same digest: %q", d1)
	}
}

// ---------------------------------------------------------------------------
// truncateBytes
// ---------------------------------------------------------------------------

func TestTruncateBytes_Short(t *testing.T) {
	t.Parallel()
	// String shorter than max should be returned as-is.
	// 短于 max 的字符串应原样返回。
	got := truncateBytes("short", 100)
	if got != "short" {
		t.Errorf("expected %q, got %q", "short", got)
	}
}

func TestTruncateBytes_ExactLength(t *testing.T) {
	t.Parallel()
	// String exactly at max length should be returned as-is.
	// 长度恰好等于 max 的字符串应原样返回。
	got := truncateBytes("abcde", 5)
	if got != "abcde" {
		t.Errorf("expected %q, got %q", "abcde", got)
	}
}

func TestTruncateBytes_Long(t *testing.T) {
	t.Parallel()
	// String longer than max should be truncated to max bytes.
	// 超过 max 的字符串应被截断。
	got := truncateBytes("hello world", 5)
	if got != "hello" {
		t.Errorf("expected %q, got %q", "hello", got)
	}
}

func TestTruncateBytes_ZeroMax(t *testing.T) {
	t.Parallel()
	// max <= 0 should return the original string (no truncation).
	// max <= 0 时应返回原始字符串。
	got := truncateBytes("anything", 0)
	if got != "anything" {
		t.Errorf("expected %q, got %q", "anything", got)
	}
}

func TestTruncateBytes_NegativeMax(t *testing.T) {
	t.Parallel()
	// Negative max should return the original string.
	// 负数 max 应返回原始字符串。
	got := truncateBytes("anything", -1)
	if got != "anything" {
		t.Errorf("expected %q, got %q", "anything", got)
	}
}

func TestTruncateBytes_EmptyString(t *testing.T) {
	t.Parallel()
	// Empty string should always return empty.
	// 空字符串始终返回空。
	got := truncateBytes("", 10)
	if got != "" {
		t.Errorf("expected empty string, got %q", got)
	}
}

// ---------------------------------------------------------------------------
// isTerminalInstallError
// ---------------------------------------------------------------------------

func TestIsTerminalInstallError_Nil(t *testing.T) {
	t.Parallel()
	// nil error should return false.
	// nil 错误应返回 false。
	if isTerminalInstallError(nil) {
		t.Error("expected false for nil error")
	}
}

func TestIsTerminalInstallError_InvalidRequest(t *testing.T) {
	t.Parallel()
	// K8s Invalid error should be terminal.
	// K8s Invalid 错误应被识别为终端错误。
	err := apiErrors.NewInvalid(
		schema.GroupKind{Group: "middleware.cn", Kind: "MiddlewareBaseline"},
		"test-baseline",
		nil,
	)
	if !isTerminalInstallError(err) {
		t.Error("expected true for apiErrors.IsInvalid error")
	}
}

func TestIsTerminalInstallError_BadRequest(t *testing.T) {
	t.Parallel()
	// K8s BadRequest error should be terminal.
	// K8s BadRequest 错误应被识别为终端错误。
	err := apiErrors.NewBadRequest("invalid spec")
	if !isTerminalInstallError(err) {
		t.Error("expected true for apiErrors.IsBadRequest error")
	}
}

func TestIsTerminalInstallError_TransientError(t *testing.T) {
	t.Parallel()
	// Generic transient errors should not be terminal.
	// 一般性瞬态错误不应被视为终端错误。
	err := fmt.Errorf("network timeout")
	if isTerminalInstallError(err) {
		t.Error("expected false for transient error")
	}
}

func TestNormalizedPackageLabels(t *testing.T) {
	t.Parallel()
	source := map[string]string{
		v1.LabelProject:        consts.ProjectZeusOperator,
		v1.LabelComponent:      "ZooKeeper",
		v1.LabelPackageVersion: "1.0.0",
	}

	got := normalizedPackageLabels(source)
	if got[v1.LabelProject] != consts.ProjectOpenSaola {
		t.Fatalf("expected project label to be normalized to %q, got %q", consts.ProjectOpenSaola, got[v1.LabelProject])
	}
	if got[v1.LabelComponent] != "ZooKeeper" {
		t.Fatalf("expected component label to be preserved, got %q", got[v1.LabelComponent])
	}
	source[v1.LabelComponent] = "changed"
	if got[v1.LabelComponent] != "ZooKeeper" {
		t.Fatal("expected normalized labels to be copied, not aliased")
	}
}

func TestIsTerminalInstallError_YAMLConversionError(t *testing.T) {
	t.Parallel()
	// Error containing "error converting YAML to JSON" should be terminal.
	// 包含 "error converting YAML to JSON" 的错误应为终端错误。
	err := fmt.Errorf("error converting YAML to JSON: some details")
	if !isTerminalInstallError(err) {
		t.Error("expected true for YAML conversion error")
	}
}

func TestIsTerminalInstallError_YAMLParseError(t *testing.T) {
	t.Parallel()
	// Error containing "yaml:" should be terminal.
	// 包含 "yaml:" 的错误应为终端错误。
	err := fmt.Errorf("yaml: line 5: mapping values are not allowed")
	if !isTerminalInstallError(err) {
		t.Error("expected true for yaml parse error")
	}
}

func TestIsTerminalInstallError_InvalidMapKey(t *testing.T) {
	t.Parallel()
	// Error containing "invalid map key" should be terminal.
	// 包含 "invalid map key" 的错误应为终端错误。
	err := fmt.Errorf("invalid map key: found non-string key")
	if !isTerminalInstallError(err) {
		t.Error("expected true for invalid map key error")
	}
}

func TestIsTerminalInstallError_NotFoundIsNotTerminal(t *testing.T) {
	t.Parallel()
	// K8s NotFound error should NOT be terminal (it's transient / retryable).
	// K8s NotFound 错误不应被识别为终端错误。
	err := apiErrors.NewNotFound(
		schema.GroupResource{Group: "middleware.cn", Resource: "middlewarebaselines"},
		"test-baseline",
	)
	if isTerminalInstallError(err) {
		t.Error("expected false for NotFound error")
	}
}

func TestIsTerminalInstallError_ConflictIsNotTerminal(t *testing.T) {
	t.Parallel()
	// K8s Conflict error should NOT be terminal.
	// K8s Conflict 错误不应被识别为终端错误。
	err := apiErrors.NewConflict(
		schema.GroupResource{Group: "middleware.cn", Resource: "middlewarebaselines"},
		"test-baseline",
		fmt.Errorf("object has been modified"),
	)
	if isTerminalInstallError(err) {
		t.Error("expected false for Conflict error")
	}
}

func newMiddlewarePackageTestClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	if err := v1.AddToScheme(s); err != nil {
		t.Fatalf("add middleware scheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
}

func buildPackageRelease(t *testing.T, root string, files map[string]string) []byte {
	t.Helper()
	buf := &bytes.Buffer{}
	tw := tar.NewWriter(buf)
	for name, data := range files {
		path := root + "/" + name
		if err := tw.WriteHeader(&tar.Header{
			Name: path,
			Size: int64(len(data)),
			Mode: 0o644,
		}); err != nil {
			t.Fatalf("write tar header %s: %v", path, err)
		}
		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatalf("write tar data %s: %v", path, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar writer: %v", err)
	}
	compressed, _, err := packages.Compress(buf.Bytes())
	if err != nil {
		t.Fatalf("compress package: %v", err)
	}
	return compressed
}

func TestHandleSecretDelete_MissingPackageNoops(t *testing.T) {
	t.Parallel()
	cli := newMiddlewarePackageTestClient(t)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "pkg-missing", Namespace: "middleware-operator"}}

	if err := HandleSecret(context.Background(), cli, secret, consts.HandleActionDelete); err != nil {
		t.Fatalf("expected missing MiddlewarePackage delete to be ignored, got %v", err)
	}
}

func TestHandleSecretDelete_DeletesExistingPackage(t *testing.T) {
	t.Parallel()
	mp := &v1.MiddlewarePackage{ObjectMeta: metav1.ObjectMeta{Name: "pkg-existing"}}
	cli := newMiddlewarePackageTestClient(t, mp)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: mp.Name, Namespace: "middleware-operator"}}

	if err := HandleSecret(context.Background(), cli, secret, consts.HandleActionDelete); err != nil {
		t.Fatalf("unexpected delete error: %v", err)
	}

	got := &v1.MiddlewarePackage{}
	err := cli.Get(context.Background(), client.ObjectKey{Name: mp.Name}, got)
	if !apiErrors.IsNotFound(err) {
		t.Fatalf("expected MiddlewarePackage to be deleted, got err=%v object=%#v", err, got)
	}
}

func TestHandleSecretUninstall_BlocksWhenPackageIsUsed(t *testing.T) {
	const (
		secretName = "redis-v1"
		namespace  = "middleware-operator"
	)
	oldNamespace := packages.DataNamespace
	packages.SetDataNamespace(namespace)
	t.Cleanup(func() {
		packages.SetDataNamespace(oldNamespace)
		packages.InvalidatePackageCache(secretName)
	})

	release := buildPackageRelease(t, "redis-1.0.0", map[string]string{
		"metadata.yaml": "name: redis\nversion: \"1.0.0\"\n",
	})
	now := metav1.Now()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:              secretName,
			Namespace:         namespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{v1.FinalizerPackageSecret},
			Labels: map[string]string{
				v1.LabelProject: consts.ProjectOpenSaola,
			},
		},
		Data: map[string][]byte{
			packages.Release: release,
		},
	}
	middleware := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-redis",
			Namespace: "app",
			Labels: map[string]string{
				v1.LabelPackageName: secretName,
			},
		},
		Spec: v1.MiddlewareSpec{Baseline: "redis-cluster"},
	}
	cli := newMiddlewarePackageTestClient(t, secret, middleware)

	if err := HandleSecret(context.Background(), cli, secret, consts.HandleActionPublish); err == nil {
		t.Fatalf("expected usage error, got nil")
	}

	got := &corev1.Secret{}
	if err := cli.Get(context.Background(), client.ObjectKey{Name: secretName, Namespace: namespace}, got); err != nil {
		t.Fatalf("get Secret after blocked uninstall: %v", err)
	}
	if !controllerutil.ContainsFinalizer(got, v1.FinalizerPackageSecret) {
		t.Fatalf("expected package finalizer to remain while package is in use")
	}
	if !strings.Contains(got.Annotations[v1.AnnotationUninstallError], "app/my-redis") {
		t.Fatalf("expected uninstallError to mention usage, got %q", got.Annotations[v1.AnnotationUninstallError])
	}
}

func TestHandleSecretUninstall_DeletesSecretAfterCleanup(t *testing.T) {
	const (
		secretName = "redis-v1-delete"
		namespace  = "middleware-operator"
	)
	oldNamespace := packages.DataNamespace
	packages.SetDataNamespace(namespace)
	t.Cleanup(func() {
		packages.SetDataNamespace(oldNamespace)
		packages.InvalidatePackageCache(secretName)
	})

	release := buildPackageRelease(t, "redis-1.0.0", map[string]string{
		"metadata.yaml": "name: redis\nversion: \"1.0.0\"\n",
	})
	now := metav1.Now()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:              secretName,
			Namespace:         namespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{v1.FinalizerPackageSecret},
			Labels: map[string]string{
				v1.LabelProject: consts.ProjectOpenSaola,
			},
		},
		Data: map[string][]byte{
			packages.Release: release,
		},
	}
	mp := &v1.MiddlewarePackage{ObjectMeta: metav1.ObjectMeta{Name: secretName}}
	cli := newMiddlewarePackageTestClient(t, secret, mp)

	if err := HandleSecret(context.Background(), cli, secret, consts.HandleActionPublish); err != nil {
		t.Fatalf("expected nil error, got: %v", err)
	}

	gotSecret := &corev1.Secret{}
	err := cli.Get(context.Background(), client.ObjectKey{Name: secretName, Namespace: namespace}, gotSecret)
	if err != nil && !apiErrors.IsNotFound(err) {
		t.Fatalf("get Secret after finalizer cleanup: %v", err)
	}
	if err == nil {
		if controllerutil.ContainsFinalizer(gotSecret, v1.FinalizerPackageSecret) {
			t.Fatalf("expected package finalizer to be removed, got %#v", gotSecret.Finalizers)
		}
		if gotSecret.Labels[v1.LabelEnabled] != "false" {
			t.Fatalf("expected Secret enabled=false, got %q", gotSecret.Labels[v1.LabelEnabled])
		}
	}

	gotMP := &v1.MiddlewarePackage{}
	err = cli.Get(context.Background(), client.ObjectKey{Name: secretName}, gotMP)
	if !apiErrors.IsNotFound(err) {
		t.Fatalf("expected MiddlewarePackage to be deleted, got err=%v object=%#v", err, gotMP)
	}
}

func TestHandleResourceDelete_IgnoresMissingPublishedResources(t *testing.T) {
	// This fixture changes the process-wide package data namespace.
	const (
		secretName = "pkg-delete-missing"
		namespace  = "middleware-operator"
	)
	oldNamespace := packages.DataNamespace
	packages.SetDataNamespace(namespace)
	t.Cleanup(func() {
		packages.SetDataNamespace(oldNamespace)
		packages.InvalidatePackageCache(secretName)
	})

	release := buildPackageRelease(t, "testpkg-1.0.0", map[string]string{
		"metadata.yaml": "name: testpkg\nversion: \"1.0.0\"\n",
		"baselines/standard.yaml": `apiVersion: middleware.cn/v1
kind: MiddlewareBaseline
metadata:
  name: test-standard
spec: {}
`,
		"baselines/operator.yaml": `apiVersion: middleware.cn/v1
kind: MiddlewareOperatorBaseline
metadata:
  name: test-operator
spec: {}
`,
		"actions/restart.yaml": `apiVersion: middleware.cn/v1
kind: MiddlewareActionBaseline
metadata:
  name: test-restart
spec:
  baselineType: NormalAction
  actionType: restart
  steps: []
`,
		"configurations/config.yaml": `apiVersion: middleware.cn/v1
kind: MiddlewareConfiguration
metadata:
  name: test-config
spec:
  template: |
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: test
`,
	})
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: namespace,
			Labels: map[string]string{
				v1.LabelProject:        consts.ProjectOpenSaola,
				v1.LabelComponent:      "testpkg",
				v1.LabelPackageVersion: "1.0.0",
				v1.LabelPackageName:    secretName,
				v1.LabelEnabled:        "true",
			},
		},
		Data: map[string][]byte{
			packages.Release: release,
		},
	}
	mp := &v1.MiddlewarePackage{ObjectMeta: metav1.ObjectMeta{Name: secretName}}
	cli := newMiddlewarePackageTestClient(t, secret, mp)

	if err := HandleResource(context.Background(), cli, consts.HandleActionDelete, secretName); err != nil {
		t.Fatalf("expected missing published resources to be ignored during delete, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// NOTE: Check, HandleSecret, and HandleResource require a real or fake
// controller-runtime client and are tightly coupled to K8s API calls.
// They need integration tests (envtest) rather than pure unit tests.
//
// 注意：Check、HandleSecret、HandleResource 需要真实或 fake 的
// controller-runtime client，与 K8s API 调用紧耦合，
// 适合用集成测试（envtest）而非纯单元测试。
// ---------------------------------------------------------------------------

func TestDeletePackageResourceOwnership(t *testing.T) {
	pkg := &v1.MiddlewarePackage{
		ObjectMeta: metav1.ObjectMeta{Name: "audit-v1", UID: "package-a"},
		Spec:       v1.MiddlewarePackageSpec{Version: "v1"},
	}
	tests := []struct {
		name                string
		change              func(*v1.MiddlewareConfiguration)
		wantError, wantGone bool
	}{
		{name: "current owner", wantGone: true},
		{name: "already moved to B", change: func(m *v1.MiddlewareConfiguration) {
			m.OwnerReferences[0].Name, m.OwnerReferences[0].UID = "audit-v2", "package-b"
			m.Labels[v1.LabelPackageName], m.Labels[v1.LabelPackageVersion] = "audit-v2", "v2"
		}},
		{name: "previous UID of same package name", change: func(m *v1.MiddlewareConfiguration) { m.OwnerReferences[0].UID = "old-package" }, wantError: true},
		{name: "missing controller", change: func(m *v1.MiddlewareConfiguration) { m.OwnerReferences = nil }, wantError: true},
		{name: "non-controller owner", change: func(m *v1.MiddlewareConfiguration) { m.OwnerReferences[0].Controller = new(false) }, wantError: true},
		{name: "another owner kind", change: func(m *v1.MiddlewareConfiguration) { m.OwnerReferences[0].Kind = "Middleware" }, wantError: true},
		{name: "another API group", change: func(m *v1.MiddlewareConfiguration) { m.OwnerReferences[0].APIVersion = "example.org/v1" }, wantError: true},
		{name: "missing owner UID", change: func(m *v1.MiddlewareConfiguration) { m.OwnerReferences[0].UID = "" }, wantError: true},
		{name: "missing package name", change: func(m *v1.MiddlewareConfiguration) { delete(m.Labels, v1.LabelPackageName) }, wantError: true},
		{name: "missing package version", change: func(m *v1.MiddlewareConfiguration) { delete(m.Labels, v1.LabelPackageVersion) }, wantError: true},
		{name: "mismatched package name", change: func(m *v1.MiddlewareConfiguration) { m.Labels[v1.LabelPackageName] = "audit-v2" }, wantError: true},
		{name: "mismatched package version", change: func(m *v1.MiddlewareConfiguration) { m.Labels[v1.LabelPackageVersion] = "v2" }, wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			object := &v1.MiddlewareConfiguration{ObjectMeta: metav1.ObjectMeta{
				Name: "shared", UID: "definition",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pkg, v1.GroupVersion.WithKind("MiddlewarePackage"))},
				Labels:          map[string]string{v1.LabelPackageName: pkg.Name, v1.LabelPackageVersion: pkg.Spec.Version},
			}}
			if tt.change != nil {
				tt.change(object)
			}
			cli := newMiddlewarePackageTestClient(t, object)
			err := deletePackageResource(t.Context(), cli, pkg, object.Name, &v1.MiddlewareConfiguration{})
			if (err != nil) != tt.wantError {
				t.Fatalf("delete returned %v, want error=%v", err, tt.wantError)
			}
			err = cli.Get(t.Context(), client.ObjectKeyFromObject(object), &v1.MiddlewareConfiguration{})
			if (err != nil && !apiErrors.IsNotFound(err)) || apiErrors.IsNotFound(err) != tt.wantGone {
				t.Fatalf("GET returned %v, want gone=%v", err, tt.wantGone)
			}
		})
	}
}

func TestAbsentSecretEventPreservesReplacementOrUsedPackage(t *testing.T) {
	for _, test := range []struct {
		name    string
		object  client.Object
		blocked bool
	}{
		{name: "replacement archive", object: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "active", Namespace: packages.DataNamespace}}},
		{name: "MID still uses package", object: &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default", Labels: map[string]string{v1.LabelPackageName: "active"}}}, blocked: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			mp := &v1.MiddlewarePackage{ObjectMeta: metav1.ObjectMeta{Name: "active", UID: "active-uid"}}
			cli := newMiddlewarePackageTestClient(t, mp, test.object)
			event := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: mp.Name, Namespace: packages.DataNamespace}}
			err := HandleSecret(t.Context(), cli, event, consts.HandleActionDelete)
			if (err != nil) != test.blocked {
				t.Fatalf("got %v, want blocked=%v", err, test.blocked)
			}
			if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mp), mp); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHandleSecretInvalidatesPackageCacheOnCleanup(t *testing.T) {
	prevNS := packages.DataNamespace
	packages.SetDataNamespace("opensaola-data")
	packages.SetAPIReader(nil)
	t.Cleanup(func() {
		packages.SetDataNamespace(prevNS)
		packages.SetAPIReader(nil)
	})

	buildArchive := func(pkgName string) []byte {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		raw := []byte("name: redis\nversion: 1.0.0\n")
		if err := tw.WriteHeader(&tar.Header{Name: pkgName + "/metadata.yaml", Size: int64(len(raw)), Typeflag: tar.TypeReg, Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(raw); err != nil {
			t.Fatal(err)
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

	seedAndVerifyCached := func(t *testing.T, cli client.Client, strippedSecret *corev1.Secret) {
		t.Helper()
		pkgName := strippedSecret.Name
		t.Cleanup(func() { packages.InvalidatePackageCache(pkgName) })
		meta, err := packages.GetMetadata(t.Context(), cli, pkgName)
		if err != nil || meta.Name != "redis" {
			t.Fatalf("seed GetMetadata() = %#v, err=%v", meta, err)
		}
		strippedCli := newMiddlewarePackageTestClient(t, strippedSecret)
		if cached, err := packages.Get(t.Context(), strippedCli, pkgName); err != nil || cached.Metadata.Name != "redis" {
			t.Fatalf("expected package %s cached before cleanup, err=%v", pkgName, err)
		}
	}

	assertEvicted := func(t *testing.T, strippedSecret *corev1.Secret) {
		t.Helper()
		// With Data=nil and matching RV, packages.Get returns cached Metadata ("redis")
		// only if packageCache still holds the entry; a cache miss yields empty metadata.
		strippedCli := newMiddlewarePackageTestClient(t, strippedSecret)
		got, err := packages.Get(t.Context(), strippedCli, strippedSecret.Name)
		if err == nil && got != nil && got.Metadata != nil && got.Metadata.Name == "redis" {
			t.Fatalf("expected package %s cache entry to be evicted", strippedSecret.Name)
		}
	}

	t.Run("HandleActionDelete invalidates package cache", func(t *testing.T) {
		const pkgName = "pkg-cache-delete"
		mp := &v1.MiddlewarePackage{ObjectMeta: metav1.ObjectMeta{Name: pkgName, UID: "uid-del"}}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: pkgName, Namespace: packages.DataNamespace, ResourceVersion: "1"},
			Data:       map[string][]byte{packages.Release: buildArchive(pkgName)},
		}
		stripped := secret.DeepCopy()
		stripped.Data = nil
		seedAndVerifyCached(t, newMiddlewarePackageTestClient(t, mp, secret), stripped)

		cliDeleted := newMiddlewarePackageTestClient(t, mp)
		if err := HandleSecret(t.Context(), cliDeleted, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: pkgName, Namespace: packages.DataNamespace}}, consts.HandleActionDelete); err != nil {
			t.Fatalf("HandleSecret(Delete) error = %v", err)
		}
		if err := cliDeleted.Get(t.Context(), client.ObjectKeyFromObject(mp), &v1.MiddlewarePackage{}); !apiErrors.IsNotFound(err) {
			t.Fatalf("expected MiddlewarePackage deleted, got err=%v", err)
		}
		assertEvicted(t, stripped)
	})

	t.Run("finalizePackageSecret invalidates package cache", func(t *testing.T) {
		const pkgName = "pkg-cache-finalize"
		now := metav1.Now()
		mp := &v1.MiddlewarePackage{ObjectMeta: metav1.ObjectMeta{Name: pkgName, UID: "uid-fin"}}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:              pkgName,
				Namespace:         packages.DataNamespace,
				ResourceVersion:   "1",
				Finalizers:        []string{v1.FinalizerPackageSecret},
				DeletionTimestamp: &now,
			},
			Data: map[string][]byte{packages.Release: buildArchive(pkgName)},
		}
		stripped := secret.DeepCopy()
		stripped.Data = nil
		cli := newMiddlewarePackageTestClient(t, mp, secret)
		seedAndVerifyCached(t, cli, stripped)

		if err := HandleSecret(t.Context(), cli, secret.DeepCopy(), consts.HandleActionUpdate); err != nil {
			t.Fatalf("HandleSecret(finalize) error = %v", err)
		}
		if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mp), &v1.MiddlewarePackage{}); !apiErrors.IsNotFound(err) {
			t.Fatalf("expected MiddlewarePackage finalized & deleted, got err=%v", err)
		}
		assertEvicted(t, stripped)
	})

	t.Run("uninstall invalidates package cache", func(t *testing.T) {
		const pkgName = "pkg-cache-uninstall"
		mp := &v1.MiddlewarePackage{ObjectMeta: metav1.ObjectMeta{Name: pkgName, UID: "uid-uninst"}}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:            pkgName,
				Namespace:       packages.DataNamespace,
				ResourceVersion: "1",
				Labels:          map[string]string{v1.LabelEnabled: "true"},
				Annotations:     map[string]string{v1.LabelUnInstall: "true"},
			},
			Data: map[string][]byte{packages.Release: buildArchive(pkgName)},
		}
		stripped := secret.DeepCopy()
		stripped.Data = nil
		cli := newMiddlewarePackageTestClient(t, mp, secret)
		seedAndVerifyCached(t, cli, stripped)

		if err := HandleSecret(t.Context(), cli, secret.DeepCopy(), consts.HandleActionUpdate); err != nil {
			t.Fatalf("HandleSecret(uninstall) error = %v", err)
		}
		var updated corev1.Secret
		if err := cli.Get(t.Context(), client.ObjectKeyFromObject(secret), &updated); err != nil {
			t.Fatalf("get updated secret error = %v", err)
		}
		if updated.Labels[v1.LabelEnabled] != "false" {
			t.Fatalf("expected uninstall to disable secret, labels=%v", updated.Labels)
		}
		assertEvicted(t, stripped)
	})
}

func TestRequestedUninstallReportsUsersInOrder(t *testing.T) {
	const name = "requested-uninstall"
	t.Cleanup(func() { packages.InvalidatePackageCache(name) })
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: packages.DataNamespace,
			Labels:      map[string]string{v1.LabelEnabled: "true"},
			Annotations: map[string]string{v1.LabelUnInstall: "true", "keep": "value"},
			Finalizers:  []string{v1.FinalizerPackageSecret},
		},
		Data: map[string][]byte{packages.Release: buildPackageRelease(t, "redis-1.0", map[string]string{
			"metadata.yaml": "name: redis\nversion: '1.0'\n",
		})},
	}
	labels := map[string]string{v1.LabelPackageName: name}
	mid := &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "prod", Labels: labels}}
	mid.Spec.Baseline, mid.Status.State = "cluster", "Ready"
	op := &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "operator", Namespace: "app", Labels: labels}}
	op.Status.State = "Running"
	cli := newMiddlewarePackageTestClient(t, secret, op, mid)
	if err := HandleSecret(t.Context(), cli, secret, consts.HandleActionUpdate); err != nil {
		t.Fatal(err)
	}
	got := new(corev1.Secret)
	if err := cli.Get(t.Context(), client.ObjectKeyFromObject(secret), got); err != nil {
		t.Fatal(err)
	}
	if _, pending := got.Annotations[v1.LabelUnInstall]; pending {
		t.Fatal("blocked uninstall request was not consumed")
	}
	if got.Labels[v1.LabelEnabled] != "true" || got.Annotations["keep"] != "value" || !controllerutil.ContainsFinalizer(got, v1.FinalizerPackageSecret) {
		t.Fatalf("blocked uninstall changed package state: %+v", got.ObjectMeta)
	}
	const users = "middleware prod/cache(baseline=cluster,state=Ready) middlewareoperator app/operator(state=Running)"
	if msg := got.Annotations[v1.AnnotationUninstallError]; !strings.HasSuffix(msg, users) {
		t.Fatalf("unexpected uninstall error: %q", msg)
	}
}
