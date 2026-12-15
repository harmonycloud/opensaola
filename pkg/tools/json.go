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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type StructMergeType string

const (
	StructMergeMapType   StructMergeType = "map"
	StructMergeArrayType StructMergeType = "array"
)

// Keep number tokens exact until they reach their destination type. In
// particular a RawExtension may carry an int64 that a float64 cannot represent.
func decodeMergeJSON(data []byte, into any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	return decoder.Decode(into)
}

func marshalPair(old, new any) ([]byte, []byte, error) {
	a, err := json.Marshal(old)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal old object: %w", err)
	}
	b, err := json.Marshal(new)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal new object: %w", err)
	}
	return a, b, nil
}

// Merges preserve number tokens. Comparisons retain json.Unmarshal's
// float64 semantics, including its type errors for the requested shape.
func decodePair[T any](old, new []byte, decode func([]byte, any) error) (a, b T, err error) {
	if err := decode(old, &a); err != nil {
		return a, b, fmt.Errorf("failed to unmarshal old object: %w", err)
	}
	if err := decode(new, &b); err != nil {
		return a, b, fmt.Errorf("failed to unmarshal new object: %w", err)
	}
	return a, b, nil
}

func StructMerge(old, new any, typo StructMergeType) error {
	a, b, err := marshalPair(old, new)
	if err != nil || string(a) == "null" {
		return err
	}
	if string(b) == "null" {
		return decodeMergeJSON(a, new)
	}
	switch typo {
	case StructMergeMapType:
		return mergeJSON(a, b, new, MergeMap)
	case StructMergeArrayType:
		return mergeJSON(a, b, new, MergeArray)
	default:
		// Preserve the empty-input error for an unknown merge type.
		return decodeMergeJSON(nil, new)
	}
}

func mergeJSON[T any](old, new []byte, dst any, merge func(T, T) T) error {
	a, b, err := decodePair[T](old, new, decodeMergeJSON)
	if err != nil {
		return err
	}
	data, err := json.Marshal(merge(a, b))
	if err != nil {
		return fmt.Errorf("failed to marshal result: %w", err)
	}
	return decodeMergeJSON(data, dst)
}

func MergeMap(old, new map[string]any) map[string]any {
	if old == nil {
		old = make(map[string]any, len(new))
	}
	for key, v := range new {
		switch item := v.(type) {
		case map[string]any:
			if prev, ok := old[key].(map[string]any); ok {
				v = MergeMap(prev, item)
			}
		case []any:
			if prev, ok := old[key].([]any); ok {
				v = MergeArray(prev, item)
			}
		}
		old[key] = v
	}
	return old
}

func MergeMapString(old, new map[string]string) map[string]string {
	maps.Copy(old, new)
	return old
}

var ArrayStructKey = []string{"name", "serviceAccountName"}

func MergeArray(old, new []any) []any {
	for i, v := range new {
		item, ok := v.(map[string]any)
		if !ok {
			old = new
			continue
		}
		// Merge every matching element. Even a nonmatching shared key
		// rules out a positional update.
		shared, matched := false, false
		for j, previous := range old {
			obj, _ := previous.(map[string]any)
			for _, key := range ArrayStructKey {
				a, aOK := obj[key]
				b, bOK := item[key]
				if !aOK || !bOK {
					continue
				}
				shared = true
				if reflect.DeepEqual(a, b) {
					old[j] = MergeMap(obj, item)
					matched = true
					break
				}
			}
		}
		if matched {
			continue
		}
		if shared || i >= len(old) {
			old = append(old, item)
		} else if previous, ok := old[i].(map[string]any); ok {
			old[i] = MergeMap(previous, item)
		} else {
			old[i] = item
		}
	}
	return old
}

// generateComparableKey generates a unique key to identify non-structured array elements, supporting multiple types.
func generateComparableKey(value interface{}) string {
	switch v := value.(type) {
	case string:
		return v
	case int, int64, float64, bool:
		return fmt.Sprintf("%v", v)
	default:
		// For complex types (e.g. map), use JSON serialization
		bytes, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(bytes)
	}
}

// ExtractJsonKey extracts the leaf keys from JSON in dot-notation format (xx.xx.x.x).
func ExtractJsonKey(jsonStr string) (jsonMap map[string]any, err error) {
	jsonNode := gjson.Parse(jsonStr)
	jsonMap = make(map[string]any)
	if jsonNode.Type != gjson.JSON {
		return nil, fmt.Errorf("invalid json format")
	}
	recursionHandleNode("", jsonNode, jsonMap)
	return
}

// CompareJson compares two JSON values.
// Note: only compares keys that exist in old.
func CompareJson(ctx context.Context, new, old any) (isSame bool, err error) {
	// Compare the CR spec
	newBytes, _ := json.Marshal(new)
	oldBytes, _ := json.Marshal(old)
	newKeyMap, err := ExtractJsonKey(string(newBytes))
	if err != nil {
		return false, fmt.Errorf("invalid new json format")
	}
	oldKeyMap, err := ExtractJsonKey(string(oldBytes))
	if err != nil {
		return false, fmt.Errorf("invalid old json format")
	}
	l := log.FromContext(ctx).WithName("json")
	for k, v := range oldKeyMap {
		if v != nil && newKeyMap[k] != v {
			l.Info("json diff detected", "key", k, "old", v, "new", newKeyMap[k])
			return false, nil
		}
	}
	return true, nil
}

func recursionHandleNode(key string, node gjson.Result, jsonMap map[string]any) {
	switch {
	case node.IsObject():
		for name, child := range node.Map() {
			recursionHandleNode(key+"."+strings.ReplaceAll(name, ".", "\\."), child, jsonMap)
		}
	case node.IsArray():
		array := node.Array()
		sortJSONElements(array)
		for i, child := range array {
			recursionHandleNode(fmt.Sprintf("%s.%d", key, i), child, jsonMap)
		}
	case node.Type != gjson.JSON:
		jsonMap[key[1:]] = node.Value()
	}
}

func sortJSONElements(array []gjson.Result) {
	byName := !slices.ContainsFunc(array, func(item gjson.Result) bool {
		_, named := item.Map()["name"]
		return !item.IsObject() || !named
	})
	if byName {
		sort.Slice(array, func(i, j int) bool { return array[i].Get("name").String() < array[j].Get("name").String() })
		return
	}
	// Serialize each unnamed element only once.
	type element struct {
		key  string
		node gjson.Result
	}
	items := make([]element, len(array))
	for i, node := range array {
		items[i] = element{generateComparableKey(node.Value()), node}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].key < items[j].key })
	for i, item := range items {
		array[i] = item.node
	}
}

// ParseJsonkvToMap parses a JSON key-value pair into a map.
func ParseJsonkvToMap(ctx context.Context, mp map[string]interface{}, key string, value interface{}) error {
	mpBytes, err := json.Marshal(mp)
	if err != nil {
		return err
	}
	result, err := sjson.Set(string(mpBytes), key, value)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(result), &mp)
}

func StructCompare(old, new any, typo StructMergeType) (bool, error) {
	a, b, err := marshalPair(old, new)
	if err != nil {
		return false, err
	}
	// At the root, null and an empty collection of the selected shape
	// compare equal. Nested null values remain distinct from collections.
	switch typo {
	case StructMergeMapType:
		left, right, err := decodePair[map[string]any](a, b, json.Unmarshal)
		return err == nil && maps.EqualFunc(left, right, equalJSONValue), err
	case StructMergeArrayType:
		left, right, err := decodePair[[]any](a, b, json.Unmarshal)
		return err == nil && slices.EqualFunc(left, right, equalJSONValue), err
	default:
		return true, nil
	}
}

// Values decoded by json.Unmarshal are trees of maps, slices and comparable scalars.
func equalJSONValue(a, b any) bool {
	switch v := a.(type) {
	case map[string]any:
		other, ok := b.(map[string]any)
		return ok && maps.EqualFunc(v, other, equalJSONValue)
	case []any:
		other, ok := b.([]any)
		return ok && slices.EqualFunc(v, other, equalJSONValue)
	default:
		return a == b
	}
}
