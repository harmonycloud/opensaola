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
	"slices"
	"strings"
	"sync"

	"sigs.k8s.io/yaml"

	"github.com/harmonycloud/opensaola/internal/service/middlewareaction"
	"github.com/harmonycloud/opensaola/internal/service/middlewarebaseline"
	"github.com/harmonycloud/opensaola/internal/service/middlewareconfiguration"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	"github.com/harmonycloud/opensaola/pkg/tools"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Check validates Middleware
func Check(ctx context.Context, cli client.Client, m *v1.Middleware) error {
	defer func() {
		log.FromContext(ctx).Info("finished validating Middleware", "name", m.Name, "namespace", m.Namespace)
	}()
	log.FromContext(ctx).Info("validating Middleware", "name", m.Name, "namespace", m.Namespace)

	conditionChecked := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeChecked)
	if conditionChecked.Status != metav1.ConditionTrue || conditionChecked.ObservedGeneration < m.Generation {
		conditionChecked.Success(ctx, m.Generation)
	}
	return nil
}

var updatingLocker sync.Mutex

func targetUpgradeBaseline(m *v1.Middleware) string {
	if m == nil {
		return ""
	}
	return cmp.Or(m.Annotations[v1.LabelBaseline], m.Spec.Baseline)
}

func middlewareObjectRef(m *v1.Middleware) status.ObjectRef {
	if m == nil {
		return status.ObjectRef{APIVersion: v1.GroupVersion.String(), Kind: "Middleware"}
	}
	return status.ObjectRef{
		APIVersion: v1.GroupVersion.String(),
		Kind:       "Middleware",
		Namespace:  m.Namespace,
		Name:       m.Name,
	}
}

func missingNecessaryDiagnostic(m *v1.Middleware, baseline v1.MiddlewareBaseline, fieldPath, expected, actual string) error {
	return &status.Diagnostic{
		Phase:              status.PhaseConfigValidation,
		Controller:         "middleware",
		Resource:           middlewareObjectRef(m),
		FieldPath:          fieldPath,
		Expected:           expected,
		Actual:             actual,
		Generation:         m.Generation,
		ObservedGeneration: m.Status.ObservedGeneration,
		Cause:              fmt.Errorf("required parameter missing: %s", fieldPath),
		Next: fmt.Sprintf(
			"set %s on Middleware %s/%s or provide a default in MiddlewareBaseline %s/%s spec.necessary",
			fieldPath,
			m.Namespace,
			m.Name,
			m.Labels[v1.LabelPackageName],
			baseline.Name,
		),
	}
}

func missingNecessaryFieldPath(required, actual map[string]any, prefix string) (fieldPath, expected, actualValue string, missing bool) {
	for key, requiredValue := range required {
		if slices.Contains(NecessaryIgnore, key) {
			continue
		}

		path := prefix + "." + key
		actualNested, ok := actual[key]
		if !ok {
			return path, "present", "missing", true
		}

		requiredMap, requiredIsMap := requiredValue.(map[string]any)
		if !requiredIsMap {
			continue
		}

		actualMap, actualIsMap := actualNested.(map[string]any)
		if !actualIsMap {
			return path, "object", fmt.Sprintf("%T", actualNested), true
		}
		if nestedPath, nestedExpected, nestedActual, nestedMissing := missingNecessaryFieldPath(requiredMap, actualMap, path); nestedMissing {
			return nestedPath, nestedExpected, nestedActual, true
		}
	}
	return "", "", "", false
}

var errInvalidUpgradeNecessary = errors.New("target baseline rejected necessary")

// IsUpgradeRejected distinguishes a terminal request from a retryable read or publication failure.
func IsUpgradeRejected(err error) bool {
	return errors.Is(err, consts.ErrPackageInstallFailed) || errors.Is(err, errInvalidUpgradeNecessary)
}

func ReplacePackage(ctx context.Context, cli client.Client, m *v1.Middleware) (retErr error) {
	if _, ok := m.Annotations[v1.LabelUpdate]; !ok {
		return nil
	}
	updatingLocker.Lock()
	defer updatingLocker.Unlock()
	live, err := k8s.GetMiddleware(ctx, cli, m.Name, m.Namespace)
	if err != nil {
		return fmt.Errorf("failed to get Middleware: %w", err)
	}
	if _, ok := live.Annotations[v1.LabelUpdate]; !ok {
		return errors.New("no upgrade annotation found, skipping")
	}
	conditionChecked := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeChecked)
	status.BeginUpgrade(m, &m.Status.Conditions, m.Status.State)
	m.Status.State = v1.StateUpdating
	if err := k8s.UpdateMiddlewareStatus(apply.WithMiddlewareUpgrade(ctx, m), cli, m); err != nil {
		return err
	}
	defer func() {
		switch {
		case errors.Is(retErr, consts.ErrPackageNotReady):
			status.SetUpdating(m, &m.Status.Conditions, "PackageNotReady", "waiting for target package")
		case retErr != nil:
			log.FromContext(ctx).Error(retErr, "failed to upgrade Middleware")
			status.FailUpgrade(m, &m.Status.Conditions, retErr)
		}
		if updateErr := k8s.UpdateMiddlewareStatus(apply.WithMiddlewareUpgrade(ctx, m), cli, m); updateErr != nil {
			log.FromContext(ctx).Error(updateErr, "failed to update Middleware status during upgrade")
			retErr = updateErr
			return
		}
		// Consume a rejected request only after its failure is durable.
		if IsUpgradeRejected(retErr) {
			if err := patchUpgradeOwner(ctx, cli, m, func(live *v1.Middleware) {
				delete(live.Annotations, v1.LabelUpdate)
				delete(live.Annotations, v1.LabelBaseline)
			}); err != nil {
				retErr = err
			}
		}
	}()

	log.FromContext(ctx).Info("upgrading Middleware", "name", m.Name, "namespace", m.Namespace)
	if conditionChecked.Status != metav1.ConditionTrue {
		return fmt.Errorf("middleware validation failed: %s", conditionChecked.Message)
	}

	mp, err := packages.ListCompatibleMiddlewarePackages(ctx, cli, client.MatchingLabels{
		v1.LabelComponent:      m.Labels[v1.LabelComponent],
		v1.LabelPackageVersion: m.Annotations[v1.LabelUpdate],
	})
	if err != nil {
		return err
	}

	if len(mp) != 1 {
		return fmt.Errorf("failed to get new package: expected 1 package but got %d", len(mp))
	}

	packageName := mp[0].Name
	targetBaseline := targetUpgradeBaseline(m)
	log.FromContext(ctx).Info("upgrading in progress", "name", m.Name, "namespace", m.Namespace, "package", packageName, "version", m.Annotations[v1.LabelUpdate], "baseline", targetBaseline)

	// Do not continue parsing/switching baseline when package is not ready: avoid tight loop stuck in Updating state.
	enabled, installErr, statusErr := packages.GetInstallStatus(ctx, cli, packageName)
	if statusErr != nil || (!enabled && installErr == "") {
		return consts.ErrPackageNotReady
	}
	if !enabled {
		return fmt.Errorf("%w: %s", consts.ErrPackageInstallFailed, installErr)
	}
	baseline, err := packages.GetMiddlewareBaseline(ctx, cli, targetBaseline, packageName)
	if err != nil {
		return err
	}
	log.FromContext(ctx).Info("upgrading [querying baseline]", "name", m.Name, "namespace", m.Namespace, "package", packageName, "version", m.Annotations[v1.LabelUpdate], "baseline", baseline.Name)

	pkg, pkgErr := packages.Get(ctx, cli, packageName)
	if pkgErr != nil || pkg == nil || !pkg.Enabled {
		return consts.ErrPackageNotReady
	}
	// After checking package membership, resolve the same definition as the
	// renderer. A live baseline can override the packaged form.
	selected, err := middlewarebaseline.Get(ctx, cli, baseline.Name, packageName)
	if err != nil {
		return err
	}
	fields, err := necessaryFields(selected.Spec.Necessary)
	if err != nil {
		return err
	}
	if isRJSFNecessary(fields) {
		if err := validateRJSFNecessary(m, &selected, fields); err != nil {
			return fmt.Errorf("%w %s/%s: %w", errInvalidUpgradeNecessary, packageName, baseline.Name, err)
		}
	}
	target := status.UpgradeTarget{Package: packageName, Version: m.Annotations[v1.LabelUpdate], Baseline: baseline.Name}
	if err := startUpgradePublication(ctx, cli, m, status.UpgradePublication{SourceVersion: m.Labels[v1.LabelPackageVersion], Target: target}); err != nil {
		return err
	}
	status.SetUpdating(m, &m.Status.Conditions, "PublishingResources", "publishing resources")
	log.FromContext(ctx).Info("Middleware package switched", "package", packageName)
	return nil
}

var NecessaryIgnore = []string{
	"repository",
}

// TemplateParseWithBaseline parses and merges templates with the baseline
func TemplateParseWithBaseline(ctx context.Context, cli client.Client, m *v1.Middleware) (err error) {
	conditionTemplateParseWithBaseline := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeTemplateParseWithBaseline)
	defer func() {
		if err != nil {
			err = status.WrapDiagnostic(err, status.Diagnostic{
				Phase:              status.PhaseTemplateRender,
				Controller:         "middleware",
				Resource:           middlewareObjectRef(m),
				Generation:         m.Generation,
				ObservedGeneration: m.Status.ObservedGeneration,
				Next: fmt.Sprintf(
					"check Middleware %s/%s, MiddlewareBaseline %s/%s, and rendered template inputs under spec.parameters/spec.configurations",
					m.Namespace,
					m.Name,
					m.Labels[v1.LabelPackageName],
					m.Spec.Baseline,
				),
			})
			log.FromContext(ctx).Error(err, "TemplateParseWithBaseline error", status.DiagnosticLogValues(err)...)
			conditionTemplateParseWithBaseline.Failed(ctx, err.Error(), m.Generation)
		} else {
			log.FromContext(ctx).Info("TemplateParseWithBaseline finished")
			conditionTemplateParseWithBaseline.Success(ctx, m.Generation)
		}
	}()
	return renderMiddlewareWithBaseline(ctx, cli, m)
}

// Publication and deletion inherit the same references and metadata.
// Return the failing field for the more specific deletion diagnostic.
func mergeBaselineReferences(base *v1.MiddlewareBaseline, m *v1.Middleware) (string, error) {
	if err := tools.StructMerge(&base.Spec.Configurations, &m.Spec.Configurations, tools.StructMergeArrayType); err != nil {
		return "configurations", err
	}
	return packages.MergeBaselineMetadata(&base.ObjectMeta, &m.ObjectMeta)
}

// renderMiddlewareWithBaseline performs the Baseline merge and template
// rendering without writing status or child resources. Callers that need
// normal reconciliation semantics should use TemplateParseWithBaseline; pause
// snapshot/adoption code uses this helper only on a Middleware DeepCopy.
func renderMiddlewareWithBaseline(ctx context.Context, cli client.Client, m *v1.Middleware) error {

	// Get the baseline template
	baseline, err := middlewarebaseline.Get(ctx, cli, m.Spec.Baseline, m.Labels[v1.LabelPackageName])
	if err != nil {
		return fmt.Errorf("get baseline error: %w", err)
	}

	if err := mergeMiddlewareParameters(ctx, cli, &baseline, m); err != nil {
		return fmt.Errorf("struct merge error: %w", err)
	}

	if _, err := mergeBaselineReferences(&baseline, m); err != nil {
		return fmt.Errorf("struct merge error: %w", err)
	}

	// Publication metadata belongs exclusively to the MID.
	delete(m.Annotations, v1.AnnotationPendingUpgrade)

	if err := middlewareaction.MergePreActions(m, baseline.Spec.PreActions); err != nil {
		return err
	}

	if err := validateMiddlewareNecessary(m, &baseline); err != nil {
		return err
	}

	templateValues, err := tools.GetTemplateValues(ctx, m)
	if err != nil {
		return fmt.Errorf("get template values error: %w", err)
	}

	parameters, err := renderMiddlewareParameters(ctx, &m.Spec.Parameters, templateValues)
	if err != nil {
		return err
	}

	preActionsYamlBytes, err := yaml.Marshal(m.Spec.PreActions)
	if err != nil {
		return fmt.Errorf("marshal pre actions error: %w", err)
	}

	preActionsParse, err := tools.TemplateParse(ctx, string(preActionsYamlBytes), templateValues)
	if err != nil {
		return fmt.Errorf("template parse error: %w", err)
	}

	if err := yaml.Unmarshal([]byte(preActionsParse), &m.Spec.PreActions); err != nil {
		return fmt.Errorf("unmarshal pre actions error: %w", err)
	}

	templateValues.Parameters = parameters
	configurations, err := middlewareconfiguration.RenderConfigurationReferences(ctx, m.Spec.Configurations, templateValues)
	if err != nil {
		return err
	}
	m.Spec.Configurations = configurations

	// Render only baseline-sourced template entries so user or system annotations containing Go template syntax (e.g. kubectl last-applied-configuration) are preserved verbatim.
	if err := renderBaselineMetadataMap(ctx, m.Labels, baseline.Labels, templateValues); err != nil {
		return err
	}
	return renderBaselineMetadataMap(ctx, m.Annotations, baseline.Annotations, templateValues)
}

func renderBaselineMetadataMap(ctx context.Context, dst, baselineSrc map[string]string, templateValues *tools.TemplateValues) error {
	for k, baselineVal := range baselineSrc {
		val, ok := dst[k]
		if !ok || val != baselineVal || !strings.Contains(val, "{{") {
			continue
		}
		rendered, err := tools.TemplateParse(ctx, val, templateValues)
		if err != nil {
			return fmt.Errorf("template parse error: %w", err)
		}
		dst[k] = rendered
	}
	return nil
}
