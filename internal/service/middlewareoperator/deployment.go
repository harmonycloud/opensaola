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
	"fmt"

	"github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"github.com/harmonycloud/opensaola/pkg/tools/ctxkeys"
	appsv1 "k8s.io/api/apps/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// buildDeployment publishes or updates the rendered operator Deployment.
func buildDeployment(ctx context.Context, cli client.Client, action consts.HandleAction, m *v1.MiddlewareOperator) (err error) {
	conditionApplyOperator := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeApplyOperator)
	defer func() {
		if err != nil {
			log.FromContext(ctx).Error(err, "build deployment error")
			conditionApplyOperator.Failed(ctx, err.Error(), m.Generation)
		} else {
			log.FromContext(ctx).Info("build deployment finished")
			conditionApplyOperator.Success(ctx, m.Generation)
		}
		errUpdateStatus := k8s.UpdateMiddlewareOperatorStatus(ctx, cli, m)
		if errUpdateStatus != nil {
			log.FromContext(ctx).Error(errUpdateStatus, "update middleware operator status error")
			if err == nil {
				err = errUpdateStatus
			}
		}
	}()

	deployment := new(appsv1.Deployment)
	err = json.Unmarshal(m.Spec.Deployment.Raw, deployment)
	if err != nil {
		return fmt.Errorf("unmarshal deployment error: %w", err)
	}

	if len(deployment.Spec.Template.Spec.Containers) == 0 {
		return nil
	}

	if action != consts.HandleActionPublish && action != consts.HandleActionUpdate {
		return nil
	}
	deployment.Name = m.Name
	deployment.Namespace = m.Namespace
	deployment.Labels = m.Labels
	scheme, err := ctxkeys.SchemeFrom(ctx)
	if err != nil {
		return fmt.Errorf("get scheme from context: %w", err)
	}
	if err := ctrl.SetControllerReference(m, deployment, scheme); err != nil {
		return fmt.Errorf("set controller reference error: %w", err)
	}

	if action == consts.HandleActionPublish {
		log.FromContext(ctx).Info("creating deployment", "name", deployment.Name)
		if err := k8s.CreateDeployment(ctx, cli, deployment); err != nil {
			return fmt.Errorf("create deployment error: %w", err)
		}
		return nil
	}
	if err := k8s.CreateOrPatchDeployment(ctx, cli, deployment); err != nil {
		return fmt.Errorf("update deployment error: %w", err)
	}
	return nil
}

// CompareDeployment compares the Deployment
func CompareDeployment(ctx context.Context, cli client.Client, deployment *appsv1.Deployment, m *v1.MiddlewareOperator) error {
	if m != nil && v1.IsReconcileSuspended(m.GetAnnotations()) {
		log.FromContext(ctx).Info("skipping MiddlewareOperator deployment drift reconciliation because it is suspended",
			"name", m.Name,
			"namespace", m.Namespace,
			"annotation", v1.AnnotationSuspendReconcile,
		)
		return nil
	}
	err := TemplateParseWithBaseline(ctx, cli, m)
	if err != nil {
		return err
	}

	// Get the Deployment as it was at publish time
	var published *appsv1.Deployment
	err = json.Unmarshal(m.Spec.Deployment.Raw, &published)
	if err != nil {
		return fmt.Errorf("unmarshal old deployment error: %w", err)
	}

	return k8s.ReconcileDeploymentSpec(ctx, cli, deployment, published.Spec)
}
