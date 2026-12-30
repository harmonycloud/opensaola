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
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"github.com/harmonycloud/opensaola/pkg/tools/ctxkeys"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

// handleRBAC publishes permissions. Cleanup validates the whole set before deleting anything.
func handleRBAC(ctx context.Context, cli client.Client, act consts.HandleAction, m *v1.MiddlewareOperator) error {
	if act != consts.HandleActionPublish && act != consts.HandleActionUpdate {
		return fmt.Errorf("unexpected RBAC publication action %q", act)
	}
	condition := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeApplyRBAC)
	logger := log.FromContext(ctx)
	var errs []string
	for _, permission := range m.Spec.Permissions {
		name := permission.ServiceAccountName
		record := func(resource string, err error) {
			if err == nil {
				return
			}
			errs = append(errs, fmt.Sprintf("%s %s error: %v", act, resource, err))
		}
		meta := metav1.ObjectMeta{Name: name, Namespace: m.Namespace, Labels: m.Labels}
		sa := &corev1.ServiceAccount{ObjectMeta: meta}
		if err := applyRBAC(ctx, cli, m, sa, k8s.UpdateServiceAccount); err != nil {
			record("service account", err)
			continue
		}

		subjects := []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: m.Namespace}}
		ref := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Name: name}
		switch m.Spec.PermissionScope {
		case v1.PermissionScopeCluster:
			meta.Namespace = ""
			ref.Kind = "ClusterRole"
			role := &rbacv1.ClusterRole{ObjectMeta: meta, Rules: permission.Rules}
			binding := &rbacv1.ClusterRoleBinding{ObjectMeta: meta, Subjects: subjects, RoleRef: ref}
			err := applyRBAC(ctx, cli, m, role, k8s.UpdateClusterRole)
			record("role", err)
			if err == nil {
				record("role binding", applyRBAC(ctx, cli, m, binding, k8s.UpdateClusterRoleBinding))
			}
		case v1.PermissionScopeNamespace:
			ref.Kind = "Role"
			role := &rbacv1.Role{ObjectMeta: meta, Rules: permission.Rules}
			binding := &rbacv1.RoleBinding{ObjectMeta: meta, Subjects: subjects, RoleRef: ref}
			err := applyRBAC(ctx, cli, m, role, k8s.UpdateRole)
			record("role", err)
			if err == nil {
				record("role binding", applyRBAC(ctx, cli, m, binding, k8s.UpdateRoleBinding))
			}
		}
	}
	if len(errs) > 0 {
		err := errors.New(strings.Join(errs, ";"))
		logger.Error(err, "rbac error", "action", act)
		condition.Failed(ctx, err.Error(), m.Generation)
		return err
	}
	logger.Info("rbac finished", "action", act)
	condition.Success(ctx, m.Generation)
	return nil
}

// A namespaced MO cannot be the Kubernetes controller of a ClusterRole.
const operatorRBACOwner = "middleware.cn/operator-uid"

func applyRBAC[T any, P interface {
	*T
	client.Object
}](ctx context.Context, cli client.Client,
	owner *v1.MiddlewareOperator, obj P, update func(context.Context, client.Client, P) error) error {
	if owner.UID == "" {
		return fmt.Errorf("missing operator UID for %s", obj.GetName())
	}
	if obj.GetNamespace() != "" {
		scheme, err := operatorScheme(ctx, cli)
		if err != nil {
			return err
		}
		if err := ctrl.SetControllerReference(owner, obj, scheme); err != nil {
			return fmt.Errorf("set controller reference error: %w", err)
		}
	} else {
		obj.SetAnnotations(map[string]string{operatorRBACOwner: string(owner.UID)})
	}
	reader := apply.ManagedResourceReader(cli)
	live := P(new(T))
	key := client.ObjectKeyFromObject(obj)
	if err := reader.Get(ctx, key, live); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		return cli.Create(ctx, obj)
	}
	uid, rv := live.GetUID(), live.GetResourceVersion()
	ownership, err := classifyRBAC(ctx, reader, owner, live)
	if err != nil {
		return fmt.Errorf("verify ownership of %T %s: %w", live, key, err)
	}
	if uid == "" || rv == "" || ownership != rbacOwned {
		return fmt.Errorf("preserving %T %s: could not verify operator ownership", live, key)
	}
	if live.GetDeletionTimestamp() != nil {
		return fmt.Errorf("%T %s is being deleted", live, key)
	}
	obj.SetUID(uid)
	obj.SetResourceVersion(rv)
	return update(ctx, cli, obj)
}

type rbacOwnership int

const (
	rbacUnknown rbacOwnership = iota
	rbacForeign
	rbacOwned
)

// A failed lookup must never be interpreted as evidence of a different owner.
func classifyRBAC(ctx context.Context, reader client.Reader, m *v1.MiddlewareOperator, live client.Object) (rbacOwnership, error) {
	if live.GetNamespace() != "" {
		if live.GetNamespace() == m.Namespace && metav1.IsControlledBy(live, m) {
			return rbacOwned, nil
		}
		if metav1.GetControllerOf(live) != nil {
			return rbacForeign, nil
		}
		return rbacUnknown, nil
	}
	if len(live.GetOwnerReferences()) != 0 {
		return rbacForeign, nil
	}
	if uid, present := live.GetAnnotations()[operatorRBACOwner]; present {
		if uid == "" {
			return rbacUnknown, nil
		}
		if uid != string(m.UID) {
			return rbacForeign, nil
		}
		return rbacOwned, nil
	}
	return legacyRBACOwnership(ctx, reader, m, live)
}

func legacyRBACOwnership(ctx context.Context, reader client.Reader, m *v1.MiddlewareOperator, live client.Object) (rbacOwnership, error) {
	// A legacy cluster-scoped pair has no owner marker. Require an earlier
	// publication, matching package and a binding to this MO's owned account.
	pkg := live.GetLabels()[v1.LabelPackageName]
	if m.Status.ObservedGeneration == 0 || pkg == "" {
		return rbacUnknown, nil
	}
	// Selection switches the MO and account before the legacy cluster pair.
	// Older controllers updated the Deployment spec but left its original labels.
	if pkg != m.Labels[v1.LabelPackageName] {
		version := live.GetLabels()[v1.LabelPackageVersion]
		dep := &appsv1.Deployment{}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(m), dep); err != nil {
			return rbacUnknown, client.IgnoreNotFound(err)
		}
		if version == "" || !metav1.IsControlledBy(dep, m) {
			return rbacUnknown, nil
		}
		matchesDeployment := dep.Labels[v1.LabelPackageName] == pkg && dep.Labels[v1.LabelPackageVersion] == version
		if !matchesDeployment {
			if dep.Spec.Template.Spec.ServiceAccountName != live.GetName() {
				return rbacUnknown, nil
			}
			match, err := matchesPendingRBACSource(ctx, reader, m, live)
			if err != nil || !match {
				return rbacUnknown, err
			}
		}
	}
	name := live.GetName()
	binding, ok := live.(*rbacv1.ClusterRoleBinding)
	if !ok {
		binding = &rbacv1.ClusterRoleBinding{}
		if err := reader.Get(ctx, client.ObjectKey{Name: name}, binding); err != nil {
			return rbacUnknown, client.IgnoreNotFound(err)
		}
		if _, marked := binding.Annotations[operatorRBACOwner]; marked || len(binding.OwnerReferences) != 0 {
			return rbacUnknown, nil
		}
	}
	if binding.Labels[v1.LabelPackageName] != pkg || binding.Labels[v1.LabelPackageVersion] != live.GetLabels()[v1.LabelPackageVersion] ||
		binding.RoleRef.APIGroup != rbacv1.GroupName || binding.RoleRef.Kind != "ClusterRole" || binding.RoleRef.Name != name || len(binding.Subjects) != 1 {
		return rbacUnknown, nil
	}
	s := binding.Subjects[0]
	if s.Kind != "ServiceAccount" || s.Namespace != m.Namespace || s.Name != name {
		return rbacUnknown, nil
	}
	sa := &corev1.ServiceAccount{}
	if err := reader.Get(ctx, client.ObjectKey{Name: name, Namespace: m.Namespace}, sa); err != nil {
		return rbacUnknown, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(sa, m) {
		return rbacUnknown, nil
	}
	return rbacOwned, nil
}

// A receipt records the source version, not the package name. Resolve the
// actual package referenced by the legacy RBAC before trusting that version.
func matchesPendingRBACSource(ctx context.Context, reader client.Reader, m *v1.MiddlewareOperator, live client.Object) (bool, error) {
	var pending status.UpgradePublication
	if json.Unmarshal([]byte(m.Annotations[v1.AnnotationPendingUpgrade]), &pending) != nil || pending.ID == "" ||
		pending.SourceVersion != live.GetLabels()[v1.LabelPackageVersion] {
		return false, nil
	}
	target := pending.Target
	if target.Package == "" || target.Package != m.Labels[v1.LabelPackageName] ||
		target.Version == "" || target.Version != m.Labels[v1.LabelPackageVersion] ||
		target.Baseline == "" || target.Baseline != m.Spec.Baseline {
		return false, nil
	}
	component := m.Labels[v1.LabelComponent]
	if component == "" || live.GetLabels()[v1.LabelComponent] != component {
		return false, nil
	}
	source := &v1.MiddlewarePackage{}
	key := client.ObjectKey{Name: live.GetLabels()[v1.LabelPackageName]}
	if err := reader.Get(ctx, key, source); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return source.Spec.Name == component && source.Spec.Version == pending.SourceVersion, nil
}
