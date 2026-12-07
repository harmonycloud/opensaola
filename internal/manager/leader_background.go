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

package manager

import (
	"context"
	"sync"

	"github.com/harmonycloud/opensaola/internal/resource"
	"github.com/harmonycloud/opensaola/internal/service/synchronizer"
	"github.com/harmonycloud/opensaola/internal/service/watcher"
	"github.com/harmonycloud/opensaola/pkg/tools/ctxkeys"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	ctrlmanager "sigs.k8s.io/controller-runtime/pkg/manager"
)

// LeaderBackgroundTasks starts and tears down leader-scoped watchers, timers,
// and status synchronization loops.
type LeaderBackgroundTasks struct {
	cli    client.Client
	scheme *runtime.Scheme
	// cfg is the REST config used to build the NsInformerManager clientset.
	cfg *rest.Config
}

var _ ctrlmanager.Runnable = (*LeaderBackgroundTasks)(nil)
var _ ctrlmanager.LeaderElectionRunnable = (*LeaderBackgroundTasks)(nil)

// NewLeaderBackgroundTasks constructs a LeaderElectionRunnable for leader-only loops.
func NewLeaderBackgroundTasks(cli client.Client, scheme *runtime.Scheme, cfg *rest.Config) *LeaderBackgroundTasks {
	return &LeaderBackgroundTasks{cli: cli, scheme: scheme, cfg: cfg}
}

// NeedLeaderElection returns true so background loops run only on the elected leader.
func (t *LeaderBackgroundTasks) NeedLeaderElection() bool {
	return true
}

// Start launches leader background routines and stops them when ctx is canceled.
func (t *LeaderBackgroundTasks) Start(ctx context.Context) error {
	l := log.FromContext(ctx).WithName("leaderBackgroundTasks")

	// Leader may switch/re-enter; ensure global state is clean to prevent stale stopChan/Map from blocking watcher/sync startup or leaking goroutines.
	watcher.StopAllCRWatchers()
	synchronizer.StopAllSyncCustomResources()

	// Start the namespace-scoped informer manager used by SyncCustomResourceV2.
	var nsInformerManager *synchronizer.NsInformerManager
	if t.cfg != nil {
		var err error
		nsInformerManager, err = synchronizer.StartNsInformerManager(ctx, t.cfg)
		if err != nil {
			l.Error(err, "start NsInformerManager")
		} else {
			nsInformerManager.UseStatusDebouncers()
		}
	} else {
		l.Info("no REST config provided, NsInformerManager will not start")
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		if err := watcher.StartCRWatcher(ctxkeys.WithScheme(ctx, t.scheme), t.cli); err != nil {
			l.Error(err, "StartCRWatcher failed")
		}
	}()
	go func() {
		defer wg.Done()
		resource.InitCacheCleanupTimer(ctx)
	}()
	go func() {
		defer wg.Done()
		resource.InitActionsCleanupTimer(ctx, t.cli)
	}()

	<-ctx.Done()

	// CR watchers and SyncV2 sessions observe this leader's context and clean up
	// their own identities. Do not globally stop them here: a replacement leader
	// may already have registered new watchers/sessions in this process.
	synchronizer.StopNsInformerManagerIfCurrent(nsInformerManager)
	wg.Wait()
	return nil
}
