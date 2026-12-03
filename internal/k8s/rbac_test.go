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

package k8s

import (
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCreateRoleInTargetNamespace(t *testing.T) {
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: "team-a"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}}},
	}
	other := role.DeepCopy()
	other.Namespace = "team-b"
	other.Rules[0].Verbs = []string{"list"}
	cli := fake.NewClientBuilder().WithObjects(other).Build()

	if err := CreateRole(t.Context(), cli, role.DeepCopy()); err != nil {
		t.Fatalf("create beside same name in another namespace: %v", err)
	}
	if err := CreateRole(t.Context(), cli, role.DeepCopy()); err != nil {
		t.Fatalf("reuse matching role: %v", err)
	}
	conflict := role.DeepCopy()
	conflict.Rules[0].Verbs = []string{"watch"}
	if err := CreateRole(t.Context(), cli, conflict); err == nil {
		t.Fatal("accepted conflicting rules")
	}
}

func TestCreateRoleBindingInTargetNamespace(t *testing.T) {
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: "team-a"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "reader"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "operator", Namespace: "team-a"}},
	}
	other := binding.DeepCopy()
	other.Namespace = "team-b"
	other.Subjects[0].Namespace = "team-b"
	cli := fake.NewClientBuilder().WithObjects(other).Build()

	if err := CreateRoleBinding(t.Context(), cli, binding.DeepCopy()); err != nil {
		t.Fatalf("create beside same name in another namespace: %v", err)
	}
	if err := CreateRoleBinding(t.Context(), cli, binding.DeepCopy()); err != nil {
		t.Fatalf("reuse matching binding: %v", err)
	}
	conflict := binding.DeepCopy()
	conflict.Subjects[0].Name = "other"
	if err := CreateRoleBinding(t.Context(), cli, conflict); err == nil {
		t.Fatal("accepted conflicting subjects")
	}
	conflict = binding.DeepCopy()
	conflict.RoleRef.Name = "other"
	if err := CreateRoleBinding(t.Context(), cli, conflict); err == nil {
		t.Fatal("accepted conflicting role reference")
	}
}
