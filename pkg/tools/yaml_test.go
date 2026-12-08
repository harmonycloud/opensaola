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

package tools

import (
	"testing"
)

func TestProcessYAMLGoTemp_SingleQuoted(t *testing.T) {
	t.Parallel()

	input := []byte("  value: '{{ .Value }}'")
	want := "  value: {{ .Value }}"

	got := string(ProcessYAMLGoTemp(input))
	if got != want {
		t.Errorf("ProcessYAMLGoTemp() =\n%s\nwant:\n%s", got, want)
	}
}

func TestProcessYAMLGoTemp_DoubleQuoted(t *testing.T) {
	t.Parallel()

	input := []byte(`  value: "{{ .Value }}"`)
	want := "  value: {{ .Value }}"

	got := string(ProcessYAMLGoTemp(input))
	if got != want {
		t.Errorf("ProcessYAMLGoTemp() =\n%s\nwant:\n%s", got, want)
	}
}

func TestProcessYAMLGoTemp_NoTemplate(t *testing.T) {
	t.Parallel()

	input := []byte("name: hello\nreplicas: 3\nimage: nginx:latest")
	want := "name: hello\nreplicas: 3\nimage: nginx:latest"

	got := string(ProcessYAMLGoTemp(input))
	if got != want {
		t.Errorf("ProcessYAMLGoTemp() =\n%s\nwant:\n%s", got, want)
	}
}

func TestProcessYAMLGoTemp_MultipleTemplates(t *testing.T) {
	t.Parallel()

	input := []byte("name: '{{ .Name }}'\nversion: \"{{ .Version }}\"")
	want := "name: {{ .Name }}\nversion: {{ .Version }}"

	got := string(ProcessYAMLGoTemp(input))
	if got != want {
		t.Errorf("ProcessYAMLGoTemp() =\n%s\nwant:\n%s", got, want)
	}
}

func TestProcessYAMLGoTemp_HyphenAndDottedKeys(t *testing.T) {
	t.Parallel()

	input := []byte("app-name: '{{ .Globe.Name }}'\nmy.setting.key: \"{{ .Values.setting }}\"\nnested-quoted: '\"{{ .Values.nested }}\"'")
	want := "app-name: {{ .Globe.Name }}\nmy.setting.key: {{ .Values.setting }}\nnested-quoted: '{{ .Values.nested }}'"

	got := string(ProcessYAMLGoTemp(input))
	if got != want {
		t.Errorf("ProcessYAMLGoTemp() =\n%s\nwant:\n%s", got, want)
	}
}
