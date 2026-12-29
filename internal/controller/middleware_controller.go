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

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/client-go/util/retry"

	"github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/concurrency"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/middleware"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"github.com/harmonycloud/opensaola/internal/service/watcher"
	"github.com/harmonycloud/opensaola/pkg/tools/ctxkeys"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// MiddlewareReconciler reconciles a Middleware object
type MiddlewareReconciler Dependencies

func currentFalseCondition(conditions []metav1.Condition, generation int64) (metav1.Condition, bool) {
	for _, condition := range conditions {
		// Updating records the last upgrade, even when the current installation is healthy.
		if condition.Type != v1.CondTypeUpdating && condition.Status == metav1.ConditionFalse && condition.ObservedGeneration >= generation {
			return condition, true
		}
	}
	return metav1.Condition{}, false
}

// publicationState keeps a pending upgrade visible until selection and publication finish.
func publicationState(owner client.Object, conditions *[]metav1.Condition, reconcileErr error) (v1.State, string) {
	annotations := owner.GetAnnotations()
	_, requested := annotations[v1.LabelUpdate]
	upgrading := requested || annotations[v1.AnnotationPendingUpgrade] != ""
	if upgrading && reconcileErr != nil {
		if errors.Is(reconcileErr, consts.ErrPackageNotReady) {
			return v1.StateUpdating, ""
		}
		status.FailUpgrade(owner, conditions, reconcileErr)
		return v1.StateUnavailable, reconcileErr.Error()
	}
	if condition, ok := currentFalseCondition(*conditions, owner.GetGeneration()); ok {
		return v1.StateUnavailable, condition.Message
	}
	if reconcileErr != nil {
		return v1.StateUnavailable, reconcileErr.Error()
	}
	if upgrading {
		return v1.StateUpdating, ""
	}
	return v1.StateAvailable, ""
}

// A package switch can change the published resources without changing the
// owner's generation. Old controllers persisted these failures as plain text.
func needsFieldTopologyRetry(conditions []metav1.Condition, generation int64, primary bool) bool {
	for _, c := range conditions {
		if (primary || c.Type == v1.CondTypeBuildExtraResource) && status.FieldTopologyRetry(c, generation) {
			return true
		}
	}
	return false
}

//+kubebuilder:rbac:groups=middleware.cn,resources=middlewares,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=middleware.cn,resources=middlewares/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=middleware.cn,resources=middlewares/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *MiddlewareReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	ctx = withReconcileLogger(ctx, "middleware", "Middleware", req)

	log.FromContext(ctx).V(1).Info("start processing middleware", "req", req)

	// Get middleware
	mid, err := k8s.GetMiddleware(ctx, r.Client, req.Name, req.Namespace)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !mid.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.deleteMiddleware(apply.WithResourceIntentEvents(ctx, r.Recorder), mid)
	}
	if !controllerutil.ContainsFinalizer(mid, v1.FinalizerMiddleware) {
		if err := addOwnerFinalizer(ctx, r.Client, mid, v1.FinalizerMiddleware, "Middleware"); err != nil {
			log.FromContext(ctx).Error(err, "failed to add finalizer for middleware", "namespace", mid.Namespace, "name", mid.Name)
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}
	if err := migrateConfigurationReferences(ctx, r.Client, r.Recorder, mid); err != nil {
		defer retryConfigurationMigration(&result, &retErr)
	}
	if err := apply.SyncMiddlewareReconcileOverrides(ctx, r.Client, mid); err != nil {
		r.Recorder.Event(mid, "Warning", "ReconcileOverridesUnavailable", err.Error())
		// A prior successful generation must not make a missing adoption
		// record look like a completed publication. Never advance its receipt.
		mid.Status.State, mid.Status.Reason = v1.StateUnavailable, err.Error()
		if mid.Annotations[v1.LabelUpdate] != "" || mid.Annotations[v1.AnnotationPendingUpgrade] != "" {
			status.FailUpgrade(mid, &mid.Status.Conditions, err)
			ctx = apply.WithMiddlewareUpgrade(ctx, mid)
		}
		return ctrl.Result{}, errors.Join(err, k8s.UpdateMiddlewareStatus(ctx, r.Client, mid))
	}
	if handled, pauseResult, pauseErr := r.handleMiddlewareReconcilePause(ctx, mid); handled {
		return pauseResult, pauseErr
	}

	observedGeneration := mid.Status.ObservedGeneration
	trackUpgrade := mid.Annotations[v1.LabelUpdate] != "" || mid.Annotations[v1.AnnotationPendingUpgrade] != ""
	wasReconcilePaused := hasReconcilePaused(mid.Status.Conditions)
	var resumeFinalizationFailed bool

	defer func() {
		// Finalization may have committed even when the response was lost.
		// A stale deferred status write must not reinstate or discard a pause.
		if resumeFinalizationFailed {
			return
		}
		state, reason := publicationState(mid, &mid.Status.Conditions, retErr)
		if state != mid.Status.State {
			log.FromContext(ctx).Info("state transition", "from", string(mid.Status.State), "to", string(state), "reason", reason)
		}

		mid.Status.State = state
		mid.Status.Reason = reason

		converged := retErr == nil && !result.Requeue && result.RequeueAfter == 0
		if converged {
			mid.Status.ObservedGeneration = max(mid.Status.ObservedGeneration, mid.Generation)
		}

		statusCtx := ctx
		if trackUpgrade {
			statusCtx = apply.WithMiddlewareUpgrade(ctx, mid)
		}
		review := updateFieldReview(mid, &mid.Status.Conditions, retErr, r.Recorder)
		statusErr := k8s.UpdateMiddlewareStatus(statusCtx, r.Client, mid)
		if statusErr == nil && (retErr == nil || review) {
			statusErr = clearFieldChoice(ctx, r.Client, mid)
		}
		if statusErr != nil {
			log.FromContext(ctx).Error(statusErr, "failed to update middleware status", "namespace", mid.Namespace, "name", mid.Name)
			if retErr == nil {
				retErr = statusErr
			}
		}
		// Advance the processed generation before scheduling the existence-only
		// fallback; the fallback must not make a successful publish look pending.
		if converged && retErr == nil && mid.Status.ObservedGeneration == mid.Generation {
			result.RequeueAfter = 5 * time.Minute
		}
	}()

	checkCtx := ctx
	if trackUpgrade {
		checkCtx = apply.WithMiddlewareUpgrade(ctx, mid)
	}
	if err = middleware.Check(checkCtx, r.Client, mid); err != nil {
		r.Recorder.Event(mid, "Warning", "ValidationFailed", err.Error())
		log.FromContext(ctx).Error(err, "middleware check failed", "namespace", mid.Namespace, "name", mid.Name)
		return ctrl.Result{}, err
	}

	if err = middleware.ReplacePackage(ctxkeys.WithScheme(ctx, r.Scheme), r.Client, mid); err != nil {
		if errors.Is(err, consts.ErrPackageNotReady) {
			r.Recorder.Event(mid, "Warning", "PackageNotReady", "Package not ready, will retry")
			log.FromContext(ctx).Info("middleware package not ready, requeuing", "namespace", mid.Namespace, "name", mid.Name, "requeueAfter", 5*time.Second)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		if middleware.IsUpgradeRejected(err) {
			log.FromContext(ctx).Info("middleware upgrade rejected", "namespace", mid.Namespace, "name", mid.Name, "err", err)
			// A spec edit submitted with the request still needs publication
			// against the source baseline. Do not mark it observed here.
			if mid.Generation > observedGeneration {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, nil
		}
		r.Recorder.Event(mid, "Warning", "UpgradeFailed", err.Error())
		return ctrl.Result{}, fmt.Errorf("upgrade failed: %w", err)
	}

	if err := middleware.RecoverLegacyUpgrade(ctx, r.Client, mid); err != nil {
		return ctrl.Result{}, err
	}
	pendingUpgrade := mid.Annotations[v1.AnnotationPendingUpgrade] != ""
	trackUpgrade = trackUpgrade || pendingUpgrade
	ctx = apply.WithResourceIntentEvents(ctx, r.Recorder)
	needsPublication := meta.IsStatusConditionTrue(mid.Status.Conditions, apply.FieldConflictCondition) || observedGeneration == 0 || mid.Generation > observedGeneration || pendingUpgrade ||
		wasReconcilePaused || mid.Status.PendingConfigurationWrite != nil || needsFieldTopologyRetry(mid.Status.Conditions, mid.Generation, true)
	if !needsPublication {
		recovered, rebuildErr := middleware.RebuildMissingPrimaryCustomResource(ctxkeys.WithScheme(ctx, r.Scheme), r.Client, mid)
		if rebuildErr != nil {
			condition := status.GetCondition(ctx, &mid.Status.Conditions, v1.CondTypeApplyCluster)
			r.Recorder.Event(mid, "Warning", condition.Reason, rebuildErr.Error())
			return ctrl.Result{}, rebuildErr
		}
		if recovered {
			r.Recorder.Event(mid, "Normal", "PrimaryResourceRecovered", "Missing primary resource recovery completed")
		}
		// This fallback only checks primary-resource existence. It covers missed
		// delete events without replaying present resources or migrating legacy
		// objects. Schedule it only after this generation has already converged.
		return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
	}

	action := consts.HandleActionUpdate
	if observedGeneration == 0 {
		action = consts.HandleActionPublish
	}
	if err := middleware.HandleResource(ctxkeys.WithScheme(ctx, r.Scheme), r.Client, action, mid); err != nil {
		log.FromContext(ctx).Error(err, "middleware publication failed", "action", action, "namespace", mid.Namespace, "name", mid.Name)
		return ctrl.Result{}, err
	}
	if wasReconcilePaused {
		if err := r.finalizeMiddlewareReconcileResume(ctx, mid); err != nil {
			resumeFinalizationFailed = true
			return ctrl.Result{}, err
		}
	}
	if pendingUpgrade {
		if err := middleware.CompleteUpgradePublication(ctx, r.Client, mid); err != nil {
			return ctrl.Result{}, err
		}
	}
	if action == consts.HandleActionPublish {
		r.Recorder.Event(mid, "Normal", "Published", "Middleware published successfully")
	} else {
		r.Recorder.Event(mid, "Normal", "Updated", "Middleware updated successfully")
	}

	return ctrl.Result{}, nil
}

func addOwnerFinalizer(ctx context.Context, cli client.Client, owner client.Object, finalizer, kind string) error {
	controllerutil.AddFinalizer(owner, finalizer)
	if err := cli.Update(ctx, owner); err != nil {
		return err
	}
	log.FromContext(ctx).Info(kind+" finalizer added", "name", owner.GetName(), "namespace", owner.GetNamespace(),
		"path", "mainline", "finalizer_action", "add", "legacy_reason", "", "cleanup_result", "skipped")
	return nil
}

func deletePath(legacy bool) string {
	if legacy {
		return "legacy"
	}
	return "mainline"
}

// Re-read on each conflict. A replacement at the same key owns its own
// finalizer. Each controller keeps its existing cache and NotFound policy.
func removeOwnerFinalizer(ctx context.Context, cli client.Client, owner client.Object, finalizer string, read func() (client.Object, error)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := read()
		if err != nil {
			return err
		}
		if latest.GetUID() != owner.GetUID() {
			return nil
		}
		controllerutil.RemoveFinalizer(latest, finalizer)
		return cli.Update(ctx, latest)
	})
}

func (r *MiddlewareReconciler) deleteMiddleware(ctx context.Context, mid *v1.Middleware) error {
	logger := log.FromContext(ctx).WithValues("name", mid.Name, "namespace", mid.Namespace)
	hasFinalizer := controllerutil.ContainsFinalizer(mid, v1.FinalizerMiddleware)
	logger.Info("Middleware entering deletion branch", "hasFinalizer", hasFinalizer,
		"deletionTimestamp", mid.GetDeletionTimestamp(), "packageName", mid.GetLabels()[v1.LabelPackageName],
		"configurationsCount", len(mid.Spec.Configurations))
	if !hasFinalizer {
		logger.Info("Middleware has no finalizer on deletion, skipping cleanup", "warning", true,
			"path", "mainline", "finalizer_action", "missing", "legacy_reason", "", "cleanup_result", "skipped")
		return nil
	}

	resolved, usedLegacy, legacyReason, err := middleware.ResolveDeleteContext(ctx, r.Client, mid)
	logger = logger.WithValues("path", deletePath(usedLegacy), "legacy_reason", legacyReason)
	cleanupResult := "success"
	if err != nil {
		if !middleware.CanSkipDeleteCleanup(mid) {
			logger.Error(err, "Middleware delete context resolution failed", "finalizer_action", "keep", "cleanup_result", "error")
			return err
		}
		cleanupResult = "skipped"
		logger.Info("Middleware delete cleanup skipped because no managed resources were created",
			"warning", true, "finalizer_action", "remove", "cleanup_result", cleanupResult, "resolve_error", err.Error())
	} else if err := middleware.HandleResource(ctx, r.Client, consts.HandleActionDelete, resolved); err != nil {
		if !middleware.CanSkipDeleteCleanup(resolved) {
			logger.Error(err, "Middleware cleanup failed", "finalizer_action", "keep", "cleanup_result", "error")
			return err
		}
		cleanupResult = "skipped"
		logger.Info("Middleware delete cleanup skipped after cleanup error because no managed resources were created",
			"warning", true, "finalizer_action", "remove", "cleanup_result", cleanupResult, "cleanup_error", err.Error())
	}

	err = removeOwnerFinalizer(ctx, r.Client, mid, v1.FinalizerMiddleware, func() (client.Object, error) {
		return k8s.GetMiddleware(ctx, r.Client, mid.Name, mid.Namespace)
	})
	if err != nil && !apiErrors.IsNotFound(err) {
		return err
	}
	k8s.MiddlewareCache.Delete(client.ObjectKeyFromObject(mid).String())
	r.Recorder.Event(mid, "Normal", "Deleted", "Middleware cleanup completed")
	logger.Info("Middleware deletion cleanup completed", "finalizer_action", "remove", "cleanup_result", cleanupResult)
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *MiddlewareReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1.Middleware{}).
		WatchesRawSource(source.Channel(watcher.MiddlewareReconcileEvents(), &handler.EnqueueRequestForObject{})).
		Named("middleware").
		WithEventFilter(middlewareUpdatePredicate()).
		WithOptions(concurrency.ControllerOptions("MIDDLEWARE", 1)).
		Complete(r)
}
