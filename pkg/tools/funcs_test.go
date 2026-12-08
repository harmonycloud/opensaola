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
	"fmt"
	"io"
	"k8s.io/apimachinery/pkg/util/yaml"
	"os"
	"testing"
)

func Test_toCue(t *testing.T) {
	open, err := os.Open("test.yaml")
	if err != nil {
		return
	}
	x, _ := io.ReadAll(open)
	mp := make(map[string]interface{})
	err = yaml.Unmarshal(x, &mp)
	if err != nil {
		panic(err)
	}

	type args struct {
		data interface{}
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "test1",
			args: args{
				data: mp,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := toCue(tt.args.data)
			fmt.Println(s)
		})
	}
}

func TestToCueHardening(t *testing.T) {
	t.Parallel()
	strVal := "hello\n\"world\"\\slash\t!"
	var nilPtr *string
	tests := []struct {
		name string
		in   any
		want string
	}{
		{
			name: "special string escaping",
			in:   strVal,
			want: `"hello\n\"world\"\\slash\t!"`,
		},
		{
			name: "deterministic sorted map keys",
			in:   map[string]any{"z": 1, "a": true, "m": uint64(42)},
			want: `{"a": true, "m": 42, "z": 1}`,
		},
		{
			name: "pointers and nil",
			in:   map[string]any{"ptr": &strVal, "nilPtr": nilPtr, "rawNil": nil},
			want: `{"nilPtr": null, "ptr": "hello\n\"world\"\\slash\t!", "rawNil": null}`,
		},
		{
			name: "uint and float formatting",
			in:   []any{uint8(7), uint64(100), float32(1.5), float64(2.25)},
			want: `[7, 100, 1.5, 2.25]`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := toCue(tc.in); got != tc.want {
				t.Fatalf("toCue(%#v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
