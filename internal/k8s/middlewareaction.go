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

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func DeleteMiddlewareAction(ctx context.Context, cli client.Client, m *v1.MiddlewareAction) error {
	return cli.Delete(ctx, m)
}

func GetMiddlewareAction(ctx context.Context, cli client.Client, name, namespace string) (*v1.MiddlewareAction, error) {
	return getObject[v1.MiddlewareAction](ctx, cli, client.ObjectKey{Name: name, Namespace: namespace})
}

func ListMiddlewareActions(ctx context.Context, cli client.Client, namespace string, labelsSelector client.MatchingLabels) ([]v1.MiddlewareAction, error) {
	list := new(v1.MiddlewareActionList)
	err := cli.List(ctx, list, client.InNamespace(namespace), labelsSelector)
	if err != nil {
		return nil, err
	}

	return append([]v1.MiddlewareAction(nil), list.Items...), nil
}

// UpdateMiddlewareActionStatus claims a new execution with the resourceVersion
// read during preparation. After dispatch, an unrelated metadata edit is safe
// to retry only while the same Action still has our previous receipt.
func UpdateMiddlewareActionStatus(ctx context.Context, cli client.Client, m *v1.MiddlewareAction, previous *v1.MiddlewareActionStatus) error {
	m.Status.ObservedGeneration = m.Generation
	if previous == nil {
		return cli.Status().Update(ctx, m)
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		err := cli.Status().Update(ctx, m)
		if !errors.IsConflict(err) {
			return err
		}
		var now v1.MiddlewareAction
		reader := statusReader(cli)
		if readErr := reader.Get(ctx, client.ObjectKeyFromObject(m), &now); readErr != nil {
			return readErr
		}
		if now.UID == m.UID && now.Generation == m.Generation && equality.Semantic.DeepEqual(now.Status, *previous) {
			m.ResourceVersion = now.ResourceVersion
		}
		return err
	})
}
