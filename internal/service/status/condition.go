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

package status

import (
	"context"
	"strings"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type Condition struct {
	*metav1.Condition
}

// FieldTopologyRetry recognizes both the v1.5.2 failure persisted before a
// controller upgrade and the migration failure reported by the current writer.
func FieldTopologyRetry(c metav1.Condition, generation int64) bool {
	if c.Status != metav1.ConditionFalse || c.ObservedGeneration != generation ||
		(c.Type != v1.CondTypeBuildExtraResource && c.Type != v1.CondTypeApplyCluster) {
		return false
	}
	return topologyFailureMessage(c.Message)
}

func topologyFailureMessage(message string) bool {
	for _, marker := range []string{
		"managed resource write blocked: resource schema changed since recorded intent",
		"managed resource write blocked: pending field topology changed",
		"managed resource write blocked: legacy pending field topology changed",
		"managed resource write blocked: invalid field history",
		"managed resource write blocked: resource intent record identity mismatch",
		"field topology migration:",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// Unknown condition types retain their previous reason. Step receipts
// have separate rules in Failed and SuccessWithMsg.
var conditionReasons = map[string]struct{ success, failed string }{
	v1.CondTypeChecked:                   {v1.CondReasonCheckedSuccess, v1.CondReasonCheckedFailed},
	v1.CondTypeBuildExtraResource:        {v1.CondReasonBuildExtraResourceSuccess, v1.CondReasonBuildExtraResourceFailed},
	v1.CondTypeApplyRBAC:                 {v1.CondReasonApplyRBACSuccess, v1.CondReasonApplyRBACFailed},
	v1.CondTypeApplyOperator:             {v1.CondReasonApplyOperatorSuccess, v1.CondReasonApplyOperatorFailed},
	v1.CondTypeApplyCluster:              {v1.CondReasonApplyClusterSuccess, v1.CondReasonApplyClusterFailed},
	v1.CondTypeMapCueFields:              {v1.CondReasonMapCueFieldsSuccess, v1.CondReasonMapCueFieldsFailed},
	v1.CondTypeExecuteAction:             {v1.CondReasonExecuteActionSuccess, v1.CondReasonExecuteActionFailed},
	v1.CondTypeExecuteCue:                {v1.CondReasonExecuteCueSuccess, v1.CondReasonExecuteCueFailed},
	v1.CondTypeExecuteCmd:                {v1.CondReasonExecuteCmdSuccess, v1.CondReasonExecuteCmdFailed},
	v1.CondTypeRunning:                   {v1.CondReasonRunningSuccess, v1.CondReasonRunningFailed},
	v1.CondTypeUpdating:                  {v1.CondReasonUpdatingSuccess, v1.CondReasonUpdatingFailed},
	v1.CondTypeTemplateParseWithBaseline: {v1.CondReasonTemplateParseWithBaselineSuccess, v1.CondReasonTemplateParseWithBaselineFailed},
}

// Failed marks the condition as failed
func (c *Condition) Failed(ctx context.Context, message string, og int64) {
	// A temporary API error during recovery must not send a same-generation
	// owner back to existence-only reconciliation. Success clears this marker.
	if FieldTopologyRetry(*c.Condition, og) && !topologyFailureMessage(message) {
		message = "field topology migration: " + message
	}
	c.Status = metav1.ConditionFalse
	c.LastTransitionTime = metav1.Now()
	c.ObservedGeneration = og
	c.Message = message

	if reasons, ok := conditionReasons[c.Type]; ok {
		c.Reason = reasons.failed
	} else if strings.HasPrefix(c.Type, "STEP-") {
		c.Reason = v1.CondReasonExecuteActionFailed
	}
}

// Success marks the condition as succeeded
func (c *Condition) Success(ctx context.Context, og int64) {
	c.Status = metav1.ConditionTrue
	c.LastTransitionTime = metav1.Now()
	c.ObservedGeneration = og
	c.Message = "Succeeded"
	if reasons, ok := conditionReasons[c.Type]; ok {
		c.Reason = reasons.success
	}
}

// SuccessWithMsg marks the condition as succeeded with a custom message
func (c *Condition) SuccessWithMsg(ctx context.Context, msg string, og int64) {
	c.Status = metav1.ConditionTrue
	c.LastTransitionTime = metav1.Now()
	c.ObservedGeneration = og
	c.Message = msg
	switch c.Type {
	case v1.CondTypeExecuteCmd:
		c.Reason = v1.CondReasonExecuteCmdSuccess
	case v1.CondTypeExecuteCue:
		c.Reason = v1.CondReasonExecuteCueSuccess
	}

	if strings.HasPrefix(c.Type, "STEP-") {
		c.Reason = v1.CondReasonExecuteActionSuccess
	}
}

// GetCondition retrieves the specified Condition, initializing it if absent
func GetCondition(ctx context.Context, conditions *[]metav1.Condition, conditionType string) *Condition {
	condition := meta.FindStatusCondition(*conditions, conditionType)
	if condition == nil {
		meta.SetStatusCondition(conditions, ConditionInit(ctx, conditionType, 1))
		condition = meta.FindStatusCondition(*conditions, conditionType)
	}
	return &Condition{Condition: condition}
}

func ConditionInit(ctx context.Context, typo string, og int64) metav1.Condition {
	return metav1.Condition{
		Type:               typo,
		Status:             metav1.ConditionUnknown,
		ObservedGeneration: og,
		LastTransitionTime: metav1.Now(),
		Reason:             v1.CondReasonIniting,
		Message:            "Initializing",
	}
}
