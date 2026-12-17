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
	"strings"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const formDefinition = `{
  "schema":{"type":"object","required":["version","resource"],"additionalProperties":false},
  "uiSchema":{"ui:order":["version","resource","repository","auth"]},
  "version":{"schema":{"type":"string","enum":["8.19.9","9.2.3"],"default":"8.19.9"},"uiSchema":{"ui:widget":"select"}},
  "resource":{
    "schema":{"type":"object"},
    "master":{
      "schema":{"type":"object","required":["volumes"]},
      "replicas":{"schema":{"type":"integer","minimum":3,"not":{"multipleOf":2}}},
      "volumes":{"schema":{"type":"array","minItems":1,"items":{
        "type":"object","properties":{"storageClass":{"type":"string"}}
      }}}
    }
  },
  "auth":{
    "schema":{"type":"object","required":["enabled"],
      "if":{"properties":{"enabled":{"const":true}}},"then":{"required":["uiOnly"],"properties":{"password":{"minLength":8}}}},
    "enabled":{"schema":{"type":"boolean"}},
    "password":{"schema":{"type":"string","pattern":"^[a-z]+$"},"uiSchema":{"ui:widget":"password"}}
  },
  "repository":{"schema":{"type":"string"},"uiSchema":{"ui:widget":"hidden"}}
}`

const formValues = `{"version":"8.19.9","repository":"registry","auth":{"enabled":false,"password":"abcdefgh"},"resource":{"master":{"replicas":3,"volumes":[{"storageClass":"a"},{"storageClass":"b"}]}}}`

func TestNecessaryFormValidation(t *testing.T) {
	t.Parallel()
	base := &v1.MiddlewareBaseline{ObjectMeta: metav1.ObjectMeta{Name: "sample"}}
	base.Spec.Necessary.Raw = []byte(formDefinition)
	for _, tc := range []struct{ name, find, replace, path, expected string }{
		{"all business values without descriptors", "", "", "", ""},
		{"hidden field absent", `"repository":"registry",`, "", "repository", "present"},
		{"object omitted from UI required", `"auth":{"enabled":false,"password":"abcdefgh"},`, "", "auth", "present"},
		{"no default injection", `"version":"8.19.9",`, "", "version", "present"},
		{"enum", "8.19.9", "7.16.2", "version", "enum"},
		{"type", `"replicas":3`, `"replicas":"3"`, "resource.master.replicas", "integer"},
		{"odd", `"replicas":3`, `"replicas":4`, "resource.master.replicas", "not"},
		{"missing child", `"replicas":3,`, "", "resource.master.replicas", "present"},
		{"array element", `"storageClass":"b"`, "", "resource.master.volumes[1].storageClass", "present"},
		{"missing even when disabled", `,"password":"abcdefgh"`, "", "auth.password", "present"},
		{"ignore UI-only required in conditional", "false", "true", "", ""},
		{"retain conditional constraints", `false,"password":"abcdefgh"`, `true,"password":"short"`, "auth.password", "minLength"},
		{"sensitive value", "abcdefgh", "Private@123", "auth.password", "pattern"},
		{"hidden field type", `"registry"`, "false", "repository", "string"},
		{"unknown property", `"auth":`, `"unexpected":true,"auth":`, "", "additionalProperties"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mid := &v1.Middleware{}
			input := strings.Replace(formValues, tc.find, tc.replace, 1)
			mid.Spec.Necessary.Raw = []byte(input)
			err := validateMiddlewareNecessary(mid, base)
			if string(mid.Spec.Necessary.Raw) != input || string(base.Spec.Necessary.Raw) != formDefinition {
				t.Fatal("validation changed the form or submitted data")
			}
			if tc.expected == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			d, ok := errors.AsType[*status.Diagnostic](err)
			if !ok || d.Phase != status.PhaseConfigValidation || d.FieldPath != strings.TrimSuffix("spec.necessary."+tc.path, ".") || d.Expected != tc.expected {
				t.Fatalf("unexpected diagnostic: %v", err)
			}
			if strings.Contains(err.Error(), "Private@123") {
				t.Fatal("diagnostic included submitted password")
			}
		})
	}
}

func TestNecessaryRenderAndDelete(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, definition, values, expected string
		inherit                            bool
	}{
		{"form", formDefinition, formValues, "", false},
		{"empty form", `{"schema":{"type":"object"},"uiSchema":{},"version":{"schema":{"type":"string"}}}`, "", "spec.necessary.version", false},
		{"required hidden repository", `{"schema":{"type":"object","required":[]},"uiSchema":{},"repository":{"schema":{"type":"string"},"uiSchema":{"ui:widget":"hidden"}}}`, "{}", "spec.necessary.repository", false},
		{"UI-only keys", `{"schema":{"type":"object","required":["schema","uiSchema","uiOnly"]},"uiSchema":{}}`, "{}", "", false},
		{"legacy schema field", `{"schema":{"type":"object"}}`, "{}", "spec.necessary.schema", true},
		{"legacy descriptor names", `{"schema":"","uiSchema":"","repository":""}`, `{"schema":"a"}`, "spec.necessary.uiSchema", true},
		{"legacy repository", `{"schema":"","repository":""}`, `{"schema":"a"}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := v1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			labels := map[string]string{v1.LabelPackageName: t.Name()}
			base := &v1.MiddlewareBaseline{ObjectMeta: metav1.ObjectMeta{Name: "form", Labels: labels}}
			base.Spec.Necessary.Raw = []byte(tc.definition)
			base.Spec.Parameters.Raw = []byte(`{"sample":true}`)
			mid := &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "qa", Labels: labels, Generation: 1}}
			mid.Spec.Baseline = base.Name
			if tc.values != "" {
				mid.Spec.Necessary.Raw = []byte(tc.values)
			}
			if tc.name == "form" {
				base.Spec.Parameters.Raw = []byte(`{"tag":"{{ .Necessary.version }}","replicas":"{{ .Necessary.resource.master.replicas }}"}`)
			}
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(base).Build()
			err := TemplateParseWithBaseline(t.Context(), cli, mid)
			if tc.expected == "" && err != nil {
				t.Fatal(err)
			}
			if tc.expected != "" && (err == nil || !strings.Contains(err.Error(), "fieldPath="+tc.expected)) {
				t.Fatalf("expected %s in %v", tc.expected, err)
			}
			if tc.name == "form" && !strings.Contains(string(mid.Spec.Parameters.Raw), "8.19.9") {
				t.Fatalf("unrendered parameters: %s", mid.Spec.Parameters.Raw)
			}
			mid.Spec.Necessary = runtime.RawExtension{}
			if _, err := hydrateDeleteContext(t.Context(), cli, mid); err != nil {
				t.Fatal(err)
			}
			if (len(mid.Spec.Necessary.Raw) > 0) != tc.inherit {
				t.Fatalf("unexpected deletion input: %s", mid.Spec.Necessary.Raw)
			}
		})
	}
}
