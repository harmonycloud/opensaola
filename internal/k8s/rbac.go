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
	"maps"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func rbacKey(obj client.Object) client.ObjectKey {
	switch obj.(type) {
	case *rbacv1.ClusterRole, *rbacv1.ClusterRoleBinding:
		return client.ObjectKey{Name: obj.GetName()}
	}
	return client.ObjectKeyFromObject(obj)
}

// A publish checks for conflicts but never changes an existing resource.
// An update probes for existence first, then re-reads on every write attempt.
func createOrUpdateRBAC[T any, P objectPointer[T]](ctx context.Context, cli client.Client, desired P, resource string,
	create, update func(context.Context, client.Client, P) error) error {
	_, err := getRBAC[T, P](ctx, cli, rbacKey(desired), resource)
	if apierrors.IsNotFound(err) {
		return create(ctx, cli, desired)
	}
	if err != nil {
		return err
	}
	return update(ctx, cli, desired)
}

func getRBAC[T any, P objectPointer[T]](ctx context.Context, cli client.Client, key client.ObjectKey, resource string) (P, error) {
	obj := P(new(T))
	if err := cli.Get(ctx, key, obj); err != nil {
		return nil, fmt.Errorf("get %s %s error: %w", resource, key.Name, err)
	}
	return obj, nil
}

func updateRBAC[T any, P objectPointer[T]](ctx context.Context, cli client.Client, desired P, kind, resource string, merge func(P)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		now := P(new(T))
		if err := cli.Get(ctx, rbacKey(desired), now); err != nil {
			return err
		}
		// A controller that already verified ownership pins its decision to
		// that exact object. Retry from the controller on any newer revision.
		if desired.GetUID() != "" && (now.GetUID() != desired.GetUID() || now.GetResourceVersion() != desired.GetResourceVersion()) {
			return fmt.Errorf("%s %s changed after ownership verification", kind, desired.GetName())
		}
		if len(desired.GetAnnotations()) > 0 {
			annotations := maps.Clone(now.GetAnnotations())
			if annotations == nil {
				annotations = map[string]string{}
			}
			maps.Copy(annotations, desired.GetAnnotations())
			now.SetAnnotations(annotations)
		}
		now.SetLabels(desired.GetLabels())
		merge(now)
		if err := cli.Update(ctx, now); err != nil {
			return fmt.Errorf("update %s error: %w", resource, err)
		}
		logRBAC(ctx, "Update", kind, desired)
		return nil
	})
}

func deleteRBAC(ctx context.Context, cli client.Client, live client.Object, kind string) error {
	if err := cli.Delete(ctx, live); err != nil {
		return err
	}
	logRBAC(ctx, "Delete", kind, live)
	return nil
}

func logRBAC(ctx context.Context, action, kind string, obj client.Object) {
	msg := action + " " + kind + " succeeded"
	if kind == "ClusterRoleBinding" || (kind == "ClusterRole" && action != "Delete") {
		log.FromContext(ctx).Info(msg, "name", obj.GetName())
		return
	}
	log.FromContext(ctx).Info(msg, "name", obj.GetName(), "namespace", obj.GetNamespace())
}

func GetServiceAccount(ctx context.Context, cli client.Client, name, namespace string) (*corev1.ServiceAccount, error) {
	return getRBAC[corev1.ServiceAccount](ctx, cli, client.ObjectKey{Name: name, Namespace: namespace}, "service account")
}

func CreateServiceAccount(ctx context.Context, cli client.Client, sa *corev1.ServiceAccount) error {
	err := cli.Get(ctx, client.ObjectKeyFromObject(sa), &corev1.ServiceAccount{})
	if apierrors.IsNotFound(err) {
		if err := cli.Create(ctx, sa); err != nil {
			return fmt.Errorf("create service account error: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("get service account error: %w", err)
	}
	logRBAC(ctx, "Create", "ServiceAccount", sa)
	return nil
}

func DeleteServiceAccount(ctx context.Context, cli client.Client, sa *corev1.ServiceAccount) error {
	return deleteRBAC(ctx, cli, sa, "ServiceAccount")
}

func CreateOrUpdateServiceAccount(ctx context.Context, cli client.Client, sa *corev1.ServiceAccount) error {
	_, err := GetServiceAccount(ctx, cli, sa.Name, sa.Namespace)
	if apierrors.IsNotFound(err) {
		return CreateServiceAccount(ctx, cli, sa)
	}
	if err != nil {
		return err
	}
	return UpdateServiceAccount(ctx, cli, sa)
}

func UpdateServiceAccount(ctx context.Context, cli client.Client, sa *corev1.ServiceAccount) error {
	return updateRBAC(ctx, cli, sa, "ServiceAccount", "service account", func(now *corev1.ServiceAccount) {
		if sa.AutomountServiceAccountToken != nil {
			now.AutomountServiceAccountToken = sa.AutomountServiceAccountToken
		}
		if len(sa.ImagePullSecrets) > 0 {
			now.ImagePullSecrets = mergeReferences(now.ImagePullSecrets, sa.ImagePullSecrets, func(r corev1.LocalObjectReference) string { return r.Name })
		}
		if len(sa.Secrets) > 0 {
			now.Secrets = mergeReferences(now.Secrets, sa.Secrets, func(r corev1.ObjectReference) string { return r.Name })
		}
	})
}

// Keep the first reference for each name, including fields populated by the cluster.
func mergeReferences[T any](existing, desired []T, name func(T) string) []T {
	out := make([]T, 0, len(existing)+len(desired))
	seen := make(map[string]bool, cap(out))
	for _, refs := range [][]T{existing, desired} {
		for _, ref := range refs {
			if key := name(ref); !seen[key] {
				seen[key] = true
				out = append(out, ref)
			}
		}
	}
	return out
}

// Cluster-wide publishes historically report lookup failures without the name.
func createRBAC[T any, P objectPointer[T]](ctx context.Context, cli client.Client, desired P, kind, resource string, conflict func(P) bool) error {
	live := P(new(T))
	err := cli.Get(ctx, rbacKey(desired), live)
	if apierrors.IsNotFound(err) {
		if err := cli.Create(ctx, desired); err != nil {
			return fmt.Errorf("create %s error: %w", resource, err)
		}
	} else if err != nil {
		// Keep the original lookup messages, including the historical binding error.
		switch kind {
		case "ClusterRoleBinding":
			return fmt.Errorf("get service account error: %w", err)
		case "ClusterRole":
			return fmt.Errorf("get cluster role error: %w", err)
		default:
			return fmt.Errorf("get %s %s error: %w", resource, desired.GetName(), err)
		}
	}
	exists := err == nil
	if kind == "ClusterRole" || kind == "ClusterRoleBinding" {
		exists = live.GetName() == desired.GetName()
	}
	if exists && conflict(live) {
		field := "rules"
		if kind == "RoleBinding" || kind == "ClusterRoleBinding" {
			field = "spec"
		}
		return fmt.Errorf("%s with same name but different %s already exists: %s", resource, field, desired.GetName())
	}
	logRBAC(ctx, "Create", kind, desired)
	return nil
}

func CreateRole(ctx context.Context, cli client.Client, want *rbacv1.Role) error {
	return createRBAC(ctx, cli, want, "Role", "role", func(live *rbacv1.Role) bool {
		return !cmp.Equal(want.Rules, live.Rules)
	})
}

func CreateOrUpdateRole(ctx context.Context, cli client.Client, want *rbacv1.Role) error {
	return createOrUpdateRBAC(ctx, cli, want, "role", CreateRole, UpdateRole)
}

func UpdateRole(ctx context.Context, cli client.Client, want *rbacv1.Role) error {
	return updateRBAC(ctx, cli, want, "Role", "role", func(now *rbacv1.Role) {
		now.Annotations = want.Annotations
		now.Rules = want.Rules
	})
}

func GetRole(ctx context.Context, cli client.Client, name, namespace string) (*rbacv1.Role, error) {
	return getRBAC[rbacv1.Role](ctx, cli, client.ObjectKey{Name: name, Namespace: namespace}, "role")
}

func DeleteRole(ctx context.Context, cli client.Client, name, namespace string) error {
	obj, err := GetRole(ctx, cli, name, namespace)
	if err != nil {
		return fmt.Errorf("get role error: %w", err)
	}
	return deleteRBAC(ctx, cli, obj, "Role")
}

func CreateRoleBinding(ctx context.Context, cli client.Client, want *rbacv1.RoleBinding) error {
	return createRBAC(ctx, cli, want, "RoleBinding", "role binding", func(live *rbacv1.RoleBinding) bool {
		return !cmp.Equal(want.Subjects, live.Subjects) || !cmp.Equal(want.RoleRef, live.RoleRef)
	})
}

func CreateOrUpdateRoleBinding(ctx context.Context, cli client.Client, want *rbacv1.RoleBinding) error {
	return createOrUpdateRBAC(ctx, cli, want, "role binding", CreateRoleBinding, UpdateRoleBinding)
}

func UpdateRoleBinding(ctx context.Context, cli client.Client, want *rbacv1.RoleBinding) error {
	return updateRBAC(ctx, cli, want, "RoleBinding", "role binding", func(now *rbacv1.RoleBinding) {
		now.Annotations = want.Annotations
		now.Subjects = want.Subjects
		now.RoleRef = want.RoleRef
	})
}

func GetRoleBinding(ctx context.Context, cli client.Client, name, namespace string) (*rbacv1.RoleBinding, error) {
	return getRBAC[rbacv1.RoleBinding](ctx, cli, client.ObjectKey{Name: name, Namespace: namespace}, "role binding")
}

func DeleteRoleBinding(ctx context.Context, cli client.Client, name, namespace string) error {
	obj, err := GetRoleBinding(ctx, cli, name, namespace)
	if err != nil {
		return fmt.Errorf("get role binding error: %w", err)
	}
	return deleteRBAC(ctx, cli, obj, "RoleBinding")
}

func CreateClusterRole(ctx context.Context, cli client.Client, want *rbacv1.ClusterRole) error {
	return createRBAC(ctx, cli, want, "ClusterRole", "cluster role", func(live *rbacv1.ClusterRole) bool {
		return !cmp.Equal(want.Rules, live.Rules)
	})
}

func CreateOrUpdateClusterRole(ctx context.Context, cli client.Client, want *rbacv1.ClusterRole) error {
	return createOrUpdateRBAC(ctx, cli, want, "cluster role", CreateClusterRole, UpdateClusterRole)
}

func UpdateClusterRole(ctx context.Context, cli client.Client, want *rbacv1.ClusterRole) error {
	return updateRBAC(ctx, cli, want, "ClusterRole", "cluster role", func(now *rbacv1.ClusterRole) {
		now.Annotations = want.Annotations
		now.Rules = want.Rules
		now.AggregationRule = want.AggregationRule
	})
}

func GetClusterRole(ctx context.Context, cli client.Client, name string) (*rbacv1.ClusterRole, error) {
	return getRBAC[rbacv1.ClusterRole](ctx, cli, client.ObjectKey{Name: name}, "cluster role")
}

func DeleteClusterRole(ctx context.Context, cli client.Client, name string) error {
	obj, err := GetClusterRole(ctx, cli, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("delete cluster role error: %w", err)
	}
	return deleteRBAC(ctx, cli, obj, "ClusterRole")
}

func CreateClusterRoleBinding(ctx context.Context, cli client.Client, want *rbacv1.ClusterRoleBinding) error {
	return createRBAC(ctx, cli, want, "ClusterRoleBinding", "cluster role binding", func(live *rbacv1.ClusterRoleBinding) bool {
		return !cmp.Equal(want.Subjects, live.Subjects) || !cmp.Equal(want.RoleRef, live.RoleRef)
	})
}

func CreateOrUpdateClusterRoleBinding(ctx context.Context, cli client.Client, want *rbacv1.ClusterRoleBinding) error {
	return createOrUpdateRBAC(ctx, cli, want, "cluster role binding", CreateClusterRoleBinding, UpdateClusterRoleBinding)
}

func UpdateClusterRoleBinding(ctx context.Context, cli client.Client, want *rbacv1.ClusterRoleBinding) error {
	return updateRBAC(ctx, cli, want, "ClusterRoleBinding", "cluster role binding", func(now *rbacv1.ClusterRoleBinding) {
		now.Annotations = want.Annotations
		now.Subjects = want.Subjects
		now.RoleRef = want.RoleRef
	})
}

func GetClusterRoleBinding(ctx context.Context, cli client.Client, name string) (*rbacv1.ClusterRoleBinding, error) {
	return getRBAC[rbacv1.ClusterRoleBinding](ctx, cli, client.ObjectKey{Name: name}, "cluster role binding")
}

func DeleteClusterRoleBinding(ctx context.Context, cli client.Client, name string) error {
	obj, err := GetClusterRoleBinding(ctx, cli, name)
	if err != nil {
		return fmt.Errorf("get cluster role binding error: %w", err)
	}
	return deleteRBAC(ctx, cli, obj, "ClusterRoleBinding")
}
