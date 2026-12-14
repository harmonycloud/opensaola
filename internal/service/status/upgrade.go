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
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// UpgradePublication is stored in pending-upgrade when the version labels switch.
// Older receipts lack the source version. Only MID checkpoints its primary write.
type UpgradePublication struct {
	ID                string        `json:"id"`
	SourceVersion     string        `json:"sourceVersion,omitempty"`
	Target            UpgradeTarget `json:"target"`
	PrimaryGeneration *int64        `json:"primaryGeneration,omitempty"`
	LegacyGeneration  *int64        `json:"legacyGeneration,omitempty"`
}

type UpgradeTarget struct {
	Package  string `json:"package"`
	Version  string `json:"version,omitempty"`
	Baseline string `json:"baseline"`
}

// Before selection, use the requested version even if a previous publication is pending.
func upgradeDescription(owner metav1.Object) string {
	from, to := owner.GetLabels()[v1.LabelPackageVersion], owner.GetAnnotations()[v1.LabelUpdate]
	if to == "" {
		var pending UpgradePublication
		to = from
		from = ""
		if json.Unmarshal([]byte(owner.GetAnnotations()[v1.AnnotationPendingUpgrade]), &pending) == nil {
			from = pending.SourceVersion
			if to == "" {
				to = pending.Target.Version
			}
		}
	}
	if to == "" {
		return "package " + owner.GetLabels()[v1.LabelPackageName]
	}
	if from == "" {
		return "package to " + to
	}
	return "package from " + from + " to " + to
}

// BeginUpgrade preserves the previous attempt during an automatic retry, but
// a fresh request on a healthy installation always starts at Unknown.
func BeginUpgrade(owner metav1.Object, conditions *[]metav1.Condition, state v1.State) {
	previous := meta.FindStatusCondition(*conditions, v1.CondTypeUpdating)
	if previous != nil && previous.ObservedGeneration == owner.GetGeneration() && state != v1.StateAvailable {
		target := upgradeDescription(owner)
		if previous.Status == metav1.ConditionFalse && strings.HasPrefix(previous.Message, "Failed to upgrade "+target+": ") {
			return
		}
		if previous.Status == metav1.ConditionUnknown && strings.HasPrefix(previous.Message, "Upgrading "+target+": ") {
			return
		}
	}
	SetUpdating(owner, conditions, v1.CondReasonIniting, "")
}

// SetUpdating retains one upgrade result and only advances the transition time on a status change.
func SetUpdating(owner metav1.Object, conditions *[]metav1.Condition, reason, detail string) {
	target := upgradeDescription(owner)
	c := metav1.Condition{
		Type: v1.CondTypeUpdating, ObservedGeneration: owner.GetGeneration(),
		Status: metav1.ConditionUnknown, Reason: reason,
	}
	switch reason {
	case v1.CondReasonUpdatingSuccess:
		c.Status = metav1.ConditionTrue
		c.Message = "Successfully upgraded " + target
	case v1.CondReasonUpdatingFailed:
		c.Status = metav1.ConditionFalse
		c.Message = "Failed to upgrade " + target + ": " + detail
	default:
		if reason != v1.CondReasonIniting && meta.IsStatusConditionFalse(*conditions, c.Type) {
			return
		}
		c.Message = "Upgrading " + target
		if detail != "" {
			c.Message += ": " + detail
		}
	}
	meta.SetStatusCondition(conditions, c)
}

// Keep the stage and cause readable. Detailed diagnostics remain on the stage condition.
func FailUpgrade(owner metav1.Object, conditions *[]metav1.Condition, err error) {
	detail := strings.TrimPrefix(err.Error(), "upgrade failed: ")
	if d, ok := errors.AsType[*Diagnostic](err); ok && d.Cause != nil {
		detail = strings.Replace(detail, d.Error(), fmt.Sprintf("%s: %v", d.Phase, d.Cause), 1)
	}
	SetUpdating(owner, conditions, v1.CondReasonUpdatingFailed, detail)
}
