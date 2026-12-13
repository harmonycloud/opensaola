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
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/pkg/tools/ctxkeys"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	kjson "sigs.k8s.io/json"
	"sigs.k8s.io/yaml"
)

var cmdStepTimeout = 5 * time.Minute

const (
	maxActionCommandOutputBytes = 1 << 20
	actionTruncatedSuffix       = "\n[output truncated]"
)

type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newCappedBuffer(limit int) *cappedBuffer {
	return &cappedBuffer{limit: limit}
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		if len(p) > 0 {
			b.truncated = true
		}
		return len(p), nil
	}
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		if len(p) <= remaining {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:remaining])
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *cappedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]byte, b.buf.Len(), b.buf.Len()+len(actionTruncatedSuffix))
	copy(out, b.buf.Bytes())
	if b.truncated {
		out = append(out, actionTruncatedSuffix...)
	}
	return out
}

func runBoundedCommand(cmd *exec.Cmd) ([]byte, error) {
	buf := newCappedBuffer(maxActionCommandOutputBytes)
	cmd.Stdout = buf
	cmd.Stderr = buf
	err := cmd.Run()
	return buf.Bytes(), err
}

// executeCmd executes a CMD step
func executeCmd(ctx *context.Context, cli client.Client, step v1.Step, m *v1.MiddlewareAction) error {
	return executeCmdWithRunner(ctx, cli, step, m, runBoundedCommand)
}

func executeCmdWithRunner(ctx *context.Context, cli client.Client, step v1.Step, m *v1.MiddlewareAction, run func(*exec.Cmd) ([]byte, error)) error {
	return executeStep(ctx, cli, step, m, func(step v1.Step) (string, error) {
		cmdCtx, cancel := context.WithTimeout(*ctx, cmdStepTimeout)
		defer cancel()

		if len(step.CMD.Command) == 0 {
			return "", errors.New("command must not be empty")
		}
		// This runs shell syntax. Only trusted callers may create or modify actions.
		cmd := exec.CommandContext(cmdCtx, "sh", "-c", strings.Join(step.CMD.Command, " "))

		log.FromContext(*ctx).V(1).Info("executing command step", "step", step.Name, "commandArgs", len(step.CMD.Command))

		output, err := run(cmd)
		if err != nil {
			if cmdCtx.Err() != nil {
				err = fmt.Errorf("%w: %w", cmdCtx.Err(), err)
			}
			return "", commandStepError(err, output)
		}
		return commandStepSuccessMessage(output), exposeCommandOutput(ctx, step, output)
	})
}

func exposeCommandOutput(ctx *context.Context, step v1.Step, output []byte) error {
	if !step.Output.Expose {
		return nil
	}
	if step.Output.Type == "string" {
		output = bytes.ReplaceAll(output, []byte("\n"), nil)
	}
	return exposeStepOutput(ctx, step, output)
}

// exposeStepOutput decodes a command or HTTP response for subsequent step templates.
func exposeStepOutput(ctx *context.Context, step v1.Step, output []byte) error {
	entry := make(map[string]any)
	switch step.Output.Type {
	case "json", "yaml":
		if step.Output.Type == "yaml" {
			var err error
			output, err = yaml.YAMLToJSON(output)
			if err != nil {
				return parseExposedOutputError(step.Output.Type, step.Name)
			}
		}
		var content map[string]any
		if err := kjson.UnmarshalCaseSensitivePreserveInts(output, &content); err != nil {
			return parseExposedOutputError(step.Output.Type, step.Name)
		}
		entry["output"] = exposedObjectValue(step.Output.Type, content)
	case "string":
		entry["output"] = string(output)
	}
	storeStepOutput(ctx, step.Name, entry)
	return nil
}

// Older action templates receive an empty map for a null or empty YAML document,
// and a nil map for JSON null. Keep the distinction when the object is missing.
func exposedObjectValue(format string, content map[string]any) map[string]any {
	if format == "yaml" && content == nil {
		return map[string]any{}
	}
	return content
}

func storeStepOutput(ctx *context.Context, name string, entry map[string]any) {
	steps := ctxkeys.StepFrom(*ctx)
	steps[name] = entry
	*ctx = ctxkeys.WithStep(*ctx, steps)
}
