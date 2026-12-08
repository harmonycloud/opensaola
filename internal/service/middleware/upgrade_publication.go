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

package middleware

import (
	"context"
	"encoding/json"
	"fmt"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/middlewareaction"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The selected package labels, baseline, and publication ID are switched by a
// single API patch. Only the receipt and its phase are controller metadata.
type upgradePublication struct {
	ID                string        `json:"id"`
	Target            upgradeTarget `json:"target"`
	PrimaryGeneration *int64        `json:"primaryGeneration,omitempty"`
	LegacyGeneration  *int64        `json:"legacyGeneration,omitempty"`
}

type upgradeTarget struct {
	Package  string `json:"package"`
	Version  string `json:"version,omitempty"`
	Baseline string `json:"baseline"`
}

func selectedUpgradeTarget(mid *v1.Middleware) upgradeTarget {
	return upgradeTarget{Package: mid.Labels[v1.LabelPackageName], Version: mid.Labels[v1.LabelPackageVersion], Baseline: mid.Spec.Baseline}
}

func patchUpgradeOwner(ctx context.Context, cli client.Client, mid *v1.Middleware, change func(*v1.Middleware)) error {
	ctx = apply.WithMiddlewareUpgrade(ctx, mid)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live := new(v1.Middleware)
		if err := apply.ManagedResourceReader(cli).Get(ctx, client.ObjectKeyFromObject(mid), live); err != nil {
			return err
		}
		if err := apply.CheckMiddlewareUpgradeOwner(ctx, live); err != nil {
			return err
		}
		before := live.DeepCopy()
		change(live)
		if err := cli.Patch(ctx, live, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		mid.ObjectMeta = live.ObjectMeta
		mid.Spec.Baseline = live.Spec.Baseline
		return nil
	})
}

func startUpgradePublication(ctx context.Context, cli client.Client, mid *v1.Middleware, publication upgradePublication) error {
	publication.ID = string(uuid.NewUUID())
	raw, err := json.Marshal(publication)
	if err != nil {
		return err
	}
	return patchUpgradeOwner(ctx, cli, mid, func(live *v1.Middleware) {
		if live.Labels == nil {
			live.Labels = make(map[string]string)
		}
		if live.Annotations == nil {
			live.Annotations = make(map[string]string)
		}
		if publication.Target.Package != "" {
			live.Labels[v1.LabelPackageName] = publication.Target.Package
		}
		if publication.Target.Version != "" {
			live.Labels[v1.LabelPackageVersion] = publication.Target.Version
		}
		live.Spec.Baseline = publication.Target.Baseline
		delete(live.Annotations, v1.LabelUpdate)
		delete(live.Annotations, v1.LabelBaseline)
		live.Annotations[v1.AnnotationPendingUpgrade] = string(raw)
	})
}

// Older controllers consumed the upgrade request before the primary write.
// UpdatingSuccess paired with ApplyClusterFailed identifies a switched package
// whose pre-actions and Configurations already succeeded.
func RecoverLegacyUpgrade(ctx context.Context, cli client.Client, mid *v1.Middleware) error {
	if mid.Annotations[v1.AnnotationPendingUpgrade] != "" || mid.Annotations[v1.LabelUpdate] != "" {
		return nil
	}
	applied := meta.FindStatusCondition(mid.Status.Conditions, v1.CondTypeApplyCluster)
	switched := meta.FindStatusCondition(mid.Status.Conditions, v1.CondTypeUpdating)
	failed := applied != nil && applied.ObservedGeneration == mid.Generation && applied.Status == metav1.ConditionFalse && applied.Reason == v1.CondReasonApplyClusterFailed
	legacy := switched != nil && switched.Status == metav1.ConditionTrue && switched.Reason == v1.CondReasonUpdatingSuccess && switched.ObservedGeneration == mid.Generation
	if mid.Status.State != v1.StateUpdating && !(legacy && failed) {
		return nil
	}
	publication := upgradePublication{Target: selectedUpgradeTarget(mid), LegacyGeneration: &mid.Generation}
	if failed {
		publication.PrimaryGeneration = &mid.Generation
	}
	return startUpgradePublication(ctx, cli, mid, publication)
}

func publishUpgrade(ctx context.Context, cli client.Client, action consts.HandleAction, mid *v1.Middleware) error {
	var publication upgradePublication
	if err := json.Unmarshal([]byte(mid.Annotations[v1.AnnotationPendingUpgrade]), &publication); err != nil || publication.ID == "" {
		return fmt.Errorf("invalid Middleware upgrade publication receipt")
	}
	if !meta.IsStatusConditionTrue(mid.Status.Conditions, v1.CondTypeChecked) {
		return fmt.Errorf("Middleware is awaiting validation before publishing the upgrade")
	}
	ctx = apply.WithMiddlewareUpgrade(ctx, mid)
	rendered := mid.DeepCopy()
	// Typed client reads can omit TypeMeta. PreActions validate their input GVK.
	rendered.SetGroupVersionKind(v1.GroupVersion.WithKind("Middleware"))
	defer func() { mid.Status = rendered.Status }()
	if err := TemplateParseWithBaseline(ctx, cli, rendered); err != nil {
		return err
	}
	target := selectedUpgradeTarget(mid)
	primaryPending := publication.Target == target && publication.PrimaryGeneration != nil && *publication.PrimaryGeneration == mid.Generation
	legacy := publication.Target == target && publication.LegacyGeneration != nil && *publication.LegacyGeneration == mid.Generation
	if err := middlewareaction.HandleUpgradePreActions(ctx, cli, rendered, publication.ID, primaryPending, legacy); err != nil {
		status.GetCondition(ctx, &rendered.Status.Conditions, v1.CondTypeUpdating).Failed(ctx, err.Error(), mid.Generation)
		return fmt.Errorf("handle upgrade preActions: %w", err)
	}
	if !primaryPending || mid.Status.PendingConfigurationWrite != nil {
		if err := handleExtraResource(ctx, cli, action, rendered); err != nil {
			return fmt.Errorf("build extra resource: %w", err)
		}
		publication.Target = target
		publication.PrimaryGeneration = &mid.Generation
		if !legacy || !primaryPending {
			publication.LegacyGeneration = nil
		}
		raw, err := json.Marshal(publication)
		if err != nil {
			return err
		}
		if err := patchUpgradeOwner(ctx, cli, mid, func(live *v1.Middleware) {
			live.Annotations[v1.AnnotationPendingUpgrade] = string(raw)
		}); err != nil {
			return err
		}
		ctx = apply.WithMiddlewareUpgrade(ctx, mid)
	}
	if err := buildCustomResource(ctx, cli, action, rendered); err != nil {
		return fmt.Errorf("build cr: %w", err)
	}
	return nil
}

// CompleteUpgradePublication acknowledges the selected target after the normal
// publish/update path, including any concurrent pause-resume finalization.
func CompleteUpgradePublication(ctx context.Context, cli client.Client, mid *v1.Middleware) error {
	applied := meta.FindStatusCondition(mid.Status.Conditions, v1.CondTypeApplyCluster)
	if applied == nil || applied.ObservedGeneration != mid.Generation || applied.Status != metav1.ConditionTrue {
		return fmt.Errorf("primary resource has not been confirmed for Middleware generation %d", mid.Generation)
	}
	ctx = apply.WithMiddlewareUpgrade(ctx, mid)
	// A restart between the status write and acknowledgement still sees the
	// pending receipt; the managed writer confirms the same desired object.
	status.GetCondition(ctx, &mid.Status.Conditions, v1.CondTypeUpdating).Success(ctx, mid.Generation)
	mid.Status.ObservedGeneration = mid.Generation
	mid.Status.State = v1.StateAvailable
	mid.Status.Reason = ""
	for _, c := range mid.Status.Conditions {
		if c.Status == metav1.ConditionFalse && c.ObservedGeneration >= mid.Generation {
			mid.Status.State, mid.Status.Reason = v1.StateUnavailable, c.Message
			break
		}
	}
	if err := k8s.UpdateMiddlewareStatus(ctx, cli, mid); err != nil {
		return err
	}
	return patchUpgradeOwner(ctx, cli, mid, func(live *v1.Middleware) { delete(live.Annotations, v1.AnnotationPendingUpgrade) })
}
