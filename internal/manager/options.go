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

// Package manager wires controller-runtime options, controllers, and runtime dependencies for OpenSaola.
package manager

import (
	"fmt"
	"net/http"
	"sync"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s/kubeclient"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	corev1 "k8s.io/api/core/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

const leaderElectionID = "5056ac73.middleware.cn"

var registerDefaultSchemeOnce sync.Once

// Config captures manager, REST client, and leader election settings.
type Config struct {
	MetricsAddr                   string
	ProbeAddr                     string
	WebhookServer                 webhook.Server
	EnableLeaderElection          bool
	LeaderElectionLeaseDuration   time.Duration
	LeaderElectionRenewDeadline   time.Duration
	LeaderElectionRetryPeriod     time.Duration
	LeaderElectionReleaseOnCancel bool
	KubeQPS                       float64
	KubeBurst                     int
	KubeTimeout                   time.Duration
	WatchHTTPClient               *http.Client
}

// NewScheme constructs the runtime Scheme required by the OpenSaola manager
// and ensures v1 types are registered on clientgoscheme.Scheme as well.
func NewScheme() *runtime.Scheme {
	registerDefaultSchemeOnce.Do(func() {
		utilruntime.Must(v1.AddToScheme(clientgoscheme.Scheme))
	})
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(ext.AddToScheme(s))
	utilruntime.Must(v1.AddToScheme(s))
	return s
}

// SecretCacheOptions returns cache filtering and stripping options for Secrets.
// Only operator-owned Secrets are cached and Secret.Data is stripped to reduce memory.
func SecretCacheOptions() cache.ByObject {
	return cache.ByObject{
		Label: consts.OpenSaolaProjectSelector(v1.LabelProject),
		Transform: func(obj interface{}) (interface{}, error) {
			if secret, ok := obj.(*corev1.Secret); ok {
				packages.RecordSecretDataDigest(secret)
				secret.Data = nil
			}
			return obj, nil
		},
	}
}

// ValidateLeaderElection verifies leader election timing invariants when enabled.
func ValidateLeaderElection(cfg Config) error {
	if !cfg.EnableLeaderElection {
		return nil
	}
	if cfg.LeaderElectionRenewDeadline >= cfg.LeaderElectionLeaseDuration {
		return fmt.Errorf("invalid leader election config: renew-deadline (%s) must be < lease-duration (%s)",
			cfg.LeaderElectionRenewDeadline, cfg.LeaderElectionLeaseDuration)
	}
	if cfg.LeaderElectionRetryPeriod >= cfg.LeaderElectionRenewDeadline {
		return fmt.Errorf("invalid leader election config: retry-period (%s) must be < renew-deadline (%s)",
			cfg.LeaderElectionRetryPeriod, cfg.LeaderElectionRenewDeadline)
	}
	return nil
}

// BuildRESTConfigs returns separate copied REST configs for business requests
// and leader election without mutating base.
func BuildRESTConfigs(base *rest.Config, cfg Config) (businessCfg, leaderCfg *rest.Config) {
	businessCfg = rest.CopyConfig(base)
	businessCfg.QPS = float32(cfg.KubeQPS)
	businessCfg.Burst = cfg.KubeBurst
	businessCfg.Timeout = cfg.KubeTimeout

	// Use a dedicated REST config for leader election to avoid sharing rate-limiter/http client with business requests.
	leaderCfg = rest.CopyConfig(businessCfg)
	leaderCfg.QPS = 5
	leaderCfg.Burst = 10
	// Keep leader-election requests short-lived so a hung API TCP connection
	// cannot stall lease renewal past LeaderElectionRenewDeadline.
	maxLeaderTimeout := 10 * time.Second
	if cfg.LeaderElectionRetryPeriod > 0 && cfg.LeaderElectionRetryPeriod < maxLeaderTimeout {
		maxLeaderTimeout = cfg.LeaderElectionRetryPeriod
	}
	leaderCfg.Timeout = cfg.KubeTimeout
	if leaderCfg.Timeout <= 0 || leaderCfg.Timeout > maxLeaderTimeout {
		leaderCfg.Timeout = maxLeaderTimeout
	}
	return businessCfg, leaderCfg
}

// BuildWatchHTTPClient returns an HTTP client derived from base with Timeout
// cleared so long-lived Kubernetes watch streams are not aborted by unary client timeouts.
func BuildWatchHTTPClient(base *rest.Config) (*http.Client, error) {
	if base == nil {
		return nil, nil
	}
	watchCfg := rest.CopyConfig(base)
	watchCfg.Timeout = 0
	return rest.HTTPClientFor(watchCfg)
}

// BuildManagerOptions builds controller-runtime Manager options matching OpenSaola defaults.
func BuildManagerOptions(scheme *runtime.Scheme, leaderCfg *rest.Config, cfg Config) ctrl.Options {
	cacheOpts := cache.Options{
		ByObject: map[client.Object]cache.ByObject{&corev1.Secret{}: SecretCacheOptions()},
	}
	if cfg.WatchHTTPClient != nil {
		cacheOpts.HTTPClient = cfg.WatchHTTPClient
	}
	opts := ctrl.Options{
		Scheme:                        scheme,
		MapperProvider:                kubeclient.NewManagerRESTMapper,
		Metrics:                       metricsserver.Options{BindAddress: cfg.MetricsAddr},
		WebhookServer:                 cfg.WebhookServer,
		HealthProbeBindAddress:        cfg.ProbeAddr,
		LeaderElection:                cfg.EnableLeaderElection,
		LeaderElectionID:              leaderElectionID,
		Cache:                         cacheOpts,
		LeaderElectionConfig:          leaderCfg,
		LeaderElectionReleaseOnCancel: cfg.LeaderElectionReleaseOnCancel,
	}
	if cfg.LeaderElectionLeaseDuration > 0 {
		lease := cfg.LeaderElectionLeaseDuration
		opts.LeaseDuration = &lease
	}
	if cfg.LeaderElectionRenewDeadline > 0 {
		renew := cfg.LeaderElectionRenewDeadline
		opts.RenewDeadline = &renew
	}
	if cfg.LeaderElectionRetryPeriod > 0 {
		retry := cfg.LeaderElectionRetryPeriod
		opts.RetryPeriod = &retry
	}
	return opts
}
