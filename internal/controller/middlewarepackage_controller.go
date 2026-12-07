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
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/middlewarepackage"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// MiddlewarePackageReconciler reconciles a MiddlewarePackage object
type MiddlewarePackageReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
}

const secretRequestPrefix = "__secret__/"

//+kubebuilder:rbac:groups=middleware.cn,resources=middlewarepackages,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=middleware.cn,resources=middlewarepackages/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=middleware.cn,resources=middlewarepackages/finalizers,verbs=update
//+kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;patch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *MiddlewarePackageReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	ctx = withReconcileLogger(ctx, "middlewarepackage", "MiddlewarePackage", req)

	if strings.HasPrefix(req.Name, secretRequestPrefix) {
		secretName := strings.TrimPrefix(req.Name, secretRequestPrefix)
		log.FromContext(ctx).V(1).Info("start processing Secret",
			"key", types.NamespacedName{Namespace: req.Namespace, Name: secretName}.String(),
		)
		if err := r.HandleSecret(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: req.Namespace, Name: secretName}}); err != nil {
			r.Recorder.Eventf(r.getPackageForEvent(ctx, secretName), "Warning", "HandleSecretFailed", "Failed to handle secret %s: %v", secretName, err)
			log.FromContext(ctx).Error(err, "failed to handle Secret", "secretName", secretName)
			return middlewarePackageSecretErrorResult(err)
		}
		return ctrl.Result{}, nil
	}

	log.FromContext(ctx).V(1).Info("start processing MiddlewarePackage", "name", req.Name)
	if err := r.HandlePackage(ctx, req); err != nil {
		if apiErrors.IsNotFound(err) {
			log.FromContext(ctx).V(1).Info("MiddlewarePackage not found, skipping", "name", req.Name)
			return ctrl.Result{}, nil
		}
		r.Recorder.Eventf(r.getPackageForEvent(ctx, req.Name), "Warning", "HandlePackageFailed", "Failed to handle package %s: %v", req.Name, err)
		log.FromContext(ctx).Error(err, "failed to handle MiddlewarePackage", "name", req.Name)
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func middlewarePackageSecretErrorResult(err error) (ctrl.Result, error) {
	if err == nil {
		return ctrl.Result{}, nil
	}
	if apiErrors.IsNotFound(err) {
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	return ctrl.Result{}, err
}

func (r *MiddlewarePackageReconciler) HandlePackage(ctx context.Context, req ctrl.Request) error {
	// Get MiddlewarePackage
	mp, err := k8s.GetMiddlewarePackage(ctx, r.Client, req.Name)
	if err != nil {
		return err
	}

	// Validate MiddlewarePackage
	if err = middlewarepackage.Check(ctx, r.Client, mp); err != nil {
		r.Recorder.Event(mp, "Warning", "ValidationFailed", err.Error())
		return err
	}

	r.Recorder.Eventf(mp, "Normal", "Validated", "Package %s validated successfully", mp.Name)

	return nil
}

// getPackageForEvent returns a minimal MiddlewarePackage object suitable for recording events.
// Used when the full object is not available (e.g., in Reconcile before HandlePackage).
func (r *MiddlewarePackageReconciler) getPackageForEvent(ctx context.Context, name string) *v1.MiddlewarePackage {
	mp, err := k8s.GetMiddlewarePackage(ctx, r.Client, name)
	if err != nil {
		// Return a minimal object so the event recorder doesn't panic
		return &v1.MiddlewarePackage{
			ObjectMeta: metav1.ObjectMeta{Name: name},
		}
	}
	return mp
}

func (r *MiddlewarePackageReconciler) HandleSecret(ctx context.Context, req ctrl.Request) error {
	secret, err := k8s.GetSecret(ctx, r.Client, req.Name, req.Namespace)
	if err != nil && !apiErrors.IsNotFound(err) {
		return err
	}
	if secret != nil {
		if err = middlewarepackage.HandleSecret(ctx, r.Client, secret, consts.HandleActionPublish); err != nil {
			return err
		}
	} else {
		if err = middlewarepackage.HandleSecret(ctx, r.Client, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      req.Name,
				Namespace: req.Namespace,
			},
		}, consts.HandleActionDelete); err != nil {
			return err
		}
	}
	return nil
}

func (r *MiddlewarePackageReconciler) isOpenSaolaSecret(object client.Object) bool {
	if object == nil {
		return false
	}
	return consts.IsOpenSaolaProject(object.GetLabels()[v1.LabelProject])
}

func (r *MiddlewarePackageReconciler) secretPredicate() predicate.Predicate {
	annotationChanged := func(oldSecret, newSecret *corev1.Secret, key string) bool {
		oldVal, oldOk := oldSecret.Annotations[key]
		newVal, newOk := newSecret.Annotations[key]
		if oldOk != newOk {
			return true
		}
		return oldVal != newVal
	}

	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return r.isOpenSaolaSecret(e.Object)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			if s, ok := e.Object.(*corev1.Secret); ok {
				packages.ForgetSecretDataDigest(s)
			}
			return r.isOpenSaolaSecret(e.Object)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			if !r.isOpenSaolaSecret(e.ObjectNew) {
				return false
			}
			oldSecret, okOld := e.ObjectOld.(*corev1.Secret)
			newSecret, okNew := e.ObjectNew.(*corev1.Secret)
			if !okOld || !okNew {
				return true
			}
			if (oldSecret.GetDeletionTimestamp() == nil) != (newSecret.GetDeletionTimestamp() == nil) {
				return true
			}

			// Only enqueue on meaningful content changes (checking recorded Data digests when Transform stripped Secret.Data); skip metadata-only updates
			if packages.SecretDataDigestChanged(oldSecret, newSecret) {
				return true
			}
			if annotationChanged(oldSecret, newSecret, v1.LabelInstall) {
				return true
			}
			if annotationChanged(oldSecret, newSecret, v1.LabelUnInstall) {
				return true
			}
			return false
		},
	}
}

func (r *MiddlewarePackageReconciler) secretToRequests(ctx context.Context, object client.Object) []reconcile.Request {
	if !r.isOpenSaolaSecret(object) {
		return nil
	}
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{
			Namespace: object.GetNamespace(),
			Name:      secretRequestPrefix + object.GetName(),
		},
	}}
}

// SetupWithManager sets up the controller with the Manager.
func (r *MiddlewarePackageReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1.MiddlewarePackage{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.secretToRequests),
			builder.WithPredicates(r.secretPredicate()),
		).
		Named("middlewarepackage").
		Complete(r)
}
