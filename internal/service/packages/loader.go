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
	"fmt"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/cache"
	"github.com/harmonycloud/opensaola/pkg/tools"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type packageResource[T any] interface {
	*T
	metav1.Object
	DeepCopy() *T
}

// CachedLoader unifies cluster-first, cache-second, package-archive-fallback
// loading for package-owned definitions with deep-copy isolation.
type CachedLoader[T any, PT packageResource[T]] struct {
	Cache         *cache.Store[string, T]
	GetCluster    func(ctx context.Context, cli client.Client, name string) (PT, error)
	FindInPackage func(ctx context.Context, cli client.Client, pkgName, name string) (PT, error)
	NotFoundError func(name, pkgName string) error
}

// Get loads the named definition scoped to pkgName using cluster -> cache -> package archive order.
func (l CachedLoader[T, PT]) Get(ctx context.Context, cli client.Client, name, pkgName string) (T, error) {
	var zero T
	key := fmt.Sprintf("%s/%s", pkgName, name)

	live, err := l.GetCluster(ctx, cli, name)
	if err != nil && !apierrors.IsNotFound(err) {
		return zero, err
	}
	if err == nil && live != nil && live.GetLabels()[v1.LabelPackageName] == pkgName {
		l.Cache.Set(key, *live.DeepCopy())
		return *live.DeepCopy(), nil
	}

	if cached, ok := l.Cache.Get(key); ok {
		return *PT(&cached).DeepCopy(), nil
	}

	fromPkg, err := l.FindInPackage(ctx, cli, pkgName, name)
	if err != nil {
		return zero, err
	}
	if fromPkg != nil {
		metadata, err := GetMetadata(ctx, cli, pkgName)
		if err != nil {
			return zero, err
		}
		var copied PT = fromPkg.DeepCopy()
		copied.SetLabels(labels.Set{
			v1.LabelComponent:      metadata.Name,
			v1.LabelPackageVersion: metadata.Version,
			v1.LabelPackageName:    pkgName,
		})
		l.Cache.Set(key, *copied.DeepCopy())
		return *copied.DeepCopy(), nil
	}

	return zero, l.NotFoundError(name, pkgName)
}

// FindByName looks up the named package definition inside a slice returned by a package reader.
func FindByName[T any, PT packageResource[T]](ctx context.Context, cli client.Client, pkgName, name string, list func(context.Context, client.Client, string) ([]PT, error)) (PT, error) {
	items, err := list(ctx, cli, pkgName)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if item.GetName() == name {
			return item, nil
		}
	}
	return nil, nil
}

// MergeBaselineMetadata inherits baseline labels and annotations, retaining
// explicit owner values. Return the field name for deletion diagnostics.
func MergeBaselineMetadata(base, owner *metav1.ObjectMeta) (string, error) {
	if err := tools.StructMerge(&base.Labels, &owner.Labels, tools.StructMergeMapType); err != nil {
		return "labels", err
	}
	if err := tools.StructMerge(&base.Annotations, &owner.Annotations, tools.StructMergeMapType); err != nil {
		return "annotations", err
	}
	return "", nil
}
