/*
Copyright 2026 The OpenSaola Authors.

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
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"github.com/harmonycloud/opensaola/pkg/tools"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"k8s.io/apimachinery/pkg/runtime"
)

const necessaryPath = "spec.necessary"

func necessaryFields(raw runtime.RawExtension) (map[string]any, error) {
	data, err := raw.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("marshal necessary error: %w", err)
	}
	// Keep JSON numbers exact on both sides of enum, const and range checks.
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("unmarshal necessary error: %w", err)
	}
	if value == nil {
		return map[string]any{}, nil
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("expected an object at " + necessaryPath)
	}
	return fields, nil
}

func validateMiddlewareNecessary(m *v1.Middleware, baseline *v1.MiddlewareBaseline) error {
	fields, err := necessaryFields(baseline.Spec.Necessary)
	if err != nil {
		return err
	}
	if isRJSFNecessary(fields) {
		return validateRJSFNecessary(m, baseline, fields)
	}

	data, err := m.Spec.Necessary.MarshalJSON()
	if err != nil {
		return fmt.Errorf("marshal necessary error: %w", err)
	}
	actual, err := tools.JsonToMap(data)
	if err != nil {
		return fmt.Errorf("unmarshal necessary error: %w", err)
	}
	if path, want, got, missing := missingNecessaryFieldPath(fields, actual, necessaryPath); missing {
		return missingNecessaryDiagnostic(m, *baseline, path, want, got)
	}
	return nil
}

func validateRJSFNecessary(m *v1.Middleware, baseline *v1.MiddlewareBaseline, fields map[string]any) error {
	diagnostic := &status.Diagnostic{
		Phase:              status.PhaseConfigValidation,
		Controller:         "middleware",
		Resource:           middlewareObjectRef(m),
		FieldPath:          necessaryPath,
		Generation:         m.Generation,
		ObservedGeneration: m.Status.ObservedGeneration,
	}
	schema, err := compileNecessarySchema(fields)
	if err != nil {
		if issue, ok := errors.AsType[*necessarySchemaError](err); ok {
			diagnostic.FieldPath = issue.path
		}
		diagnostic.FailedObject = status.ObjectRefFromObject(baseline, v1.GroupVersion.WithKind("MiddlewareBaseline"))
		diagnostic.Cause = fmt.Errorf("invalid MiddlewareBaseline %s necessary: %w", baseline.Name, err)
		diagnostic.Next = "correct the necessary schema in the selected MiddlewareBaseline"
		return diagnostic
	}
	values, err := necessaryFields(m.Spec.Necessary)
	if err != nil {
		diagnostic.Cause = errors.New("expected an object at " + necessaryPath)
		return diagnostic
	}
	if err := schema.Validate(values); err != nil {
		// Library messages may include the submitted value. Only report the
		// instance path, keyword and type, even in wrapped upgrade failures.
		diagnostic.Next = "correct the Middleware parameters for baseline " + baseline.Name
		diagnostic.Expected, diagnostic.Actual = "schema match", "invalid"
		if failure, ok := errors.AsType[*jsonschema.ValidationError](err); ok {
			diagnostic.FieldPath, diagnostic.Expected, diagnostic.Actual = necessaryFailure(necessaryIssue(failure), values)
		}
		diagnostic.Cause = fmt.Errorf("invalid %s: expected %s, got %s", diagnostic.FieldPath, diagnostic.Expected, diagnostic.Actual)
		return diagnostic
	}
	return nil
}

func necessaryIssue(e *jsonschema.ValidationError) *jsonschema.ValidationError {
	for len(e.Causes) > 0 {
		switch e.ErrorKind.(type) {
		case *kind.OneOf, *kind.AnyOf:
			// A single failing alternative need not be the user's intended variant.
			return e
		}
		// Map traversal order changes between reconciles. Keep the reported
		// field stable so repeated validation does not churn status.
		e = slices.MinFunc(e.Causes, func(a, b *jsonschema.ValidationError) int {
			return slices.Compare(a.InstanceLocation, b.InstanceLocation)
		})
	}
	return e
}

func necessaryFailure(issue *jsonschema.ValidationError, value any) (path, expected, actual string) {
	path = necessaryPath
	for _, part := range issue.InstanceLocation {
		switch node := value.(type) {
		case []any:
			path += "[" + part + "]"
			if index, err := strconv.Atoi(part); err == nil && index >= 0 && index < len(node) {
				value = node[index]
			}
		case map[string]any:
			path += "." + part
			value = node[part]
		}
	}
	switch rule := issue.ErrorKind.(type) {
	case *kind.Required:
		if len(rule.Missing) > 0 {
			return path + "." + rule.Missing[0], "present", "missing"
		}
	case *kind.Dependency:
		if len(rule.Missing) > 0 {
			return path + "." + rule.Missing[0], "present", "missing"
		}
	case *kind.Type:
		return path, strings.Join(rule.Want, "|"), rule.Got
	case *kind.Not:
		return path, "not", "disallowed"
	}
	if keywords := issue.ErrorKind.KeywordPath(); len(keywords) > 0 {
		return path, keywords[0], "invalid"
	}
	return path, "schema match", "invalid"
}
