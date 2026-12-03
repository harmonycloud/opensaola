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

	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"

	"github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/concurrency"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/middleware"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"github.com/harmonycloud/opensaola/internal/service/synchronizer"
	"github.com/harmonycloud/opensaola/internal/service/watcher"
	"github.com/harmonycloud/opensaola/pkg/tools/ctxkeys"
	"k8s.io/apimachinery/pkg/api/equality"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// MiddlewareReconciler reconciles a Middleware object
type MiddlewareReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
}

func currentFalseCondition(conditions []metav1.Condition, generation int64) (metav1.Condition, bool) {
	for _, condition := range conditions {
		if condition.Status != metav1.ConditionFalse {
			continue
		}
		if condition.ObservedGeneration < generation {
			continue
		}
		return condition, true
	}
	return metav1.Condition{}, false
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
		log.FromContext(ctx).Info("Middleware entering deletion branch",
			"name", mid.Name,
			"namespace", mid.Namespace,
			"hasFinalizer", controllerutil.ContainsFinalizer(mid, v1.FinalizerMiddleware),
			"deletionTimestamp", mid.GetDeletionTimestamp(),
			"packageName", mid.GetLabels()[v1.LabelPackageName],
			"configurationsCount", len(mid.Spec.Configurations),
		)
		if controllerutil.ContainsFinalizer(mid, v1.FinalizerMiddleware) {
			resolved, usedLegacy, legacyReason, resolveErr := middleware.ResolveDeleteContext(ctx, r.Client, mid)
			path := "mainline"
			if usedLegacy {
				path = "legacy"
			}
			cleanupResult := "success"
			if resolveErr != nil {
				if !middleware.CanSkipDeleteCleanup(mid) {
					log.FromContext(ctx).Error(resolveErr, "Middleware delete context resolution failed",
						"name", mid.Name,
						"namespace", mid.Namespace,
						"path", path,
						"finalizer_action", "keep",
						"legacy_reason", legacyReason,
						"cleanup_result", "error",
					)
					return ctrl.Result{}, resolveErr
				}
				cleanupResult = "skipped"
				log.FromContext(ctx).Info("Middleware delete cleanup skipped because no managed resources were created",
					"warning", true,
					"name", mid.Name,
					"namespace", mid.Namespace,
					"path", path,
					"finalizer_action", "remove",
					"legacy_reason", legacyReason,
					"cleanup_result", cleanupResult,
					"resolve_error", resolveErr.Error(),
				)
			} else if cleanErr := middleware.HandleResource(ctx, r.Client, consts.HandleActionDelete, resolved); cleanErr != nil {
				if !middleware.CanSkipDeleteCleanup(resolved) {
					log.FromContext(ctx).Error(cleanErr, "Middleware cleanup failed",
						"name", mid.Name,
						"namespace", mid.Namespace,
						"path", path,
						"finalizer_action", "keep",
						"legacy_reason", legacyReason,
						"cleanup_result", "error",
					)
					return ctrl.Result{}, cleanErr
				}
				cleanupResult = "skipped"
				log.FromContext(ctx).Info("Middleware delete cleanup skipped after cleanup error because no managed resources were created",
					"warning", true,
					"name", mid.Name,
					"namespace", mid.Namespace,
					"path", path,
					"finalizer_action", "remove",
					"legacy_reason", legacyReason,
					"cleanup_result", cleanupResult,
					"cleanup_error", cleanErr.Error(),
				)
			}
			if updateErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				latest, getErr := k8s.GetMiddleware(ctx, r.Client, req.Name, req.Namespace)
				if getErr != nil {
					return getErr
				}
				if latest.UID != mid.UID {
					return nil // The finalizer belonged to the previous owner.
				}
				controllerutil.RemoveFinalizer(latest, v1.FinalizerMiddleware)
				return r.Update(ctx, latest)
			}); updateErr != nil {
				if !apiErrors.IsNotFound(updateErr) {
					return ctrl.Result{}, updateErr
				}
			}
			r.Recorder.Event(mid, "Normal", "Deleted", "Middleware cleanup completed")
			log.FromContext(ctx).Info("Middleware deletion cleanup completed",
				"name", mid.Name,
				"namespace", mid.Namespace,
				"path", path,
				"finalizer_action", "remove",
				"legacy_reason", legacyReason,
				"cleanup_result", cleanupResult,
			)
		} else {
			log.FromContext(ctx).Info("Middleware has no finalizer on deletion, skipping cleanup",
				"warning", true,
				"name", mid.Name,
				"namespace", mid.Namespace,
				"path", "mainline",
				"finalizer_action", "missing",
				"legacy_reason", "",
				"cleanup_result", "skipped",
			)
		}
		return ctrl.Result{}, nil
	}
	if !controllerutil.ContainsFinalizer(mid, v1.FinalizerMiddleware) {
		controllerutil.AddFinalizer(mid, v1.FinalizerMiddleware)
		if updateErr := r.Update(ctx, mid); updateErr != nil {
			log.FromContext(ctx).Error(updateErr, "failed to add finalizer for middleware", "namespace", mid.Namespace, "name", mid.Name)
			return ctrl.Result{}, updateErr
		}
		log.FromContext(ctx).Info("Middleware finalizer added",
			"name", mid.Name,
			"namespace", mid.Namespace,
			"path", "mainline",
			"finalizer_action", "add",
			"legacy_reason", "",
			"cleanup_result", "skipped",
		)
		return ctrl.Result{Requeue: true}, nil
	}
	if err := migrateConfigurationReferences(ctx, r.Client, r.Recorder, mid); err != nil {
		defer retryConfigurationMigration(&result, &retErr)
	}
	if err := k8s.SyncMiddlewareReconcileOverrides(ctx, r.Client, mid); err != nil {
		r.Recorder.Event(mid, "Warning", "ReconcileOverridesUnavailable", err.Error())
		return ctrl.Result{}, err
	}
	if handled, pauseResult, pauseErr := r.handleMiddlewareReconcilePause(ctx, mid); handled {
		return pauseResult, pauseErr
	}

	observedGeneration := mid.Status.ObservedGeneration
	trackUpgrade := mid.Annotations[v1.LabelUpdate] != "" || mid.Annotations[v1.AnnotationPendingUpgrade] != ""
	wasReconcilePaused := hasReconcilePaused(mid.Status.Conditions)

	defer func() {
		// Status convergence:
		// - Updating is a transient state during the upgrade flow and should not persist due to errors/retries
		// - Errors should be reflected as Unavailable + reason, not perpetual Updating
		state := v1.StateAvailable
		reason := ""

		// Keep the upgrade condition until selection and publication both finish.
		_, requested := mid.Annotations[v1.LabelUpdate]
		upgrading := requested || mid.Annotations[v1.AnnotationPendingUpgrade] != ""
		if !upgrading {
			allOtherTrue := true
			for _, c := range mid.Status.Conditions {
				if c.Type != "Updating" && c.Status != metav1.ConditionTrue {
					allOtherTrue = false
					break
				}
			}
			if allOtherTrue {
				filtered := mid.Status.Conditions[:0]
				for _, c := range mid.Status.Conditions {
					if c.Type != "Updating" {
						filtered = append(filtered, c)
					}
				}
				mid.Status.Conditions = filtered
			}
		}

		if condition, ok := currentFalseCondition(mid.Status.Conditions, mid.Generation); ok {
			state = v1.StateUnavailable
			reason = condition.Message
		}

		// For an active upgrade report the failing stage of this attempt.
		if retErr != nil && (state == v1.StateAvailable || upgrading) {
			state = v1.StateUnavailable
			reason = retErr.Error()
		}

		if upgrading && state == v1.StateAvailable {
			state = v1.StateUpdating
			reason = ""
		}

		if state != mid.Status.State {
			log.FromContext(ctx).Info("state transition", "from", string(mid.Status.State), "to", string(state), "reason", reason)
		}

		mid.Status.State = state
		mid.Status.Reason = reason

		// Only advance ObservedGeneration when this reconcile has converged with no requeue needed, to avoid incorrectly marking as processed during failures/retries.
		// Note: result is a named return value, readable inside defer.
		if retErr == nil && !result.Requeue && result.RequeueAfter == 0 {
			if mid.Status.ObservedGeneration < mid.Generation {
				mid.Status.ObservedGeneration = mid.Generation
			}
		}

		statusCtx := ctx
		if trackUpgrade {
			statusCtx = k8s.WithMiddlewareUpgrade(ctx, mid)
		}
		statusErr := k8s.UpdateMiddlewareStatus(statusCtx, r.Client, mid)
		if statusErr != nil {
			log.FromContext(ctx).Error(statusErr, "failed to update middleware status", "namespace", mid.Namespace, "name", mid.Name)
			if retErr == nil {
				retErr = statusErr
			}
		}
		// Advance the processed generation before scheduling the existence-only
		// fallback; the fallback must not make a successful publish look pending.
		if retErr == nil && !result.Requeue && result.RequeueAfter == 0 && mid.Status.ObservedGeneration == mid.Generation {
			result.RequeueAfter = 5 * time.Minute
		}
	}()

	checkCtx := ctx
	if trackUpgrade {
		checkCtx = k8s.WithMiddlewareUpgrade(ctx, mid)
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
		if errors.Is(err, consts.ErrPackageInstallFailed) {
			log.FromContext(ctx).Info("middleware package install failed, aborting", "warning", true, "namespace", mid.Namespace, "name", mid.Name, "err", err)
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
	ctx = k8s.WithResourceIntentEvents(ctx, r.Recorder)
	needsPublication := observedGeneration == 0 || mid.Generation > observedGeneration || pendingUpgrade ||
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

// SetupWithManager sets up the controller with the Manager.
func (r *MiddlewareReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Define predicate filter
	pred := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			// Skip status-only update events
			oldObj, ok := e.ObjectOld.(*v1.Middleware)
			if !ok {
				return true
			}
			newObj, ok := e.ObjectNew.(*v1.Middleware)
			if !ok {
				return true
			}
			// A referenced workload may already belong to another MID. Refresh its
			// observer even when this update also carries a status change.
			synchronizer.NotifyWorkloadReferenceChange(oldObj, newObj)

			// Compare whether status has changed
			if !equality.Semantic.DeepEqual(oldObj.Status, newObj.Status) {
				return false // Skip status updates
			}

			// Allow metadata or other field update events
			return true
		},
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&v1.Middleware{}).
		WatchesRawSource(source.Channel(watcher.MiddlewareReconcileEvents(), &handler.EnqueueRequestForObject{})).
		Named("middleware").
		WithEventFilter(pred).
		WithOptions(concurrency.ControllerOptions("MIDDLEWARE", 1)).
		Complete(r)
}
