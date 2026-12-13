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
	"github.com/harmonycloud/opensaola/internal/cache"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func MiddlewareOperatorGroupVersionKind() schema.GroupVersionKind {
	return v1.GroupVersion.WithKind("MiddlewareOperator")
}

func MiddlewareOperatorGroupResource() schema.GroupResource {
	return v1.GroupVersion.WithResource("MiddlewareOperator").GroupResource()
}

// CreateMiddlewareOperator creates a MiddlewareOperator.
func CreateMiddlewareOperator(ctx context.Context, cli client.Client, m *v1.MiddlewareOperator) error {
	// First check if it already exists
	_, err := GetMiddlewareOperator(ctx, cli, m.Name, m.Namespace)
	if err == nil {
		return errors.NewAlreadyExists(MiddlewareOperatorGroupResource(), m.Name)
	}
	return cli.Create(ctx, m)
}

var MiddlewareOperatorCache = cache.New[string, v1.MiddlewareOperator](0)

func GetMiddlewareOperator(ctx context.Context, cli client.Client, name, namespace string) (*v1.MiddlewareOperator, error) {
	return getOwner(ctx, cli, client.ObjectKey{Name: name, Namespace: namespace}, MiddlewareOperatorCache)
}

// OperatorRuntimeSummary describes the primary Deployment reported by its MiddlewareOperator.
type OperatorRuntimeSummary struct {
	Available string
	Ready     bool
	Runtime   string
}

// UpdateMiddlewareOperatorRuntimeStatus records one Deployment observation. A nil detail
// removes that Deployment. Only the primary Deployment can change the optional summary.
func UpdateMiddlewareOperatorRuntimeStatus(
	ctx context.Context, cli client.Client, owner client.ObjectKey, ownerUID types.UID,
	deploymentName string, detail *appsv1.DeploymentStatus, summary *OperatorRuntimeSummary,
) error {
	if ownerUID == "" || deploymentName == "" {
		return fmt.Errorf("runtime update for MiddlewareOperator %s requires an owner UID and deployment name", owner)
	}
	if summary != nil && deploymentName != owner.Name {
		return fmt.Errorf("deployment %q cannot set the runtime summary for MiddlewareOperator %s", deploymentName, owner)
	}

	reader := statusReader(cli)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var now v1.MiddlewareOperator
		if err := reader.Get(ctx, owner, &now); err != nil {
			return client.IgnoreNotFound(err)
		}
		if now.UID != ownerUID || !now.DeletionTimestamp.IsZero() {
			return nil
		}

		base := now.DeepCopy()
		if detail == nil {
			delete(now.Status.OperatorStatus, deploymentName)
		} else {
			if now.Status.OperatorStatus == nil {
				now.Status.OperatorStatus = make(map[string]appsv1.DeploymentStatus)
			}
			now.Status.OperatorStatus[deploymentName] = *detail
		}
		if summary != nil {
			now.Status.OperatorAvailable = summary.Available
			now.Status.Ready = summary.Ready
			now.Status.Runtime = summary.Runtime
		}
		if equality.Semantic.DeepEqual(base.Status, now.Status) {
			return nil
		}

		patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
		return client.IgnoreNotFound(cli.Status().Patch(ctx, &now, patch))
	})
}

// UpdateMiddlewareOperatorStatus preserves live Deployment summaries and Configuration checkpoints.
func UpdateMiddlewareOperatorStatus(ctx context.Context, cli client.Client, m *v1.MiddlewareOperator) error {
	return updateOwnerStatus(ctx, cli, m, MiddlewareOperatorCache, "MiddlewareOperator", "MiddlewareOperator", func(live *v1.MiddlewareOperator) (bool, error) {
		next := live.Status
		next.ObservedGeneration = max(m.Status.ObservedGeneration, next.ObservedGeneration)
		next.State, next.Reason = m.Status.State, m.Status.Reason
		next.Conditions = slices.Clone(m.Status.Conditions)
		if equality.Semantic.DeepEqual(live.Status, next) {
			return false, nil
		}
		live.Status = next
		return true, nil
	})
}
