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

package middleware

import (
	"context"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CanSkipDeleteCleanup is only for missing prerequisites before cleanup starts.
// A failed publication may have written children before reporting its error.
// Never use missing status to suppress a failure during resource cleanup.
func CanSkipDeleteCleanup(m *v1.Middleware) bool {
	if m == nil {
		return true
	}
	return m.Status.ObservedGeneration == 0 && m.Status.CustomResources.CreationTimestamp.IsZero() &&
		m.Status.PendingConfigurationWrite == nil && len(m.Status.RenderedConfigurationResources) == 0 &&
		meta.FindStatusCondition(m.Status.Conditions, v1.CondTypeBuildExtraResource) == nil &&
		meta.FindStatusCondition(m.Status.Conditions, v1.CondTypeApplyCluster) == nil
}

func deleteFields(m *v1.Middleware) k8s.DeleteFields {
	return k8s.DeleteFields{Baseline: &m.Spec.Baseline, OperatorBaseline: &m.Spec.OperatorBaseline}
}

// ShouldUseLegacyDeleteFallback reports whether the object lacks required deletion fields.
func ShouldUseLegacyDeleteFallback(m *v1.Middleware) (bool, string) {
	return deleteFields(m).NeedsFallback(m.Labels[v1.LabelPackageName])
}

// ResolveDeleteContext returns a private copy and attempts cache recovery only if required.
func ResolveDeleteContext(_ context.Context, _ client.Client, m *v1.Middleware) (*v1.Middleware, bool, string, error) {
	cp := m.DeepCopy()
	return k8s.ResolveDeleteContext(cp, k8s.MiddlewareCache, deleteFields)
}
