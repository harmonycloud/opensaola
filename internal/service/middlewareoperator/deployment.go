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
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"github.com/harmonycloud/opensaola/pkg/tools/ctxkeys"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Check the primary name before provisioning dependencies. The later
// write performs its own read and identity check to cover concurrent changes.
func checkPrimaryDeployment(ctx context.Context, cli client.Client, m *v1.MiddlewareOperator) error {
	if m.Spec.Deployment == nil {
		return nil
	}
	var want appsv1.Deployment
	if err := json.Unmarshal(m.Spec.Deployment.Raw, &want); err != nil {
		return fmt.Errorf("unmarshal deployment error: %w", err)
	}
	if len(want.Spec.Template.Spec.Containers) == 0 {
		return nil
	}
	live := &appsv1.Deployment{}
	if err := apply.ManagedResourceReader(cli).Get(ctx, client.ObjectKeyFromObject(m), live); err != nil {
		return client.IgnoreNotFound(err)
	}
	live.SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind("Deployment"))
	return apply.VerifyManagedIdentity(m, live)
}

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

	live := &appsv1.Deployment{}
	err = apply.ManagedResourceReader(cli).Get(ctx, client.ObjectKeyFromObject(deployment), live)
	if apierrors.IsNotFound(err) {
		if err = cli.Create(ctx, deployment); err != nil {
			return fmt.Errorf("create deployment error: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("get deployment error: %w", err)
	}
	return reconcileOperatorDeployment(ctx, cli, m, live, deployment.Spec)
}

// Publication, resume and drift repairs use the same ownership and merge rules.
// The update retains the observed UID and resourceVersion. Never retry by name.
func reconcileOperatorDeployment(ctx context.Context, cli client.Client, m *v1.MiddlewareOperator, live *appsv1.Deployment, desired appsv1.DeploymentSpec) error {
	if live == nil || live.Name != m.Name {
		return fmt.Errorf("unexpected primary deployment for %s", client.ObjectKeyFromObject(m))
	}
	live = live.DeepCopy()
	live.SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind("Deployment"))
	if err := apply.VerifyManagedIdentity(m, live); err != nil {
		return err
	}
	return k8s.ReconcileDeploymentSpec(ctx, cli, live, desired, m.Labels)
}

// CompareDeployment compares the Deployment
func CompareDeployment(ctx context.Context, cli client.Client, deployment *appsv1.Deployment, m *v1.MiddlewareOperator) error {
	if m == nil {
		return fmt.Errorf("middleware operator is nil")
	}
	if v1.IsReconcileSuspended(m.GetAnnotations()) {
		log.FromContext(ctx).Info("skipping MiddlewareOperator deployment drift reconciliation because it is suspended",
			"name", m.Name,
			"namespace", m.Namespace,
			"annotation", v1.AnnotationSuspendReconcile,
		)
		return nil
	}
	rendered := m.DeepCopy()
	rendered.SetGroupVersionKind(v1.GroupVersion.WithKind("MiddlewareOperator"))
	err := TemplateParseWithBaseline(ctx, cli, rendered)
	if err != nil {
		return err
	}

	// Get the Deployment as it was at publish time
	var published *appsv1.Deployment
	err = json.Unmarshal(rendered.Spec.Deployment.Raw, &published)
	if err != nil {
		return fmt.Errorf("unmarshal old deployment error: %w", err)
	}

	return reconcileOperatorDeployment(ctx, cli, m, deployment, published.Spec)
}
