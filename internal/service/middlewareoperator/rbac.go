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
	"errors"
	"fmt"
	"strings"

	"github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"github.com/harmonycloud/opensaola/pkg/tools/ctxkeys"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func operatorScheme(ctx context.Context, cli client.Client) (*runtime.Scheme, error) {
	if scheme, err := ctxkeys.SchemeFrom(ctx); err == nil && scheme != nil {
		return scheme, nil
	}
	if cli != nil && cli.Scheme() != nil {
		return cli.Scheme(), nil
	}
	return nil, fmt.Errorf("get scheme from context: missing scheme")
}

// handleRBAC attempts every resource in order, even after a failure.
func handleRBAC(ctx context.Context, cli client.Client, act consts.HandleAction, m *v1.MiddlewareOperator) error {
	condition := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeApplyRBAC)
	logger := log.FromContext(ctx)
	var errs []string
	for _, permission := range m.Spec.Permissions {
		name := permission.ServiceAccountName
		record := func(resource, kind string, err error) {
			if err == nil {
				return
			}
			if act == consts.HandleActionDelete {
				logger.Info("failed to delete "+kind, "warning", true, "name", m.Name, "namespace", m.Namespace,
					"permissionScope", m.Spec.PermissionScope, "serviceAccountName", name, "err", err.Error())
			}
			errs = append(errs, fmt.Sprintf("%s %s error: %v", act, resource, err))
		}
		meta := metav1.ObjectMeta{Name: name, Namespace: m.Namespace, Labels: m.Labels}
		sa := &corev1.ServiceAccount{ObjectMeta: meta}
		record("service account", "ServiceAccount", applyRBAC(ctx, cli, act, m, sa,
			k8s.CreateServiceAccount, k8s.CreateOrUpdateServiceAccount,
			func() error { return k8s.DeleteServiceAccount(ctx, cli, sa) }))

		subjects := []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: m.Namespace}}
		ref := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Name: name}
		switch m.Spec.PermissionScope {
		case v1.PermissionScopeCluster:
			meta.Namespace = ""
			ref.Kind = "ClusterRole"
			role := &rbacv1.ClusterRole{ObjectMeta: meta, Rules: permission.Rules}
			record("role", "Role/ClusterRole", applyRBAC(ctx, cli, act, nil, role,
				k8s.CreateClusterRole, k8s.CreateOrUpdateClusterRole,
				func() error { return k8s.DeleteClusterRole(ctx, cli, name) }))
			binding := &rbacv1.ClusterRoleBinding{ObjectMeta: meta, Subjects: subjects, RoleRef: ref}
			record("role binding", "RoleBinding/ClusterRoleBinding", applyRBAC(ctx, cli, act, nil, binding,
				k8s.CreateClusterRoleBinding, k8s.CreateOrUpdateClusterRoleBinding,
				func() error { return k8s.DeleteClusterRoleBinding(ctx, cli, name) }))
		case v1.PermissionScopeNamespace:
			ref.Kind = "Role"
			role := &rbacv1.Role{ObjectMeta: meta, Rules: permission.Rules}
			record("role", "Role/ClusterRole", applyRBAC(ctx, cli, act, m, role,
				k8s.CreateRole, k8s.CreateOrUpdateRole,
				func() error { return k8s.DeleteRole(ctx, cli, name, m.Namespace) }))
			binding := &rbacv1.RoleBinding{ObjectMeta: meta, Subjects: subjects, RoleRef: ref}
			record("role binding", "RoleBinding/ClusterRoleBinding", applyRBAC(ctx, cli, act, m, binding,
				k8s.CreateRoleBinding, k8s.CreateOrUpdateRoleBinding,
				func() error { return k8s.DeleteRoleBinding(ctx, cli, name, m.Namespace) }))
		}
	}
	if len(errs) > 0 {
		err := errors.New(strings.Join(errs, ";"))
		if act != consts.HandleActionDelete {
			logger.Error(err, "rbac error", "action", act)
			condition.Failed(ctx, err.Error(), m.Generation)
		}
		return err
	}
	if act != consts.HandleActionDelete {
		logger.Info("rbac finished", "action", act)
		condition.Success(ctx, m.Generation)
	}
	return nil
}

// Only namespaced resources can have a MiddlewareOperator owner.
func applyRBAC[T client.Object](ctx context.Context, cli client.Client, act consts.HandleAction,
	owner *v1.MiddlewareOperator, obj T, create, update func(context.Context, client.Client, T) error, remove func() error) error {
	switch act {
	case consts.HandleActionDelete:
		return client.IgnoreNotFound(remove())
	case consts.HandleActionPublish, consts.HandleActionUpdate:
		if owner != nil {
			scheme, err := operatorScheme(ctx, cli)
			if err != nil {
				return err
			}
			if err := ctrl.SetControllerReference(owner, obj, scheme); err != nil {
				return fmt.Errorf("set controller reference error: %w", err)
			}
		}
		if act == consts.HandleActionPublish {
			return create(ctx, cli, obj)
		}
		return update(ctx, cli, obj)
	}
	return nil
}
