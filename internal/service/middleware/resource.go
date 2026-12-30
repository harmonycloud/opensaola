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
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/harmonycloud/opensaola/internal/service/middlewareaction"

	"github.com/harmonycloud/opensaola/internal/service/customresource"

	"github.com/harmonycloud/opensaola/internal/service/middlewarebaseline"
	"github.com/harmonycloud/opensaola/internal/service/synchronizer"
	"github.com/harmonycloud/opensaola/pkg/tools"
	"github.com/harmonycloud/opensaola/pkg/tools/ctxkeys"
	ctrl "sigs.k8s.io/controller-runtime"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/middlewareconfiguration"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"github.com/harmonycloud/opensaola/internal/service/watcher"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func hydrateDeleteContext(ctx context.Context, cli client.Client, m *v1.Middleware) (*v1.MiddlewareBaseline, error) {
	logger := log.FromContext(ctx).WithValues("name", m.Name, "namespace", m.Namespace)
	operator := m.Spec.OperatorBaseline
	configs, labels, annotations := len(m.Spec.Configurations), len(m.Labels), len(m.Annotations)
	logger.Info("start hydrating Middleware delete context",
		"packageName", m.Labels[v1.LabelPackageName], "baseline", m.Spec.Baseline,
		"configurationsCount", configs, "operatorBaseline", operator.Name,
		"gvkName", operator.GvkName, "hasNecessary", len(m.Spec.Necessary.Raw) > 0)

	baseline, err := middlewarebaseline.Get(ctx, cli, m.Spec.Baseline, m.Labels[v1.LabelPackageName])
	if err != nil {
		return nil, fmt.Errorf("get baseline error: %w", err)
	}

	if field, err := mergeBaselineReferences(&baseline, m); err != nil {
		return nil, fmt.Errorf("struct merge %s error: %w", field, err)
	}
	current := &m.Spec.OperatorBaseline
	current.Name = cmp.Or(operator.Name, baseline.Spec.OperatorBaseline.Name)
	current.GvkName = cmp.Or(operator.GvkName, baseline.Spec.OperatorBaseline.GvkName)
	inheritNecessary := len(m.Spec.Necessary.Raw) == 0 && len(baseline.Spec.Necessary.Raw) > 0
	if inheritNecessary {
		// Deletion may need legacy values, but a form definition is never instance data.
		fields, decodeErr := necessaryFields(baseline.Spec.Necessary)
		inheritNecessary = decodeErr == nil && !isRJSFNecessary(fields)
		if inheritNecessary {
			m.Spec.Necessary = *baseline.Spec.Necessary.DeepCopy()
		}
	}

	logger.Info("finished hydrating Middleware delete context",
		"packageName", m.Labels[v1.LabelPackageName], "baseline", m.Spec.Baseline,
		"configurationsBefore", configs, "configurationsAfter", len(m.Spec.Configurations),
		"labelsBefore", labels, "labelsAfter", len(m.Labels),
		"annotationsBefore", annotations, "annotationsAfter", len(m.Annotations),
		"operatorBaselineBefore", operator.Name, "operatorBaselineAfter", current.Name,
		"gvkNameBefore", operator.GvkName, "gvkNameAfter", current.GvkName,
		"operatorBaselineHydrated", operator.Name == "" && current.Name != "",
		"gvkNameHydrated", operator.GvkName == "" && current.GvkName != "",
		"necessaryHydrated", inheritNecessary, "hasNecessaryAfterHydrate", len(m.Spec.Necessary.Raw) > 0,
		"configurationsHydrated", len(m.Spec.Configurations) > configs,
		"labelsHydrated", len(m.Labels) > labels, "annotationsHydrated", len(m.Annotations) > annotations)

	return &baseline, nil
}

func HandleResource(ctx context.Context, cli client.Client, action consts.HandleAction, m *v1.Middleware) error {
	if m == nil {
		return fmt.Errorf("middleware is nil")
	}
	if action != consts.HandleActionDelete && v1.IsMiddlewareReconcileWriteSuspended(m.GetAnnotations(), m.Status.Conditions) {
		log.FromContext(ctx).Info("skipping Middleware child-resource reconciliation because it is suspended",
			"name", m.Name,
			"namespace", m.Namespace,
			"annotation", v1.AnnotationSuspendReconcile,
		)
		return nil
	}
	// Deleting the primary resource needs only its identity.
	if action == consts.HandleActionDelete {
		baseline, err := hydrateDeleteContext(ctx, cli, m)
		if err != nil {
			// An invalid initial reference can fail before there was a publication.
			// Only a missing definition qualifies, never a failed API request.
			if (apierrors.IsNotFound(err) || errors.Is(err, middlewarebaseline.ErrNotFound)) && CanSkipDeleteCleanup(m) {
				log.FromContext(ctx).Info("Skipping cleanup for unpublished Middleware with missing baseline", "baseline", m.Spec.Baseline)
				return nil
			}
			return fmt.Errorf("hydrate delete context error: %w", err)
		}
		log.FromContext(ctx).Info("start executing Middleware delete cleanup",
			"name", m.Name,
			"namespace", m.Namespace,
			"packageName", m.GetLabels()[v1.LabelPackageName],
			"configurationsCount", len(m.Spec.Configurations),
			"baseline", m.Spec.Baseline,
			"operatorBaseline", m.Spec.OperatorBaseline.Name,
			"gvkName", m.Spec.OperatorBaseline.GvkName,
			"deletionTimestamp", m.GetDeletionTimestamp(),
		)
		// A dynamic Configuration with no recorded target may need the same
		// parameters that were available to its baseline reference on publication.
		prepareParameters := func(ctx context.Context, values *tools.TemplateValues, project middlewareconfiguration.DeleteParameterProjection) error {
			rendered := m.DeepCopy()
			if err := mergeMiddlewareParameters(ctx, cli, baseline, rendered); err != nil {
				return err
			}
			if project != nil {
				if err := project(&rendered.Spec.Parameters); err != nil {
					return err
				}
			}
			parameters, err := renderMiddlewareParameters(ctx, &rendered.Spec.Parameters, values)
			values.Parameters = parameters
			return err
		}
		if err := middlewareconfiguration.DeleteTemplateRenderedResources(ctx, cli, m, m, prepareParameters); err != nil {
			return fmt.Errorf("build extra resource error: %w", err)
		}
		// Delete CR (delete-only: only need gvk + name + namespace)
		if err := buildCustomResource(ctx, cli, action, m); err != nil {
			return fmt.Errorf("build cr error: %w", err)
		}
		return nil
	}

	if m.Annotations[v1.AnnotationPendingUpgrade] != "" {
		return publishUpgrade(ctx, cli, action, m)
	}

	rendered := m.DeepCopy()
	rendered.SetGroupVersionKind(v1.GroupVersion.WithKind("Middleware"))
	defer func() { m.Status = rendered.Status }()

	conditionChecked := status.GetCondition(ctx, &rendered.Status.Conditions, v1.CondTypeChecked)
	if conditionChecked.Status != metav1.ConditionTrue {
		return nil
	}
	if err := TemplateParseWithBaseline(ctx, cli, rendered); err != nil {
		return err
	}

	if err := middlewareaction.HandlePreActions(ctx, cli, rendered); err != nil {
		return fmt.Errorf("handle preActions error: %w", err)
	}

	if err := handleExtraResource(ctx, cli, action, rendered); err != nil {
		return fmt.Errorf("build extra resource error: %w", err)
	}

	if err := buildCustomResource(ctx, cli, action, rendered); err != nil {
		return fmt.Errorf("build cr error: %w", err)
	}
	return nil
}

// RenderPrimaryCustomResource renders the effective primary custom resource
// without writing it. It is used by the pause/recovery state machine to take a
// target identity and desired state onto which observed changes are applied.
func RenderPrimaryCustomResource(ctx context.Context, cli client.Client, m *v1.Middleware) (*unstructured.Unstructured, error) {
	return renderPrimaryCustomResource(ctx, cli, m, true)
}

// RenderPrimaryCustomResourceWithoutOverrides renders the current Baseline,
// template, and pure PreAction output before persistent reconcile overrides
// are applied. It is the base against which a new complete override patch is
// generated.
func RenderPrimaryCustomResourceWithoutOverrides(ctx context.Context, cli client.Client, m *v1.Middleware) (*unstructured.Unstructured, error) {
	return renderPrimaryCustomResource(ctx, cli, m, false)
}

func renderPrimaryCustomResource(ctx context.Context, cli client.Client, m *v1.Middleware, applyOverrides bool) (*unstructured.Unstructured, error) {
	if m == nil {
		return nil, fmt.Errorf("middleware is nil")
	}
	rendered := m.DeepCopy()
	if err := renderMiddlewareWithBaseline(ctx, cli, rendered); err != nil {
		return nil, err
	}
	if err := middlewareaction.RenderPreActions(ctx, cli, rendered); err != nil {
		return nil, fmt.Errorf("render pre actions: %w", err)
	}
	cr, err := customresource.GetNeedPublishCustomResource(ctx, cli, rendered)
	if err != nil {
		return nil, err
	}
	if applyOverrides {
		if err := ApplyReconcileOverrides(ctx, cli, m, cr); err != nil {
			return nil, err
		}
	}
	return cr, nil
}

func handleExtraResource(ctx context.Context, cli client.Client, act consts.HandleAction, m *v1.Middleware) error {
	condition := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeBuildExtraResource)
	return middlewareconfiguration.PublishExtraResources(ctx, cli, act, m, condition)
}

// seedInitialCustomResourcePhase persists Creating immediately after the first
// successful primary custom resource apply. SyncCustomResourceV2 takes over
// from this seed once the target resource exposes a derived or native phase.
func seedInitialCustomResourcePhase(ctx context.Context, cli client.Client, action consts.HandleAction, m *v1.Middleware) error {
	if m == nil || action != consts.HandleActionPublish || m.Status.CustomResources.Phase != v1.PhaseUnknown {
		return nil
	}

	effectivePhase := m.Status.CustomResources.Phase
	if err := k8s.PatchMiddlewareStatusFields(ctx, cli, m.Name, m.Namespace, func(s *v1.MiddlewareStatus) {
		// A synchronizer update may have won the race after the primary resource
		// was applied. Do not replace an observed runtime phase with Creating.
		if s.CustomResources.Phase == v1.PhaseUnknown {
			s.CustomResources.Phase = v1.PhaseCreating
		}
		effectivePhase = s.CustomResources.Phase
	}); err != nil {
		return fmt.Errorf("seed initial custom resource phase: %w", err)
	}

	// Keep the reconcile copy consistent with the value that was actually
	// persisted. Later controller status updates deliberately preserve
	// the runtime-owned customResources field.
	m.Status.CustomResources.Phase = effectivePhase
	return nil
}

func deletePrimaryResource(ctx context.Context, cli client.Client, m *v1.Middleware) error {
	gvk, err := customresource.HandleGvk(ctx, cli, m)
	if err != nil {
		return fmt.Errorf("handle gvk error: %w", err)
	}
	cr := new(unstructured.Unstructured)
	cr.SetGroupVersionKind(*gvk)
	cr.SetName(m.Name)
	cr.SetNamespace(m.Namespace)

	// Delete events can be filtered or missed. Retire the local observer even
	// if the API already forgot this resource or the delete must be retried.
	watcher.ReleaseCRWatcherForMiddleware(ctx, m.Namespace, m.Name, cr)
	synchronizer.StopSyncCustomResource(synchronizer.SyncCustomResourceSessionKey(m.Namespace, m.Name))
	if err := apply.DeletePrimaryResource(ctx, cli, m, *gvk); err != nil {
		log.FromContext(ctx).Error(err, "delete custom resource error")
		return err
	}
	return nil
}

func buildCustomResource(ctx context.Context, cli client.Client, action consts.HandleAction, m *v1.Middleware) (err error) {
	condition := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeApplyCluster)
	if action == consts.HandleActionDelete {
		return deletePrimaryResource(ctx, cli, m)
	}
	defer func() {
		if err != nil {
			condition.Failed(ctx, err.Error(), m.Generation)
		} else {
			condition.Success(ctx, m.Generation)
		}
	}()

	cr, err := customresource.GetNeedPublishCustomResource(ctx, cli, m)
	if err != nil {
		return fmt.Errorf("parse cr error: %w", err)
	}
	if err := ApplyReconcileOverrides(ctx, cli, m, cr); err != nil {
		return fmt.Errorf("apply reconcile overrides: %w", err)
	}
	if action != consts.HandleActionPublish && action != consts.HandleActionUpdate {
		return nil
	}
	if policy, ok := v1.ReconcileResumePolicyFor(m.GetAnnotations()); ok && policy == v1.ReconcileResumePolicyMerge && m.Status.ReconcilePause != nil {
		if err := VerifyPausedPrimaryCustomResourceForApply(ctx, cli, m.Status.ReconcilePause, cr); err != nil {
			return fmt.Errorf("verify paused primary custom resource before resume apply: %w", err)
		}
	}
	scheme, schemeErr := ctxkeys.SchemeFrom(ctx)
	if schemeErr != nil {
		return fmt.Errorf("get scheme from context: %w", schemeErr)
	}
	diagnostic := func(cause error, next string, owner status.ObjectRef) error {
		return status.WrapDiagnostic(cause, status.Diagnostic{
			Phase:              status.PhaseRuntimeReconcile,
			Controller:         "middleware",
			Resource:           middlewareObjectRef(m),
			Owner:              owner,
			FailedObject:       status.ObjectRefFromObject(cr, cr.GroupVersionKind()),
			Generation:         m.Generation,
			ObservedGeneration: m.Status.ObservedGeneration,
			Next:               next,
		})
	}
	publicationError := func(cause error, message, next string) error {
		wrapped := diagnostic(cause, next, middlewareObjectRef(m))
		log.FromContext(ctx).Error(wrapped, message, status.DiagnosticLogValues(wrapped)...)
		return wrapped
	}
	if err = ctrl.SetControllerReference(m, cr, scheme); err != nil {
		return publicationError(err, "CustomResource set controller reference error",
			"check the rendered custom resource metadata.ownerReferences and Middleware controller scheme registration")
	}
	if err = apply.NewManagedResourceWriter(cli).Reconcile(ctx, m, cr, ""); err != nil {
		// Do not release a shared watcher here: this reconcile may be a retry
		// after the CR was already published and registered. Membership is
		// released only by the explicit Middleware delete path.
		return publicationError(err, "create or patch custom resource error", fmt.Sprintf(
			"run kubectl describe %s %s -n %s and kubectl get events -n %s --field-selector involvedObject.name=%s",
			strings.ToLower(cr.GetKind()), cr.GetName(), cr.GetNamespace(), cr.GetNamespace(), cr.GetName()))
	}
	if err = seedInitialCustomResourcePhase(ctx, cli, action, m); err != nil {
		return err
	}

	// Start or join the shared namespace/GVK watcher. Membership is tracked by
	// CR name, avoiding component-wide counter resets that could stop another
	// Middleware's watcher.
	if _, _, watcherErr := watcher.EnsureCRWatcher(ctx, cli, cr, m.Name, m.Namespace); watcherErr != nil {
		return diagnostic(watcherErr, "check the dynamic custom-resource watcher registration and informer logs", status.ObjectRef{})
	}

	go syncPrimaryStatus(ctx, cli, cr, m.DeepCopy(), "custom resource sync exited with error")
	return nil
}

func syncPrimaryStatus(ctx context.Context, cli client.Client, cr *unstructured.Unstructured, m *v1.Middleware, message string) {
	if err := synchronizer.SyncCustomResourceV2(ctx, cli, cr, m); err != nil {
		log.FromContext(ctx).Error(err, message, "gvk", cr.GroupVersionKind(), "namespace", cr.GetNamespace(), "name", cr.GetName())
	}
}
