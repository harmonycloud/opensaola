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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"sigs.k8s.io/yaml"

	"github.com/harmonycloud/opensaola/internal/service/middlewarebaseline"
	"github.com/harmonycloud/opensaola/internal/service/middlewareconfiguration"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	"github.com/harmonycloud/opensaola/pkg/tools"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"k8s.io/apimachinery/pkg/api/meta"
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
		err := k8s.UpdateMiddlewareStatus(ctx, cli, m)
		if err != nil {
			return fmt.Errorf("failed to update Middleware status: %w", err)
		}
	}
	return nil
}

var updatingLocker sync.Mutex

func targetUpgradeBaseline(m *v1.Middleware) string {
	if m == nil {
		return ""
	}
	if baseline := m.GetAnnotations()[v1.LabelBaseline]; baseline != "" {
		return baseline
	}
	return m.Spec.Baseline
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
		isIgnore := false
		for _, ignore := range NecessaryIgnore {
			if key == ignore {
				isIgnore = true
				break
			}
		}
		if isIgnore {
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

func ReplacePackage(ctx context.Context, cli client.Client, m *v1.Middleware) (retErr error) {
	// If the upgrade annotation exists, start the upgrade flow
	_, ok := m.GetAnnotations()[v1.LabelUpdate]
	if ok {
		updatingLocker.Lock()
		defer updatingLocker.Unlock()
		mo, err := k8s.GetMiddleware(ctx, cli, m.Name, m.Namespace)
		if err != nil {
			return fmt.Errorf("failed to get Middleware: %w", err)
		}
		if _, ok = mo.GetAnnotations()[v1.LabelUpdate]; !ok {
			return errors.New("no upgrade annotation found, skipping")
		}
		conditionChecked := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeChecked)
		conditionUpdating := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeUpdating)
		if conditionUpdating.Status == metav1.ConditionTrue {
			meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
				Type: v1.CondTypeUpdating, Status: metav1.ConditionUnknown, Reason: v1.CondReasonIniting,
				Message: "Checking target package", ObservedGeneration: m.Generation,
			})
		}
		m.Status.State = v1.StateUpdating
		err = k8s.UpdateMiddlewareStatus(k8s.WithMiddlewareUpgrade(ctx, m), cli, m)
		if err != nil {
			return err
		}
		defer func() {
			switch {
			case errors.Is(retErr, consts.ErrPackageNotReady):
				meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
					Type: v1.CondTypeUpdating, Status: metav1.ConditionUnknown, Reason: "PackageNotReady",
					Message:            fmt.Sprintf("Waiting for target package version %q to be ready", m.Annotations[v1.LabelUpdate]),
					ObservedGeneration: m.Generation,
				})
			case retErr != nil:
				log.FromContext(ctx).Error(retErr, "failed to upgrade Middleware")
				conditionUpdating.Failed(ctx, retErr.Error(), m.Generation)
			}
			if updateErr := k8s.UpdateMiddlewareStatus(k8s.WithMiddlewareUpgrade(ctx, m), cli, m); updateErr != nil {
				log.FromContext(ctx).Error(updateErr, "failed to update Middleware status during upgrade")
				if retErr == nil {
					retErr = updateErr
				}
			}
		}()

		log.FromContext(ctx).Info("upgrading Middleware", "name", m.Name, "namespace", m.Namespace)
		if conditionChecked.Status == metav1.ConditionTrue {
			// Get the new package
			var mp []v1.MiddlewarePackage
			mp, err = packages.ListCompatibleMiddlewarePackages(ctx, cli, client.MatchingLabels{
				v1.LabelComponent:      m.Labels[v1.LabelComponent],
				v1.LabelPackageVersion: m.Annotations[v1.LabelUpdate],
			})
			if err != nil {
				return err
			}

			if len(mp) != 1 {
				err = fmt.Errorf("failed to get new package: expected 1 package but got %d", len(mp))
				return err
			}

			targetBaseline := targetUpgradeBaseline(m)
			log.FromContext(ctx).Info("upgrading in progress", "name", m.Name, "namespace", m.Namespace, "package", mp[0].Name, "version", m.Annotations[v1.LabelUpdate], "baseline", targetBaseline)

			// Do not continue parsing/switching baseline when package is not ready: avoid tight loop stuck in Updating state.
			enabled, installErr, statusErr := packages.GetInstallStatus(ctx, cli, mp[0].Name)
			if statusErr != nil || !enabled {
				if statusErr == nil && installErr != "" {
					// Terminal failure: package content installation failed (e.g., invalid resource naming). Mark upgrade as failed and clear upgrade annotation to avoid 5s requeue spam.
					err = fmt.Errorf("%w: %s", consts.ErrPackageInstallFailed, installErr)
					if patchErr := patchUpgradeOwner(ctx, cli, m, func(live *v1.Middleware) {
						delete(live.Annotations, v1.LabelUpdate)
					}); patchErr != nil {
						return patchErr
					}
					return err
				}
				return consts.ErrPackageNotReady
			}

			// Parse the new package
			var baseline *v1.MiddlewareBaseline
			baseline, err = packages.GetMiddlewareBaseline(ctx, cli, targetBaseline, mp[0].Name)
			if err != nil {
				return err
			}
			log.FromContext(ctx).Info("upgrading [querying baseline]", "name", m.Name, "namespace", m.Namespace, "package", mp[0].Name, "version", m.Annotations[v1.LabelUpdate], "baseline", baseline.Name)

			pkg, pkgErr := packages.Get(ctx, cli, mp[0].Name)
			if pkgErr != nil || pkg == nil || !pkg.Enabled {
				return consts.ErrPackageNotReady
			}
			target := upgradeTarget{Package: mp[0].Name, Version: m.Annotations[v1.LabelUpdate], Baseline: baseline.Name}
			if err := startUpgradePublication(ctx, cli, m, upgradePublication{Target: target}); err != nil {
				return err
			}
			meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{
				Type: v1.CondTypeUpdating, Status: metav1.ConditionUnknown, Reason: "PublishingResources",
				Message: "Target package selected; publishing resources", ObservedGeneration: m.Generation,
			})
			log.FromContext(ctx).Info("Middleware package switched", "package", mp[0].Name)
		}
	}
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
		if updateErr := k8s.UpdateMiddlewareStatus(ctx, cli, m); updateErr != nil {
			log.FromContext(ctx).Error(updateErr, "update middleware status error")
			if err == nil {
				err = updateErr
			}
		}
	}()
	return renderMiddlewareWithBaseline(ctx, cli, m)
}

// renderMiddlewareWithBaseline performs the Baseline merge and template
// rendering without writing status or child resources. Callers that need
// normal reconciliation semantics should use TemplateParseWithBaseline; pause
// snapshot/adoption code uses this helper only on a Middleware DeepCopy.
func renderMiddlewareWithBaseline(ctx context.Context, cli client.Client, m *v1.Middleware) (err error) {

	// Get the baseline template
	baseline, err := middlewarebaseline.Get(ctx, cli, m.Spec.Baseline, m.Labels[v1.LabelPackageName])
	if err != nil {
		return fmt.Errorf("get baseline error: %w", err)
	}

	err = mergeMiddlewareParameters(ctx, cli, &baseline, m)
	if err != nil {
		return fmt.Errorf("struct merge error: %w", err)
	}

	err = tools.StructMerge(&baseline.Spec.Configurations, &m.Spec.Configurations, tools.StructMergeArrayType)
	if err != nil {
		return fmt.Errorf("struct merge error: %w", err)
	}

	err = tools.StructMerge(&baseline.Labels, &m.Labels, tools.StructMergeMapType)
	if err != nil {
		return fmt.Errorf("struct merge error: %w", err)
	}

	err = tools.StructMerge(&baseline.Annotations, &m.Annotations, tools.StructMergeMapType)
	if err != nil {
		return fmt.Errorf("struct merge error: %w", err)
	}

	// Publication metadata belongs exclusively to the MID.
	delete(m.Annotations, v1.AnnotationPendingUpgrade)

	for idx, baselinePre := range baseline.Spec.PreActions {
		if !baselinePre.Fixed {
			for _, pre := range m.Spec.PreActions {
				if pre.Name == baselinePre.Name {
					err = tools.StructMerge(&baselinePre, &pre, tools.StructMergeMapType)
					if err != nil {
						return fmt.Errorf("struct merge error: %w", err)
					}
					baseline.Spec.PreActions[idx] = pre
					break
				}
			}
		}
	}

	m.Spec.PreActions = baseline.Spec.PreActions

	// Check whether required parameters are present
	var (
		necessaryMap, necessaryBaselineMap     map[string]any
		necessaryBytes, necessaryBaselineBytes []byte
	)

	necessaryMap = make(map[string]any)
	necessaryBytes, err = m.Spec.Necessary.MarshalJSON()
	if err != nil {
		return fmt.Errorf("marshal necessary error: %w", err)
	}
	err = json.Unmarshal(necessaryBytes, &necessaryMap)
	if err != nil {
		return fmt.Errorf("unmarshal necessary error: %w", err)
	}

	necessaryBaselineMap = make(map[string]any)
	necessaryBaselineBytes, err = baseline.Spec.Necessary.MarshalJSON()
	if err != nil {
		return fmt.Errorf("marshal necessary error: %w", err)
	}
	err = json.Unmarshal(necessaryBaselineBytes, &necessaryBaselineMap)
	if err != nil {
		return fmt.Errorf("unmarshal necessary error: %w", err)
	}

	if fieldPath, expected, actual, missing := missingNecessaryFieldPath(necessaryBaselineMap, necessaryMap, "spec.necessary"); missing {
		return missingNecessaryDiagnostic(m, baseline, fieldPath, expected, actual)
	}

	templateValues, err := tools.GetTemplateValues(ctx, m)
	if err != nil {
		return fmt.Errorf("get template values error: %w", err)
	}

	parameters, err := renderMiddlewareParameters(ctx, &m.Spec.Parameters, templateValues)
	if err != nil {
		return err
	}

	var preActionsYamlBytes []byte
	preActionsYamlBytes, err = yaml.Marshal(m.Spec.PreActions)
	if err != nil {
		return fmt.Errorf("marshal pre actions error: %w", err)
	}

	var preActionsParse string
	preActionsParse, err = tools.TemplateParse(ctx, string(preActionsYamlBytes), templateValues)
	if err != nil {
		return fmt.Errorf("template parse error: %w", err)
	}

	err = yaml.Unmarshal([]byte(preActionsParse), &m.Spec.PreActions)
	if err != nil {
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
	if err := renderBaselineMetadataMap(ctx, m.Annotations, baseline.Annotations, templateValues); err != nil {
		return err
	}

	return nil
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
