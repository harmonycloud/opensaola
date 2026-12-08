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

package kubeclient

import (
	"net/http"
	"sync"
	"time"

	apiextclientset "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

type managerRESTMapper struct {
	meta.RESTMapper
	config     *rest.Config
	httpClient *http.Client
}

// NewManagerRESTMapper uses the default controller-runtime mapper for all
// cached lookups, and keeps the same connection available for fresh discovery.
func NewManagerRESTMapper(config *rest.Config, httpClient *http.Client) (meta.RESTMapper, error) {
	mapper, err := apiutil.NewDynamicRESTMapper(config, httpClient)
	if err != nil {
		return nil, err
	}
	return &managerRESTMapper{RESTMapper: mapper, config: config, httpClient: httpClient}, nil
}

func (m *managerRESTMapper) FreshRESTMapper() (meta.RESTMapper, error) {
	return apiutil.NewDynamicRESTMapper(m.config, m.httpClient)
}

const (
	defaultKubeQPS     float32 = 50
	defaultKubeBurst           = 100
	defaultKubeTimeout         = 30 * time.Second
)

var (
	cfgMu          sync.RWMutex
	cfg            *rest.Config
	dynClient      *dynamic.DynamicClient
	watchDynClient *dynamic.DynamicClient
	apiextClient   *apiextclientset.Clientset
	cs             *kubernetes.Clientset
	dc             *discovery.DiscoveryClient

	loadDefaultRestConfig = ctrl.GetConfig
)

func applyConfigDefaults(in *rest.Config) *rest.Config {
	if in == nil {
		return nil
	}
	cp := rest.CopyConfig(in)
	if cp.QPS <= 0 {
		cp.QPS = defaultKubeQPS
	}
	if cp.Burst <= 0 {
		cp.Burst = defaultKubeBurst
	}
	if cp.Timeout <= 0 {
		cp.Timeout = defaultKubeTimeout
	}
	return cp
}

// SetRestConfig replaces the shared Kubernetes REST config and clears cached
// typed/dynamic/discovery clients so subsequent calls use the updated config.
func SetRestConfig(c *rest.Config) {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	cfg = applyConfigDefaults(c)
	dynClient = nil
	watchDynClient = nil
	apiextClient = nil
	cs = nil
	dc = nil
}

// GetRestConfig returns a copy of the configured Kubernetes REST config, falling
// back to controller-runtime's default loader when SetRestConfig has not been called.
func GetRestConfig() (*rest.Config, error) {
	cfgMu.RLock()
	if cfg != nil {
		cp := rest.CopyConfig(cfg)
		cfgMu.RUnlock()
		return cp, nil
	}
	cfgMu.RUnlock()

	cfgMu.Lock()
	defer cfgMu.Unlock()
	cCfg, err := ensureConfigLocked()
	if err != nil {
		return nil, err
	}
	return rest.CopyConfig(cCfg), nil
}

// ensureConfigLocked requires cfgMu.Lock() to be held by the caller.
func ensureConfigLocked() (*rest.Config, error) {
	if cfg == nil {
		loaded, err := loadDefaultRestConfig()
		if err != nil {
			return nil, err
		}
		cfg = applyConfigDefaults(loaded)
	}
	return cfg, nil
}

func getOrInitClient[T any](slot **T, ctor func(*rest.Config) (*T, error)) (*T, error) {
	cfgMu.RLock()
	if *slot != nil {
		c := *slot
		cfgMu.RUnlock()
		return c, nil
	}
	cfgMu.RUnlock()

	cfgMu.Lock()
	defer cfgMu.Unlock()
	if *slot != nil {
		return *slot, nil
	}
	cCfg, err := ensureConfigLocked()
	if err != nil {
		return nil, err
	}
	created, err := ctor(cCfg)
	if err != nil {
		return nil, err
	}
	*slot = created
	return created, nil
}

// GetDynClient returns the cached dynamic client, creating it on demand.
func GetDynClient() (*dynamic.DynamicClient, error) {
	return getOrInitClient(&dynClient, dynamic.NewForConfig)
}

func newWatchDynClient(c *rest.Config) (*dynamic.DynamicClient, error) {
	watchCfg := rest.CopyConfig(c)
	watchCfg.Timeout = 0
	return dynamic.NewForConfig(watchCfg)
}

// GetWatchDynClient returns a dynamic client with Timeout cleared for long-lived watch streams.
func GetWatchDynClient() (*dynamic.DynamicClient, error) {
	return getOrInitClient(&watchDynClient, newWatchDynClient)
}

// GetRuntimeClient returns a new controller-runtime client.
func GetRuntimeClient(opt client.Options) (runtimeClient client.Client, err error) {
	cCfg, err := GetRestConfig()
	if err != nil {
		return nil, err
	}
	runtimeClient, err = client.New(cCfg, opt)
	if err != nil {
		return nil, err
	}
	return runtimeClient, nil
}

// GetApiextensionsv1Client returns the cached apiextensionsv1 client, creating it on demand.
func GetApiextensionsv1Client() (*apiextclientset.Clientset, error) {
	return getOrInitClient(&apiextClient, apiextclientset.NewForConfig)
}

// GetClientSet returns the cached Kubernetes clientset, creating it on demand.
func GetClientSet() (*kubernetes.Clientset, error) {
	return getOrInitClient(&cs, kubernetes.NewForConfig)
}

// GetDiscoveryClient returns the cached DiscoveryClient, creating it on demand.
func GetDiscoveryClient() (*discovery.DiscoveryClient, error) {
	return getOrInitClient(&dc, discovery.NewDiscoveryClientForConfig)
}
