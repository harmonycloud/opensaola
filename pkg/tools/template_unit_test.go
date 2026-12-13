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

package tools

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/pkg/tools/ctxkeys"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/discovery"
)

type stubQuoter struct {
	metav1.ObjectMeta
	unified        *runtime.RawExtension
	middlewareName string
}

func (s *stubQuoter) GetConfigurations() []v1.Configuration { return nil }
func (s *stubQuoter) GetUnified() *runtime.RawExtension     { return s.unified }
func (s *stubQuoter) GetPreActions() []v1.PreAction         { return nil }
func (s *stubQuoter) GetMiddlewareName() string             { return s.middlewareName }

func TestProcessYAMLGoTemp_NestedAndEdgeCases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "nested double inside single quotes",
			in:   `  key: '"{{ .Globe.Name }}"'`,
			want: `  key: '{{ .Globe.Name }}'`,
		},
		{
			name: "nested single inside double quotes",
			in:   `  key: "'{{ .Globe.Name }}'"`,
			want: `  key: "{{ .Globe.Name }}"`,
		},
		{
			name: "multiline mixed document",
			in:   "replicas: '{{ .Values.replicas }}'\nplain: ok\nport: \"{{ .Values.port }}\"",
			want: "replicas: {{ .Values.replicas }}\nplain: ok\nport: {{ .Values.port }}",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := string(ProcessYAMLGoTemp([]byte(tc.in))); got != tc.want {
				t.Fatalf("ProcessYAMLGoTemp() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStructMergeAndMergeMaps(t *testing.T) {
	t.Parallel()

	t.Run("StructMerge map preserves old keys and overrides set keys", func(t *testing.T) {
		t.Parallel()
		oldMap := map[string]any{"a": "old", "keep": "yes", "exact": int64(9007199254740993)}
		newMap := map[string]any{"a": "new", "added": true}
		if err := StructMerge(&oldMap, &newMap, StructMergeMapType); err != nil {
			t.Fatalf("StructMerge() error = %v", err)
		}
		if newMap["a"] != "new" || newMap["keep"] != "yes" || newMap["added"] != true {
			t.Fatalf("unexpected merged map: %#v", newMap)
		}
	})

	t.Run("StructMerge null handling", func(t *testing.T) {
		t.Parallel()
		var oldPtr *map[string]any
		dst := map[string]any{"x": 1}
		if err := StructMerge(oldPtr, &dst, StructMergeMapType); err != nil {
			t.Fatalf("null old error = %v", err)
		}
		if dst["x"] != 1 {
			t.Fatalf("expected dst unchanged, got %#v", dst)
		}
		src := map[string]any{"y": "from-old"}
		var nilDst map[string]any
		if err := StructMerge(&src, &nilDst, StructMergeMapType); err != nil {
			t.Fatalf("null new error = %v", err)
		}
		if nilDst["y"] != "from-old" {
			t.Fatalf("expected old copied into nilDst, got %#v", nilDst)
		}
	})

	t.Run("StructMerge array merges named items", func(t *testing.T) {
		t.Parallel()
		oldArr := []map[string]any{{"name": "c1", "image": "old", "pull": "Always"}}
		newArr := []map[string]any{{"name": "c1", "image": "new"}, {"name": "c2", "image": "sidecar"}}
		if err := StructMerge(&oldArr, &newArr, StructMergeArrayType); err != nil {
			t.Fatalf("StructMerge(array) error = %v", err)
		}
		if len(newArr) != 2 || newArr[0]["image"] != "new" || newArr[0]["pull"] != "Always" {
			t.Fatalf("unexpected merged array: %#v", newArr)
		}
	})

	t.Run("MergeMapString and JsonToMap", func(t *testing.T) {
		t.Parallel()
		merged := MergeMapString(map[string]string{"a": "1", "b": "2"}, map[string]string{"b": "override", "c": "3"})
		if !reflect.DeepEqual(merged, map[string]string{"a": "1", "b": "override", "c": "3"}) {
			t.Fatalf("unexpected MergeMapString result: %#v", merged)
		}
		m, err := JsonToMap([]byte(`{"k":"v","n":1}`))
		if err != nil || m["k"] != "v" {
			t.Fatalf("JsonToMap valid error=%v map=%#v", err, m)
		}
		if _, err := JsonToMap([]byte("{bad")); err == nil {
			t.Fatal("expected JsonToMap error for invalid JSON")
		}
	})
}

func TestExtractJsonKeyAndCompareJson(t *testing.T) {
	t.Parallel()
	extracted, err := ExtractJsonKey(`{"a":{"b.c":"val"},"items":[{"name":"z","v":1},{"name":"a","v":2}]}`)
	if err != nil {
		t.Fatalf("ExtractJsonKey() error = %v", err)
	}
	if extracted[`a.b\.c`] != "val" {
		t.Fatalf("expected escaped dot key, got %#v", extracted)
	}
	if _, err := ExtractJsonKey("not-json"); err == nil {
		t.Fatal("expected ExtractJsonKey error for invalid JSON")
	}

	same, err := CompareJson(t.Context(), map[string]any{"a": 1, "extra": 2}, map[string]any{"a": 1})
	if err != nil || !same {
		t.Fatalf("CompareJson subset same=%t err=%v", same, err)
	}
	diff, err := CompareJson(t.Context(), map[string]any{"a": 2}, map[string]any{"a": 1})
	if err != nil || diff {
		t.Fatalf("CompareJson diff same=%t err=%v", diff, err)
	}
}

func TestAPIVersionsAndTemplateParse(t *testing.T) {
	t.Parallel()
	var nilAV *APIVersions
	if nilAV.Has("apps/v1") {
		t.Fatal("nil APIVersions must return false")
	}
	av := &APIVersions{
		versions:  map[string]bool{"apps/v1": true, "v1": true},
		resources: map[string]bool{"apps/v1/Deployment": true},
	}
	if !av.Has("apps/v1") || !av.Has("apps/v1/Deployment") || av.Has("batch/v1") {
		t.Fatal("unexpected APIVersions.Has behavior")
	}

	vals := &TemplateValues{Values: map[string]any{"name": "redis"}}
	rendered, err := TemplateParse(t.Context(), `{{ define "sub" }}hi-{{ .Values.name }}{{ end }}{{ required "missing name" .Values.name }}:{{ include "sub" . }}`, vals)
	if err != nil || rendered != "redis:hi-redis" {
		t.Fatalf("TemplateParse() = %q, err=%v", rendered, err)
	}
	if _, err := TemplateParse(t.Context(), `{{ required "need val" .Values.absent }}`, vals); err == nil || !strings.Contains(err.Error(), "need val") {
		t.Fatalf("expected required error, got %v", err)
	}
	if _, err := TemplateParse(t.Context(), `{{ fail "boom" }}`, vals); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected fail error, got %v", err)
	}
	if out, err := ParseTemplate(t.Context(), []byte(`hello {{ "world" }}`)); err != nil || string(out) != "hello world" {
		t.Fatalf("ParseTemplate() = %q, err=%v", string(out), err)
	}
}

func TestGetTemplateValues_OfflineFallback(t *testing.T) {
	ctx := ctxkeys.WithStep(context.Background(), map[string]any{"step1": map[string]any{"output": "ok"}})
	q := &stubQuoter{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "demo-op",
			Namespace:   "app-ns",
			Labels:      map[string]string{v1.LabelPackageName: "redis-pkg"},
			Annotations: map[string]string{"k": "v"},
		},
		unified:        &runtime.RawExtension{Raw: []byte(`{"registry":"local.registry","exact":9007199254740993}`)},
		middlewareName: "demo-mid",
	}

	tv, err := GetTemplateValues(ctx, q)
	if err != nil {
		t.Fatalf("GetTemplateValues() error = %v", err)
	}
	if tv.Globe["Name"] != "demo-op" || tv.Globe["Namespace"] != "app-ns" || tv.Globe["PackageName"] != "redis-pkg" || tv.Globe["MiddlewareName"] != "demo-mid" {
		t.Fatalf("unexpected Globe values: %#v", tv.Globe)
	}
	if tv.Globe["registry"] != "local.registry" || tv.Necessary["exact"] != int64(9007199254740993) {
		t.Fatalf("expected integer precision in Necessary/Globe: %#v / %#v", tv.Globe, tv.Necessary)
	}
	if tv.Step["step1"] == nil || tv.Capabilities.APIVersions == nil {
		t.Fatalf("expected Step and non-nil APIVersions fallback, got %#v", tv)
	}
}

type fakeCapabilitiesDiscovery struct {
	discovery.DiscoveryInterface
	versionCalls atomic.Int32
	groupCalls   atomic.Int32
	failNext     atomic.Bool
	entered      chan struct{}
	enterOnce    sync.Once
	release      chan struct{}
}

func (f *fakeCapabilitiesDiscovery) ServerVersion() (*version.Info, error) {
	f.versionCalls.Add(1)
	if f.entered != nil {
		f.enterOnce.Do(func() { close(f.entered) })
	}
	if f.release != nil {
		<-f.release
	}
	if f.failNext.Load() {
		return nil, errors.New("discovery version unavailable")
	}
	return &version.Info{Major: "1", Minor: "31", GitVersion: "v1.31.0"}, nil
}

func (f *fakeCapabilitiesDiscovery) ServerGroups() (*metav1.APIGroupList, error) {
	f.groupCalls.Add(1)
	if f.failNext.Load() {
		return nil, errors.New("discovery groups unavailable")
	}
	return &metav1.APIGroupList{
		Groups: []metav1.APIGroup{{
			Name:     "apps",
			Versions: []metav1.GroupVersionForDiscovery{{GroupVersion: "apps/v1", Version: "v1"}},
		}},
	}, nil
}

func (f *fakeCapabilitiesDiscovery) ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error) {
	return &metav1.APIResourceList{
		GroupVersion: groupVersion,
		APIResources: []metav1.APIResource{{Name: "deployments", Kind: "Deployment"}},
	}, nil
}

func TestGetTemplateValues_CapabilitiesCacheTTL(t *testing.T) {
	origGetDC := getDiscoveryClient
	origNow := capabilitiesNow
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	capabilitiesNow = func() time.Time { return now }
	ResetCapabilitiesCache()
	t.Cleanup(func() {
		getDiscoveryClient = origGetDC
		capabilitiesNow = origNow
		ResetCapabilitiesCache()
	})

	fakeDC := &fakeCapabilitiesDiscovery{}
	getDiscoveryClient = func() (discovery.DiscoveryInterface, error) {
		return fakeDC, nil
	}

	q := &stubQuoter{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "ns"}}
	for range 10 {
		tv, err := GetTemplateValues(t.Context(), q)
		if err != nil {
			t.Fatalf("GetTemplateValues() error = %v", err)
		}
		if !tv.Capabilities.APIVersions.Has("apps/v1/Deployment") || tv.Capabilities.KubeVersion.GitVersion != "v1.31.0" {
			t.Fatalf("unexpected cached capabilities: %#v", tv.Capabilities)
		}
	}
	if fakeDC.versionCalls.Load() != 1 || fakeDC.groupCalls.Load() != 1 {
		t.Fatalf("expected 1 discovery fetch across 10 calls, got version=%d groups=%d", fakeDC.versionCalls.Load(), fakeDC.groupCalls.Load())
	}

	// Advance past 5m TTL -> refreshes once.
	now = now.Add(capabilitiesCacheTTL + time.Second)
	if _, err := GetTemplateValues(t.Context(), q); err != nil {
		t.Fatalf("GetTemplateValues() refresh error = %v", err)
	}
	if fakeDC.versionCalls.Load() != 2 || fakeDC.groupCalls.Load() != 2 {
		t.Fatalf("expected refresh after 5m TTL, got version=%d groups=%d", fakeDC.versionCalls.Load(), fakeDC.groupCalls.Load())
	}

	// Failure caches for shorter error TTL (30s) then retries.
	fakeDC.failNext.Store(true)
	now = now.Add(capabilitiesCacheTTL + time.Second)
	tvErr, err := GetTemplateValues(t.Context(), q)
	if err != nil || tvErr.Capabilities.APIVersions == nil {
		t.Fatalf("expected error fallback without failing render, got err=%v", err)
	}
	if fakeDC.versionCalls.Load() != 3 {
		t.Fatalf("expected 3rd version call on expiry, got %d", fakeDC.versionCalls.Load())
	}

	now = now.Add(15 * time.Second)
	if _, err := GetTemplateValues(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	if fakeDC.versionCalls.Load() != 3 {
		t.Fatalf("expected error snapshot cached inside 30s error TTL, got %d calls", fakeDC.versionCalls.Load())
	}

	fakeDC.failNext.Store(false)
	now = now.Add(20 * time.Second) // total 35s > 30s error TTL
	tvRecovered, err := GetTemplateValues(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	if fakeDC.versionCalls.Load() != 4 || !tvRecovered.Capabilities.APIVersions.Has("apps/v1/Deployment") {
		t.Fatalf("expected recovery after 30s error TTL, calls=%d, hasDeployment=%t",
			fakeDC.versionCalls.Load(), tvRecovered.Capabilities.APIVersions.Has("apps/v1/Deployment"))
	}
}

func TestGetTemplateValues_CapabilitiesSingleFlightAndContextCancel(t *testing.T) {
	origGetDC := getDiscoveryClient
	origNow := capabilitiesNow
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	capabilitiesNow = func() time.Time { return now }
	ResetCapabilitiesCache()
	t.Cleanup(func() {
		getDiscoveryClient = origGetDC
		capabilitiesNow = origNow
		ResetCapabilitiesCache()
	})

	fakeDC := &fakeCapabilitiesDiscovery{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	getDiscoveryClient = func() (discovery.DiscoveryInterface, error) {
		return fakeDC, nil
	}

	q := &stubQuoter{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "ns"}}

	const waiters = 8
	var wg sync.WaitGroup
	errs := make(chan error, waiters)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := GetTemplateValues(t.Context(), q)
		errs <- err
	}()

	<-fakeDC.entered

	// A caller with a canceled context exits immediately without blocking on the in-flight refresh.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	startCancel := time.Now()
	tvCanceled, err := GetTemplateValues(canceledCtx, q)
	if err != nil || tvCanceled.Capabilities.APIVersions == nil {
		t.Fatalf("canceled GetTemplateValues() err=%v, tv=%#v", err, tvCanceled)
	}
	if time.Since(startCancel) > time.Second {
		t.Fatalf("canceled GetTemplateValues() blocked too long: %s", time.Since(startCancel))
	}

	for range waiters - 1 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tv, err := GetTemplateValues(t.Context(), q)
			if err != nil {
				errs <- err
				return
			}
			if !tv.Capabilities.APIVersions.Has("apps/v1/Deployment") {
				errs <- errors.New("missing cached Deployment capability")
				return
			}
			errs <- nil
		}()
	}

	// Yield briefly so concurrent waiters enter the wait path, then release the single flight.
	time.Sleep(30 * time.Millisecond)
	close(fakeDC.release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent GetTemplateValues() failed: %v", err)
		}
	}
	if fakeDC.versionCalls.Load() != 1 || fakeDC.groupCalls.Load() != 1 {
		t.Fatalf("expected 1 coalesced discovery fetch, got version=%d groups=%d",
			fakeDC.versionCalls.Load(), fakeDC.groupCalls.Load())
	}
}

func TestTemplateValuesIsolateNestedInputs(t *testing.T) {
	q := &stubQuoter{unified: &runtime.RawExtension{Raw: []byte(`{"items":[{"id":9007199254740993}]}`)}}
	values, err := GetTemplateValues(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	got, err := TemplateParse(t.Context(), `{{ $_ := set (index .Globe.items 0) "id" 0 }}{{ (index .Necessary.items 0).id }}`, values)
	if err != nil || got != "9007199254740993" {
		t.Fatalf("Necessary after editing Globe: got %q, err %v", got, err)
	}
}
