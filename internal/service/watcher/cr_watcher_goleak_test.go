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

package watcher

import (
	"testing"

	"github.com/harmonycloud/opensaola/internal/testutil"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestStopAllCRWatchers_NoGoroutineLeak(t *testing.T) {
	before := testutil.CaptureGoroutines()
	t.Cleanup(StopAllCRWatchers)

	gvk := schema.GroupVersionKind{Group: "test.cn", Version: "v1", Kind: "Widget"}
	cw := NewCRWatcher(gvk, "leak-ns")
	CustomResourceWatcherMap.Store(gvk.String()+"/leak-ns", cw)
	if !cw.addMember("mid-1") {
		t.Fatal("expected addMember to succeed")
	}

	StopAllCRWatchers()
	select {
	case <-cw.StopChan:
	default:
		t.Fatal("expected StopAllCRWatchers to close StopChan")
	}
	if _, ok := CustomResourceWatcherMap.Load(gvk.String() + "/leak-ns"); ok {
		t.Fatal("expected StopAllCRWatchers to remove entry from map")
	}

	testutil.VerifyNoGoroutineLeaks(t, before)
}
