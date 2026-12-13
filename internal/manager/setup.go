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

package manager

import (
	"fmt"

	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/controller"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/k8s/kubeclient"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
)

// WireRuntimeDependencies configures package/k8s APIReaders and intent schema resolution.
func WireRuntimeDependencies(cfg *rest.Config, mgr ctrl.Manager) error {
	kubeclient.SetRestConfig(cfg)

	// Set APIReader so packages.Get() bypasses the cache (which strips Secret.Data).
	packages.SetAPIReader(mgr.GetAPIReader())

	// Set APIReader for status update retries to bypass the informer cache,
	// preventing stale-cache 409 loops under high concurrency.
	k8s.SetStatusAPIReader(mgr.GetAPIReader())
	apply.ConfigureManagedResources(mgr.GetAPIReader())
	intentSchemas, err := apply.NewIntentSchemaResolver(cfg)
	if err != nil {
		return fmt.Errorf("unable to configure resource intent schemas: %w", err)
	}
	apply.ConfigureIntentSchemaArchive(packages.DataNamespace, packages.VisitHistoricalCRDs)
	apply.ConfigureResourceIntents(intentSchemas)
	if err := mgr.Add(intentSchemas); err != nil {
		return fmt.Errorf("unable to register OpenAPI schema preload: %w", err)
	}
	return nil
}

// RegisterControllers registers all OpenSaola controllers with mgr.
func RegisterControllers(mgr ctrl.Manager) error {
	// Initialize one controller at a time so a setup failure stops registration
	// before the next event recorder is created.
	deps := func(source string) controller.Dependencies {
		return controller.Dependencies{
			Client:   mgr.GetClient(),
			Scheme:   mgr.GetScheme(),
			Recorder: mgr.GetEventRecorderFor(source),
		}
	}
	controllers := []struct {
		name  string
		setup func() error
	}{
		{"MiddlewareOperatorBaseline", func() error {
			r := controller.MiddlewareOperatorBaselineReconciler(deps("middlewareoperatorbaseline-controller"))
			return r.SetupWithManager(mgr)
		}},
		{"Middleware", func() error {
			r := controller.MiddlewareReconciler(deps("middleware-controller"))
			return r.SetupWithManager(mgr)
		}},
		{"MiddlewareBaseline", func() error {
			r := controller.MiddlewareBaselineReconciler(deps("middlewarebaseline-controller"))
			return r.SetupWithManager(mgr)
		}},
		{"MiddlewareOperator", func() error {
			r := controller.MiddlewareOperatorReconciler(deps("middleware-operator-controller"))
			return r.SetupWithManager(mgr)
		}},
		{"MiddlewareOperatorRuntime", func() error {
			r := controller.MiddlewareOperatorRuntimeReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}
			return r.SetupWithManager(mgr)
		}},
		{"MiddlewareConfiguration", func() error {
			r := controller.MiddlewareConfigurationReconciler(deps("middlewareconfiguration-controller"))
			return r.SetupWithManager(mgr)
		}},
		{"MiddlewareActionBaseline", func() error {
			r := controller.MiddlewareActionBaselineReconciler(deps("middlewareactionbaseline-controller"))
			return r.SetupWithManager(mgr)
		}},
		{"MiddlewareAction", func() error {
			r := controller.MiddlewareActionReconciler(deps("middlewareaction-controller"))
			return r.SetupWithManager(mgr)
		}},
		{"MiddlewarePackage", func() error {
			r := controller.MiddlewarePackageReconciler(deps("middlewarepackage-controller"))
			return r.SetupWithManager(mgr)
		}},
	}
	for _, c := range controllers {
		if err := c.setup(); err != nil {
			return fmt.Errorf("unable to create controller %s: %w", c.name, err)
		}
	}
	return nil
}

// AddHealthAndBackgroundRunnables registers certificate watcher, probes, intent collector, and leader tasks.
func AddHealthAndBackgroundRunnables(cfg *rest.Config, mgr ctrl.Manager, certWatcher *certwatcher.CertWatcher) error {
	if certWatcher != nil {
		if err := mgr.Add(certWatcher); err != nil {
			return fmt.Errorf("unable to add webhook certificate watcher to manager: %w", err)
		}
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("unable to set up health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("unable to set up ready check: %w", err)
	}
	if err := mgr.Add(apply.NewResourceIntentCollector(mgr.GetClient(), mgr.GetAPIReader())); err != nil {
		return fmt.Errorf("unable to add resource intent collector: %w", err)
	}
	if err := mgr.Add(NewLeaderBackgroundTasks(mgr.GetClient(), mgr.GetScheme(), cfg)); err != nil {
		return fmt.Errorf("unable to add leader background tasks: %w", err)
	}
	return nil
}
