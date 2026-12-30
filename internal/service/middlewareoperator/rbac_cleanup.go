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

package middlewareoperator

import (
	"context"
	"fmt"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// DeleteResources returns whether any RBAC objects were deliberately preserved.
// An error keeps the finalizer until the next reconciliation.
func DeleteResources(ctx context.Context, cli client.Client, m *v1.MiddlewareOperator, recorder record.EventRecorder) (bool, error) {
	if IsNoOperatorResource(m) {
		return false, nil
	}
	owner := m.DeepCopy()
	owner.SetGroupVersionKind(v1.GroupVersion.WithKind("MiddlewareOperator"))
	if err := hydrateDeleteContext(ctx, cli, owner); err != nil {
		return false, fmt.Errorf("hydrate delete context error: %w", err)
	}
	cleanup, err := prepareRBACCleanup(ctx, cli, owner, recorder)
	if err == nil {
		if err := handleExtraResource(ctx, cli, consts.HandleActionDelete, owner); err != nil {
			return false, err
		}
		err = cleanup.remove(ctx, cli)
	}
	if err != nil {
		if recorder != nil {
			recorder.Event(m, corev1.EventTypeWarning, "RBACCleanupFailed", err.Error())
		}
		return false, fmt.Errorf("clean up operator RBAC: %w", err)
	}
	if err := apply.DeletePrimaryResource(ctx, cli, owner, appsv1.SchemeGroupVersion.WithKind("Deployment")); err != nil {
		return false, fmt.Errorf("delete deployment error: %w", err)
	}
	return cleanup.preserved, nil
}

type rbacCleanup struct {
	owned     []client.Object
	preserved bool
}

// Verify every permission while the Deployment, bindings and accounts still
// exist. Pin legacy cluster resources before the first destructive write.
func prepareRBACCleanup(ctx context.Context, cli client.Client, m *v1.MiddlewareOperator, recorder record.EventRecorder) (rbacCleanup, error) {
	var plan rbacCleanup
	reader := apply.ManagedResourceReader(cli)
	for _, permission := range m.Spec.Permissions {
		meta := metav1.ObjectMeta{Name: permission.ServiceAccountName, Namespace: m.Namespace}
		sa := &corev1.ServiceAccount{ObjectMeta: meta}
		var resources []client.Object
		switch m.Spec.PermissionScope {
		case v1.PermissionScopeCluster:
			meta.Namespace = ""
			resources = []client.Object{&rbacv1.ClusterRole{ObjectMeta: meta}, &rbacv1.ClusterRoleBinding{ObjectMeta: meta}}
		case v1.PermissionScopeNamespace:
			resources = []client.Object{&rbacv1.Role{ObjectMeta: meta}, &rbacv1.RoleBinding{ObjectMeta: meta}}
		}
		for _, obj := range append(resources, sa) {
			key := client.ObjectKeyFromObject(obj)
			if err := reader.Get(ctx, key, obj); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return plan, fmt.Errorf("read %T %s: %w", obj, key, err)
			}
			if m.UID == "" || obj.GetUID() == "" || obj.GetResourceVersion() == "" {
				return plan, fmt.Errorf("missing identity for %T %s or its operator", obj, key)
			}
			ownership, err := classifyRBAC(ctx, reader, m, obj)
			if err != nil {
				return plan, fmt.Errorf("verify ownership of %T %s: %w", obj, key, err)
			}
			if ownership != rbacOwned {
				plan.preserved = true
				event, reason, cause := corev1.EventTypeWarning, "RBACOwnershipUnknown", "insufficient ownership evidence"
				if ownership == rbacForeign {
					event, reason, cause = corev1.EventTypeNormal, "RBACResourcePreserved", "different owner"
				}
				log.FromContext(ctx).Info(reason, "resource", key, "cause", cause)
				if recorder != nil {
					recorder.Eventf(m, event, reason, "Preserving %T %s: %s", obj, key, cause)
				}
				continue
			}
			plan.owned = append(plan.owned, obj)
		}
	}
	return plan, plan.markLegacyOwners(ctx, cli, m)
}

func (plan rbacCleanup) markLegacyOwners(ctx context.Context, cli client.Client, m *v1.MiddlewareOperator) error {
	for _, obj := range plan.owned {
		if obj.GetNamespace() != "" || obj.GetAnnotations()[operatorRBACOwner] != "" {
			continue
		}
		before, ok := obj.DeepCopyObject().(client.Object)
		if !ok {
			return fmt.Errorf("cannot copy %T for ownership patch", obj)
		}
		annotations := obj.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		annotations[operatorRBACOwner] = string(m.UID)
		obj.SetAnnotations(annotations)
		if err := cli.Patch(ctx, obj, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("mark %T %s before cleanup: %w", obj, obj.GetName(), err)
		}
		if obj.GetUID() != before.GetUID() || obj.GetResourceVersion() == "" || obj.GetAnnotations()[operatorRBACOwner] != string(m.UID) {
			return fmt.Errorf("ownership marker not confirmed for %T %s", obj, obj.GetName())
		}
	}
	return nil
}

func (plan rbacCleanup) remove(ctx context.Context, cli client.Client) error {
	for _, obj := range plan.owned {
		uid, rv := obj.GetUID(), obj.GetResourceVersion()
		if err := cli.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &rv}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete %T %s: %w", obj, client.ObjectKeyFromObject(obj), err)
		}
	}
	return nil
}
