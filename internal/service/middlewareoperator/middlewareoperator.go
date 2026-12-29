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
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/harmonycloud/opensaola/internal/service/middlewareaction"
	"github.com/harmonycloud/opensaola/internal/service/middlewareoperatorbaseline"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	"sigs.k8s.io/yaml"

	"github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/middlewareconfiguration"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"github.com/harmonycloud/opensaola/pkg/tools"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const defaultUpgradePackageUnavailableTimeout = 50 * time.Second

/*
File: middlewareOperator.go defines MiddlewareOperator-related operations
including but not limited to: resource fetching, validation, status updates, RBAC generation, deployment generation, field mapping, etc.
*/

func skipNoOperatorResource(ctx context.Context, cli client.Client, m *v1.MiddlewareOperator) error {
	if IsNoOperatorResource(m) {
		m.Status.State = v1.StateAvailable
		return consts.NoOperator
	}
	return nil
}

func IsNoOperatorResource(m *v1.MiddlewareOperator) bool {
	return m != nil && m.Annotations[v1.LabelNoOperator] == "true"
}

// Step1: MiddlewareOperator validation

// Check validates MiddlewareOperator
func Check(ctx context.Context, cli client.Client, m *v1.MiddlewareOperator) error {
	conditionChecked := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeChecked)
	defer func() {
		log.FromContext(ctx).Info("finished validating MiddlewareOperator", "name", m.Name, "namespace", m.Namespace)
	}()
	log.FromContext(ctx).Info("validating MiddlewareOperator", "name", m.Name, "namespace", m.Namespace)

	if skipNoOperatorResource(ctx, cli, m) == nil && m.Spec.Baseline == "" {
		conditionChecked.Failed(ctx, "baseline must not be empty", m.Generation)
	} else {
		conditionChecked.Success(ctx, m.Generation)
	}

	return nil
}

var updatingLocks sync.Map // map[string]*sync.Mutex

func lockOperatorUpgrade(namespace, name string) func() {
	key := namespace + "/" + name
	raw, _ := updatingLocks.LoadOrStore(key, &sync.Mutex{})
	mu, ok := raw.(*sync.Mutex)
	if !ok {
		mu = &sync.Mutex{}
	}
	mu.Lock()
	return mu.Unlock
}

func targetUpgradeBaseline(m *v1.MiddlewareOperator) string {
	if m == nil {
		return ""
	}
	return cmp.Or(m.Annotations[v1.LabelBaseline], m.Spec.Baseline)
}

func packageUnavailableMessage(targetVersion, reason string) string {
	return fmt.Sprintf("waiting for upgrade target package to be ready: version=%s, reason=%s", targetVersion, reason)
}

func markPackageUnavailable(ctx context.Context, conditionUpdating *status.Condition, targetVersion, reason string, og int64) error {
	if conditionUpdating == nil || conditionUpdating.Condition == nil {
		return consts.ErrPackageNotReady
	}
	message := packageUnavailableMessage(targetVersion, reason)
	if conditionUpdating.Status != metav1.ConditionUnknown || !strings.Contains(conditionUpdating.Message, fmt.Sprintf("version=%s,", targetVersion)) {
		conditionUpdating.Status = metav1.ConditionUnknown
		conditionUpdating.LastTransitionTime = metav1.Now()
	}
	conditionUpdating.ObservedGeneration = og
	conditionUpdating.Reason = "PackageNotReady"
	conditionUpdating.Message = message
	if time.Since(conditionUpdating.LastTransitionTime.Time) < defaultUpgradePackageUnavailableTimeout {
		log.FromContext(ctx).Info("upgrade target package temporarily unavailable", "warning", true, "message", message)
		return consts.ErrPackageNotReady
	}
	return fmt.Errorf("%w: %s, timeout=%s", consts.ErrPackageUnavailableExceeded, message, defaultUpgradePackageUnavailableTimeout)
}

func ReplacePackage(ctx context.Context, cli client.Client, m *v1.MiddlewareOperator) (retErr error) {
	if _, ok := m.GetAnnotations()[v1.LabelUpdate]; !ok {
		return nil
	}
	unlock := lockOperatorUpgrade(m.Namespace, m.Name)
	defer unlock()
	mo, err := k8s.GetMiddlewareOperator(ctx, cli, m.Name, m.Namespace)
	if err != nil {
		return fmt.Errorf("failed to get MiddlewareOperator: %w", err)
	}
	if _, ok := mo.GetAnnotations()[v1.LabelUpdate]; !ok {
		log.FromContext(ctx).V(1).Info("upgrade annotation already cleared on cluster MiddlewareOperator, skipping", "namespace", m.Namespace, "name", m.Name)
		m.Annotations = annotationsWithoutUpgradeRequest(m.Annotations)
		return nil
	}
	conditionChecked := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeChecked)
	conditionUpdating := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeUpdating)
	targetVersion := m.Annotations[v1.LabelUpdate]
	// Preserve the waiting window across reconciles, including older controllers' messages.
	if conditionUpdating.Status != metav1.ConditionUnknown || !strings.Contains(conditionUpdating.Message, fmt.Sprintf("version=%s,", targetVersion)) {
		status.BeginUpgrade(m, &m.Status.Conditions, m.Status.State)
	}
	m.Status.State = v1.StateUpdating
	if err := k8s.UpdateMiddlewareOperatorStatus(ctx, cli, m); err != nil {
		return err
	}
	defer func() {
		switch {
		case errors.Is(retErr, consts.ErrPackageNotReady):
			status.SetUpdating(m, &m.Status.Conditions, "PackageNotReady", conditionUpdating.Message)
		case retErr != nil:
			log.FromContext(ctx).Error(retErr, "failed to upgrade MiddlewareOperator")
			status.FailUpgrade(m, &m.Status.Conditions, retErr)
		}
		if updateErr := k8s.UpdateMiddlewareOperatorStatus(ctx, cli, m); updateErr != nil {
			log.FromContext(ctx).Error(updateErr, "failed to update MiddlewareOperator status during upgrade")
			retErr = updateErr
			return
		}
		if errors.Is(retErr, consts.ErrPackageInstallFailed) || errors.Is(retErr, consts.ErrPackageUnavailableExceeded) {
			if err := patchUpgradeOwner(ctx, cli, m, func(live *v1.MiddlewareOperator) {
				live.Annotations = annotationsWithoutUpgradeRequest(live.Annotations)
				delete(live.Annotations, v1.AnnotationPendingUpgrade)
			}); err != nil {
				retErr = err
			}
		}
	}()

	log.FromContext(ctx).Info("upgrading MiddlewareOperator", "name", m.Name, "namespace", m.Namespace)
	if conditionChecked.Status != metav1.ConditionTrue {
		return fmt.Errorf("operator validation failed: %s", conditionChecked.Message)
	}
	unavailable := func(reason string) error {
		return markPackageUnavailable(ctx, conditionUpdating, targetVersion, reason, m.Generation)
	}

	mp, err := packages.ListCompatibleMiddlewarePackages(ctx, cli, client.MatchingLabels{
		v1.LabelComponent:      m.Labels[v1.LabelComponent],
		v1.LabelPackageVersion: targetVersion,
	})
	if err != nil {
		return err
	}
	if len(mp) != 1 {
		return unavailable(fmt.Sprintf("failed to get new package: expected 1 package but got %d", len(mp)))
	}
	packageName := mp[0].Name

	enabled, installErr, statusErr := packages.GetInstallStatus(ctx, cli, packageName)
	if statusErr != nil {
		return unavailable(fmt.Sprintf("failed to get target package status: %v", statusErr))
	}
	if !enabled {
		if installErr != "" {
			return fmt.Errorf("%w: %s", consts.ErrPackageInstallFailed, installErr)
		}
		return unavailable(fmt.Sprintf("target package not ready: enabled=%t", enabled))
	}

	targetBaseline := targetUpgradeBaseline(m)
	if skipNoOperatorResource(ctx, cli, m) == nil {
		if _, err := packages.GetMiddlewareOperatorBaseline(ctx, cli, targetBaseline, packageName); err != nil {
			return err
		}
	}

	// Recheck the target before the switch. Keep the current spec and metadata
	// intact until the API confirms the patch, including on conflict retries.
	pkg, err := packages.Get(ctx, cli, packageName)
	switch {
	case err != nil:
		return unavailable(fmt.Sprintf("failed to re-fetch package after switching: %v", err))
	case pkg == nil:
		return unavailable("package is nil after switching to new package")
	case !pkg.Enabled:
		return unavailable(fmt.Sprintf("package still not enabled after switching: %s", packageName))
	}

	nextSpec := v1.MiddlewareOperatorSpec{
		Globe:      m.Spec.Globe,
		PreActions: m.Spec.PreActions,
		Baseline:   targetBaseline,
	}
	nextLabels := make(map[string]string, len(m.Labels)+2)
	maps.Copy(nextLabels, m.Labels)
	nextLabels[v1.LabelPackageVersion] = targetVersion
	nextLabels[v1.LabelPackageName] = packageName
	publication := status.UpgradePublication{
		SourceVersion: m.Labels[v1.LabelPackageVersion],
		Target:        status.UpgradeTarget{Package: packageName, Version: targetVersion, Baseline: targetBaseline},
	}
	if err := startUpgradePublication(ctx, cli, m, nextSpec, nextLabels, publication); err != nil {
		return err
	}
	status.SetUpdating(m, &m.Status.Conditions, "PublishingResources", "publishing resources")
	if _, refreshErr := k8s.GetMiddlewareOperator(ctx, cli, m.Name, m.Namespace); refreshErr != nil {
		log.FromContext(ctx).Info("failed to refresh MiddlewareOperator cache", "warning", true, "namespace", m.Namespace, "name", m.Name, "err", refreshErr)
	}
	return nil
}

func handleExtraResource(ctx context.Context, cli client.Client, act consts.HandleAction, m *v1.MiddlewareOperator) error {
	condition := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeBuildExtraResource)
	if act == consts.HandleActionDelete {
		return middlewareconfiguration.DeleteTemplateRenderedResources(ctx, cli, m, m, nil)
	}
	return middlewareconfiguration.PublishExtraResources(ctx, cli, act, m, condition)
}

// HandleResource handles resources
func HandleResource(ctx context.Context, cli client.Client, action consts.HandleAction, m *v1.MiddlewareOperator) error {
	if m == nil {
		return fmt.Errorf("middleware operator is nil")
	}
	rendered := m.DeepCopy()
	rendered.SetGroupVersionKind(v1.GroupVersion.WithKind("MiddlewareOperator"))
	defer func() { m.Status = rendered.Status }()
	if action != consts.HandleActionDelete && v1.IsReconcileSuspended(rendered.GetAnnotations()) {
		log.FromContext(ctx).Info("skipping MiddlewareOperator child-resource reconciliation because it is suspended",
			"name", rendered.Name,
			"namespace", rendered.Namespace,
			"annotation", v1.AnnotationSuspendReconcile,
		)
		return nil
	}
	if action == consts.HandleActionDelete && IsNoOperatorResource(rendered) {
		return nil
	}
	if err := skipNoOperatorResource(ctx, cli, rendered); err != nil {
		return err
	}

	if action == consts.HandleActionDelete {
		if err := hydrateDeleteContext(ctx, cli, rendered); err != nil {
			return fmt.Errorf("hydrate delete context error: %w", err)
		}
		// Delete path: avoid relying on full template rendering (only need to locate name/namespace)
		if err := handleExtraResource(ctx, cli, action, rendered); err != nil {
			return err
		}
		// RBAC deletion is best-effort (historical behavior: delete does not report condition)
		if err := handleRBAC(ctx, cli, action, rendered); err != nil {
			log.FromContext(ctx).Info("MiddlewareOperator failed to delete RBAC, continuing with subsequent cleanup",
				"warning", true,
				"name", rendered.Name,
				"namespace", rendered.Namespace,
				"packageName", rendered.GetLabels()[v1.LabelPackageName],
				"permissionScope", rendered.Spec.PermissionScope,
				"permissions", len(rendered.Spec.Permissions),
				"err", err.Error(),
			)
		}
		// Deployment deletion only needs name/namespace
		if err := apply.DeletePrimaryResource(ctx, cli, rendered, appsv1.SchemeGroupVersion.WithKind("Deployment")); err != nil {
			return fmt.Errorf("delete deployment error: %w", err)
		}
		return nil
	}

	conditionChecked := status.GetCondition(ctx, &rendered.Status.Conditions, v1.CondTypeChecked)
	if conditionChecked.Status != metav1.ConditionTrue {
		return nil
	}
	if err := TemplateParseWithBaseline(ctx, cli, rendered); err != nil {
		log.FromContext(ctx).Error(err, "template parse with baseline error")
		return err
	}
	if err := checkPrimaryDeployment(ctx, cli, rendered); err != nil {
		status.GetCondition(ctx, &rendered.Status.Conditions, v1.CondTypeApplyOperator).Failed(ctx, err.Error(), rendered.Generation)
		return err
	}
	if err := handleExtraResource(ctx, cli, action, rendered); err != nil {
		log.FromContext(ctx).Error(err, "publish extra resource error")
		return err
	}
	if err := handleRBAC(ctx, cli, action, rendered); err != nil {
		log.FromContext(ctx).Error(err, "build rbac error")
		return err
	}
	if err := buildDeployment(ctx, cli, action, rendered); err != nil {
		return fmt.Errorf("build deployment error: %w", err)
	}
	return nil
}

func hydrateDeleteContext(ctx context.Context, cli client.Client, m *v1.MiddlewareOperator) error {
	logger := log.FromContext(ctx).WithValues("name", m.Name, "namespace", m.Namespace)
	scope := m.Spec.PermissionScope
	inheritScope := scope == "" || scope == v1.PermissionScopeUnknown
	hasGlobe := func() bool { return m.Spec.Globe != nil && len(m.Spec.Globe.Raw) > 0 }
	configs, permissions := len(m.Spec.Configurations), len(m.Spec.Permissions)
	labels, annotations := len(m.Labels), len(m.Annotations)
	logger.Info("start hydrating MiddlewareOperator delete context",
		"packageName", m.Labels[v1.LabelPackageName], "baseline", m.Spec.Baseline,
		"configurationsCount", configs, "permissionsCount", permissions,
		"permissionScope", scope, "hasGlobe", hasGlobe())

	baseline, err := middlewareoperatorbaseline.Get(ctx, cli, m.Spec.Baseline, m.Labels[v1.LabelPackageName])
	if err != nil {
		return fmt.Errorf("get baseline error: %w", err)
	}

	if err = tools.StructMerge(&baseline.Spec.Configurations, &m.Spec.Configurations, tools.StructMergeArrayType); err != nil {
		return fmt.Errorf("struct merge configurations error: %w", err)
	}

	if err = tools.StructMerge(&baseline.Spec.Permissions, &m.Spec.Permissions, tools.StructMergeArrayType); err != nil {
		return fmt.Errorf("struct merge permissions error: %w", err)
	}

	// Permission templates must see the owner's original Globe and metadata.
	values, err := tools.GetTemplateValues(ctx, m)
	if err != nil {
		return fmt.Errorf("get template values for permission rendering: %w", err)
	}
	for i := range m.Spec.Permissions {
		perm := &m.Spec.Permissions[i]
		if !strings.Contains(perm.ServiceAccountName, "{{") {
			continue
		}
		rendered, err := tools.TemplateParse(ctx, perm.ServiceAccountName, values)
		if err != nil {
			log.FromContext(ctx).Info("render permission ServiceAccountName failed", "warning", true, "err", err)
			continue
		}
		perm.ServiceAccountName = strings.TrimSpace(rendered)
	}

	if field, err := packages.MergeBaselineMetadata(&baseline.ObjectMeta, &m.ObjectMeta); err != nil {
		return fmt.Errorf("struct merge %s error: %w", field, err)
	}
	if inheritScope {
		m.Spec.PermissionScope = baseline.Spec.PermissionScope
	}
	inheritGlobe := !hasGlobe() && baseline.Spec.Globe != nil
	if inheritGlobe {
		m.Spec.Globe = baseline.Spec.Globe.DeepCopy()
	}

	logger.Info("finished hydrating MiddlewareOperator delete context",
		"packageName", m.Labels[v1.LabelPackageName], "baseline", m.Spec.Baseline,
		"configurationsBefore", configs, "configurationsAfter", len(m.Spec.Configurations),
		"permissionsBefore", permissions, "permissionsAfter", len(m.Spec.Permissions),
		"labelsBefore", labels, "labelsAfter", len(m.Labels),
		"annotationsBefore", annotations, "annotationsAfter", len(m.Annotations),
		"permissionScopeBefore", scope, "permissionScopeAfter", m.Spec.PermissionScope,
		"permissionScopeHydrated", inheritScope && m.Spec.PermissionScope != "",
		"globeHydrated", inheritGlobe, "hasGlobeAfterHydrate", hasGlobe(),
		"configurationsHydrated", len(m.Spec.Configurations) > configs,
		"permissionsHydrated", len(m.Spec.Permissions) > permissions,
		"labelsHydrated", len(m.Labels) > labels, "annotationsHydrated", len(m.Annotations) > annotations)

	return nil
}

func TemplateParseWithBaseline(ctx context.Context, cli client.Client, m *v1.MiddlewareOperator) error {
	if err := renderOperatorWithBaseline(ctx, cli, m); err != nil {
		return err
	}
	if err := middlewareaction.HandlePreActions(ctx, cli, m); err != nil {
		return fmt.Errorf("handle preActions error: %w", err)
	}
	return nil
}

func renderOperatorWithBaseline(ctx context.Context, cli client.Client, m *v1.MiddlewareOperator) error {
	// Get the associated baseline template
	baseline, err := middlewareoperatorbaseline.Get(ctx, cli, m.Spec.Baseline, m.Labels[v1.LabelPackageName])
	if err != nil {
		return fmt.Errorf("get baseline error: %w", err)
	}

	if err := tools.StructMerge(&baseline.Spec, &m.Spec, tools.StructMergeMapType); err != nil {
		return fmt.Errorf("struct merge error: %w", err)
	}

	if err := tools.StructMerge(&baseline.Labels, &m.Labels, tools.StructMergeMapType); err != nil {
		return fmt.Errorf("struct merge error: %w", err)
	}

	if err := middlewareaction.MergePreActions(m, baseline.Spec.PreActions); err != nil {
		return err
	}

	templateValues, err := tools.GetTemplateValues(ctx, m)
	if err != nil {
		return fmt.Errorf("get template values error: %w", err)
	}

	specBytes, err := yaml.Marshal(m.Spec)
	if err != nil {
		return fmt.Errorf("marshal spec error: %w", err)
	}

	parse, err := tools.TemplateParse(ctx, string(tools.ProcessYAMLGoTemp(specBytes)), templateValues)
	if err != nil {
		return fmt.Errorf("template parse error: %w", err)
	}

	if err := yaml.Unmarshal([]byte(parse), &m.Spec); err != nil {
		return fmt.Errorf("unmarshal spec error: %w", err)
	}

	return nil
}
