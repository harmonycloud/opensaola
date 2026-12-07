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
	"regexp"
	"strings"
)

var (
	yamlSingleQuotePattern          = regexp.MustCompile(`(\s*[A-Za-z0-9_.-]+\s*:\s*)'(\{\{.*?\}\})'`)
	yamlDoubleQuotePattern          = regexp.MustCompile(`(\s*[A-Za-z0-9_.-]+\s*:\s*)"(\{\{.*?\}\})"`)
	yamlNestedDoubleInSinglePattern = regexp.MustCompile(`(\s*[A-Za-z0-9_.-]+\s*:\s*)'("(\{\{.*?\}\})")'`)
	yamlNestedSingleInDoublePattern = regexp.MustCompile(`(\s*[A-Za-z0-9_.-]+\s*:\s*)"('(\{\{.*?\}\})')"`)
)

func ProcessYAMLGoTemp(yamlBytes []byte) []byte {
	yamlString := string(yamlBytes)
	lines := strings.Split(yamlString, "\n")

	for idx, line := range lines {
		// Handle nested quotes: '"{{...}}"' -> '{{...}}'
		if yamlNestedDoubleInSinglePattern.MatchString(line) {
			line = yamlNestedDoubleInSinglePattern.ReplaceAllString(line, `${1}'${3}'`)
		} else if yamlNestedSingleInDoublePattern.MatchString(line) {
			// Handle nested quotes: "'{{...}}'" -> "{{...}}"
			line = yamlNestedSingleInDoublePattern.ReplaceAllString(line, `${1}"${3}"`)
		} else if yamlSingleQuotePattern.MatchString(line) {
			// Handle single-quoted Go template: '{{...}}' -> {{...}}
			line = yamlSingleQuotePattern.ReplaceAllString(line, `${1}${2}`)
		} else if yamlDoubleQuotePattern.MatchString(line) {
			// Handle double-quoted Go template: "{{...}}" -> {{...}}
			line = yamlDoubleQuotePattern.ReplaceAllString(line, `${1}${2}`)
		}
		lines[idx] = line
	}

	// Convert the processed string back to a byte slice and return
	return []byte(strings.Join(lines, "\n"))
}
