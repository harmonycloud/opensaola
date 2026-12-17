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

package middlewareaction

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/build"
	"cuelang.org/go/cue/cuecontext"
	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/k8s/kubeclient"
	"github.com/harmonycloud/opensaola/pkg/tools"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kjson "sigs.k8s.io/json"
)

// Read fields in declaration order so the first invalid field is reported.
// Exec addresses a REST resource directly and does not require apiversion.
func cueTarget(resource cue.Value, exec bool) (*unstructured.Unstructured, error) {
	target := new(unstructured.Unstructured)
	for _, field := range []struct {
		name string
		set  func(string)
	}{
		{"apiversion", target.SetAPIVersion},
		{"kind", target.SetKind},
		{"name", target.SetName},
		{"namespace", target.SetNamespace},
	} {
		if exec && field.name == "apiversion" {
			continue
		}
		value, err := resource.LookupPath(cue.ParsePath(field.name)).String()
		if err != nil {
			return nil, fmt.Errorf("resource %s error: %w", field.name, err)
		}
		field.set(value)
	}
	return target, nil
}

// executeCue executes a CUE step
func executeCue(ctx *context.Context, cli client.Client, step v1.Step, m *v1.MiddlewareAction) error {
	return executeStep(ctx, cli, step, m, func(step v1.Step) (string, error) {
		if step.Type != StepTypeKubectlExec && step.Type != StepTypeKubectlGet && step.Type != StepTypeKubectlEdit {
			return "", fmt.Errorf("unsupported CUE step type %q", step.Type)
		}
		inst := cuecontext.New().CompileString(step.CUE)
		resource := inst.LookupPath(cue.ParsePath("parameters.resource"))
		target, err := cueTarget(resource, step.Type == StepTypeKubectlExec)
		if err != nil {
			return "", err
		}
		if step.Type == StepTypeKubectlExec {
			return execCueCommand(ctx, step, resource, target.GetKind(), target.GetName(), target.GetNamespace())
		}
		if step.Type == StepTypeKubectlGet {
			obj, getCRerr := k8s.GetCustomResource(*ctx, cli, target.GetName(), target.GetNamespace(), target.GroupVersionKind())
			if getCRerr != nil && !apiErrors.IsNotFound(getCRerr) {
				return "", getCRerr
			}
			if step.Output.Expose {
				entry := make(map[string]any)
				if step.Output.Type == "json" || step.Output.Type == "yaml" {
					var content map[string]any
					if obj != nil {
						content = obj.Object
					}
					entry["output"] = exposedObjectValue(step.Output.Type, content)
				}
				storeStepOutput(ctx, step.Name, entry)
			}
			return "", nil
		}

		var labels, annotations map[string]string
		for _, field := range []struct {
			name string
			dst  *map[string]string
		}{{"labels", &labels}, {"annotations", &annotations}} {
			if raw, err := resource.LookupPath(cue.ParsePath(field.name)).MarshalJSON(); err == nil {
				if err := json.Unmarshal(raw, field.dst); err != nil {
					return "", fmt.Errorf("unmarshal %s failed: %w", field.name, err)
				}
			}
		}
		raw, err := inst.LookupPath(cue.ParsePath("output")).MarshalJSON()
		if err != nil {
			return "", fmt.Errorf("resource output error: %w", err)
		}
		var output map[string]any
		if err := kjson.UnmarshalCaseSensitivePreserveInts(raw, &output); err != nil {
			return "", fmt.Errorf("decode action output: %w", err)
		}
		return "", editActionResource(*ctx, cli, target, labels, annotations, output)
	})
}

func execCueCommand(ctx *context.Context, step v1.Step, resource cue.Value, kind, name, namespace string) (string, error) {
	var execCommand []string
	container, err := resource.LookupPath(cue.ParsePath("container")).String()
	if err != nil {
		return "", fmt.Errorf("resource container error: %w", err)
	}
	execCommandIterator, err := resource.LookupPath(cue.ParsePath("execCommand")).List()
	if err != nil {
		return "", fmt.Errorf("resource container error: %w", err)
	}
	clientSet, err := kubeclient.GetClientSet()
	if err != nil {
		return "", err
	}

	for execCommandIterator.Next() {
		cmdString, err := execCommandIterator.Value().String()
		if err != nil {
			return "", err
		}
		execCommand = append(execCommand, cmdString)
	}

	req := clientSet.CoreV1().RESTClient().Post().
		Resource(kind).
		Name(name).
		Namespace(namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   execCommand,
			Stdin:     false,
			Stdout:    true,
			Stderr:    true,
			TTY:       false,
		}, scheme.ParameterCodec)
	cfg, err := kubeclient.GetRestConfig()
	if err != nil {
		return "", fmt.Errorf("get kubeconfig error: %w", err)
	}
	executor, err := remotecommand.NewSPDYExecutor(cfg, "POST", req.URL())
	if err != nil {
		return "", err
	}

	execCtx, cancel := context.WithTimeout(*ctx, cmdStepTimeout)
	defer cancel()
	stdout := newCappedBuffer(maxActionCommandOutputBytes)
	stderr := newCappedBuffer(maxActionCommandOutputBytes)
	err = executor.StreamWithContext(execCtx, remotecommand.StreamOptions{
		Stdout: stdout,
		Stderr: stderr,
		Tty:    false,
	})
	if err != nil {
		if execCtx.Err() != nil {
			err = fmt.Errorf("%w: %w", execCtx.Err(), err)
		}
		return "", kubectlExecError(err, execCommand, stdout.Bytes(), stderr.Bytes())
	}

	msg := kubectlExecSuccessMessage(execCommand, stdout.Bytes())
	if step.Output.Expose {
		return msg, exposeStepOutput(ctx, step, stdout.Bytes())
	}
	return msg, nil
}

// Retry only the edit, never the action or its preceding steps.
func editActionResource(ctx context.Context, cli client.Client, target *unstructured.Unstructured, labels, annotations map[string]string, output map[string]any) error {
	live, getErr := k8s.GetCustomResource(ctx, cli, target.GetName(), target.GetNamespace(), target.GroupVersionKind())
	if getErr != nil && !apiErrors.IsNotFound(getErr) {
		return getErr
	}
	mergeMetadata := func(current, additions map[string]string) map[string]string {
		if current == nil {
			return additions
		}
		maps.Copy(current, additions)
		return current
	}
	withMetadata := func(obj *unstructured.Unstructured) *unstructured.Unstructured {
		after := obj.DeepCopy()
		if len(labels) > 0 {
			after.SetLabels(mergeMetadata(after.GetLabels(), labels))
		}
		if len(annotations) > 0 {
			after.SetAnnotations(mergeMetadata(after.GetAnnotations(), annotations))
		}
		return after
	}
	if getErr != nil {
		after := withMetadata(target)
		after.Object = tools.MergeMap(after.Object, output)
		if after.GroupVersionKind() != target.GroupVersionKind() || client.ObjectKeyFromObject(after) != client.ObjectKeyFromObject(target) {
			return fmt.Errorf("action output changed the target identity")
		}
		if err := apply.ValidateActionMetadata(nil, after); err != nil {
			return err
		}
		for key := range output {
			if isActionResourceField(key) {
				return cli.Create(ctx, after, client.FieldOwner("opensaola-action"))
			}
		}
		// An empty edit is a no-op. Metadata and status edits require an existing target.
		if reflect.DeepEqual(after.Object, target.Object) {
			return nil
		}
		return getErr
	}
	patch := func(current *unstructured.Unstructured) error {
		after, err := mergeActionOutput(ctx, apply.NewManagedResourceWriter(cli).IntentSchemas, withMetadata(current), output)
		if err != nil {
			return err
		}
		return apply.PatchActionResource(ctx, cli, current, after)
	}
	err := patch(live)
	// JSON Patch resourceVersion tests can fail with 422 instead of 409.
	if _, editsStatus := output["status"]; editsStatus || (!apiErrors.IsConflict(err) && !apiErrors.IsInvalid(err)) {
		return err
	}
	fresh := &unstructured.Unstructured{}
	fresh.SetGroupVersionKind(live.GroupVersionKind())
	if readErr := apply.ManagedResourceReader(cli).Get(ctx, client.ObjectKeyFromObject(live), fresh); readErr != nil {
		return readErr
	}
	if !onlyActionStatusChanged(live, fresh) {
		return err
	}
	return patch(fresh)
}

func onlyActionStatusChanged(live, fresh *unstructured.Unstructured) bool {
	if fresh.GetDeletionTimestamp() != nil || fresh.GetResourceVersion() == live.GetResourceVersion() ||
		reflect.DeepEqual(live.Object["status"], fresh.Object["status"]) {
		return false
	}
	// Keep identity, generation, ownership and all business fields in the comparison.
	withoutStatus := func(obj *unstructured.Unstructured) map[string]any {
		copy := obj.DeepCopy()
		copy.SetResourceVersion("")
		copy.SetManagedFields(nil)
		delete(copy.Object, "status")
		return copy.Object
	}
	return reflect.DeepEqual(withoutStatus(live), withoutStatus(fresh))
}

// Resource fields include spec, data, stringData and custom root fields.
func isActionResourceField(key string) bool {
	switch key {
	case "apiVersion", "kind", "metadata", "status":
		return false
	default:
		return true
	}
}

// A one-off edit has no deletion history. Use the same list keys as the
// shared writer for business fields. Explicit status and metadata edits keep
// their existing semantics and are checked against the original target below.
func mergeActionOutput(ctx context.Context, schemas apply.IntentSchemaResolver, after *unstructured.Unstructured, output map[string]any) (*unstructured.Unstructured, error) {
	envelope := make(map[string]any)
	fields := make(map[string]any)
	for key, value := range output {
		if isActionResourceField(key) {
			fields[key] = value
		} else {
			envelope[key] = value
		}
	}
	targetGVK := after.GroupVersionKind()
	targetKey := client.ObjectKeyFromObject(after)
	after.Object = tools.MergeMap(after.Object, envelope)
	if after.GroupVersionKind() != targetGVK || client.ObjectKeyFromObject(after) != targetKey {
		return nil, fmt.Errorf("action output changed the target identity")
	}
	if len(fields) == 0 {
		return after, nil
	}
	if schemas == nil {
		return nil, fmt.Errorf("action field edit requires a resource schema resolver")
	}
	converter, _, err := schemas.Resolve(ctx, targetGVK)
	if err != nil {
		return nil, err
	}
	declaration := &unstructured.Unstructured{Object: fields}
	declaration.SetGroupVersionKind(targetGVK)
	declaration.SetName(targetKey.Name)
	declaration.SetNamespace(targetKey.Namespace)
	return apply.OverlayActionFields(converter, after, declaration)
}

// mapCue maps CUE to JSON
func mapCue(ctx context.Context, step *v1.Step) error {
	if step.CUE == "" {
		return nil
	}
	// Build CUE value
	bi := build.NewContext().NewInstance("-", nil)
	if err := tools.ParseAndAddCueFile(bi, "-", step.CUE); err != nil {
		return fmt.Errorf("parse and add cue file error: %w", err)
	}
	inst := cuecontext.New().BuildInstance(bi)
	instBytes, err := inst.MarshalJSON()
	if err != nil {
		return fmt.Errorf("inst to string error: %w", err)
	}
	step.CUE = string(instBytes)
	return nil
}
