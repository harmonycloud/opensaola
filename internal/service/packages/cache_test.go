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

package packages

import (
	"context"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestPackageCache_HitMiss(t *testing.T) {
	key := packageCacheKey(DataNamespace, "test-pkg")
	packageCache.Delete(key)
	t.Cleanup(func() { InvalidatePackageCache("test-pkg") })

	pkg := &Package{
		Name:    "test-pkg",
		Enabled: true,
		Files:   map[string][]byte{"a.yaml": []byte("hello")},
	}
	packageCache.Set(key, &cacheEntry{
		uid:             "uid-1",
		resourceVersion: "rv-100",
		pkg:             pkg,
	})

	ce, ok := packageCache.Get(key)
	if !ok {
		t.Fatal("cache entry not found")
	}
	if ce.uid != "uid-1" || ce.resourceVersion != "rv-100" {
		t.Errorf("entry = (%q, %q), want (uid-1, rv-100)", ce.uid, ce.resourceVersion)
	}
	if ce.pkg.Name != "test-pkg" {
		t.Errorf("pkg.Name = %q, want %q", ce.pkg.Name, "test-pkg")
	}

	InvalidatePackageCache("test-pkg")
	if _, ok := packageCache.Get(key); ok {
		t.Error("cache entry should be deleted after InvalidatePackageCache")
	}
}

func TestPackageGet_MetadataPrecheckUIDAndNamespaceIsolation(t *testing.T) {
	prevNS := DataNamespace
	SetAPIReader(nil)
	t.Cleanup(func() {
		SetDataNamespace(prevNS)
		SetAPIReader(nil)
		InvalidatePackageCacheInNamespace("ns-a", "same-pkg")
		InvalidatePackageCacheInNamespace("ns-b", "same-pkg")
	})

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	tarA := buildPackageTar(t, "redis-1.0.0", map[string]string{"metadata.yaml": "name: redis-a\nversion: 1.0.0\n"})
	compA, _, err := Compress(tarA)
	if err != nil {
		t.Fatal(err)
	}
	tarA2 := buildPackageTar(t, "redis-2.0.0", map[string]string{"metadata.yaml": "name: redis-a2\nversion: 2.0.0\n"})
	compA2, _, err := Compress(tarA2)
	if err != nil {
		t.Fatal(err)
	}
	tarB := buildPackageTar(t, "mysql-1.0.0", map[string]string{"metadata.yaml": "name: mysql-b\nversion: 1.0.0\n"})
	compB, _, err := Compress(tarB)
	if err != nil {
		t.Fatal(err)
	}

	secA := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "same-pkg", Namespace: "ns-a", UID: "uid-a1", ResourceVersion: "10"},
		Data:       map[string][]byte{Release: compA},
	}
	secB := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "same-pkg", Namespace: "ns-b", UID: "uid-b1", ResourceVersion: "10"},
		Data:       map[string][]byte{Release: compB},
	}

	var fullSecretGets, metaSecretGets atomic.Int32
	var activeBacking atomic.Pointer[client.Reader]
	initialBacking := client.Reader(fake.NewClientBuilder().WithScheme(scheme).WithObjects(secA, secB).Build())
	activeBacking.Store(&initialBacking)
	reader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				switch obj.(type) {
				case *metav1.PartialObjectMetadata:
					metaSecretGets.Add(1)
				case *corev1.Secret:
					fullSecretGets.Add(1)
				}
				return (*activeBacking.Load()).Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	SetAPIReader(reader)

	SetDataNamespace("ns-a")
	pkgA, err := Get(t.Context(), reader, "same-pkg")
	if err != nil || pkgA.Metadata.Name != "redis-a" {
		t.Fatalf("first Get ns-a = %#v, err=%v", pkgA, err)
	}
	if fullSecretGets.Load() != 1 || metaSecretGets.Load() != 0 {
		t.Fatalf("expected 1 full Secret Get on miss, got full=%d meta=%d", fullSecretGets.Load(), metaSecretGets.Load())
	}

	// Second call on ns-a hits cache via PartialObjectMetadata without full Secret Get.
	pkgAHit, err := Get(t.Context(), reader, "same-pkg")
	if err != nil || pkgAHit.Metadata.Name != "redis-a" {
		t.Fatalf("cached Get ns-a = %#v, err=%v", pkgAHit, err)
	}
	if fullSecretGets.Load() != 1 || metaSecretGets.Load() != 1 {
		t.Fatalf("expected metadata precheck only on hit, got full=%d meta=%d", fullSecretGets.Load(), metaSecretGets.Load())
	}

	// Different namespace with identical name/RV/Secret must stay isolated.
	SetDataNamespace("ns-b")
	pkgB, err := Get(t.Context(), reader, "same-pkg")
	if err != nil || pkgB.Metadata.Name != "mysql-b" {
		t.Fatalf("Get ns-b = %#v, err=%v", pkgB, err)
	}
	if fullSecretGets.Load() != 2 {
		t.Fatalf("expected separate full fetch for ns-b, got full=%d", fullSecretGets.Load())
	}

	// Same ResourceVersion but recreated UID invalidates cached entry.
	SetDataNamespace("ns-a")
	secARecreated := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "same-pkg", Namespace: "ns-a", UID: "uid-a2", ResourceVersion: "10"},
		Data:       map[string][]byte{Release: compA2},
	}
	nextBacking := client.Reader(fake.NewClientBuilder().WithScheme(scheme).WithObjects(secARecreated, secB).Build())
	activeBacking.Store(&nextBacking)
	pkgARefetched, err := Get(t.Context(), reader, "same-pkg")
	if err != nil || pkgARefetched.Metadata.Name != "redis-a2" {
		t.Fatalf("Get after UID change = %#v, err=%v", pkgARefetched, err)
	}
	if fullSecretGets.Load() != 3 || metaSecretGets.Load() != 2 {
		t.Fatalf("expected refetch on UID mismatch, got full=%d meta=%d", fullSecretGets.Load(), metaSecretGets.Load())
	}
}
