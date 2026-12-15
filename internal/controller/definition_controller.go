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

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/middlewareactionbaseline"
	"github.com/harmonycloud/opensaola/internal/service/middlewarebaseline"
	"github.com/harmonycloud/opensaola/internal/service/middlewareconfiguration"
	"github.com/harmonycloud/opensaola/internal/service/middlewareoperatorbaseline"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Dependencies supplies the client, type registry and controller-specific event source.
type Dependencies struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
}

// Definitions share a generation-based watch and a validation loop. Each
// controller retains its own queue, recorder and type-specific Check function.
func setupDefinitionController(mgr ctrl.Manager, name string, obj client.Object, r reconcile.Reconciler) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(obj, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named(name).
		Complete(r)
}

func reconcileDefinition[T client.Object](
	ctx context.Context, req ctrl.Request, cli client.Client, recorder record.EventRecorder, kind string,
	get func(context.Context, client.Client, string) (T, error),
	check func(context.Context, client.Client, T) error,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.V(1).Info("start processing middleware"+strings.TrimPrefix(kind, "Middleware"), "req", req)
	obj, err := get(ctx, cli, req.Name)
	if err != nil {
		// The operator baseline also reports read failures to the controller log.
		if kind == "MiddlewareOperatorBaseline" && !apierrors.IsNotFound(err) {
			logger.Error(err, "failed to get middlewareOperatorBaseline")
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if err := check(ctx, cli, obj); err != nil {
		recorder.Event(obj, "Warning", "ValidationFailed", err.Error())
		if kind == "MiddlewareOperatorBaseline" {
			logger.Error(err, "failed to validate middlewareOperatorBaseline")
		} else {
			logger.Error(err, "failed to validate "+kind, "name", req.Name)
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

type MiddlewareBaselineReconciler Dependencies

//+kubebuilder:rbac:groups=middleware.cn,resources=middlewarebaselines,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=middleware.cn,resources=middlewarebaselines/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=middleware.cn,resources=middlewarebaselines/finalizers,verbs=update

func (r *MiddlewareBaselineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = withReconcileLogger(ctx, "middlewarebaseline", "MiddlewareBaseline", req)
	return reconcileDefinition(ctx, req, r.Client, r.Recorder, "MiddlewareBaseline",
		k8s.GetMiddlewareBaseline, middlewarebaseline.Check)
}

func (r *MiddlewareBaselineReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return setupDefinitionController(mgr, "middlewarebaseline", &v1.MiddlewareBaseline{}, r)
}

type MiddlewareOperatorBaselineReconciler Dependencies

//+kubebuilder:rbac:groups=middleware.cn,resources=middlewareoperatorbaselines,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=middleware.cn,resources=middlewareoperatorbaselines/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=middleware.cn,resources=middlewareoperatorbaselines/finalizers,verbs=update

func (r *MiddlewareOperatorBaselineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = withReconcileLogger(ctx, "middlewareoperatorbaseline", "MiddlewareOperatorBaseline", req)
	return reconcileDefinition(ctx, req, r.Client, r.Recorder, "MiddlewareOperatorBaseline",
		k8s.GetMiddlewareOperatorBaseline, middlewareoperatorbaseline.Check)
}

func (r *MiddlewareOperatorBaselineReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return setupDefinitionController(mgr, "middlewareoperatorbaseline", &v1.MiddlewareOperatorBaseline{}, r)
}

type MiddlewareActionBaselineReconciler Dependencies

//+kubebuilder:rbac:groups=middleware.cn,resources=middlewareactionbaselines,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=middleware.cn,resources=middlewareactionbaselines/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=middleware.cn,resources=middlewareactionbaselines/finalizers,verbs=update

func (r *MiddlewareActionBaselineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = withReconcileLogger(ctx, "middlewareactionbaseline", "MiddlewareActionBaseline", req)
	return reconcileDefinition(ctx, req, r.Client, r.Recorder, "MiddlewareActionBaseline",
		k8s.GetMiddlewareActionBaseline, middlewareactionbaseline.Check)
}

func (r *MiddlewareActionBaselineReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return setupDefinitionController(mgr, "middlewareactionbaseline", &v1.MiddlewareActionBaseline{}, r)
}

type MiddlewareConfigurationReconciler Dependencies

//+kubebuilder:rbac:groups=middleware.cn,resources=middlewareconfigurations,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=middleware.cn,resources=middlewareconfigurations/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=middleware.cn,resources=middlewareconfigurations/finalizers,verbs=update

func (r *MiddlewareConfigurationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = withReconcileLogger(ctx, "middlewareconfiguration", "MiddlewareConfiguration", req)
	return reconcileDefinition(ctx, req, r.Client, r.Recorder, "MiddlewareConfiguration",
		k8s.GetMiddlewareConfiguration, middlewareconfiguration.Check)
}

func (r *MiddlewareConfigurationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return setupDefinitionController(mgr, "middlewareconfiguration", &v1.MiddlewareConfiguration{}, r)
}
