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

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func deleteFields(m *v1.MiddlewareOperator) k8s.DeleteFields {
	return k8s.DeleteFields{Baseline: &m.Spec.Baseline}
}

// ShouldUseLegacyDeleteFallback reports whether the object lacks required deletion fields.
func ShouldUseLegacyDeleteFallback(m *v1.MiddlewareOperator) (bool, string) {
	return deleteFields(m).NeedsFallback(m.Labels[v1.LabelPackageName])
}

// ResolveDeleteContext returns a private copy and attempts cache recovery only if required.
func ResolveDeleteContext(_ context.Context, _ client.Client, m *v1.MiddlewareOperator) (*v1.MiddlewareOperator, bool, string, error) {
	cp := m.DeepCopy()
	if IsNoOperatorResource(cp) {
		return cp, false, "", nil
	}
	return k8s.ResolveDeleteContext(cp, k8s.MiddlewareOperatorCache, deleteFields)
}
