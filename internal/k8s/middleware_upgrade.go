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

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"k8s.io/apimachinery/pkg/types"
)

// A metadata-only package switch does not advance generation. Bind every
// upgrade write (including managed-writer conflict retries) to its selection.
type middlewareUpgradeKey struct{}
type middlewareUpgradeOwner struct {
	uid                                                                        types.UID
	generation                                                                 int64
	component, pkg, version, baseline, request, requestedBaseline, publication string
}

func upgradeOwner(m *v1.Middleware) middlewareUpgradeOwner {
	return middlewareUpgradeOwner{
		uid: m.UID, generation: m.Generation, component: m.Labels[v1.LabelComponent],
		pkg: m.Labels[v1.LabelPackageName], version: m.Labels[v1.LabelPackageVersion],
		baseline: m.Spec.Baseline, request: m.Annotations[v1.LabelUpdate],
		requestedBaseline: m.Annotations[v1.LabelBaseline], publication: m.Annotations[v1.AnnotationPendingUpgrade],
	}
}

func WithMiddlewareUpgrade(ctx context.Context, mid *v1.Middleware) context.Context {
	return context.WithValue(ctx, middlewareUpgradeKey{}, upgradeOwner(mid))
}

func CheckMiddlewareUpgradeOwner(ctx context.Context, live *v1.Middleware) error {
	expected, ok := ctx.Value(middlewareUpgradeKey{}).(middlewareUpgradeOwner)
	if ok && (expected != upgradeOwner(live) || !live.DeletionTimestamp.IsZero() || v1.IsMiddlewareReconcileWriteSuspended(live.Annotations, live.Status.Conditions)) {
		return fmt.Errorf("Middleware %s/%s changed during upgrade publication", live.Namespace, live.Name)
	}
	return nil
}
