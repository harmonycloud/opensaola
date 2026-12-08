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

package packages

import (
	"archive/tar"
	"bytes"
	"errors"
	"strings"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func buildPackageTar(t *testing.T, root string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for path, content := range files {
		raw := []byte(content)
		if err := tw.WriteHeader(&tar.Header{
			Name:     root + "/" + path,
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
	return buf.Bytes()
}

func TestCompressDeCompressRoundTripAndErrors(t *testing.T) {
	t.Parallel()
	payload := buildPackageTar(t, "redis-pkg", map[string]string{
		"metadata.yaml": "name: redis\nversion: 7.2.7\n",
	})
	compressed, n, err := Compress(payload)
	if err != nil {
		t.Fatalf("Compress() error = %v", err)
	}
	if n != len(payload) || len(compressed) == 0 {
		t.Fatalf("unexpected Compress result: n=%d len=%d", n, len(compressed))
	}
	decompressed, err := DeCompress(compressed)
	if err != nil {
		t.Fatalf("DeCompress() error = %v", err)
	}
	if !bytes.Equal(decompressed, payload) {
		t.Fatal("decompressed payload differs from original")
	}

	if _, err := DeCompress([]byte("not-valid-zstd-stream")); err == nil {
		t.Fatal("expected DeCompress error for invalid zstd bytes")
	}

	oversized := bytes.Repeat([]byte{0}, maxDecompressedPackageBytes+1024)
	compressedOversized, _, err := Compress(oversized)
	if err != nil {
		t.Fatalf("Compress(oversized) error = %v", err)
	}
	if _, err := DeCompress(compressedOversized); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected size limit error for oversized zstd payload, got %v", err)
	}
}

func TestPackageGetMetadataAndInstallStatus(t *testing.T) {
	prevNS := DataNamespace
	SetDataNamespace("opensaola-data")
	SetAPIReader(nil)
	t.Cleanup(func() {
		SetDataNamespace(prevNS)
		SetAPIReader(nil)
	})

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	tarBytes := buildPackageTar(t, "redis-1.0.0", map[string]string{
		"metadata.yaml": "name: redis\nversion: 1.0.0\n",
	})
	compressed, _, err := Compress(tarBytes)
	if err != nil {
		t.Fatal(err)
	}

	const pkgName = "pkg-get-test"
	const badPkgName = "pkg-bad-test"
	t.Cleanup(func() {
		InvalidatePackageCache(pkgName)
		InvalidatePackageCache(badPkgName)
	})

	validSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            pkgName,
			Namespace:       "opensaola-data",
			ResourceVersion: "1",
			Labels: map[string]string{
				v1.LabelProject:   consts.ProjectOpenSaola,
				v1.LabelComponent: "redis",
				v1.LabelEnabled:   "true",
			},
		},
		Data: map[string][]byte{Release: compressed},
	}
	badSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            badPkgName,
			Namespace:       "opensaola-data",
			ResourceVersion: "1",
			Annotations:     map[string]string{v1.AnnotationInstallError: "corrupt archive"},
		},
		Data: map[string][]byte{Release: []byte("corrupt")},
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(validSecret, badSecret).Build()

	meta, err := GetMetadata(t.Context(), cli, pkgName)
	if err != nil || meta.Name != "redis" || meta.Version != "1.0.0" {
		t.Fatalf("GetMetadata() = %#v, err=%v", meta, err)
	}

	// Second call hits cache even if APIReader returns a Secret with Data stripped (same RV).
	strippedSecret := validSecret.DeepCopy()
	strippedSecret.Data = nil
	SetAPIReader(fake.NewClientBuilder().WithScheme(scheme).WithObjects(strippedSecret).Build())
	cachedPkg, err := Get(t.Context(), cli, pkgName)
	if err != nil || !cachedPkg.Enabled || cachedPkg.Metadata.Name != "redis" {
		t.Fatalf("cached Get() = %#v, err=%v", cachedPkg, err)
	}

	SetAPIReader(nil)
	if _, err := Get(t.Context(), cli, badPkgName); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("expected ErrInvalidArchive, got %v", err)
	}

	enabled, installErr, err := GetInstallStatus(t.Context(), cli, validSecret.Name)
	if err != nil || !enabled || installErr != "" {
		t.Fatalf("GetInstallStatus(valid) = (%t, %q, %v)", enabled, installErr, err)
	}
	enabled, installErr, err = GetInstallStatus(t.Context(), cli, badSecret.Name)
	if err != nil || enabled || installErr != "corrupt archive" {
		t.Fatalf("GetInstallStatus(bad) = (%t, %q, %v)", enabled, installErr, err)
	}
	if _, _, err := GetInstallStatus(t.Context(), cli, "missing"); !apierrors.IsNotFound(err) {
		t.Fatalf("expected NotFound, got %v", err)
	}
}
