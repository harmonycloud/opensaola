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

package middleware

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/middlewarebaseline"
	"github.com/harmonycloud/opensaola/internal/service/middlewareoperatorbaseline"
	"github.com/harmonycloud/opensaola/internal/service/synchronizer"
	"github.com/harmonycloud/opensaola/internal/service/watcher"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRebuildMissingPrimaryCustomResource_SelfHealsWatcherAndSyncOnHealthyCR(t *testing.T) {
	origEnsureWatcher := ensurePrimaryCRWatcherFunc
	watcher.StopAllCRWatchers()
	synchronizer.StopAllSyncCustomResources()
	middlewarebaseline.BaselineCache.Clear()
	middlewareoperatorbaseline.OperatorBaselineCache.Clear()

	mgrCtx, mgrCancel := context.WithCancel(t.Context())
	mgr, err := synchronizer.StartNsInformerManager(mgrCtx, &rest.Config{Host: "https://127.0.0.1:6443"})
	if err != nil {
		t.Fatalf("StartNsInformerManager() error = %v", err)
	}
	t.Cleanup(func() {
		ensurePrimaryCRWatcherFunc = origEnsureWatcher
		mgrCancel()
		synchronizer.StopNsInformerManagerIfCurrent(mgr)
		synchronizer.StopAllSyncCustomResources()
		watcher.StopAllCRWatchers()
		middlewarebaseline.BaselineCache.Clear()
		middlewareoperatorbaseline.OperatorBaselineCache.Clear()
	})

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	gvk := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	mb := &v1.MiddlewareBaseline{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "heal-mb",
			Labels: map[string]string{v1.LabelPackageName: "pkg-heal"},
		},
		Spec: v1.MiddlewareBaselineSpec{
			OperatorBaseline: v1.OperatorBaseline{Name: "heal-mob", GvkName: "v1"},
		},
	}
	mid := &v1.Middleware{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "heal-mid",
			Namespace:  "ns-heal",
			UID:        "mid-uid-1",
			Generation: 2,
			Labels:     map[string]string{v1.LabelPackageName: "pkg-heal"},
		},
		Spec: v1.MiddlewareSpec{
			Baseline:         "heal-mb",
			OperatorBaseline: v1.OperatorBaseline{Name: "heal-mob", GvkName: "v1"},
		},
	}
	mob := &v1.MiddlewareOperatorBaseline{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "heal-mob",
			Labels: map[string]string{v1.LabelPackageName: "pkg-heal"},
		},
		Spec: v1.MiddlewareOperatorBaselineSpec{
			GVKs: []v1.GVK{{Name: "v1", Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind}},
		},
	}
	controller := true
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "heal-mid",
			Namespace: "ns-heal",
			UID:       "dep-uid-1",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1.GroupVersion.String(),
				Kind:       "Middleware",
				Name:       mid.Name,
				UID:        mid.UID,
				Controller: &controller,
			}},
		},
	}

	var watcherCalled atomic.Bool
	var seenGVK schema.GroupVersionKind
	var seenCRName, seenMidName, seenMidNS string
	ensurePrimaryCRWatcherFunc = func(_ context.Context, _ client.Client, observed *unstructured.Unstructured, mwName, mwNS string) (*watcher.CustomResourceWatcher, bool, error) {
		watcherCalled.Store(true)
		seenGVK = observed.GroupVersionKind()
		seenCRName = observed.GetName()
		seenMidName = mwName
		seenMidNS = mwNS
		return nil, true, nil
	}

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mb, mob, mid, dep).WithStatusSubresource(mid).Build()
	recovered, err := RebuildMissingPrimaryCustomResource(mgrCtx, cli, mid)
	if err != nil {
		t.Fatalf("RebuildMissingPrimaryCustomResource() error = %v", err)
	}
	if recovered {
		t.Fatal("expected recovered=false when primary CR already exists")
	}

	if !watcherCalled.Load() || seenGVK != gvk || seenCRName != dep.Name || seenMidName != mid.Name || seenMidNS != mid.Namespace {
		t.Fatalf("watcher ensure = called:%v gvk:%v cr:%q mid:%s/%s, want (%v, %q, %s/%s)",
			watcherCalled.Load(), seenGVK, seenCRName, seenMidNS, seenMidName, gvk, dep.Name, mid.Namespace, mid.Name)
	}

	deadline := time.Now().Add(2 * time.Second)
	for !synchronizer.IsSyncCustomResourceActive(mid.Namespace, mid.Name, gvk, dep.Name) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !synchronizer.IsSyncCustomResourceActive(mid.Namespace, mid.Name, gvk, dep.Name) {
		t.Fatal("expected SyncCustomResourceV2 session to be self-healed on healthy CR")
	}
}
