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
	"maps"
	"reflect"
	"slices"

	"k8s.io/apimachinery/pkg/types"

	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

// renderedConfigurationApplyResult separates the physical identity rendered
// in this reconcile from the subset that is safe to put in the lifecycle
// inventory. A rendered-but-unmanaged identity still prevents an older status
// entry with the same target from being deleted.
type renderedConfigurationApplyResult struct {
	identity  v1.RenderedConfigurationResource
	inventory *v1.RenderedConfigurationResource
}

// Handle applies one rendered MiddlewareConfiguration. An empty template is a
// deliberate no-op; stale-object cleanup is performed by the caller from the
// prior status inventory.
func Handle(ctx context.Context, cli client.Client, owner metav1.Object, act consts.HandleAction, m *v1.MiddlewareConfiguration) (*renderedConfigurationApplyResult, error) {
	return handleRenderedConfiguration(ctx, cli, owner, act, m, nil)
}

// The batch caller supplies the addresses already rendered in this batch.
// Standalone Handle does not manage an owner's publication inventory.
func handleRenderedConfiguration(ctx context.Context, cli client.Client, owner metav1.Object, act consts.HandleAction, m *v1.MiddlewareConfiguration, seen map[string]string) (*renderedConfigurationApplyResult, error) {
	ownerObj, ok := owner.(client.Object)
	if !ok {
		return nil, fmt.Errorf("unsupported owner type %T", owner)
	}
	obj := new(unstructured.Unstructured)
	if err := yaml.Unmarshal([]byte(m.Spec.Template), obj); err != nil {
		return nil, fmt.Errorf("failed to unmarshal CR: %w", err)
	}
	if obj.Object == nil {
		return nil, nil
	}

	gvk := obj.GroupVersionKind()
	mapping, nsErr := cli.RESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
	namespaced := nsErr == nil && mapping.Scope.Name() == meta.RESTScopeNameNamespace
	if nsErr != nil {
		if !configurationVersionUnavailable(nsErr) {
			return nil, fmt.Errorf("failed to check if resource is namespaced: %w", nsErr)
		}
		log.FromContext(ctx).Info("CRD not installed in cluster, skipping namespace/owner-ref setup",
			"kind", obj.GetKind(), "apiVersion", obj.GetAPIVersion())
	} else if namespaced && obj.GetNamespace() == "" {
		obj.SetNamespace(owner.GetNamespace())
	}

	labels := make(map[string]string)
	maps.Copy(labels, owner.GetLabels())
	maps.Copy(labels, m.GetLabels())
	maps.Copy(labels, obj.GetLabels())
	labels[v1.LabelApp] = owner.GetName()
	obj.SetLabels(labels)

	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[v1.LabelConfigurations] = m.Name

	// Describe the intended lifecycle; the writer checks the exact live object
	// before publishing it. A prior cleanup marker is not a prerequisite for
	// adopting a proven legacy Configuration resource.
	if nsErr == nil {
		annotations[v1.AnnotationConfigurationOwnerUID] = string(owner.GetUID())
		if m.GetUID() != "" {
			annotations[v1.AnnotationConfigurationUID] = string(m.GetUID())
		}
	}
	obj.SetAnnotations(annotations)

	switch act {
	case consts.HandleActionPublish, consts.HandleActionUpdate:
		disablePolicy, policyErr := configurationDisablePolicy(m, obj)
		if policyErr != nil {
			return nil, policyErr
		}
		sameNamespace := namespaced && obj.GetNamespace() == owner.GetNamespace()
		requireController := sameNamespace && configurationRequiresControllerReference(m, obj, disablePolicy)
		if requireController {
			if err := ctrl.SetControllerReference(owner, obj, cli.Scheme()); err != nil {
				return nil, fmt.Errorf("failed to set ControllerReference: %w", err)
			}
		} else if sameNamespace {
			// A template may itself include this owner, even as a non-controller.
			obj.SetOwnerReferences(withoutConfigurationOwner(obj.GetOwnerReferences(), owner))
		}

		entry := v1.RenderedConfigurationResource{
			ConfigurationName: m.Name, ConfigurationUID: m.GetUID(),
			Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind,
			Namespace: obj.GetNamespace(), Name: obj.GetName(), OwnerUID: owner.GetUID(),
			Namespaced: namespaced, DisablePolicy: disablePolicy, ControllerReferenceRequired: &requireController,
		}
		writer := apply.NewManagedResourceWriter(cli)
		if seen != nil {
			key := renderedConfigurationResourceKey(entry)
			if other, found := seen[key]; found {
				return nil, fmt.Errorf("configurations %q and %q render the same resource %s", other, m.Name, key)
			}
			seen[key] = m.Name
			writer.BeforeConfigurationWrite = prepareConfigurationWrite(ctx, cli, ownerObj, obj, entry)
		}
		writtenUID, err := writer.ReconcileWithUID(ctx, ownerObj, obj, m.Name)
		if err != nil {
			return nil, err
		}

		checkpointed := seen != nil && *pendingConfigurationWrite(ownerObj) != nil
		live, err := readConfigurationTarget(ctx, writer.Reader, client.ObjectKeyFromObject(obj), obj.GroupVersionKind())
		if err != nil {
			return nil, fmt.Errorf("get applied configuration resource: %w", err)
		}
		if writtenUID == "" || live.GetUID() != writtenUID {
			return nil, fmt.Errorf("configuration target changed after publication: expected UID %q, observed %q", writtenUID, live.GetUID())
		}
		// Cleanup authority is established only by the successfully published
		// live identity, never by an adoption decision made before the write.
		var confirmed *v1.RenderedConfigurationResource
		if hasConfigurationLifecycleMarkers(owner, live, m.Name, m.GetUID()) {
			if err := syncConfigurationOwnerReference(ctx, cli, ownerObj, live, entry); err != nil {
				return nil, err
			}
			entry.ResourceUID = live.GetUID()
			confirmed = &entry
		}
		if checkpointed {
			if err := finishConfigurationWrite(ctx, cli, ownerObj, confirmed); err != nil {
				return nil, err
			}
		}
		return &renderedConfigurationApplyResult{identity: entry, inventory: confirmed}, nil

	case consts.HandleActionDelete:
		old, err := k8s.GetCustomResource(ctx, cli, obj.GetName(), obj.GetNamespace(), obj.GroupVersionKind())
		if errors.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if obj.GetKind() == "CustomResourceDefinition" {
			return nil, nil
		}
		_, err = retireConfigurationResource(ctx, cli, owner, old, m)
		return nil, err
	}
	return nil, nil
}

// prepareConfigurationWrite binds all write retries to the initially observed
// target and commits a pending status entry before acquiring cleanup authority.
func prepareConfigurationWrite(ctx context.Context, cli client.Client, ownerObj client.Object, obj *unstructured.Unstructured, entry v1.RenderedConfigurationResource) func(*unstructured.Unstructured) error {
	// Reserve the identity before a target write. On a conflict retry,
	// reconsider only the same UID (or the result of our own create).
	var prepared bool
	var observedUID types.UID
	var token string
	return func(live *unstructured.Unstructured) error {
		var uid types.UID
		if live != nil {
			uid = live.GetUID()
		}
		if prepared {
			if uid != observedUID && !(observedUID == "" && live != nil && live.GetAnnotations()[v1.AnnotationConfigurationWriteID] == token && apply.HasConfigurationCreateReceipt(live, token)) {
				return fmt.Errorf("configuration target changed during publication: %s", client.ObjectKeyFromObject(obj))
			}
			return nil
		}
		observedUID = uid
		// Already confirmed, unchanged lifecycle: preserve the receipt on
		// normal business updates without writing owner status per target.
		if live != nil && confirmedConfigurationTarget(ownerObj, live, entry) {
			token = live.GetAnnotations()[v1.AnnotationConfigurationWriteID]
		} else {
			var err error
			token, err = beginConfigurationWrite(ctx, cli, ownerObj, entry, uid)
			if err != nil {
				return err
			}
		}
		annotations := obj.GetAnnotations()
		delete(annotations, v1.AnnotationConfigurationWriteID)
		if token != "" {
			annotations[v1.AnnotationConfigurationWriteID] = token
		}
		obj.SetAnnotations(annotations)
		prepared = true
		return nil
	}
}

func confirmedConfigurationTarget(owner client.Object, live *unstructured.Unstructured, entry v1.RenderedConfigurationResource) bool {
	records, _ := configurationInventory(owner)
	if records == nil || !hasConfigurationLifecycleMarkers(owner, live, entry.ConfigurationName, entry.ConfigurationUID) {
		return false
	}
	entry.ResourceUID = live.GetUID()
	return slices.ContainsFunc(*records, func(record v1.RenderedConfigurationResource) bool {
		return reflect.DeepEqual(record, entry)
	})
}
