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

package middlewareoperatorbaseline

import (
	"context"
	"fmt"
	"strings"

	"github.com/harmonycloud/opensaola/internal/cache"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	"github.com/harmonycloud/opensaola/internal/service/statusrule"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/harmonycloud/opensaola/internal/k8s"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Check validates a MiddlewareOperatorBaseline
func Check(ctx context.Context, cli client.Client, m *v1.MiddlewareOperatorBaseline) error {
	defer func() {
		log.FromContext(ctx).Info("finished checking MiddlewareOperatorBaseline", "name", m.Name)
	}()
	log.FromContext(ctx).Info("checking MiddlewareOperatorBaseline", "name", m.Name)

	conditionChecked := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeChecked)
	if conditionChecked.Status != metav1.ConditionTrue || conditionChecked.ObservedGeneration < m.Generation {
		if len(m.Spec.GVKs) > 0 {
			var checkErrs []string
			for index, gvk := range m.Spec.GVKs {
				if gvk.Name == "" {
					checkErrs = append(checkErrs, "name must not be empty")
				}
				if gvk.Group == "" || gvk.Version == "" || gvk.Kind == "" {
					checkErrs = append(checkErrs, "GVK must not be empty")
				}
				if err := statusrule.Validate(gvk.StatusRules); err != nil {
					checkErrs = append(checkErrs, fmt.Sprintf("gvks[%d] status rules: %v", index, err))
				}
			}
			if len(checkErrs) > 0 {
				msg := strings.Join(checkErrs, ";")
				conditionChecked.Failed(ctx, msg, m.Generation)
				m.Status.State = v1.StateUnavailable
			} else {
				conditionChecked.Success(ctx, m.Generation)
				m.Status.State = v1.StateAvailable
			}
		} else if len(m.Spec.GVKs) == 0 {
			msg := "gvks must not be empty"
			conditionChecked.Failed(ctx, msg, m.Generation)
			m.Status.State = v1.StateUnavailable
		}

		err := k8s.UpdateMiddlewareOperatorBaselineStatus(ctx, cli, m)
		if err != nil {
			return fmt.Errorf("failed to update middlewareOperatorBaseline status: %w", err)
		}
	}
	return nil
}

var OperatorBaselineCache = cache.New[string, v1.MiddlewareOperatorBaseline](0)

func Get(ctx context.Context, cli client.Client, name, pkgName string) (v1.MiddlewareOperatorBaseline, error) {
	return packages.CachedLoader[v1.MiddlewareOperatorBaseline, *v1.MiddlewareOperatorBaseline]{
		Cache:      OperatorBaselineCache,
		GetCluster: k8s.GetMiddlewareOperatorBaseline,
		FindInPackage: func(ctx context.Context, cli client.Client, p, n string) (*v1.MiddlewareOperatorBaseline, error) {
			return packages.FindByName(ctx, cli, p, n, packages.GetMiddlewareOperatorBaselines)
		},
		NotFoundError: func(n, _ string) error {
			return fmt.Errorf("middlewareoperatorbaseline %s not found", n)
		},
	}.Get(ctx, cli, name, pkgName)
}

// Deploy deploys a MiddlewareOperatorBaseline
func Deploy(ctx context.Context, cli client.Client, component, pkgverison, pkgname string, dryrun bool, m *v1.MiddlewareOperatorBaseline, owner metav1.Object) error {
	lbs := make(labels.Set)
	lbs[v1.LabelComponent] = component
	lbs[v1.LabelPackageVersion] = pkgverison
	lbs[v1.LabelPackageName] = pkgname
	m.Labels = lbs

	if owner != nil {
		// Create MiddlewareOperatorBaseline
		err := ctrl.SetControllerReference(owner, m, cli.Scheme())
		if err != nil {
			return err
		}
	}

	if !dryrun {
		return k8s.CreateMiddlewareOperatorBaseline(ctx, cli, m)
	}
	return nil
}
