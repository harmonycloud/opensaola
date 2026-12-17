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
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"k8s.io/apimachinery/pkg/runtime"
)

// The two markers belong to the root only. Legacy fields named schema or
// uiSchema still participate in the original required-key check.
func isRJSFNecessary(fields map[string]any) bool {
	root, ok := fields["schema"].(map[string]any)
	_, hasUI := fields["uiSchema"].(map[string]any)
	return ok && root["type"] == "object" && hasUI
}

type necessarySchemaError struct {
	path, detail string
}

func (e *necessarySchemaError) Error() string { return e.path + ": " + e.detail }

// Assemble an independent schema so backend validation cannot change the form
// consumed by the UI, including nested array items and inline definitions.
func necessarySchema(node map[string]any, path string) (map[string]any, error) {
	source, ok := node["schema"].(map[string]any)
	if !ok {
		return nil, &necessarySchemaError{path + ".schema", "expected an object"}
	}
	doc := runtime.DeepCopyJSON(source)
	props := make(map[string]any)
	if raw, exists := doc["properties"]; exists {
		props, ok = raw.(map[string]any)
		if !ok {
			return nil, &necessarySchemaError{path + ".schema.properties", "expected an object"}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(node)) {
		if name == "schema" || name == "uiSchema" {
			continue
		}
		child, ok := node[name].(map[string]any)
		if !ok {
			return nil, &necessarySchemaError{path + "." + name, "expected a field descriptor"}
		}
		if _, duplicate := props[name]; duplicate {
			return nil, &necessarySchemaError{path + "." + name, "duplicates a schema property"}
		}
		field, err := necessarySchema(child, path+"."+name)
		if err != nil {
			return nil, err
		}
		props[name] = field
	}
	if len(props) > 0 {
		doc["properties"] = props
	}
	return doc, nil
}

// The package's required lists are UI hints. The controller requires every
// declared business property, including hidden fields and array item fields.
// Visit schema positions only: const, enum and default may contain literal data.
func requireBusinessFields(value any) {
	switch schema := value.(type) {
	case []any:
		for _, item := range schema {
			requireBusinessFields(item)
		}
	case map[string]any:
		delete(schema, "required")
		props, _ := schema["properties"].(map[string]any)
		var required []any
		for _, name := range slices.Sorted(maps.Keys(props)) {
			if name != "schema" && name != "uiSchema" {
				required = append(required, name)
			}
		}
		if len(required) > 0 {
			schema["required"] = required
		}
		for keyword, child := range schema {
			switch keyword {
			case "properties", "patternProperties", "definitions", "$defs", "dependencies", "dependentSchemas":
				children, _ := child.(map[string]any)
				for _, sub := range children {
					requireBusinessFields(sub)
				}
			case "items", "additionalItems", "prefixItems", "contains", "additionalProperties", "propertyNames",
				"unevaluatedProperties", "unevaluatedItems", "allOf", "anyOf", "oneOf", "not", "if", "then", "else":
				requireBusinessFields(child)
			}
		}
	}
}

func compileNecessarySchema(tree map[string]any) (*jsonschema.Schema, error) {
	doc, err := necessarySchema(tree, necessaryPath)
	if err != nil {
		return nil, err
	}
	requireBusinessFields(doc)
	const id = "urn:opensaola:necessary"
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft7)
	// Resolve inline references only. The default loader also reads local files.
	compiler.UseLoader(nil)
	if err := compiler.AddResource(id, doc); err != nil {
		return nil, &necessarySchemaError{necessaryPath + ".schema", "cannot register schema"}
	}
	compiled, err := compiler.Compile(id)
	if err != nil {
		// A metaschema failure points into the assembled document, not the MID.
		if invalid, ok := errors.AsType[*jsonschema.SchemaValidationError](err); ok {
			if failure, ok := errors.AsType[*jsonschema.ValidationError](invalid.Err); ok {
				issue := necessaryIssue(failure)
				return nil, &necessarySchemaError{schemaSourcePath(tree, issue.InstanceLocation), "invalid JSON Schema keyword value"}
			}
		}
		// Compiler errors can contain arbitrary literals from the definition.
		if _, ok := errors.AsType[*jsonschema.LoadURLError](err); ok {
			return nil, &necessarySchemaError{necessaryPath + ".schema", "external schema references are disabled"}
		}
		return nil, &necessarySchemaError{necessaryPath + ".schema", "cannot compile schema or resolve its references"}
	}
	return compiled, nil
}

// Map generated properties back to the original descriptor. Once inside
// a native keyword such as items, the remaining path already matches the YAML.
func schemaSourcePath(tree map[string]any, parts []string) string {
	path := necessaryPath
	for len(parts) >= 2 && parts[0] == "properties" {
		child, ok := tree[parts[1]].(map[string]any)
		if !ok || parts[1] == "schema" || parts[1] == "uiSchema" {
			break
		}
		path += "." + parts[1]
		tree, parts = child, parts[2:]
	}
	return strings.TrimSuffix(path+".schema."+strings.Join(parts, "."), ".")
}
