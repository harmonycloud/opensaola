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

package controller

import (
	"context"
	"errors"
	"fmt"
	"k8s.io/apimachinery/pkg/api/equality"
	"net"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/middleware"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func isTransientPauseError(err error) bool {
	if err == nil {
		return false
	}
	if apierrors.IsTimeout(err) ||
		apierrors.IsServerTimeout(err) ||
		apierrors.IsTooManyRequests(err) ||
		apierrors.IsServiceUnavailable(err) ||
		apierrors.IsInternalError(err) ||
		apierrors.IsUnexpectedServerError(err) ||
		apierrors.IsConflict(err) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func (r *MiddlewareReconciler) handlePauseActionError(ctx context.Context, mid *v1.Middleware, reason, message string, actionErr error) (bool, ctrl.Result, error) {
	recordErr := r.recordMiddlewarePauseFailure(ctx, mid, reason, message)
	if recordErr == nil && apierrors.IsNotFound(actionErr) && mid.Status.ReconcilePause != nil {
		// The Secret can be restored without a change to the Middleware.
		return true, ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}
	if !isTransientPauseError(actionErr) {
		return true, ctrl.Result{}, recordErr
	}
	if recordErr != nil {
		log.FromContext(ctx).Error(recordErr, "record paused reconcile failure status")
	}
	return true, ctrl.Result{}, actionErr
}

const (
	reconcilePauseSnapshotMessage  = "primary custom resource actual spec snapshot captured for suspend-reconcile"
	reconcileResumeRequiredMessage = "set middleware.cn/resume-policy=merge to adopt actual CR changes or apply to replay desired state"
)

// handleMiddlewareReconcilePause handles the Middleware-only pause state
// machine. It returns handled=true whenever normal reconciliation must not
// proceed to child-resource writes in this pass.
func (r *MiddlewareReconciler) handleMiddlewareReconcilePause(ctx context.Context, mid *v1.Middleware) (handled bool, result ctrl.Result, err error) {
	annotations := mid.GetAnnotations()
	policy, policyValid := v1.ReconcileResumePolicyFor(annotations)
	policyRaw := annotations[v1.AnnotationResumePolicy]
	suspended := v1.IsReconcileSuspended(annotations)
	paused := hasReconcilePaused(mid.Status.Conditions)

	if policy == v1.ReconcileResumePolicyApply && (suspended || paused) {
		// A failed merge may already have published a provisional override.
		// Apply restores the accepted state from before this pause, never that
		// intermediate approval. Explicit apply also works without a valid snapshot.
		previous := mid.Spec.ReconcileOverrides
		if snap := mid.Status.ReconcilePause; snap != nil {
			data, err := apply.NewManagedResourceWriter(r.Client).LoadReconcilePauseSnapshot(ctx, mid, snap)
			if err == nil {
				previous = data.PreviousOverrides
			} else if !apierrors.IsNotFound(err) && !errors.Is(err, apply.ErrReconcilePauseSnapshotInvalid) {
				return true, ctrl.Result{}, err
			}
		}
		if suspended || !equality.Semantic.DeepEqual(previous, mid.Spec.ReconcileOverrides) {
			if err := apply.CompleteMiddlewareReconcileResume(ctx, r.Client, mid, snapshotHash(mid), policy, previous); err != nil {
				return true, ctrl.Result{}, err
			}
			return true, ctrl.Result{Requeue: true}, nil
		}
	}
	if suspended {
		if policyRaw != "" && !policyValid {
			return true, ctrl.Result{}, r.recordMiddlewarePauseFailure(ctx, mid, v1.CondReasonReconcileAdoptionFailed,
				fmt.Sprintf("unsupported %s value %q", v1.AnnotationResumePolicy, policyRaw))
		}
		switch policy {
		case v1.ReconcileResumePolicyMerge:
			return r.mergePausedMiddleware(ctx, mid)
		default:
			return r.captureMiddlewarePause(ctx, mid)
		}
	}

	if !paused {
		if policyValid && mid.Status.ReconcilePause == nil {
			if err := apply.FinalizeMiddlewareReconcileResume(ctx, r.Client, mid, policy); err != nil {
				return true, ctrl.Result{}, err
			}
			return true, ctrl.Result{Requeue: true}, nil
		}
		return false, ctrl.Result{}, nil
	}
	if !policyValid {
		// A direct deletion of suspend-reconcile previously caused an immediate
		// forced apply. Keep the durable pause marker and require an explicit
		// recovery decision instead.
		return true, ctrl.Result{}, r.recordMiddlewarePauseFailure(ctx, mid, v1.CondReasonReconcileAdoptionFailed, reconcileResumeRequiredMessage)
	}
	if policy == v1.ReconcileResumePolicyMerge && !reconcileAdoptionSucceeded(mid.Status.Conditions) {
		return r.mergePausedMiddleware(ctx, mid)
	}
	if policy == v1.ReconcileResumePolicyMerge {
		matches, verifyErr := middleware.PausedPrimaryCustomResourceSpecMatchesAdoption(ctx, r.Client, mid)
		if verifyErr != nil || !matches {
			// A second actual-spec change must be adopted before any write.
			// Recompare against the same durable pause-start observation.
			return r.mergePausedMiddleware(ctx, mid)
		}
	}
	// An apply policy is already the explicit decision to replay desired state.
	// A successful merge policy has persisted its override and may now apply it.
	return false, ctrl.Result{}, nil
}

func (r *MiddlewareReconciler) captureMiddlewarePause(ctx context.Context, mid *v1.Middleware) (bool, ctrl.Result, error) {
	if mid.Status.ReconcilePause != nil {
		if err := middleware.ValidateReconcilePauseSnapshot(ctx, r.Client, mid, mid.Status.ReconcilePause); err != nil {
			return r.handlePauseActionError(ctx, mid, v1.CondReasonReconcileSnapshotFailed, err.Error(), err)
		}
		if err := r.patchMiddlewarePauseStatus(ctx, mid, func(status *v1.MiddlewareStatus) {
			markReconcilePaused(ctx, &status.Conditions, mid.Generation)
			removeCondition(&status.Conditions, v1.CondTypeReconcileAdoption)
		}); err != nil {
			return true, ctrl.Result{}, err
		}
		return true, ctrl.Result{}, nil
	}

	snapshot, err := middleware.BuildReconcilePauseSnapshot(ctx, r.Client, mid)
	if err != nil {
		return r.handlePauseActionError(ctx, mid, v1.CondReasonReconcileSnapshotFailed, fmt.Sprintf("capture reconcile pause snapshot: %v", err), err)
	}
	if err := apply.NewManagedResourceWriter(r.Client).PublishReconcilePauseSnapshot(ctx, mid, snapshot, func(status *v1.MiddlewareStatus) {
		markReconcilePaused(ctx, &status.Conditions, mid.Generation)
		removeCondition(&status.Conditions, v1.CondTypeReconcileAdoption)
	}); err != nil {
		return true, ctrl.Result{}, err
	}
	log.FromContext(ctx).Info("Middleware reconciliation is suspended with a durable actual-spec snapshot",
		"name", mid.Name,
		"namespace", mid.Namespace,
		"annotation", v1.AnnotationSuspendReconcile,
		"snapshotHash", snapshot.Hash,
	)
	return true, ctrl.Result{}, nil
}

func (r *MiddlewareReconciler) mergePausedMiddleware(ctx context.Context, mid *v1.Middleware) (bool, ctrl.Result, error) {
	snapshot := mid.Status.ReconcilePause
	if snapshot == nil {
		return true, ctrl.Result{}, r.recordMiddlewarePauseFailure(ctx, mid, v1.CondReasonReconcileSnapshotFailed,
			"cannot merge a paused Middleware without an actual-spec snapshot; use resume-policy=apply to replay desired state")
	}
	adoption, err := middleware.AdoptPausedPrimaryCustomResource(ctx, r.Client, mid, snapshot)
	if err != nil {
		return r.handlePauseActionError(ctx, mid, v1.CondReasonReconcileAdoptionFailed,
			fmt.Sprintf("adopt actual primary custom resource changes: %v", err), err)
	}
	if err := apply.CompleteMiddlewareReconcileResume(ctx, r.Client, mid, snapshot.Hash, v1.ReconcileResumePolicyMerge, adoption.Overrides); err != nil {
		return true, ctrl.Result{}, err
	}
	if err := r.patchMiddlewarePauseStatus(ctx, mid, func(status *v1.MiddlewareStatus) {
		if status.ReconcilePause != nil && status.ReconcilePause.Hash == snapshot.Hash {
			status.ReconcilePause.AdoptedLiveSpecHash = adoption.LiveSpecHash
		}
		setReconcileAdoptionCondition(ctx, &status.Conditions, metav1.ConditionTrue, v1.CondReasonReconcileAdoptionSucceeded,
			"actual primary custom resource spec changes were adopted into reconcileOverrides", mid.Generation)
	}); err != nil {
		return true, ctrl.Result{}, err
	}
	log.FromContext(ctx).Info("Middleware reconcile resume merged actual primary custom resource changes",
		"name", mid.Name,
		"namespace", mid.Namespace,
		"snapshotHash", snapshot.Hash,
		"hasOverrides", adoption.Overrides != nil,
	)
	return true, ctrl.Result{Requeue: true}, nil
}

func (r *MiddlewareReconciler) recordMiddlewarePauseFailure(ctx context.Context, mid *v1.Middleware, reason, message string) error {
	return r.patchMiddlewarePauseStatus(ctx, mid, func(status *v1.MiddlewareStatus) {
		status.State = v1.StateUnavailable
		status.Reason = message
		markReconcilePaused(ctx, &status.Conditions, mid.Generation)
		setReconcileAdoptionCondition(ctx, &status.Conditions, metav1.ConditionFalse, reason, message, mid.Generation)
	})
}

func (r *MiddlewareReconciler) patchMiddlewarePauseStatus(ctx context.Context, mid *v1.Middleware, mutate func(*v1.MiddlewareStatus)) error {
	return k8s.PatchMiddlewareStatusFields(ctx, r.Client, mid.Name, mid.Namespace, mutate)
}

func (r *MiddlewareReconciler) finalizeMiddlewareReconcileResume(ctx context.Context, mid *v1.Middleware) error {
	policy, ok := v1.ReconcileResumePolicyFor(mid.GetAnnotations())
	if !ok {
		return fmt.Errorf("middleware reconcile resume policy missing before finalization")
	}
	removeCondition(&mid.Status.Conditions, v1.CondTypeReconcilePaused)
	removeCondition(&mid.Status.Conditions, v1.CondTypeReconcileAdoption)
	mid.Status.State, mid.Status.Reason = publicationState(mid, &mid.Status.Conditions, nil)
	if err := apply.FinalizeMiddlewareReconcileResume(ctx, r.Client, mid, policy); err != nil {
		return err
	}
	if err := apply.NewManagedResourceWriter(r.Client).CleanupReconcilePauseSnapshot(ctx, mid, mid.Status.ReconcilePause); err != nil {
		log.FromContext(ctx).Error(err, "pause Secret cleanup deferred to background collection", "name", mid.Name, "namespace", mid.Namespace)
	}
	mid.Status.ReconcilePause = nil
	delete(mid.Annotations, v1.AnnotationResumePolicy)
	return nil
}

func snapshotHash(mid *v1.Middleware) string {
	if mid.Status.ReconcilePause == nil {
		return ""
	}
	return mid.Status.ReconcilePause.Hash
}

func reconcileAdoptionSucceeded(conditions []metav1.Condition) bool {
	for _, condition := range conditions {
		if condition.Type == v1.CondTypeReconcileAdoption &&
			condition.Status == metav1.ConditionTrue &&
			condition.Reason == v1.CondReasonReconcileAdoptionSucceeded {
			return true
		}
	}
	return false
}
