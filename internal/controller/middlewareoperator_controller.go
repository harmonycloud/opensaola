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

	"github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/concurrency"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/middlewareoperator"
	"github.com/harmonycloud/opensaola/internal/service/status"
	"github.com/harmonycloud/opensaola/pkg/tools/ctxkeys"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// MiddlewareOperatorReconciler reconciles a MiddlewareOperator object
type MiddlewareOperatorReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
}

var (
	errMiddlewareOperatorFinalizerAdded  = errors.New("middlewareoperator finalizer added")
	errMiddlewareOperatorReconcilePaused = errors.New("middlewareoperator reconciliation paused")
)

//+kubebuilder:rbac:groups=middleware.cn,resources=middlewareoperators,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=middleware.cn,resources=middlewareoperators/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=middleware.cn,resources=middlewareoperators/finalizers,verbs=update
//+kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=apps,resources=deployments/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.20.2/pkg/reconcile
func (r *MiddlewareOperatorReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	ctx = withReconcileLogger(ctx, "middlewareoperator", "MiddlewareOperator", req)

	log.FromContext(ctx).V(1).Info("start processing middlewareOperator", "req", req)

	// Handle middlewareOperator
	mo, err := k8s.GetMiddlewareOperator(ctx, r.Client, req.Name, req.Namespace)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if err := migrateConfigurationReferences(ctx, r.Client, r.Recorder, mo); err != nil {
		defer retryConfigurationMigration(&result, &retErr)
	}
	if err := r.handleMiddlewareOperator(ctx, mo); err != nil {
		if errors.Is(err, errMiddlewareOperatorFinalizerAdded) {
			return ctrl.Result{Requeue: true}, nil
		}
		if errors.Is(err, errMiddlewareOperatorReconcilePaused) {
			return ctrl.Result{}, nil
		}
		if errors.Is(err, consts.NoOperator) {
			return ctrl.Result{}, nil
		}
		if errors.Is(err, consts.ErrPackageNotReady) {
			log.FromContext(ctx).Info("package not ready, requeuing", "requeueAfter", 5*time.Second)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		if errors.Is(err, consts.ErrPackageInstallFailed) {
			log.FromContext(ctx).Info("package install failed, aborting upgrade", "warning", true, "err", err)
			return ctrl.Result{}, nil
		}
		if errors.Is(err, consts.ErrPackageUnavailableExceeded) {
			log.FromContext(ctx).Info("package unavailable for too long, aborting upgrade", "warning", true, "err", err)
			return ctrl.Result{}, nil
		}
		log.FromContext(ctx).Error(err, "failed to handle MiddlewareOperator", "namespace", req.Namespace, "name", req.Name)
		return ctrl.Result{}, err
	}

	// Handle deployment
	if err := r.handleDeployment(ctx, req); err != nil {
		log.FromContext(ctx).Error(err, "failed to handle deployment for MiddlewareOperator", "namespace", req.Namespace, "name", req.Name)
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// handleMiddlewareOperator handles the middlewareOperator reconcile logic.
// Uses named return value retErr so the deferred status-write logic can detect and propagate errors.
func (r *MiddlewareOperatorReconciler) handleMiddlewareOperator(ctx context.Context, mo *v1.MiddlewareOperator) (retErr error) {
	var err error
	if !mo.DeletionTimestamp.IsZero() {
		return r.deleteMiddlewareOperator(ctx, mo)
	}
	// Object is not being deleted, ensure finalizer exists
	if !controllerutil.ContainsFinalizer(mo, v1.FinalizerMiddlewareOperator) {
		controllerutil.AddFinalizer(mo, v1.FinalizerMiddlewareOperator)
		if updateErr := r.Update(ctx, mo); updateErr != nil {
			log.FromContext(ctx).Error(updateErr, "failed to add finalizer for MiddlewareOperator", "namespace", mo.Namespace, "name", mo.Name)
			return updateErr
		}
		log.FromContext(ctx).Info("MiddlewareOperator finalizer added",
			"name", mo.Name,
			"namespace", mo.Namespace,
			"path", "mainline",
			"finalizer_action", "add",
			"legacy_reason", "",
			"cleanup_result", "skipped",
		)
		return errMiddlewareOperatorFinalizerAdded
	}
	if v1.IsReconcileSuspended(mo.GetAnnotations()) {
		if markReconcilePaused(ctx, &mo.Status.Conditions, mo.Generation) {
			if statusErr := k8s.UpdateMiddlewareOperatorStatus(ctx, r.Client, mo); statusErr != nil {
				return statusErr
			}
		}
		log.FromContext(ctx).Info("MiddlewareOperator reconciliation is suspended",
			"name", mo.Name,
			"namespace", mo.Namespace,
			"annotation", v1.AnnotationSuspendReconcile,
		)
		return errMiddlewareOperatorReconcilePaused
	}

	var (
		generation         = mo.Generation
		observedGeneration = mo.Status.ObservedGeneration
	)
	wasReconcilePaused := hasReconcilePaused(mo.Status.Conditions)

	defer func() {
		state := v1.StateAvailable
		reason := ""
		noOperator := middlewareoperator.IsNoOperatorResource(mo) || errors.Is(retErr, consts.NoOperator)
		if !noOperator {
			_, upgrading := mo.Annotations[v1.LabelUpdate]
			pendingUpgrade := mo.Annotations[v1.AnnotationPendingUpgrade] != ""
			if !upgrading && !pendingUpgrade {
				clearCompletedUpgradeCondition(&mo.Status.Conditions)
			}

			if condition, ok := currentFalseCondition(mo.Status.Conditions, mo.Generation); ok {
				state = v1.StateUnavailable
				reason = condition.Message
			}

			// When reconcile returns an error but no condition is marked False yet, fall back to writing Unavailable with the error.
			if retErr != nil && state == v1.StateAvailable {
				state = v1.StateUnavailable
				reason = retErr.Error()
			}

			// If an upgrade request or pending upgrade receipt is active, keep Updating until convergence.
			if (upgrading || pendingUpgrade) && state == v1.StateAvailable {
				state = v1.StateUpdating
				reason = ""
			}
		}

		if state != mo.Status.State {
			log.FromContext(ctx).Info("state transition", "from", string(mo.Status.State), "to", string(state), "reason", reason)
		}

		mo.Status.State = state
		mo.Status.Reason = reason

		// Only advance ObservedGeneration when this reconcile has converged successfully and is not in Updating state.
		if (retErr == nil || noOperator) && mo.Status.State != v1.StateUpdating {
			if mo.Status.ObservedGeneration < mo.Generation {
				mo.Status.ObservedGeneration = mo.Generation
			}
		}

		statusErr := k8s.UpdateMiddlewareOperatorStatus(ctx, r.Client, mo)
		if statusErr != nil {
			log.FromContext(ctx).Error(statusErr, "failed to update middlewareOperator status")
			// If business logic succeeded but status write failed, propagate the error so the controller requeues.
			if retErr == nil {
				retErr = statusErr
			}
		}
	}()

	if err = middlewareoperator.Check(ctx, r.Client, mo); err != nil {
		r.Recorder.Event(mo, "Warning", "ValidationFailed", err.Error())
		log.FromContext(ctx).Error(err, "failed to validate MiddlewareOperator", "namespace", mo.Namespace, "name", mo.Name)
		return fmt.Errorf("failed to validate middlewareOperatorBaseline: %w", err)
	}

	if err = middlewareoperator.ReplacePackage(ctxkeys.WithScheme(ctx, r.Scheme), r.Client, mo); err != nil {
		log.FromContext(ctx).Error(err, "failed to replace package for MiddlewareOperator", "namespace", mo.Namespace, "name", mo.Name)
		return fmt.Errorf("upgrade failed: %w", err)
	}
	if mo.Generation != generation {
		generation = mo.Generation
		if err = middlewareoperator.Check(ctx, r.Client, mo); err != nil {
			r.Recorder.Event(mo, "Warning", "ValidationFailed", err.Error())
			log.FromContext(ctx).Error(err, "failed to validate MiddlewareOperator", "namespace", mo.Namespace, "name", mo.Name)
			return fmt.Errorf("failed to validate middlewareOperatorBaseline: %w", err)
		}
	}
	if middlewareoperator.IsNoOperatorResource(mo) {
		return consts.NoOperator
	}
	ctx = apply.WithResourceIntentEvents(ctx, r.Recorder)
	mo.SetGroupVersionKind(v1.GroupVersion.WithKind("MiddlewareOperator"))
	// Compare generation
	// observedGeneration == 0 means initial publish
	// generation > observedGeneration or State == Updating means update is needed
	pendingUpgrade := mo.Annotations[v1.AnnotationPendingUpgrade] != ""
	if observedGeneration == 0 {
		if err = middlewareoperator.HandleResource(ctxkeys.WithScheme(ctx, r.Scheme), r.Client, consts.HandleActionPublish, mo); err != nil {
			return fmt.Errorf("failed to generate resources: %w", err)
		}
		if err = middlewareoperator.CompleteUpgradePublication(ctx, r.Client, mo); err != nil {
			return fmt.Errorf("complete upgrade publication: %w", err)
		}
		if wasReconcilePaused && status.GetCondition(ctx, &mo.Status.Conditions, v1.CondTypeChecked).Status == metav1.ConditionTrue {
			removeCondition(&mo.Status.Conditions, v1.CondTypeReconcilePaused)
		}
		r.Recorder.Event(mo, "Normal", "Published", "MiddlewareOperator published successfully")
	} else if generation > observedGeneration || mo.Status.State == v1.StateUpdating || pendingUpgrade || wasReconcilePaused || mo.Status.PendingConfigurationWrite != nil || needsFieldTopologyRetry(mo.Status.Conditions, generation, false) { // actual > observed means update needed
		if err = middlewareoperator.HandleResource(ctxkeys.WithScheme(ctx, r.Scheme), r.Client, consts.HandleActionUpdate, mo); err != nil {
			return fmt.Errorf("failed to update resources: %w", err)
		}
		if err = middlewareoperator.CompleteUpgradePublication(ctx, r.Client, mo); err != nil {
			return fmt.Errorf("complete upgrade publication: %w", err)
		}
		if wasReconcilePaused && status.GetCondition(ctx, &mo.Status.Conditions, v1.CondTypeChecked).Status == metav1.ConditionTrue {
			removeCondition(&mo.Status.Conditions, v1.CondTypeReconcilePaused)
		}
		r.Recorder.Event(mo, "Normal", "Updated", "MiddlewareOperator updated successfully")
	}

	return nil
}

func (r *MiddlewareOperatorReconciler) deleteMiddlewareOperator(ctx context.Context, mo *v1.MiddlewareOperator) error {
	logger := log.FromContext(ctx).WithValues("name", mo.Name, "namespace", mo.Namespace)
	if !controllerutil.ContainsFinalizer(mo, v1.FinalizerMiddlewareOperator) {
		logger.Info("MiddlewareOperator has no finalizer on deletion, skipping cleanup", "warning", true,
			"path", "mainline", "finalizer_action", "missing", "legacy_reason", "", "cleanup_result", "skipped")
		return nil
	}

	resolved, usedLegacy, legacyReason, err := middlewareoperator.ResolveDeleteContext(ctx, r.Client, mo)
	path := "mainline"
	if usedLegacy {
		path = "legacy"
	}
	logger = logger.WithValues("path", path, "legacy_reason", legacyReason)
	if err != nil {
		logger.Error(err, "MiddlewareOperator delete context resolution failed", "finalizer_action", "pending", "cleanup_result", "error")
		return err
	}
	resolved.SetGroupVersionKind(v1.GroupVersion.WithKind("MiddlewareOperator"))
	if err := middlewareoperator.HandleResource(ctxkeys.WithScheme(ctx, r.Scheme), r.Client, consts.HandleActionDelete, resolved); err != nil {
		logger.Error(err, "MiddlewareOperator cleanup failed", "finalizer_action", "pending", "cleanup_result", "error")
		return err
	}

	key := client.ObjectKeyFromObject(mo)
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &v1.MiddlewareOperator{}
		if err := r.Get(ctx, key, latest); err != nil {
			return err
		}
		if latest.UID != mo.UID {
			return nil // The finalizer belonged to the previous owner.
		}
		controllerutil.RemoveFinalizer(latest, v1.FinalizerMiddlewareOperator)
		return r.Update(ctx, latest)
	}); err != nil {
		return err
	}
	k8s.MiddlewareOperatorCache.Delete(key.String())
	r.Recorder.Event(mo, "Normal", "Deleted", "MiddlewareOperator cleanup completed")
	logger.Info("MiddlewareOperator deletion cleanup completed", "finalizer_action", "remove", "cleanup_result", "success")
	return nil
}

// handleDeployment handles the deployment reconcile logic.
func (r *MiddlewareOperatorReconciler) handleDeployment(ctx context.Context, req ctrl.Request) error {
	mo, err := k8s.GetMiddlewareOperator(ctx, r.Client, req.Name, req.Namespace)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	// Finalization removes the native Deployment before the owner object is gone.
	// A Deployment event can therefore race with finalization; never treat that
	// expected absence as drift and recreate Configuration resources.
	if !mo.DeletionTimestamp.IsZero() {
		log.FromContext(ctx).Info("skipping MiddlewareOperator deployment reconciliation because it is deleting",
			"name", mo.Name,
			"namespace", mo.Namespace,
		)
		return nil
	}
	if v1.IsReconcileSuspended(mo.GetAnnotations()) {
		log.FromContext(ctx).Info("skipping MiddlewareOperator deployment reconciliation because it is suspended",
			"name", mo.Name,
			"namespace", mo.Namespace,
			"annotation", v1.AnnotationSuspendReconcile,
		)
		return nil
	}
	if _, ok := mo.Annotations[v1.LabelUpdate]; ok {
		log.FromContext(ctx).Info("MiddlewareOperator is updating, please try again later", "warning", true, "name", req.Name)
		return nil
	}
	// Get deployment
	deployment, err := k8s.GetDeployment(ctx, r.Client, req.Name, req.Namespace)
	if err == nil {
		// Compare the actual deployment against the published deployment for diffs
		err = middlewareoperator.CompareDeployment(ctxkeys.WithScheme(ctx, r.Scheme), r.Client, deployment, mo)
		if err != nil {
			return fmt.Errorf("failed to compare deployment with published deployment: %w", err)
		}
	} else if apiErrors.IsNotFound(err) {
		conditionApplyOperator := status.GetCondition(ctx, &mo.Status.Conditions, v1.CondTypeApplyOperator)
		if conditionApplyOperator.Status == metav1.ConditionTrue {
			message := fmt.Sprintf(
				"Deployment apps/v1 %s/%s is missing for MiddlewareOperator %s/%s; expected ownerRef kind=MiddlewareOperator name=%s. Regenerating operator resources.",
				req.Namespace,
				req.Name,
				mo.Namespace,
				mo.Name,
				mo.Name,
			)
			r.Recorder.Event(mo, "Warning", "DeploymentMissing", message)
			log.FromContext(ctx).Info("MiddlewareOperator deployment missing, regenerating resources",
				"namespace", mo.Namespace,
				"name", mo.Name,
				"deploymentNamespace", req.Namespace,
				"deploymentName", req.Name,
				"expectedOwnerKind", "MiddlewareOperator",
				"expectedOwnerName", mo.Name,
			)
			// Regenerate resources
			regenerateErr := middlewareoperator.HandleResource(ctxkeys.WithScheme(ctx, r.Scheme), r.Client, consts.HandleActionPublish, mo)
			if statusErr := k8s.UpdateMiddlewareOperatorStatus(ctx, r.Client, mo); statusErr != nil {
				log.FromContext(ctx).Error(statusErr, "failed to update MiddlewareOperator status after deployment regeneration", "namespace", mo.Namespace, "name", mo.Name)
				if regenerateErr == nil {
					return fmt.Errorf("failed to update status after regenerating resources: %w", statusErr)
				}
			}
			if regenerateErr != nil {
				r.Recorder.Event(mo, "Warning", "BuildResource", regenerateErr.Error())
				return fmt.Errorf("failed to regenerate resources: %w", regenerateErr)
			}
		}
	} else {
		return fmt.Errorf("failed to get deployment: %w", err)
	}
	return nil
}

func middlewareOperatorUpdatePredicate() predicate.Predicate {
	// For: MiddlewareOperator — skip status-only updates, allow spec/metadata changes.
	// Cannot use GenerationChangedPredicate because annotation changes (e.g. upgrade-triggered
	// middleware.cn/update) do not bump generation, which would cause missed upgrade reconciles.
	// Consistent with the Middleware controller filtering strategy.
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldObj, ok := e.ObjectOld.(*v1.MiddlewareOperator)
			if !ok {
				return true
			}
			newObj, ok := e.ObjectNew.(*v1.MiddlewareOperator)
			if !ok {
				return true
			}
			if metadataChanged(oldObj, newObj) || !equality.Semantic.DeepEqual(oldObj.Spec, newObj.Spec) {
				return true
			}
			return equality.Semantic.DeepEqual(oldObj.Status, newObj.Status)
		},
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *MiddlewareOperatorReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr)

	b = b.For(&v1.MiddlewareOperator{}, builder.WithPredicates(middlewareOperatorUpdatePredicate()))

	// Owns: Deployment — skip Deployment status-only updates while enqueueing spec, label, annotation, finalizer, and deletion updates
	b = b.Owns(&appsv1.Deployment{}, builder.WithPredicates(operatorDeploymentUpdatePredicate()))

	return b.Named("middlewareoperator").WithOptions(concurrency.ControllerOptions("MIDDLEWAREOPERATOR", 1)).Complete(r)
}

// deriveRuntimePhase derives a runtime phase summary from the Deployment status.
func deriveRuntimePhase(status *appsv1.DeploymentStatus) string {
	// Check if there are any replicas
	if status.Replicas == 0 {
		return "Scaled to Zero"
	}

	// Check if all replicas are ready
	if status.ReadyReplicas == status.Replicas &&
		status.AvailableReplicas > 0 &&
		(status.UpdatedReplicas == 0 || status.UpdatedReplicas == status.Replicas) &&
		status.UnavailableReplicas == 0 {
		return "Ready"
	}

	// Check if any replicas have failed
	for _, cond := range status.Conditions {
		if cond.Type == appsv1.DeploymentReplicaFailure && cond.Status == "True" {
			return "ReplicaFailure"
		}
		if cond.Type == appsv1.DeploymentProgressing && cond.Status == "False" {
			return "Unavailable"
		}
	}

	// Check if rollout is in progress
	if status.UpdatedReplicas < status.Replicas || status.ReadyReplicas < status.Replicas {
		return "Progressing"
	}

	// Default to unknown
	return "Unknown"
}
