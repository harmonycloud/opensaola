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

package k8s

import (
	"cmp"
	"fmt"
	"strings"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// DeleteFields identifies the only fields a legacy cache entry may supply.
// OperatorBaseline applies to Middleware only. Both of its fields may be
// empty (no operator), but a partial reference is not valid for deletion.
type DeleteFields struct {
	Baseline         *string
	OperatorBaseline *v1.OperatorBaseline
}

func (f DeleteFields) missing(pkg string) []string {
	var missing []string
	if pkg == "" {
		missing = append(missing, "packageName")
	}
	if *f.Baseline == "" {
		missing = append(missing, "baseline")
	}
	if op := f.OperatorBaseline; op != nil {
		switch {
		case op.Name == "" && op.GvkName != "":
			missing = append(missing, "operatorBaseline.Name")
		case op.Name != "" && op.GvkName == "":
			missing = append(missing, "operatorBaseline.GvkName")
		}
	}
	return missing
}

func (f DeleteFields) NeedsFallback(pkg string) (bool, string) {
	if missing := f.missing(pkg); len(missing) > 0 {
		return true, "missing hard requirements: " + strings.Join(missing, ", ")
	}
	return false, ""
}

// ResolveDeleteContext fills missing fields on a private copy, never on the live or cached object.
func ResolveDeleteContext[T any, P objectPointer[T]](cp P, store *cache.Store[string, T], fields func(P) DeleteFields) (P, bool, string, error) {
	dst := fields(cp)
	labels := cp.GetLabels()
	needed, reason := dst.NeedsFallback(labels[v1.LabelPackageName])
	if !needed {
		return cp, false, "all hard requirements already present", nil
	}
	key := client.ObjectKeyFromObject(cp).String()
	cached, hit := store.Get(key)
	if !hit {
		return nil, true, reason, fmt.Errorf("delete context: cache miss for %s (%s)", key, reason)
	}
	if labels == nil {
		labels = make(map[string]string)
		cp.SetLabels(labels)
	}
	labels[v1.LabelPackageName] = cmp.Or(labels[v1.LabelPackageName], P(&cached).GetLabels()[v1.LabelPackageName])
	src := fields(&cached)
	*dst.Baseline = cmp.Or(*dst.Baseline, *src.Baseline)
	if op := dst.OperatorBaseline; op != nil {
		op.Name = cmp.Or(op.Name, src.OperatorBaseline.Name)
		op.GvkName = cmp.Or(op.GvkName, src.OperatorBaseline.GvkName)
	}
	if missing := dst.missing(labels[v1.LabelPackageName]); len(missing) > 0 {
		return nil, true, reason, fmt.Errorf("delete context: hard requirements still unmet after cache fallback for %s: missing %s", key, strings.Join(missing, ", "))
	}
	return cp, true, reason, nil
}
