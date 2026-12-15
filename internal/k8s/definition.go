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
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Package definitions are cluster-scoped. Package activation owns their spec;
// the definition controllers only read them and publish validation status.
func updateDefinitionStatus[T any, P objectPointer[T]](
	ctx context.Context, cli client.Client, desired P, observed *int64,
	kind, description string, setStatus func(P),
) error {
	retrying := false
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Keep the generation we validated, even when the live object has advanced.
		*observed = desired.GetGeneration()
		reader := client.Reader(cli)
		if direct := getStatusAPIReader(); retrying && direct != nil {
			reader = direct
		}
		live, err := getObject[T, P](ctx, reader, client.ObjectKey{Name: desired.GetName()})
		if err != nil {
			return fmt.Errorf("get %s error: %w", description, err)
		}
		retrying = true
		log.FromContext(ctx).V(1).Info("Update "+kind+" status", "version", live.GetResourceVersion())
		setStatus(live)
		if err := cli.Status().Update(ctx, live); err != nil {
			return fmt.Errorf("update %s status error: %w", description, err)
		}
		return nil
	})
}

func MiddlewareBaselineGroupResource() schema.GroupResource {
	return v1.GroupVersion.WithResource("MiddlewareBaseline").GroupResource()
}

func MiddlewareOperatorBaselineGroupResource() schema.GroupResource {
	return v1.GroupVersion.WithResource("MiddlewareOperatorBaseline").GroupResource()
}

func GetMiddlewareBaseline(ctx context.Context, cli client.Client, name string) (*v1.MiddlewareBaseline, error) {
	return getObject[v1.MiddlewareBaseline](ctx, cli, client.ObjectKey{Name: name})
}

func UpdateMiddlewareBaselineStatus(ctx context.Context, cli client.Client, m *v1.MiddlewareBaseline) error {
	return updateDefinitionStatus(ctx, cli, m, &m.Status.ObservedGeneration, "MiddlewareBaseline", "middleware baseline",
		func(live *v1.MiddlewareBaseline) { live.Status = m.Status })
}

func GetMiddlewareOperatorBaseline(ctx context.Context, cli client.Client, name string) (*v1.MiddlewareOperatorBaseline, error) {
	return getObject[v1.MiddlewareOperatorBaseline](ctx, cli, client.ObjectKey{Name: name})
}

func UpdateMiddlewareOperatorBaselineStatus(ctx context.Context, cli client.Client, m *v1.MiddlewareOperatorBaseline) error {
	return updateDefinitionStatus(ctx, cli, m, &m.Status.ObservedGeneration, "MiddlewareOperatorBaseline", "middleware operator baseline",
		func(live *v1.MiddlewareOperatorBaseline) { live.Status = m.Status })
}

func GetMiddlewareActionBaseline(ctx context.Context, cli client.Client, name string) (*v1.MiddlewareActionBaseline, error) {
	return getObject[v1.MiddlewareActionBaseline](ctx, cli, client.ObjectKey{Name: name})
}

func UpdateMiddlewareActionBaselineStatus(ctx context.Context, cli client.Client, m *v1.MiddlewareActionBaseline) error {
	return updateDefinitionStatus(ctx, cli, m, &m.Status.ObservedGeneration, "MiddlewareActionBaseline", "middleware action baseline",
		func(live *v1.MiddlewareActionBaseline) { live.Status = m.Status })
}

func GetMiddlewareConfiguration(ctx context.Context, cli client.Client, name string) (*v1.MiddlewareConfiguration, error) {
	return getObject[v1.MiddlewareConfiguration](ctx, cli, client.ObjectKey{Name: name})
}

func UpdateMiddlewareConfigurationStatus(ctx context.Context, cli client.Client, m *v1.MiddlewareConfiguration) error {
	return updateDefinitionStatus(ctx, cli, m, &m.Status.ObservedGeneration, "MiddlewareConfiguration", "middleware configuration",
		func(live *v1.MiddlewareConfiguration) { live.Status = m.Status })
}
