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

package middlewareactionbaseline

import (
	"context"
	"errors"
	"fmt"

	"github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/cache"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"github.com/mohae/deepcopy"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Check validates a MiddlewareActionBaseline
func Check(ctx context.Context, cli client.Client, m *v1.MiddlewareActionBaseline) error {
	defer func() {
		log.FromContext(ctx).Info("finished validating MiddlewareActionBaseline", "name", m.Name)
	}()
	log.FromContext(ctx).Info("validating MiddlewareActionBaseline", "name", m.Name)

	conditionChecked := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeChecked)
	validationErr := ValidateStepNames(m.Spec.Steps)
	if conditionChecked.Status != metav1.ConditionTrue || conditionChecked.ObservedGeneration < m.Generation || validationErr != nil {
		if validationErr != nil {
			conditionChecked.Failed(ctx, validationErr.Error(), m.Generation)
			m.Status.State = v1.StateUnavailable
		} else {
			conditionChecked.Success(ctx, m.Generation)
			m.Status.State = v1.StateAvailable
		}
		err := k8s.UpdateMiddlewareActionBaselineStatus(ctx, cli, m)
		if err != nil {
			return fmt.Errorf("failed to update MiddlewareActionBaseline status: %w", err)
		}

	}
	return nil
}

var ErrActionBaselineNotFound = errors.New("action baseline not found")

var ActionBaselineCache = cache.New[string, v1.MiddlewareActionBaseline](0)

func Get(ctx context.Context, cli client.Client, name, pkgName string) (v1.MiddlewareActionBaseline, error) {
	key := fmt.Sprintf("%s/%s", pkgName, name)

	baseline, err := k8s.GetMiddlewareActionBaseline(ctx, cli, name)
	if err != nil && !apierrors.IsNotFound(err) {
		return v1.MiddlewareActionBaseline{}, err
	}
	if baseline != nil && baseline.GetLabels()[v1.LabelPackageName] == pkgName {
		ActionBaselineCache.Set(key, *baseline.DeepCopy())
		return *baseline.DeepCopy(), nil
	}

	cached, ok := ActionBaselineCache.Get(key)
	if ok {
		result := deepcopy.Copy(cached)
		actionBaseline, ok := result.(v1.MiddlewareActionBaseline)
		if !ok {
			return v1.MiddlewareActionBaseline{}, fmt.Errorf("cached middlewareactionbaseline %s has unexpected type %T", name, result)
		}
		return actionBaseline, nil
	} else {

		var baselines []*v1.MiddlewareActionBaseline
		baselines, err = packages.GetMiddlewareActionBaselines(ctx, cli, pkgName)
		if err != nil {
			return v1.MiddlewareActionBaseline{}, err
		}
		for _, actionBaseline := range baselines {
			if actionBaseline.Name == name {
				var metadata *packages.Metadata
				metadata, err = packages.GetMetadata(ctx, cli, pkgName)
				if err != nil {
					return v1.MiddlewareActionBaseline{}, err
				}
				lbs := make(labels.Set)
				lbs[v1.LabelComponent] = metadata.Name
				lbs[v1.LabelPackageVersion] = metadata.Version
				lbs[v1.LabelPackageName] = pkgName
				actionBaseline.Labels = lbs
				ActionBaselineCache.Set(key, *actionBaseline)
				result := deepcopy.Copy(*actionBaseline)
				copied, ok := result.(v1.MiddlewareActionBaseline)
				if !ok {
					return v1.MiddlewareActionBaseline{}, fmt.Errorf("middlewareactionbaseline %s copy has unexpected type %T", name, result)
				}
				return copied, nil
			}
		}
	}

	return v1.MiddlewareActionBaseline{}, fmt.Errorf("%w: %q in package %q", ErrActionBaselineNotFound, name, pkgName)

}

// ValidateStepNames checks the keys used for step conditions and exposed outputs.
func ValidateStepNames(steps []v1.Step) error {
	if steps == nil {
		return errors.New("steps must be specified")
	}
	names := make(map[string]struct{}, len(steps))
	for i, step := range steps {
		if step.Name == "" {
			return fmt.Errorf("steps[%d].name must not be empty", i)
		}
		if _, exists := names[step.Name]; exists {
			return fmt.Errorf("duplicate step name %q", step.Name)
		}
		names[step.Name] = struct{}{}
	}
	return nil
}

// Deploy deploys a MiddlewareActionBaseline
func Deploy(ctx context.Context, cli client.Client, component, pkgverison, pkgname string, dryrun bool, m *v1.MiddlewareActionBaseline, owner metav1.Object) error {
	lbs := make(labels.Set)
	lbs[v1.LabelComponent] = component
	lbs[v1.LabelPackageVersion] = pkgverison
	lbs[v1.LabelPackageName] = pkgname
	m.Labels = lbs
	m.CreationTimestamp = metav1.Now()

	if owner != nil {
		// Create MiddlewareActionBaseline
		err := ctrl.SetControllerReference(owner, m, cli.Scheme())
		if err != nil {
			return err
		}
	}
	if !dryrun {
		return k8s.CreateMiddlewareActionBaseline(ctx, cli, m)
	}
	return nil
}
