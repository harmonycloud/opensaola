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
	"context"
	"errors"
	"fmt"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/cache"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCachedLoaderGet(t *testing.T) {
	newMB := func(name, pkgName string) *v1.MiddlewareBaseline {
		return &v1.MiddlewareBaseline{
			ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: map[string]string{v1.LabelPackageName: pkgName},
			},
			Spec: v1.MiddlewareBaselineSpec{
				Parameters: runtime.RawExtension{Raw: []byte(`{"k":"v"}`)},
			},
		}
	}
	notFoundErr := func(name, pkgName string) error {
		return fmt.Errorf("missing %s in %s", name, pkgName)
	}

	t.Run("cluster hit caches deep copy and isolates caller mutations", func(t *testing.T) {
		c := cache.New[string, v1.MiddlewareBaseline](0)
		clusterObj := newMB("mb-a", "pkg-1")
		pkgCalled := false
		loader := CachedLoader[v1.MiddlewareBaseline, *v1.MiddlewareBaseline]{
			Cache: c,
			GetCluster: func(context.Context, client.Client, string) (*v1.MiddlewareBaseline, error) {
				return clusterObj, nil
			},
			FindInPackage: func(context.Context, client.Client, string, string) (*v1.MiddlewareBaseline, error) {
				pkgCalled = true
				return nil, nil
			},
			NotFoundError: notFoundErr,
		}

		got, err := loader.Get(t.Context(), nil, "mb-a", "pkg-1")
		if err != nil || pkgCalled || got.Name != "mb-a" {
			t.Fatalf("unexpected Get result: got=%#v err=%v pkgCalled=%v", got, err, pkgCalled)
		}
		got.Labels[v1.LabelPackageName] = "mutated"
		got.Spec.Parameters.Raw[0] = 'X'

		cached, ok := c.Get("pkg-1/mb-a")
		if !ok || cached.Labels[v1.LabelPackageName] != "pkg-1" || string(cached.Spec.Parameters.Raw) != `{"k":"v"}` {
			t.Fatalf("cache was polluted or missing: %#v ok=%v", cached, ok)
		}
	})

	t.Run("mismatched package label falls back instead of returning cluster object", func(t *testing.T) {
		c := cache.New[string, v1.MiddlewareBaseline](0)
		wrongPkgObj := newMB("mb-a", "pkg-other")
		cachedObj := newMB("mb-a", "pkg-1")
		c.Set("pkg-1/mb-a", *cachedObj)
		pkgCalled := false

		loader := CachedLoader[v1.MiddlewareBaseline, *v1.MiddlewareBaseline]{
			Cache: c,
			GetCluster: func(context.Context, client.Client, string) (*v1.MiddlewareBaseline, error) {
				return wrongPkgObj, nil
			},
			FindInPackage: func(context.Context, client.Client, string, string) (*v1.MiddlewareBaseline, error) {
				pkgCalled = true
				return nil, nil
			},
			NotFoundError: notFoundErr,
		}

		got, err := loader.Get(t.Context(), nil, "mb-a", "pkg-1")
		if err != nil || pkgCalled || got.Labels[v1.LabelPackageName] != "pkg-1" {
			t.Fatalf("expected fallback to cache for pkg-1, got=%#v err=%v pkgCalled=%v", got, err, pkgCalled)
		}
	})

	t.Run("non-NotFound cluster error propagates without hitting cache", func(t *testing.T) {
		c := cache.New[string, v1.MiddlewareBaseline](0)
		c.Set("pkg-1/mb-a", *newMB("mb-a", "pkg-1"))
		boom := errors.New("apiserver timeout")

		loader := CachedLoader[v1.MiddlewareBaseline, *v1.MiddlewareBaseline]{
			Cache: c,
			GetCluster: func(context.Context, client.Client, string) (*v1.MiddlewareBaseline, error) {
				return nil, boom
			},
			FindInPackage: func(context.Context, client.Client, string, string) (*v1.MiddlewareBaseline, error) {
				t.Fatal("FindInPackage should not be called on cluster error")
				return nil, nil
			},
			NotFoundError: notFoundErr,
		}

		if _, err := loader.Get(t.Context(), nil, "mb-a", "pkg-1"); !errors.Is(err, boom) {
			t.Fatalf("expected cluster error %v, got %v", boom, err)
		}
	})

	t.Run("cache hit returns isolated deep copy", func(t *testing.T) {
		c := cache.New[string, v1.MiddlewareBaseline](0)
		c.Set("pkg-1/mb-a", *newMB("mb-a", "pkg-1"))

		loader := CachedLoader[v1.MiddlewareBaseline, *v1.MiddlewareBaseline]{
			Cache: c,
			GetCluster: func(context.Context, client.Client, string) (*v1.MiddlewareBaseline, error) {
				return nil, apierrors.NewNotFound(schema.GroupResource{}, "mb-a")
			},
			FindInPackage: func(context.Context, client.Client, string, string) (*v1.MiddlewareBaseline, error) {
				t.Fatal("FindInPackage should not be called on cache hit")
				return nil, nil
			},
			NotFoundError: notFoundErr,
		}

		first, err := loader.Get(t.Context(), nil, "mb-a", "pkg-1")
		if err != nil {
			t.Fatalf("first Get failed: %v", err)
		}
		first.Labels[v1.LabelPackageName] = "mutated"

		second, err := loader.Get(t.Context(), nil, "mb-a", "pkg-1")
		if err != nil || second.Labels[v1.LabelPackageName] != "pkg-1" {
			t.Fatalf("cache hit leaked mutation: got=%#v err=%v", second, err)
		}
	})

	t.Run("package fallback stamps labels on copy and caches without mutating source", func(t *testing.T) {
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
		tarBytes := buildPackageTar(t, "redis-1.2.0", map[string]string{
			"metadata.yaml": "name: redis\nversion: 1.2.0\n",
		})
		compressed, _, err := Compress(tarBytes)
		if err != nil {
			t.Fatal(err)
		}
		const pkgName = "pkg-loader-fallback"
		t.Cleanup(func() { InvalidatePackageCache(pkgName) })
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:            pkgName,
				Namespace:       "opensaola-data",
				ResourceVersion: "1",
			},
			Data: map[string][]byte{Release: compressed},
		}
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()

		c := cache.New[string, v1.MiddlewareBaseline](0)
		pkgObj := &v1.MiddlewareBaseline{
			ObjectMeta: metav1.ObjectMeta{Name: "mb-from-pkg"},
			Spec:       v1.MiddlewareBaselineSpec{Parameters: runtime.RawExtension{Raw: []byte(`{"p":1}`)}},
		}
		loader := CachedLoader[v1.MiddlewareBaseline, *v1.MiddlewareBaseline]{
			Cache: c,
			GetCluster: func(context.Context, client.Client, string) (*v1.MiddlewareBaseline, error) {
				return nil, apierrors.NewNotFound(schema.GroupResource{}, "mb-from-pkg")
			},
			FindInPackage: func(context.Context, client.Client, string, string) (*v1.MiddlewareBaseline, error) {
				return pkgObj, nil
			},
			NotFoundError: notFoundErr,
		}

		got, err := loader.Get(t.Context(), cli, "mb-from-pkg", pkgName)
		if err != nil {
			t.Fatalf("package fallback Get failed: %v", err)
		}
		if pkgObj.Labels != nil {
			t.Fatalf("source package object labels should not be mutated, got %v", pkgObj.Labels)
		}
		if got.Labels[v1.LabelComponent] != "redis" || got.Labels[v1.LabelPackageVersion] != "1.2.0" || got.Labels[v1.LabelPackageName] != pkgName {
			t.Fatalf("unexpected stamped labels: %v", got.Labels)
		}
		got.Labels[v1.LabelPackageName] = "mutated"

		cached, ok := c.Get(pkgName + "/mb-from-pkg")
		if !ok || cached.Labels[v1.LabelPackageName] != pkgName {
			t.Fatalf("cached entry missing or mutated: ok=%v labels=%v", ok, cached.Labels)
		}
	})

	t.Run("not found across cluster cache and package returns NotFoundError", func(t *testing.T) {
		c := cache.New[string, v1.MiddlewareBaseline](0)
		loader := CachedLoader[v1.MiddlewareBaseline, *v1.MiddlewareBaseline]{
			Cache: c,
			GetCluster: func(context.Context, client.Client, string) (*v1.MiddlewareBaseline, error) {
				return nil, apierrors.NewNotFound(schema.GroupResource{}, "absent")
			},
			FindInPackage: func(context.Context, client.Client, string, string) (*v1.MiddlewareBaseline, error) {
				return nil, nil
			},
			NotFoundError: notFoundErr,
		}

		_, err := loader.Get(t.Context(), nil, "absent", "pkg-1")
		if err == nil || err.Error() != "missing absent in pkg-1" {
			t.Fatalf("expected NotFoundError, got %v", err)
		}
	})
}
