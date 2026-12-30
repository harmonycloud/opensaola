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

// Package k8s wraps operations on native Kubernetes resources.
package k8s

import (
	"context"
	"fmt"
	"slices"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/pkg/tools"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

/*
File: deploy.go defines Deployment-related operations
including but not limited to: resource creation, update, and deletion.
*/

// GetDeployment retrieves a Deployment.
func GetDeployment(ctx context.Context, cli client.Client, name, namespace string) (*appsv1.Deployment, error) {
	return getObject[appsv1.Deployment](ctx, cli, client.ObjectKey{Name: name, Namespace: namespace})
}

// ReconcileDeploymentSpec writes the spec and package identity in one update
// against the observed resourceVersion. Preserve all unrelated metadata.
func ReconcileDeploymentSpec(ctx context.Context, cli client.Client, live *appsv1.Deployment, desired appsv1.DeploymentSpec, labels map[string]string) error {
	expected := deploymentDriftTarget(live.Spec, desired)
	same, err := deploymentSpecMatches(ctx, live.Spec, expected)
	if err != nil {
		return fmt.Errorf("compare deployment error: %w", err)
	}
	name, version := labels[v1.LabelPackageName], labels[v1.LabelPackageVersion]
	updatePackage := name != "" && version != "" && (live.Labels[v1.LabelPackageName] != name || live.Labels[v1.LabelPackageVersion] != version)
	if same && !updatePackage {
		return nil
	}
	target := live.DeepCopy()
	if !same {
		target.Spec = expected
	}
	if updatePackage {
		if target.Labels == nil {
			target.Labels = make(map[string]string)
		}
		target.Labels[v1.LabelPackageName], target.Labels[v1.LabelPackageVersion] = name, version
	}
	if err := cli.Update(ctx, target); err != nil {
		return fmt.Errorf("update deployment error: %w", err)
	}
	return nil
}

func deploymentSpecMatches(ctx context.Context, live, expected appsv1.DeploymentSpec) (bool, error) {
	actualPod, expectedPod := live.Template.Spec, expected.Template.Spec
	if len(actualPod.InitContainers) != len(expectedPod.InitContainers) || len(actualPod.Containers) != len(expectedPod.Containers) {
		return false, nil
	}
	for i, container := range expectedPod.InitContainers {
		actual := actualPod.InitContainers[i]
		if actual.Name != container.Name || !containerStartupMatches(actual, container) {
			return false, nil
		}
	}
	for _, container := range expectedPod.Containers {
		i := slices.IndexFunc(actualPod.Containers, func(c corev1.Container) bool { return c.Name == container.Name })
		if i < 0 || !containerStartupMatches(actualPod.Containers[i], container) {
			return false, nil
		}
	}
	return tools.CompareJson(ctx, live, expected)
}

func containerStartupMatches(actual, desired corev1.Container) bool {
	return (desired.Command == nil || slices.Equal(actual.Command, desired.Command)) &&
		(desired.Args == nil || slices.Equal(actual.Args, desired.Args))
}

func mergeDeclaredContainers(live, declared []corev1.Container) []corev1.Container {
	names := make(map[string]bool, len(declared))
	for _, container := range declared {
		names[container.Name] = true
	}
	var merged []corev1.Container
	next := 0
	for _, container := range live {
		if names[container.Name] && next < len(declared) {
			container = declared[next]
			next++
		}
		merged = append(merged, container)
	}
	return append(merged, declared[next:]...)
}

// Put declared init containers and application containers in template order,
// keeping injected init steps and sidecars in their live slots alongside the
// immutable selector and external pod template labels.
func deploymentDriftTarget(live, desired appsv1.DeploymentSpec) appsv1.DeploymentSpec {
	target := *desired.DeepCopy()
	if live.Selector != nil {
		target.Selector = live.Selector.DeepCopy()
	}
	if len(live.Template.Labels) > 0 {
		mergedLabels := make(map[string]string, len(live.Template.Labels)+len(desired.Template.Labels))
		for k, v := range live.Template.Labels {
			mergedLabels[k] = v
		}
		for k, v := range desired.Template.Labels {
			mergedLabels[k] = v
		}
		target.Template.Labels = mergedLabels
	}
	target.Template.Spec.InitContainers = mergeDeclaredContainers(live.Template.Spec.InitContainers, desired.Template.Spec.InitContainers)
	target.Template.Spec.Containers = mergeDeclaredContainers(live.Template.Spec.Containers, desired.Template.Spec.Containers)
	return target
}

// DeriveDeploymentPhase derives OpenSaola's lifecycle phase from the complete
// Deployment object. It intentionally compares status counters with
// spec.replicas: status.replicas is the number of Pods already created, not the
// desired replica count.
func DeriveDeploymentPhase(deployment *appsv1.Deployment, previousPhase v1.Phase) v1.Phase {
	if deployment == nil {
		return v1.PhaseUnknown
	}

	desired := desiredReplicas(deployment.Spec.Replicas)
	status := deployment.Status
	observed := status.ObservedGeneration >= deployment.Generation
	terminating := status.TerminatingReplicas != nil && *status.TerminatingReplicas > 0

	if observed && deploymentHasFailed(status.Conditions) {
		return v1.PhaseFailed
	}

	if observed &&
		status.Replicas == desired &&
		status.UpdatedReplicas == desired &&
		status.ReadyReplicas == desired &&
		status.AvailableReplicas == desired &&
		status.UnavailableReplicas == 0 &&
		!terminating {
		return v1.PhaseRunning
	}

	return workloadProgressPhase(deployment.Generation, previousPhase)
}

func deploymentHasFailed(conditions []appsv1.DeploymentCondition) bool {
	for _, condition := range conditions {
		if condition.Type == appsv1.DeploymentReplicaFailure && condition.Status == corev1.ConditionTrue {
			return true
		}
		if condition.Type == appsv1.DeploymentProgressing &&
			condition.Status == corev1.ConditionFalse &&
			condition.Reason == "ProgressDeadlineExceeded" {
			return true
		}
	}
	return false
}
