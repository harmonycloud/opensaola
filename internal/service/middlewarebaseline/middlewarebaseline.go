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

// Package middlewarebaseline provides operations for MiddlewareBaseline resources
package middlewarebaseline

import (
	"context"
	"errors"
	"fmt"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/cache"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	"github.com/harmonycloud/opensaola/internal/service/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Check validates a MiddlewareBaseline
func Check(ctx context.Context, cli client.Client, m *v1.MiddlewareBaseline) error {
	defer func() {
		log.FromContext(ctx).Info("finished checking MiddlewareBaseline", "name", m.Name)
	}()
	log.FromContext(ctx).Info("checking MiddlewareBaseline", "name", m.Name)

	conditionChecked := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeChecked)
	if conditionChecked.Status != metav1.ConditionTrue || conditionChecked.ObservedGeneration < m.Generation {
		conditionChecked.Success(ctx, m.Generation)
		m.Status.State = v1.StateAvailable
		if err := k8s.UpdateMiddlewareBaselineStatus(ctx, cli, m); err != nil {
			return fmt.Errorf("failed to update middlewareBaseline status: %w", err)
		}
	}
	return nil
}

var BaselineCache = cache.New[string, v1.MiddlewareBaseline](0)

// ErrNotFound means the requested baseline was absent even from the package.
var ErrNotFound = errors.New("middleware baseline not found")

func Get(ctx context.Context, cli client.Client, name, pkgName string) (v1.MiddlewareBaseline, error) {
	return packages.CachedLoader[v1.MiddlewareBaseline, *v1.MiddlewareBaseline]{
		Cache:      BaselineCache,
		GetCluster: k8s.GetMiddlewareBaseline,
		FindInPackage: func(ctx context.Context, cli client.Client, p, n string) (*v1.MiddlewareBaseline, error) {
			return packages.FindByName(ctx, cli, p, n, packages.GetMiddlewareBaselines)
		},
		NotFoundError: func(n, _ string) error {
			return fmt.Errorf("%w: %s", ErrNotFound, n)
		},
	}.Get(ctx, cli, name, pkgName)
}
