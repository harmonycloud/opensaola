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

package middlewareconfiguration

import (
	"context"
	"fmt"

	"github.com/harmonycloud/opensaola/internal/cache"
	"github.com/harmonycloud/opensaola/internal/service/packages"

	"github.com/harmonycloud/opensaola/internal/k8s"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"github.com/harmonycloud/opensaola/pkg/tools"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

// Check validates a MiddlewareConfiguration
func Check(ctx context.Context, cli client.Client, m *v1.MiddlewareConfiguration) error {
	defer func() {
		log.FromContext(ctx).Info("finished validating MiddlewareConfiguration", "name", m.Name)
	}()
	log.FromContext(ctx).Info("validating MiddlewareConfiguration", "name", m.Name)

	conditionChecked := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeChecked)
	if conditionChecked.Status != metav1.ConditionTrue || conditionChecked.ObservedGeneration < m.Generation {
		conditionChecked.Success(ctx, m.Generation)
		m.Status.State = v1.StateAvailable
		if err := k8s.UpdateMiddlewareConfigurationStatus(ctx, cli, m); err != nil {
			return fmt.Errorf("failed to update MiddlewareConfiguration status: %w", err)
		}
	}

	return nil
}

var ConfigCache = cache.New[string, v1.MiddlewareConfiguration](0)

func Get(ctx context.Context, cli client.Client, name, pkgName string) (v1.MiddlewareConfiguration, error) {
	return packages.CachedLoader[v1.MiddlewareConfiguration, *v1.MiddlewareConfiguration]{
		Cache:      ConfigCache,
		GetCluster: k8s.GetMiddlewareConfiguration,
		FindInPackage: func(ctx context.Context, cli client.Client, p, n string) (*v1.MiddlewareConfiguration, error) {
			configs, err := packages.GetConfigurations(ctx, cli, p)
			if err != nil {
				return nil, err
			}
			return configs[n], nil
		},
		NotFoundError: func(n, _ string) error {
			return fmt.Errorf("configuration %s not found", n)
		},
	}.Get(ctx, cli, name, pkgName)
}

type configurationOwner interface {
	metav1.Object
	tools.Quoter
}

// PublishExtraResources records the owner's condition after template parsing
// and inventory reconciliation. Deletion uses the owner's separate cleanup path.
func PublishExtraResources(ctx context.Context, cli client.Client, act consts.HandleAction, owner configurationOwner, condition *status.Condition) (err error) {
	defer func() {
		if err != nil {
			log.FromContext(ctx).Error(err, "extra resource error", "action", act)
			condition.Failed(ctx, err.Error(), owner.GetGeneration())
		} else {
			log.FromContext(ctx).Info("extra resource finished", "action", act)
			condition.Success(ctx, owner.GetGeneration())
		}
	}()
	if act != consts.HandleActionPublish && act != consts.HandleActionUpdate {
		return nil
	}
	configs, err := GetTemplateParsedMiddlewareConfigurations(ctx, cli, act, owner)
	if err != nil {
		return err
	}
	_, err = ReconcileRenderedConfigurationResources(ctx, cli, owner, act, configs)
	return err
}

func GetTemplateParsedMiddlewareConfigurations(ctx context.Context, cli client.Client, act consts.HandleAction, quoter tools.Quoter) ([]*v1.MiddlewareConfiguration, error) {
	var middlewareConfigurations []*v1.MiddlewareConfiguration
	baseValues, err := tools.GetTemplateValues(ctx, quoter)
	if err != nil {
		return nil, fmt.Errorf("failed to get template values: %w", err)
	}

	for _, cfg := range quoter.GetConfigurations() {
		var mc v1.MiddlewareConfiguration

		mc, err = Get(ctx, cli, cfg.Name, quoter.GetLabels()[v1.LabelPackageName])
		if err != nil {
			return nil, fmt.Errorf("get configuration %s error: %w", cfg.Name, err)
		}

		values, err := copyConfigurationRenderInputs(baseValues)
		if err != nil {
			return nil, fmt.Errorf("copy template values for configuration %s: %w", cfg.Name, err)
		}
		template, err := renderConfiguration(ctx, cfg, *values, &mc)
		if err != nil {
			return nil, fmt.Errorf("failed to handle template: %s %w", cfg.Name, err)
		}
		mc.Spec.Template = template
		middlewareConfigurations = append(middlewareConfigurations, &mc)
	}

	return middlewareConfigurations, nil
}

func renderConfiguration(ctx context.Context, cfg v1.Configuration, values tools.TemplateValues, mc *v1.MiddlewareConfiguration) (string, error) {
	if err := applyConfigurationValues(ctx, cfg, &values); err != nil {
		return "", err
	}
	return tools.TemplateParse(ctx, mc.Spec.Template, &values)
}

// RenderConfigurationReferences resolves baseline values before they are passed
// to an MCF. In particular YAML template expressions can contain quoted Go
// operands and can produce typed scalars or entire objects.
func RenderConfigurationReferences(ctx context.Context, configs []v1.Configuration, values *tools.TemplateValues) ([]v1.Configuration, error) {
	source, err := yaml.Marshal(configs)
	if err != nil {
		return nil, err
	}
	rendered, err := tools.TemplateParse(ctx, string(tools.ProcessYAMLGoTemp(source)), values)
	if err != nil {
		return nil, fmt.Errorf("render configuration references: %w", err)
	}
	var refs []v1.Configuration
	if err := yaml.Unmarshal([]byte(rendered), &refs); err != nil {
		return nil, fmt.Errorf("decode configuration references: %w", err)
	}
	return refs, nil
}
