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
	"reflect"
	"strings"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestNecessaryNativeSchema(t *testing.T) {
	t.Parallel()
	base := &v1.MiddlewareBaseline{}
	base.Spec.Necessary.Raw = []byte(`{
		"schema":{"type":"object","required":["id","choice"],
			"definitions":{"identifier":{"type":"integer","const":9007199254740993}},
			"properties":{"note":{"type":"string"}}},
		"uiSchema":{},
		"id":{"schema":{"$ref":"#/definitions/identifier"}},
		"choice":{"schema":{"oneOf":[{"type":"boolean"},{"type":"string","pattern":"^test$"}]}}
	}`)
	for _, tc := range []struct{ input, reject string }{
		{`{"id":9007199254740993,"choice":false,"note":"OK"}`, ""},
		{`{"id":9007199254740993,"choice":false}`, "note"},
		{`{"id":9007199254740992,"choice":false,"note":"OK"}`, "id"},
		{`{"id":9007199254740993,"choice":"Private@123","note":"OK"}`, "choice"},
		{`{"id":9007199254740993,"choice":"test","note":0}`, "note"},
	} {
		mid := &v1.Middleware{}
		mid.Spec.Necessary.Raw = []byte(tc.input)
		err := validateMiddlewareNecessary(mid, base)
		if tc.reject == "" {
			if err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "fieldPath=spec.necessary."+tc.reject) || strings.Contains(err.Error(), "Private@123") {
			t.Fatalf("expected sanitized rejection at %s", tc.reject)
		}
	}
}

func TestNecessaryRequiredIsDerivedOnlyForSchemaObjects(t *testing.T) {
	t.Parallel()
	tree, err := necessaryFields(runtime.RawExtension{Raw: []byte(`{
		"schema":{"type":"object","required":["uiOnly"],"definitions":{
			"row":{"type":"object","required":["uiOnly"],"properties":{
				"count":{"type":"integer"},
				"config":{"const":{"required":["literal"],"properties":{"other":true}}}
			}}
		}},
		"uiSchema":{},
		"rows":{"schema":{"type":"array","items":{"$ref":"#/definitions/row"}}}
	}`)})
	if err != nil {
		t.Fatal(err)
	}
	before := runtime.DeepCopyJSON(tree)
	schema, err := compileNecessarySchema(tree)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, tree) {
		t.Fatal("compilation changed the original form")
	}
	row := map[string]any{"count": 0, "config": map[string]any{
		"required": []any{"literal"}, "properties": map[string]any{"other": true},
	}}
	values := map[string]any{"rows": []any{row}}
	if err := schema.Validate(values); err != nil {
		t.Fatal(err)
	}
	delete(row, "count")
	if err := schema.Validate(values); err == nil {
		t.Fatal("missing property in a referenced array item was accepted")
	}
}

func TestInvalidNecessaryDefinition(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, input, path string }{
		{"invalid type", `"version":{"schema":{"type":"typo"}}`, "version.schema.type"},
		{"broken child", `"version":{"uiSchema":{}}`, "version.schema"},
		{"ambiguous", `"db":{"schema":{"type":"object","properties":{"version":{}}},"version":{"schema":{}}}`, "db.version"},
		{"malformed regex", `"password":{"schema":{"pattern":"[Private@123"}}`, "password.schema.pattern"},
		{"external reference", `"version":{"schema":{"$ref":"file:///Private@123.json"}}`, "schema"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &v1.MiddlewareBaseline{}
			base.Name = "bad-form"
			base.Spec.Necessary.Raw = []byte(`{"schema":{"type":"object"},"uiSchema":{},` + tc.input + `}`)
			err := validateMiddlewareNecessary(&v1.Middleware{}, base)
			d, ok := errors.AsType[*status.Diagnostic](err)
			if !ok || d.Phase != status.PhaseConfigValidation || d.FailedObject.Name != base.Name ||
				d.FieldPath != "spec.necessary."+tc.path || strings.Contains(err.Error(), "Private@123") {
				t.Fatalf("unexpected schema error: %v", err)
			}
		})
	}
}
