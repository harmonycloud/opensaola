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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/cuecontext"
	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/middlewareactionbaseline"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"github.com/harmonycloud/opensaola/pkg/tools"
	"github.com/harmonycloud/opensaola/pkg/tools/ctxkeys"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	kjson "sigs.k8s.io/json"
)

// ErrPreActionNotRenderSafe is returned when desired-state rendering for
// pause recovery encounters a PreAction step without a CUE patch. Rendering
// may run repeatedly and must never execute commands, HTTP actions, or
// Kubernetes writes. Pause snapshot capture does not render PreActions.
var ErrPreActionNotRenderSafe = errors.New("pre-action is not render-safe")

// MergePreActions matches the first override for each non-fixed default.
// Middleware follows baseline order. Operators keep their already merged
// spec order, including actions contributed only by the operator.
func MergePreActions(owner tools.Quoter, defaults []v1.PreAction) error {
	overrides := owner.GetPreActions()
	mid, isMiddleware := owner.(*v1.Middleware)
	for i, base := range defaults {
		if base.Fixed {
			continue
		}
		for j, action := range overrides {
			if action.Name != base.Name {
				continue
			}
			if err := tools.StructMerge(&base, &action, tools.StructMergeMapType); err != nil {
				return fmt.Errorf("struct merge error: %w", err)
			}
			if isMiddleware {
				defaults[i] = action
			} else {
				overrides[j] = action
			}
			break
		}
	}
	if isMiddleware {
		mid.Spec.PreActions = defaults
	}
	return nil
}

func HandlePreActions(ctx context.Context, cli client.Client, m tools.Quoter) (err error) {
	return handlePreActions(ctx, cli, m, false, nil)
}

// RenderPreActions applies PreAction CUE patches to an in-memory object for
// desired-state rendering. It is intentionally strict: every step must have a
// CUE patch, because rendering desired state for merge recovery or its retries
// must not run commands, HTTP actions, or Kubernetes writes.
func RenderPreActions(ctx context.Context, cli client.Client, m tools.Quoter) error {
	return handlePreActions(ctx, cli, m, true, nil)
}

func handlePreActions(ctx context.Context, cli client.Client, m tools.Quoter, renderOnly bool, journal *upgradeActionJournal) error {
	// Normal execution may change the owner before resolving the next action.
	// Render-only execution must validate the entire chain before the first patch.
	var resolved []resolvedPreAction
	for index, ref := range m.GetPreActions() {
		mad, err := getPreActionBaseline(ctx, cli, ref, m)
		if err != nil {
			return err
		}
		if renderOnly {
			if err := validatePreActionRenderSafe(&mad); err != nil {
				return err
			}
			resolved = append(resolved, resolvedPreAction{reference: ref, baseline: mad})
		} else if err := applyPreAction(ctx, cli, m, ref, &mad, false, journal, index); err != nil {
			return err
		}
	}
	for _, action := range resolved {
		if err := applyPreAction(ctx, cli, m, action.reference, &action.baseline, true, nil, 0); err != nil {
			return err
		}
	}
	return nil
}

type resolvedPreAction struct {
	reference v1.PreAction
	baseline  v1.MiddlewareActionBaseline
}

func getPreActionBaseline(ctx context.Context, cli client.Client, preAction v1.PreAction, m tools.Quoter) (v1.MiddlewareActionBaseline, error) {
	mad, err := middlewareactionbaseline.Get(ctx, cli, preAction.Name, m.GetLabels()[v1.LabelPackageName])
	if err != nil {
		log.FromContext(ctx).Error(err, "get middleware action baseline error")
		return v1.MiddlewareActionBaseline{}, err
	}
	if mad.Spec.BaselineType != v1.WorkflowPreAction {
		return v1.MiddlewareActionBaseline{}, fmt.Errorf("pre action %s is not pre action", mad.Name)
	}
	return mad, nil
}

func applyPreAction(ctx context.Context, cli client.Client, m tools.Quoter, preAction v1.PreAction, mad *v1.MiddlewareActionBaseline, renderOnly bool, journal *upgradeActionJournal, actionIndex int) error {
	mBytes, err := json.Marshal(m)
	if err != nil {
		log.FromContext(ctx).Error(err, "marshal middleware error")
		return err
	}
	temp := new(unstructured.Unstructured)
	if err = json.Unmarshal(mBytes, temp); err != nil {
		log.FromContext(ctx).Error(err, "unmarshal middleware error")
		return err
	}

	ma := new(v1.MiddlewareAction)
	ma.Spec.Baseline = preAction.Name
	ma.Labels = m.GetLabels()
	ma.Spec.Necessary = preAction.Parameters

	if err = executePreAction(ctx, cli, temp, mad, ma, renderOnly, journal, actionIndex); err != nil {
		log.FromContext(ctx).Error(err, "execute pre action error", "name", mad.Name)
		return err
	}

	tempBytes, err := json.Marshal(temp)
	if err != nil {
		log.FromContext(ctx).Error(err, "marshal temp error")
		return err
	}
	if err = json.Unmarshal(tempBytes, m); err != nil {
		log.FromContext(ctx).Error(err, "unmarshal temp error")
		return err
	}
	return nil
}

func validatePreActionRenderSafe(mad *v1.MiddlewareActionBaseline) error {
	for _, step := range mad.Spec.Steps {
		if strings.TrimSpace(step.CUE) == "" {
			return fmt.Errorf("%w: pre-action %q step %q has a non-CUE execution path", ErrPreActionNotRenderSafe, mad.Name, step.Name)
		}
	}
	return nil
}

// ExecutePreAction executes pre-actions
func ExecutePreAction(ctx context.Context, cli client.Client, obj *unstructured.Unstructured, mad *v1.MiddlewareActionBaseline, m *v1.MiddlewareAction) (err error) {
	return executePreAction(ctx, cli, obj, mad, m, false, nil, 0)
}

func executePreAction(ctx context.Context, cli client.Client, obj *unstructured.Unstructured, mad *v1.MiddlewareActionBaseline, m *v1.MiddlewareAction, renderOnly bool, journal *upgradeActionJournal, actionIndex int) error {
	raw, err := obj.MarshalJSON()
	if err != nil {
		return err
	}
	var owner tools.Quoter
	switch obj.GetKind() {
	case "Middleware":
		owner = new(v1.Middleware)
	case "MiddlewareOperator":
		owner = new(v1.MiddlewareOperator)
	default:
		return fmt.Errorf("unsupported pre-action resource kind %q", obj.GetKind())
	}
	if err := json.Unmarshal(raw, owner); err != nil {
		return err
	}
	var parameters map[string]any
	if mid, ok := owner.(*v1.Middleware); ok {
		if err := kjson.UnmarshalCaseSensitivePreserveInts(mid.Spec.Parameters.Raw, &parameters); err != nil {
			return err
		}
	}
	templateValues, err := tools.GetTemplateValues(ctx, owner)
	if err != nil {
		return err
	}
	if m.Spec.Necessary.Raw != nil {
		if err := kjson.UnmarshalCaseSensitivePreserveInts(m.Spec.Necessary.Raw, &templateValues.Necessary); err != nil {
			return err
		}
	}
	templateValues.Parameters = parameters

	// Share command outputs with subsequent step templates within this PreAction.
	if journal != nil {
		ctx = ctxkeys.WithStep(ctx, templateValues.Step)
	}
	for index, step := range mad.Spec.Steps {
		var key string
		if journal != nil {
			names := sha256.Sum256([]byte(mad.Name + "\x00" + step.Name))
			key = fmt.Sprintf("%d.%d.%x", actionIndex, index, names[:8])
			if saved, ok := journal.secret.Data["cmd."+key]; ok {
				if err := exposeCommandOutput(&ctx, step, saved); err != nil {
					return err
				}
				continue
			}
			if journal.legacy && journal.primaryPending && step.CUE == "" && len(step.CMD.Command) != 0 && (!step.Output.Expose || !laterCueUsesTemplates(mad.Spec.Steps[index+1:])) {
				continue
			}
			if saved, ok := journal.secret.Data["cue."+key]; ok {
				if err := executePreActionCue(ctx, string(saved), obj, m); err != nil {
					return err
				}
				continue
			}
		}
		if err := TemplateParseWithBaseline(ctx, cli, &step, templateValues); err != nil {
			return err
		}
		if step.CUE != "" {
			if journal != nil && journal.primaryPending && !journal.legacy {
				return fmt.Errorf("missing confirmed CUE result for pre-action %q step %q", mad.Name, step.Name)
			}
			if err := mapCue(ctx, &step); err != nil {
				return fmt.Errorf("handle cue error: %s %w", mad.Name, err)
			}
			if err := executePreActionCue(ctx, step.CUE, obj, m); err != nil {
				return fmt.Errorf("execute cue error: %w", err)
			}
			if journal != nil {
				journal.secret.Data["cue."+key] = []byte(step.CUE)
				if err := journal.save(ctx); err != nil {
					return err
				}
			}
		} else if renderOnly {
			return fmt.Errorf("%w: pre-action %q step %q has a non-CUE execution path", ErrPreActionNotRenderSafe, mad.Name, step.Name)
		} else if len(step.CMD.Command) != 0 {
			run := (*exec.Cmd).CombinedOutput
			if journal != nil {
				run = func(cmd *exec.Cmd) ([]byte, error) { return journal.runCommand(ctx, key, step, cmd) }
			}
			if err := executeCmdWithRunner(&ctx, cli, step, m, run); err != nil {
				return fmt.Errorf("execute cmd error: %w", err)
			}
		}
	}

	return nil
}

// Legacy command output can only affect the MID through a later templated
// CUE step of the same action. Its other completed commands need no replay.
func laterCueUsesTemplates(steps []v1.Step) bool {
	for _, step := range steps {
		if strings.Contains(step.CUE, "{{") {
			return true
		}
	}
	return false
}

// executePreActionCue executes CUE for pre-actions
func executePreActionCue(ctx context.Context, cueString string, obj *unstructured.Unstructured, m *v1.MiddlewareAction) (err error) {
	conditionExecuteCue := status.GetCondition(ctx, &m.Status.Conditions, v1.CondTypeExecuteCue)
	defer func() {
		if err != nil {
			conditionExecuteCue.Failed(ctx, safeActionDiagnosticMessage(err.Error()), m.Generation)
		} else {
			conditionExecuteCue.Success(ctx, m.Generation)
		}
	}()

	inst := cuecontext.New().CompileString(cueString)
	target, err := cueTarget(inst.LookupPath(cue.ParsePath("parameters.resource")), false)
	if err != nil {
		return err
	}
	if obj.GetAPIVersion() != target.GetAPIVersion() || obj.GetKind() != target.GetKind() || obj.GetName() != target.GetName() || obj.GetNamespace() != target.GetNamespace() {
		return &status.Diagnostic{
			Phase:        status.PhaseConfigValidation,
			Controller:   "middlewareaction",
			FailedObject: status.ObjectRefFromObject(obj, obj.GroupVersionKind()),
			FieldPath:    "parameters.resource",
			Expected:     cueTargetDescription(target),
			Actual:       cueTargetDescription(obj),
			Generation:   m.Generation,
			Cause:        fmt.Errorf("pre action CUE target resource does not match input object"),
			Next:         "check the pre-action CUE parameters.resource block and the MiddlewareAction target object metadata",
		}
	}

	cueJson, err := inst.LookupPath(cue.ParsePath("output")).MarshalJSON()
	if err != nil {
		return fmt.Errorf("inst to string error: %w", err)
	}

	objJson, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("inst to string error: %w", err)
	}

	var cueMap map[string]any
	if err := kjson.UnmarshalCaseSensitivePreserveInts(cueJson, &cueMap); err != nil {
		return fmt.Errorf("unmarshal cue error: %w", err)
	}

	var objMap map[string]any
	if err := kjson.UnmarshalCaseSensitivePreserveInts(objJson, &objMap); err != nil {
		return fmt.Errorf("unmarshal obj error: %w", err)
	}

	patchBytes, err := json.Marshal(tools.MergeMap(objMap, cueMap))
	if err != nil {
		return fmt.Errorf("marshal patches error: %w", err)
	}

	if err := json.Unmarshal(patchBytes, obj); err != nil {
		return fmt.Errorf("unmarshal deployment error: %w", err)
	}

	return nil
}

func cueTargetDescription(obj *unstructured.Unstructured) string {
	return fmt.Sprintf("apiVersion=%s kind=%s namespace=%s name=%s", obj.GetAPIVersion(), obj.GetKind(), obj.GetNamespace(), obj.GetName())
}
