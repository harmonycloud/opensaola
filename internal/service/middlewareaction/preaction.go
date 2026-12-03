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

func handlePreActions(ctx context.Context, cli client.Client, m tools.Quoter, renderOnly bool, journal *upgradeActionJournal) (err error) {
	if renderOnly {
		// Validate the entire chain before applying any patch. This prevents a
		// later unsafe action from leaving earlier CUE patches on the render input.
		resolved := make([]resolvedPreAction, 0, len(m.GetPreActions()))
		for _, preAction := range m.GetPreActions() {
			mad, err := getPreActionBaseline(ctx, cli, preAction, m)
			if err != nil {
				return err
			}
			if err := validatePreActionRenderSafe(&mad); err != nil {
				return err
			}
			resolved = append(resolved, resolvedPreAction{reference: preAction, baseline: mad})
		}
		for _, preAction := range resolved {
			if err := applyPreAction(ctx, cli, m, preAction.reference, &preAction.baseline, true, nil, 0); err != nil {
				return err
			}
		}
		return nil
	}

	for index, preAction := range m.GetPreActions() {
		mad, err := getPreActionBaseline(ctx, cli, preAction, m)
		if err != nil {
			return err
		}
		if err := applyPreAction(ctx, cli, m, preAction, &mad, false, journal, index); err != nil {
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

func applyPreAction(ctx context.Context, cli client.Client, m tools.Quoter, preAction v1.PreAction, mad *v1.MiddlewareActionBaseline, renderOnly bool, journal *upgradeActionJournal, actionIndex int) (err error) {
	// err = TemplateParsePreAction(ctx, cli, mad, m)
	// if err != nil {
	// 	logger.Log.Errorf("handle pre action error: %v", err)
	// 	return err
	// }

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

func TemplateParsePreAction(ctx context.Context, cli client.Client, mad *v1.MiddlewareActionBaseline, m *v1.Middleware) (err error) {
	templateValues, err := tools.GetTemplateValues(context.WithValue(ctx, tools.TemplateValuesPreActionNameKey, mad.Name), m)
	if err != nil {
		return fmt.Errorf("get template values error: %w", err)
	}

	mSpecBytes, err := json.Marshal(mad.Spec)
	if err != nil {
		return fmt.Errorf("marshal mad spec error: %w", err)
	}
	mSpecParse, err := tools.TemplateParse(ctx, string(mSpecBytes), templateValues)
	if err != nil {
		return err
	}

	err = json.Unmarshal([]byte(mSpecParse), &mad.Spec)
	if err != nil {
		return fmt.Errorf("unmarshal mSpecMap error: %w", err)
	}

	return nil
}

// ExecutePreAction executes pre-actions
func ExecutePreAction(ctx context.Context, cli client.Client, obj *unstructured.Unstructured, mad *v1.MiddlewareActionBaseline, m *v1.MiddlewareAction) (err error) {
	return executePreAction(ctx, cli, obj, mad, m, false, nil, 0)
}

func executePreAction(ctx context.Context, cli client.Client, obj *unstructured.Unstructured, mad *v1.MiddlewareActionBaseline, m *v1.MiddlewareAction, renderOnly bool, journal *upgradeActionJournal, actionIndex int) (err error) {
	var (
		quoter   tools.Quoter
		objBytes []byte
	)

	objBytes, err = obj.MarshalJSON()
	if err != nil {
		return err
	}

	var parameters map[string]any

	switch obj.GetKind() {
	case "Middleware":
		var middleware = new(v1.Middleware)
		err = json.Unmarshal(objBytes, middleware)
		if err != nil {
			return err
		}
		quoter = middleware
		parameters = make(map[string]any)
		err = kjson.UnmarshalCaseSensitivePreserveInts(middleware.Spec.Parameters.Raw, &parameters)
		if err != nil {
			return err
		}
	case "MiddlewareOperator":
		var middlewareOperator = new(v1.MiddlewareOperator)
		err = json.Unmarshal(objBytes, middlewareOperator)
		if err != nil {
			return err
		}
		quoter = middlewareOperator
	}

	var templateValues *tools.TemplateValues
	templateValues, err = tools.GetTemplateValues(ctx, quoter)
	if err != nil {
		return err
	}

	if m.Spec.Necessary.Raw != nil {
		err = kjson.UnmarshalCaseSensitivePreserveInts(m.Spec.Necessary.Raw, &templateValues.Necessary)
		if err != nil {
			return err
		}
	}

	if parameters != nil {
		templateValues.Parameters = parameters
	}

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

	// Build CUE value
	cueCtx := cuecontext.New()
	inst := cueCtx.CompileString(cueString)

	// Extract fields
	resource := inst.LookupPath(cue.ParsePath("parameters.resource"))
	apiversion, err := resource.LookupPath(cue.ParsePath("apiversion")).String()
	if err != nil {
		return fmt.Errorf("resource apiversion error: %w", err)
	}
	kind, err := resource.LookupPath(cue.ParsePath("kind")).String()
	if err != nil {
		return fmt.Errorf("resource kind error: %w", err)
	}
	name, err := resource.LookupPath(cue.ParsePath("name")).String()
	if err != nil {
		return fmt.Errorf("resource name error: %w", err)
	}
	namespace, err := resource.LookupPath(cue.ParsePath("namespace")).String()
	if err != nil {
		return fmt.Errorf("resource namespace error: %w", err)
	}

	if obj.GetAPIVersion() != apiversion || obj.GetKind() != kind || obj.GetName() != name || obj.GetNamespace() != namespace {
		return &status.Diagnostic{
			Phase:        status.PhaseConfigValidation,
			Controller:   "middlewareaction",
			FailedObject: status.ObjectRefFromObject(obj, obj.GroupVersionKind()),
			FieldPath:    "parameters.resource",
			Expected: fmt.Sprintf("apiVersion=%s kind=%s namespace=%s name=%s",
				apiversion,
				kind,
				namespace,
				name,
			),
			Actual: fmt.Sprintf("apiVersion=%s kind=%s namespace=%s name=%s",
				obj.GetAPIVersion(),
				obj.GetKind(),
				obj.GetNamespace(),
				obj.GetName(),
			),
			Generation: m.Generation,
			Cause:      fmt.Errorf("pre action CUE target resource does not match input object"),
			Next:       "check the pre-action CUE parameters.resource block and the MiddlewareAction target object metadata",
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

	cueMap := make(map[string]interface{})
	err = kjson.UnmarshalCaseSensitivePreserveInts(cueJson, &cueMap)
	if err != nil {
		return fmt.Errorf("unmarshal cue error: %w", err)
	}

	objMap := make(map[string]interface{})
	err = kjson.UnmarshalCaseSensitivePreserveInts(objJson, &objMap)
	if err != nil {
		return fmt.Errorf("unmarshal obj error: %w", err)
	}

	patches := tools.MergeMap(objMap, cueMap)

	patcheBytes, err := json.Marshal(patches)
	if err != nil {
		return fmt.Errorf("marshal patches error: %w", err)
	}

	err = json.Unmarshal(patcheBytes, obj)
	if err != nil {
		return fmt.Errorf("unmarshal deployment error: %w", err)
	}

	return nil
}
