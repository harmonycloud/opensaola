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
	controllers := []struct {
		name  string
		setup func(ctrl.Manager) error
	}{
		{
			name: "MiddlewareOperatorBaseline",
			setup: func(m ctrl.Manager) error {
				return (&controller.MiddlewareOperatorBaselineReconciler{
					Client:   m.GetClient(),
					Scheme:   m.GetScheme(),
					Recorder: m.GetEventRecorderFor("middlewareoperatorbaseline-controller"),
				}).SetupWithManager(m)
			},
		},
		{
			name: "Middleware",
			setup: func(m ctrl.Manager) error {
				return (&controller.MiddlewareReconciler{
					Client:   m.GetClient(),
					Scheme:   m.GetScheme(),
					Recorder: m.GetEventRecorderFor("middleware-controller"),
				}).SetupWithManager(m)
			},
		},
		{
			name: "MiddlewareBaseline",
			setup: func(m ctrl.Manager) error {
				return (&controller.MiddlewareBaselineReconciler{
					Client:   m.GetClient(),
					Scheme:   m.GetScheme(),
					Recorder: m.GetEventRecorderFor("middlewarebaseline-controller"),
				}).SetupWithManager(m)
			},
		},
		{
			name: "MiddlewareOperator",
			setup: func(m ctrl.Manager) error {
				return (&controller.MiddlewareOperatorReconciler{
					Client:   m.GetClient(),
					Scheme:   m.GetScheme(),
					Recorder: m.GetEventRecorderFor("middleware-operator-controller"),
				}).SetupWithManager(m)
			},
		},
		{
			name: "MiddlewareOperatorRuntime",
			setup: func(m ctrl.Manager) error {
				return (&controller.MiddlewareOperatorRuntimeReconciler{
					Client: m.GetClient(),
					Scheme: m.GetScheme(),
				}).SetupWithManager(m)
			},
		},
		{
			name: "MiddlewareConfiguration",
			setup: func(m ctrl.Manager) error {
				return (&controller.MiddlewareConfigurationReconciler{
					Client:   m.GetClient(),
					Scheme:   m.GetScheme(),
					Recorder: m.GetEventRecorderFor("middlewareconfiguration-controller"),
				}).SetupWithManager(m)
			},
		},
		{
			name: "MiddlewareActionBaseline",
			setup: func(m ctrl.Manager) error {
				return (&controller.MiddlewareActionBaselineReconciler{
					Client:   m.GetClient(),
					Scheme:   m.GetScheme(),
					Recorder: m.GetEventRecorderFor("middlewareactionbaseline-controller"),
				}).SetupWithManager(m)
			},
		},
		{
			name: "MiddlewareAction",
			setup: func(m ctrl.Manager) error {
				return (&controller.MiddlewareActionReconciler{
					Client:   m.GetClient(),
					Scheme:   m.GetScheme(),
					Recorder: m.GetEventRecorderFor("middlewareaction-controller"),
				}).SetupWithManager(m)
			},
		},
		{
			name: "MiddlewarePackage",
			setup: func(m ctrl.Manager) error {
				return (&controller.MiddlewarePackageReconciler{
					Client:   m.GetClient(),
					Scheme:   m.GetScheme(),
					Recorder: m.GetEventRecorderFor("middlewarepackage-controller"),
				}).SetupWithManager(m)
			},
		},
	}

	for _, c := range controllers {
		if err := c.setup(mgr); err != nil {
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
