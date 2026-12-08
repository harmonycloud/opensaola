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

package v1

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func loadCRDDir(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read CRD dir %s: %v", dir, err)
	}
	files := make(map[string][]byte)
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".yaml" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("read CRD file %s: %v", entry.Name(), err)
		}
		files[entry.Name()] = raw
	}
	return files
}

func walkSchemaProps(schema *apiextensionsv1.JSONSchemaProps, path string, visit func(path string, prop *apiextensionsv1.JSONSchemaProps)) {
	if schema == nil {
		return
	}
	visit(path, schema)
	for k, prop := range schema.Properties {
		p := prop
		walkSchemaProps(&p, path+"."+k, visit)
	}
	if schema.AdditionalProperties != nil && schema.AdditionalProperties.Schema != nil {
		walkSchemaProps(schema.AdditionalProperties.Schema, path+".*", visit)
	}
	if schema.Items != nil {
		if schema.Items.Schema != nil {
			walkSchemaProps(schema.Items.Schema, path+"[]", visit)
		}
		for i := range schema.Items.JSONSchemas {
			walkSchemaProps(&schema.Items.JSONSchemas[i], path+"[]", visit)
		}
	}
	for i := range schema.AllOf {
		walkSchemaProps(&schema.AllOf[i], path+".allOf", visit)
	}
	for i := range schema.AnyOf {
		walkSchemaProps(&schema.AnyOf[i], path+".anyOf", visit)
	}
	for i := range schema.OneOf {
		walkSchemaProps(&schema.OneOf[i], path+".oneOf", visit)
	}
	if schema.Not != nil {
		walkSchemaProps(schema.Not, path+".not", visit)
	}
	for k, def := range schema.Definitions {
		d := def
		walkSchemaProps(&d, path+".def."+k, visit)
	}
}

func schemaAt(t *testing.T, root *apiextensionsv1.JSONSchemaProps, path ...string) *apiextensionsv1.JSONSchemaProps {
	t.Helper()
	cur := root
	for _, seg := range path {
		if seg == "[]" {
			if cur.Items == nil || cur.Items.Schema == nil {
				t.Fatalf("expected array items schema before %v", path)
			}
			cur = cur.Items.Schema
			continue
		}
		prop, ok := cur.Properties[seg]
		if !ok {
			t.Fatalf("missing property %q in path %v", seg, path)
		}
		cur = &prop
	}
	return cur
}

func decodeEnumStrings(t *testing.T, rawEnums []apiextensionsv1.JSON) []string {
	t.Helper()
	out := make([]string, 0, len(rawEnums))
	for _, item := range rawEnums {
		var v string
		if err := json.Unmarshal(item.Raw, &v); err != nil {
			t.Fatalf("unmarshal enum item %q: %v", string(item.Raw), err)
		}
		out = append(out, v)
	}
	return out
}

func TestCRDs_K8s121CompatibleAndSyncedWithHelmChart(t *testing.T) {
	t.Parallel()

	baseDir := filepath.Join("..", "..", "config", "crd", "bases")
	chartDir := filepath.Join("..", "..", "chart", "opensaola", "files", "crds")

	baseCRDs := loadCRDDir(t, baseDir)
	chartCRDs := loadCRDDir(t, chartDir)

	if len(baseCRDs) != 8 {
		t.Fatalf("expected 8 CRDs in %s, got %d", baseDir, len(baseCRDs))
	}
	if len(baseCRDs) != len(chartCRDs) {
		t.Fatalf("CRD count mismatch: bases=%d chart=%d", len(baseCRDs), len(chartCRDs))
	}

	names := make([]string, 0, len(baseCRDs))
	for name := range baseCRDs {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		baseRaw := baseCRDs[name]
		chartRaw, ok := chartCRDs[name]
		if !ok {
			t.Fatalf("Helm chart CRD %s missing from %s", name, chartDir)
		}
		if !bytes.Equal(baseRaw, chartRaw) {
			t.Fatalf("Helm chart CRD %s differs from %s; run `make sync-chart-crds`", name, baseDir)
		}
		if strings.Contains(string(baseRaw), "x-kubernetes-validations") {
			t.Fatalf("CRD %s contains CEL x-kubernetes-validations which breaks K8s < 1.25 compatibility", name)
		}

		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(baseRaw, &crd); err != nil {
			t.Fatalf("unmarshal CRD %s: %v", name, err)
		}
		if crd.APIVersion != apiextensionsv1.SchemeGroupVersion.String() {
			t.Fatalf("CRD %s apiVersion = %q, want %q", name, crd.APIVersion, apiextensionsv1.SchemeGroupVersion.String())
		}
		for _, ver := range crd.Spec.Versions {
			if ver.Schema == nil || ver.Schema.OpenAPIV3Schema == nil {
				t.Fatalf("CRD %s version %s missing openAPIV3Schema", name, ver.Name)
			}
			walkSchemaProps(ver.Schema.OpenAPIV3Schema, ver.Name, func(path string, prop *apiextensionsv1.JSONSchemaProps) {
				if len(prop.XValidations) > 0 {
					t.Fatalf("CRD %s path %s has XValidations (%v), violating K8s >= 1.21 compatibility", name, path, prop.XValidations)
				}
			})
		}
	}
}

func TestCRDs_ExpectedOpenAPIConstraints(t *testing.T) {
	t.Parallel()

	baseDir := filepath.Join("..", "..", "config", "crd", "bases")
	parseCRD := func(file string) *apiextensionsv1.JSONSchemaProps {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(baseDir, file))
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatalf("unmarshal %s: %v", file, err)
		}
		return crd.Spec.Versions[0].Schema.OpenAPIV3Schema
	}

	assertEnum := func(root *apiextensionsv1.JSONSchemaProps, want []string, path ...string) {
		t.Helper()
		got := decodeEnumStrings(t, schemaAt(t, root, path...).Enum)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("path %v enum = %v, want %v", path, got, want)
		}
	}
	assertMinLength := func(root *apiextensionsv1.JSONSchemaProps, want int64, path ...string) {
		t.Helper()
		s := schemaAt(t, root, path...)
		if s.MinLength == nil || *s.MinLength != want {
			t.Fatalf("path %v minLength = %v, want %d", path, s.MinLength, want)
		}
	}
	assertMin := func(root *apiextensionsv1.JSONSchemaProps, want float64, path ...string) {
		t.Helper()
		s := schemaAt(t, root, path...)
		if s.Minimum == nil || *s.Minimum != want {
			t.Fatalf("path %v minimum = %v, want %v", path, s.Minimum, want)
		}
	}
	assertMax := func(root *apiextensionsv1.JSONSchemaProps, want float64, path ...string) {
		t.Helper()
		s := schemaAt(t, root, path...)
		if s.Maximum == nil || *s.Maximum != want {
			t.Fatalf("path %v maximum = %v, want %v", path, s.Maximum, want)
		}
	}

	allFiles := []string{
		"middleware.cn_middlewareactionbaselines.yaml",
		"middleware.cn_middlewareactions.yaml",
		"middleware.cn_middlewarebaselines.yaml",
		"middleware.cn_middlewareconfigurations.yaml",
		"middleware.cn_middlewareoperatorbaselines.yaml",
		"middleware.cn_middlewareoperators.yaml",
		"middleware.cn_middlewarepackages.yaml",
		"middleware.cn_middlewares.yaml",
	}
	wantStates := []string{string(StateAvailable), string(StateUnavailable), string(StateUpdating)}
	for _, f := range allFiles {
		root := parseCRD(f)
		assertEnum(root, wantStates, "status", "state")
		assertMin(root, 0, "status", "observedGeneration")
	}

	wantScopes := []string{string(PermissionScopeUnknown), string(PermissionScopeCluster), string(PermissionScopeNamespace)}
	for _, f := range []string{"middleware.cn_middlewareoperators.yaml", "middleware.cn_middlewareoperatorbaselines.yaml"} {
		root := parseCRD(f)
		assertEnum(root, wantScopes, "spec", "permissionScope")
		assertMinLength(root, 1, "spec", "permissions", "[]", "serviceAccountName")
		assertMinLength(root, 1, "spec", "configurations", "[]", "name")
		assertMinLength(root, 1, "spec", "preActions", "[]", "name")
	}

	mab := parseCRD("middleware.cn_middlewareactionbaselines.yaml")
	assertEnum(mab, []string{string(WorkflowPreAction), string(WorkflowNormalAction), string(WorkflowOpsAction)}, "spec", "baselineType")
	if steps := schemaAt(t, mab, "spec", "steps"); steps.MinItems != nil {
		t.Fatalf("MiddlewareActionBaseline spec.steps unexpectedly sets minItems=%d", *steps.MinItems)
	}
	assertMinLength(mab, 1, "spec", "steps", "[]", "name")
	assertEnum(mab, []string{"KubectlGet", "KubectlExec", "KubectlEdit"}, "spec", "steps", "[]", "type")
	assertEnum(mab, []string{"json", "yaml", "string", "text"}, "spec", "steps", "[]", "output", "type")

	ma := parseCRD("middleware.cn_middlewareactions.yaml")
	assertMinLength(ma, 1, "spec", "baseline")
	assertMinLength(ma, 1, "spec", "middlewareName")

	wantDisablePolicies := []string{ConfigurationDisablePolicyDelete, ConfigurationDisablePolicyOrphan}
	for _, f := range []string{"middleware.cn_middlewares.yaml", "middleware.cn_middlewareoperators.yaml"} {
		root := parseCRD(f)
		assertEnum(root, wantDisablePolicies, "status", "renderedConfigurationResources", "[]", "disablePolicy")
		assertEnum(root, wantDisablePolicies, "status", "pendingConfigurationWrite", "resource", "disablePolicy")
		assertMinLength(root, 1, "status", "pendingConfigurationWrite", "id")
		assertMin(root, 0, "status", "renderedConfigurationResourcesGeneration")
	}

	mid := parseCRD("middleware.cn_middlewares.yaml")
	assertMinLength(mid, 1, "spec", "configurations", "[]", "name")
	assertMinLength(mid, 1, "spec", "preActions", "[]", "name")
	assertMin(mid, 0, "status", "customResources", "replicas")
	assertMin(mid, 0, "status", "customResources", "disaster", "gossip", "advertisePort")
	assertMax(mid, 65535, "status", "customResources", "disaster", "gossip", "advertisePort")
	assertMin(mid, 0, "status", "reconcilePause", "generation")
}
