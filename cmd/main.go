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

package main

import (
	"crypto/tls"
	"flag"
	"fmt"
	"net/http"
	_ "net/http/pprof"
	"os"
	"path/filepath"
	"time"

	"github.com/harmonycloud/opensaola/internal/manager"
	"github.com/harmonycloud/opensaola/internal/resource"
	"github.com/harmonycloud/opensaola/internal/resource/logger"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	"github.com/harmonycloud/opensaola/internal/version"
	"github.com/harmonycloud/opensaola/pkg/config"
	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"github.com/go-logr/zerologr"
	"github.com/spf13/viper"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = manager.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

// nolint:gocyclo
func main() {
	var metricsAddr string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var leaderElectionLeaseDuration time.Duration
	var leaderElectionRenewDeadline time.Duration
	var leaderElectionRetryPeriod time.Duration
	var leaderElectionReleaseOnCancel bool
	var kubeQPS float64
	var kubeBurst int
	var kubeTimeout time.Duration
	var probeAddr string
	var enableHTTP2 bool
	var printVersion bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8081", "The address the metrics endpoint binds to. "+
		"Serves controller-runtime built-in metrics over plain HTTP; use 0 to disable.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8080", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", true,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.DurationVar(&leaderElectionLeaseDuration, "leader-elect-lease-duration", 60*time.Second, "The duration that non-leader candidates will wait to force acquire leadership.")
	flag.DurationVar(&leaderElectionRenewDeadline, "leader-elect-renew-deadline", 45*time.Second, "The duration that the acting leader will retry refreshing leadership before giving up.")
	flag.DurationVar(&leaderElectionRetryPeriod, "leader-elect-retry-period", 15*time.Second, "The duration the LeaderElector clients should wait between tries of actions.")
	flag.BoolVar(&leaderElectionReleaseOnCancel, "leader-elect-release-on-cancel", true, "If true, the leader will step down voluntarily when the manager ends.")
	flag.Float64Var(&kubeQPS, "kube-qps", 100, "Kubernetes client QPS.")
	flag.IntVar(&kubeBurst, "kube-burst", 200, "Kubernetes client burst.")
	flag.DurationVar(&kubeTimeout, "kube-timeout", 30*time.Second, "Kubernetes REST client timeout.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the webhook server")
	flag.BoolVar(&printVersion, "version", false, "Print manager version information and exit.")
	flag.Parse()

	if printVersion {
		fmt.Fprintln(os.Stdout, version.Current())
		return
	}

	if err := config.Initialize(); err != nil {
		setupLog.Error(err, "failed to initialize config")
		os.Exit(1)
	}
	packages.SetDataNamespace(viper.GetString("data_namespace"))
	resource.Initialize()

	ctrl.SetLogger(zerologr.New(&logger.Log.Zlog).WithCallDepth(-1))
	buildInfo := version.Current()
	setupLog.Info("manager build information",
		"version", buildInfo.Version,
		"gitCommit", buildInfo.GitCommit,
		"buildDate", buildInfo.BuildDate,
	)

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Create watcher for webhook certificate
	var webhookCertWatcher *certwatcher.CertWatcher

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		var err error
		webhookCertWatcher, err = certwatcher.New(
			filepath.Join(webhookCertPath, webhookCertName),
			filepath.Join(webhookCertPath, webhookCertKey),
		)
		if err != nil {
			setupLog.Error(err, "Failed to initialize webhook certificate watcher")
			os.Exit(1)
		}

		webhookTLSOpts = append(webhookTLSOpts, func(config *tls.Config) {
			config.GetCertificate = webhookCertWatcher.GetCertificate
		})
	}

	webhookServer := webhook.NewServer(webhook.Options{
		TLSOpts: webhookTLSOpts,
	})

	mgrCfg := manager.Config{
		MetricsAddr:                   metricsAddr,
		ProbeAddr:                     probeAddr,
		WebhookServer:                 webhookServer,
		EnableLeaderElection:          enableLeaderElection,
		LeaderElectionLeaseDuration:   leaderElectionLeaseDuration,
		LeaderElectionRenewDeadline:   leaderElectionRenewDeadline,
		LeaderElectionRetryPeriod:     leaderElectionRetryPeriod,
		LeaderElectionReleaseOnCancel: leaderElectionReleaseOnCancel,
		KubeQPS:                       kubeQPS,
		KubeBurst:                     kubeBurst,
		KubeTimeout:                   kubeTimeout,
	}
	if err := manager.ValidateLeaderElection(mgrCfg); err != nil {
		setupLog.Error(err, "invalid leader election config",
			"leaseDuration", leaderElectionLeaseDuration, "renewDeadline", leaderElectionRenewDeadline, "retryPeriod", leaderElectionRetryPeriod)
		os.Exit(1)
	}

	cfg, leaderCfg := manager.BuildRESTConfigs(ctrl.GetConfigOrDie(), mgrCfg)
	watchHTTPClient, err := manager.BuildWatchHTTPClient(cfg)
	if err != nil {
		setupLog.Error(err, "unable to build watch HTTP client")
		os.Exit(1)
	}
	mgrCfg.WatchHTTPClient = watchHTTPClient

	setupLog.Info("kube client config",
		"qps", cfg.QPS, "burst", cfg.Burst, "timeout", cfg.Timeout,
		"leaderLeaseDuration", leaderElectionLeaseDuration, "leaderRenewDeadline", leaderElectionRenewDeadline, "leaderRetryPeriod", leaderElectionRetryPeriod,
		"leaderReleaseOnCancel", leaderElectionReleaseOnCancel,
	)

	mgr, err := ctrl.NewManager(cfg, manager.BuildManagerOptions(scheme, leaderCfg, mgrCfg))
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	// pprof debug endpoint (configurable via config file).
	if viper.GetBool("pprof.enabled") {
		pprofAddr := fmt.Sprintf(":%s", viper.GetString("pprof.port"))
		go func() {
			setupLog.Info("pprof server starting", "addr", pprofAddr)
			if err := http.ListenAndServe(pprofAddr, nil); err != nil {
				setupLog.Error(err, "pprof server failed")
			}
		}()
	} else {
		setupLog.Info("pprof server disabled")
	}

	if err := manager.WireRuntimeDependencies(cfg, mgr); err != nil {
		setupLog.Error(err, "unable to wire manager runtime dependencies")
		os.Exit(1)
	}
	if err := manager.RegisterControllers(mgr); err != nil {
		setupLog.Error(err, "unable to register controllers")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if webhookCertWatcher != nil {
		setupLog.Info("Adding webhook certificate watcher to manager")
	}

	if err := manager.AddHealthAndBackgroundRunnables(cfg, mgr, webhookCertWatcher); err != nil {
		setupLog.Error(err, "unable to register manager runnables")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	ctx := ctrl.SetupSignalHandler()
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
