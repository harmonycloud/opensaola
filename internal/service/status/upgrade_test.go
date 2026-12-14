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

package status

import (
	"errors"
	"strings"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestUpdatingRetryAndNewRequest(t *testing.T) {
	mid := &v1.Middleware{ObjectMeta: metav1.ObjectMeta{
		Generation: 7, Labels: map[string]string{v1.LabelPackageVersion: "1"},
		Annotations: map[string]string{v1.LabelUpdate: "2"},
	}}
	conditions := &mid.Status.Conditions
	FailUpgrade(mid, conditions, errors.New("baseline unavailable"))
	failed := (*conditions)[0]
	BeginUpgrade(mid, conditions, v1.StateUnavailable)
	if len(*conditions) != 1 || (*conditions)[0] != failed {
		t.Fatalf("retry cleared failure: %+v", *conditions)
	}
	// The previous request ended on a healthy source. An explicit retry of
	// the same version must supersede that failure, even at the same generation.
	BeginUpgrade(mid, conditions, v1.StateAvailable)
	if c := meta.FindStatusCondition(*conditions, v1.CondTypeUpdating); c == nil || c.Status != metav1.ConditionUnknown || c.Reason != v1.CondReasonIniting {
		t.Fatalf("new request still shows previous attempt: %+v", c)
	}
}

func TestUpdatingLegacyPublicationHasNoInventedSourceVersion(t *testing.T) {
	mo := &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{
		Generation: 3, Labels: map[string]string{v1.LabelPackageVersion: "2"},
		Annotations: map[string]string{v1.AnnotationPendingUpgrade: `{"id":"old","target":{"version":"2"}}`},
	}}
	SetUpdating(mo, &mo.Status.Conditions, v1.CondReasonUpdatingSuccess, "")
	if got := mo.Status.Conditions[0].Message; !strings.Contains(got, "to 2") || strings.Contains(got, "from") {
		t.Fatalf("expected only the known target version, got %q", got)
	}
}
