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

package middlewareoperator

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func patchUpgradeOwner(ctx context.Context, cli client.Client, mo *v1.MiddlewareOperator, change func(*v1.MiddlewareOperator)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live := new(v1.MiddlewareOperator)
		if err := apply.ManagedResourceReader(cli).Get(ctx, client.ObjectKeyFromObject(mo), live); err != nil {
			return err
		}
		if mo.UID != "" && live.UID != mo.UID {
			return fmt.Errorf("MiddlewareOperator %s/%s was replaced during upgrade publication", mo.Namespace, mo.Name)
		}
		if !live.DeletionTimestamp.IsZero() {
			return fmt.Errorf("MiddlewareOperator %s/%s is terminating during upgrade publication", mo.Namespace, mo.Name)
		}
		if mo.Generation != live.Generation || mo.Annotations[v1.LabelUpdate] != live.Annotations[v1.LabelUpdate] ||
			mo.Annotations[v1.LabelBaseline] != live.Annotations[v1.LabelBaseline] ||
			mo.Annotations[v1.AnnotationPendingUpgrade] != live.Annotations[v1.AnnotationPendingUpgrade] {
			return fmt.Errorf("MiddlewareOperator %s/%s changed during upgrade publication", mo.Namespace, mo.Name)
		}
		before := live.DeepCopy()
		change(live)
		if err := cli.Patch(ctx, live, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		mo.ObjectMeta = live.ObjectMeta
		mo.Spec = live.Spec
		return nil
	})
}

func annotationsWithoutUpgradeRequest(current map[string]string) map[string]string {
	annotations := make(map[string]string, len(current))
	maps.Copy(annotations, current)
	delete(annotations, v1.LabelUpdate)
	delete(annotations, v1.LabelBaseline)
	return annotations
}

func startUpgradePublication(
	ctx context.Context,
	cli client.Client,
	mo *v1.MiddlewareOperator,
	nextSpec v1.MiddlewareOperatorSpec,
	nextLabels map[string]string,
	publication status.UpgradePublication,
) error {
	publication.ID = string(uuid.NewUUID())
	raw, err := json.Marshal(publication)
	if err != nil {
		return err
	}
	return patchUpgradeOwner(ctx, cli, mo, func(live *v1.MiddlewareOperator) {
		live.Spec = nextSpec
		live.Labels = maps.Clone(nextLabels)
		annotations := annotationsWithoutUpgradeRequest(live.Annotations)
		annotations[v1.AnnotationPendingUpgrade] = string(raw)
		live.Annotations = annotations
	})
}

// CompleteUpgradePublication acknowledges a switched MiddlewareOperator package
// once resource publication has converged for the current generation.
func CompleteUpgradePublication(ctx context.Context, cli client.Client, mo *v1.MiddlewareOperator) error {
	if mo == nil || mo.Annotations[v1.AnnotationPendingUpgrade] == "" {
		return nil
	}
	applied := meta.FindStatusCondition(mo.Status.Conditions, v1.CondTypeApplyOperator)
	if !IsNoOperatorResource(mo) && (applied == nil || applied.ObservedGeneration != mo.Generation || applied.Status != metav1.ConditionTrue) {
		return fmt.Errorf("operator deployment has not been confirmed for MiddlewareOperator generation %d", mo.Generation)
	}
	// Persist the result before dropping the only record of the source version.
	status.SetUpdating(mo, &mo.Status.Conditions, v1.CondReasonUpdatingSuccess, "")
	if err := k8s.UpdateMiddlewareOperatorStatus(ctx, cli, mo); err != nil {
		return err
	}
	if err := patchUpgradeOwner(ctx, cli, mo, func(live *v1.MiddlewareOperator) {
		delete(live.Annotations, v1.AnnotationPendingUpgrade)
	}); err != nil {
		return err
	}
	// Cache refresh is best-effort after live acknowledgement succeeds.
	_, _ = k8s.GetMiddlewareOperator(ctx, cli, mo.Name, mo.Namespace)
	return nil
}
