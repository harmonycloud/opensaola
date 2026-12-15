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
	"slices"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/cache"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var MiddlewareCache = cache.New[string, v1.Middleware](0)

func GetMiddleware(ctx context.Context, cli client.Client, name, namespace string) (*v1.Middleware, error) {
	return getOwner(ctx, cli, client.ObjectKey{Name: name, Namespace: namespace}, MiddlewareCache)
}

// GetMiddlewareFresh bypasses the informer cache when an API reader is configured
// so status synchronization always observes the latest Middleware state and annotations.
func GetMiddlewareFresh(ctx context.Context, cli client.Client, name, namespace string) (*v1.Middleware, error) {
	reader := statusReader(cli)
	if reader == nil {
		return nil, fmt.Errorf("middleware reader is nil")
	}
	return getObject[v1.Middleware](ctx, reader, client.ObjectKey{Name: name, Namespace: namespace})
}

func ListMiddlewares(ctx context.Context, cli client.Client, namespace string, labelsSelector client.MatchingLabels) ([]v1.Middleware, error) {
	list := new(v1.MiddlewareList)
	err := cli.List(ctx, list, client.InNamespace(namespace), labelsSelector)
	if err != nil {
		return nil, err
	}

	return append([]v1.Middleware(nil), list.Items...), nil
}

// Controller status owns just generation, state, reason and conditions.
// Start from the latest object to preserve runtime, pause and Configuration
// checkpoints, even when another writer advanced them within one generation.
func UpdateMiddlewareStatus(ctx context.Context, cli client.Client, m *v1.Middleware) error {
	return updateOwnerStatus(ctx, cli, m, MiddlewareCache, "Middleware", "middleware", func(live *v1.Middleware) (bool, error) {
		if err := apply.CheckMiddlewareUpgradeOwner(ctx, live); err != nil {
			return false, err
		}
		// The Middleware reconciler also carries the observed generation forward in memory.
		m.Status.ObservedGeneration = max(m.Status.ObservedGeneration, live.Status.ObservedGeneration)
		next := live.Status
		next.ObservedGeneration = m.Status.ObservedGeneration
		next.State, next.Reason = m.Status.State, m.Status.Reason
		next.Conditions = slices.Clone(m.Status.Conditions)
		if equality.Semantic.DeepEqual(live.Status, next) {
			return false, nil
		}
		live.Status = next
		return true, nil
	})
}

// Ordinary reads seed the delete cache. On conflict prefer a fresh read.
// An upgrading Middleware needs the publication receipt even on its first read.
func updateOwnerStatus[T any, P ownerPointer[T]](
	ctx context.Context, cli client.Client, owner P, store *cache.Store[string, T],
	kind, description string, merge func(P) (bool, error),
) error {
	_, mid := any(owner).(*v1.Middleware)
	retrying := false
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var direct client.Reader
		if mid && apply.IsMiddlewareUpgradeContext(ctx) {
			direct = apply.ManagedResourceReader(cli)
		} else if retrying {
			direct = getStatusAPIReader()
		}
		key := client.ObjectKeyFromObject(owner)
		var live P
		var err error
		if direct == nil {
			live, err = getOwner[T, P](ctx, cli, key, store)
		} else {
			live, err = getObject[T, P](ctx, direct, key)
		}
		if err != nil {
			return fmt.Errorf("get %s error: %w", description, err)
		}
		retrying = true
		if owner.GetUID() != "" && owner.GetUID() != live.GetUID() {
			return fmt.Errorf("%s %s/%s was replaced before its status update", kind, key.Namespace, key.Name)
		}
		changed, err := merge(live)
		if err != nil {
			return err
		}
		log.FromContext(ctx).V(1).Info("Update "+kind+" status", "version", live.GetResourceVersion())
		if !changed {
			return nil
		}
		if err := cli.Status().Update(ctx, live); err != nil {
			return fmt.Errorf("update %s status error: %w", description, err)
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
		now, err := getObject[v1.Middleware](ctx, statusReader(cli), client.ObjectKey{Name: name, Namespace: namespace})
		if err != nil {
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
