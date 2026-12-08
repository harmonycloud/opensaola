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

package k8s

import (
	"context"
	"fmt"

	"github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/cache"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func MiddlewareGroupVersionKind() schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group:   "middleware.cn",
		Version: "v1",
		Kind:    "Middleware",
	}
}

func MiddlewareGroupResource() schema.GroupResource {
	return schema.GroupResource{
		Group:    MiddlewareGroupVersionKind().Group,
		Resource: MiddlewareGroupVersionKind().Kind,
	}
}

// CreateMiddleware creates a Middleware.
func CreateMiddleware(ctx context.Context, cli client.Client, m *v1.Middleware) error {
	// First check if it already exists
	_, err := GetMiddleware(ctx, cli, m.Name, m.Namespace)
	if err == nil {
		return errors.NewAlreadyExists(MiddlewareGroupResource(), m.Name)
	}
	return cli.Create(ctx, m)
}

func DeleteMiddleware(ctx context.Context, cli client.Client, m *v1.Middleware) error {
	return cli.Delete(ctx, m)
}

func UpdateMiddleware(ctx context.Context, cli client.Client, m *v1.Middleware) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		now, err := GetMiddleware(ctx, cli, m.Name, m.Namespace)
		if err != nil {
			return err
		}
		now.Spec = m.Spec
		now.Labels = m.Labels
		now.Annotations = m.Annotations
		return cli.Update(ctx, now)
	})
}

var MiddlewareCache = cache.New[string, v1.Middleware](0)

func GetMiddleware(ctx context.Context, cli client.Client, name, namespace string) (*v1.Middleware, error) {
	m := new(v1.Middleware)
	err := cli.Get(ctx, client.ObjectKey{
		Name:      name,
		Namespace: namespace,
	}, m)
	if err != nil {
		return nil, err
	}
	// TODO: evaluate whether this cache is still needed
	MiddlewareCache.Set(types.NamespacedName{Name: name, Namespace: namespace}.String(), *m.DeepCopy())
	return m, nil
}

// GetMiddlewareFresh bypasses the informer cache when an API reader is configured
// so status synchronization always observes the latest Middleware state and annotations.
func GetMiddlewareFresh(ctx context.Context, cli client.Client, name, namespace string) (*v1.Middleware, error) {
	reader := client.Reader(cli)
	if apiReader := getStatusAPIReader(); apiReader != nil {
		reader = apiReader
	}
	if reader == nil {
		return nil, fmt.Errorf("middleware reader is nil")
	}
	m := new(v1.Middleware)
	if err := reader.Get(ctx, client.ObjectKey{
		Name:      name,
		Namespace: namespace,
	}, m); err != nil {
		return nil, err
	}
	return m, nil
}

func ListMiddlewares(ctx context.Context, cli client.Client, namespace string, labelsSelector client.MatchingLabels) ([]v1.Middleware, error) {
	list := new(v1.MiddlewareList)
	err := cli.List(ctx, list, client.InNamespace(namespace), labelsSelector)
	if err != nil {
		return nil, err
	}

	var results []v1.Middleware
	for _, item := range list.Items {
		results = append(results, item)
	}
	return results, nil
}

// UpdateMiddlewareStatus updates controller-owned Middleware status fields.
// The runtime-owned CustomResources field (the initial primary-CR seed and
// SyncCustomResourceV2) is preserved from the latest API object so a deferred
// controller update cannot overwrite a newer runtime observation.
func UpdateMiddlewareStatus(ctx context.Context, cli client.Client, m *v1.Middleware) error {
	attempt := 0
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var (
			now *v1.Middleware
			err error
		)
		// Upgrade receipts may have changed in this reconcile before the
		// informer saw them. Otherwise use the ordinary cached first read.
		var reader client.Reader
		if apply.IsMiddlewareUpgradeContext(ctx) {
			reader = apply.ManagedResourceReader(cli)
		} else if attempt > 0 {
			reader = getStatusAPIReader()
		}
		if reader == nil {
			now, err = GetMiddleware(ctx, cli, m.Name, m.Namespace)
		} else {
			now = new(v1.Middleware)
			err = reader.Get(ctx, client.ObjectKeyFromObject(m), now)
		}
		if err != nil {
			return fmt.Errorf("get middleware error: %w", err)
		}
		attempt++
		if m.UID != "" && m.UID != now.UID {
			return fmt.Errorf("Middleware %s/%s was replaced before its status update", m.Namespace, m.Name)
		}

		if err := apply.CheckMiddlewareUpgradeOwner(ctx, now); err != nil {
			return err
		}

		// ObservedGeneration must be monotonically increasing: avoid overwriting with a smaller value.
		if m.Status.ObservedGeneration < now.Status.ObservedGeneration {
			m.Status.ObservedGeneration = now.Status.ObservedGeneration
		}

		log.FromContext(ctx).V(1).Info("Update Middleware status", "version", now.ResourceVersion)

		desiredStatus := *m.Status.DeepCopy()
		desiredStatus.CustomResources = now.Status.CustomResources
		// The pause and override writers own their references. Ordinary
		// status updates can be stale even within the same generation.
		desiredStatus.ReconcilePause = now.Status.ReconcilePause
		desiredStatus.ReconcileOverridesSecret = now.Status.ReconcileOverridesSecret
		// Configuration publication owns these fields and updates them between
		// writes within one generation. A general status write must preserve them.
		desiredStatus.RenderedConfigurationResources = now.Status.RenderedConfigurationResources
		desiredStatus.RenderedConfigurationResourcesGeneration = now.Status.RenderedConfigurationResourcesGeneration
		desiredStatus.PendingConfigurationWrite = now.Status.PendingConfigurationWrite

		// Compare whether status has changed
		if equality.Semantic.DeepEqual(now.Status, desiredStatus) {
			return nil
		}
		now.Status = desiredStatus

		// Retry updating the CR
		err = cli.Status().Update(ctx, now)
		if err != nil {
			return fmt.Errorf("update middleware status error: %w", err)
		}
		return nil
	})
}

// PatchMiddlewareStatusFields reads the latest Middleware from API Server,
// applies the mutate function to modify only specific fields of its status,
// then writes back. This lets runtime writers modify only the fields they own,
// preventing concurrent writers (e.g. SyncCustomResourceV2) from overwriting
// controller-owned state/conditions.
// (see English comment above)
func PatchMiddlewareStatusFields(ctx context.Context, cli client.Client, name, namespace string, mutate func(*v1.MiddlewareStatus)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		now := new(v1.Middleware)
		reader := client.Reader(cli)
		if apiReader := getStatusAPIReader(); apiReader != nil {
			reader = apiReader
		}
		if err := reader.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, now); err != nil {
			return err
		}

		before := now.Status.DeepCopy()
		mutate(&now.Status)
		if equality.Semantic.DeepEqual(*before, now.Status) {
			return nil
		}
		return cli.Status().Update(ctx, now)
	})
}
