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

package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/k8s"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Exercise the four controllers through the same cache conflict and failed write.
func TestDefinitionReconcile(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		kind, description, errorName string
		object                       client.Object
		controller                   func(client.Client, record.EventRecorder) reconcile.Reconciler
	}{
		{
			kind: "MiddlewareBaseline", description: "middleware baseline", errorName: "middlewareBaseline",
			object: &v1.MiddlewareBaseline{},
			controller: func(c client.Client, r record.EventRecorder) reconcile.Reconciler {
				return &MiddlewareBaselineReconciler{Client: c, Recorder: r}
			},
		},
		{
			kind: "MiddlewareOperatorBaseline", description: "middleware operator baseline", errorName: "middlewareOperatorBaseline",
			object: &v1.MiddlewareOperatorBaseline{
				Spec: v1.MiddlewareOperatorBaselineSpec{
					GVKs: []v1.GVK{{Name: "app", Group: "apps", Version: "v1", Kind: "Deployment"}},
				},
			},
			controller: func(c client.Client, r record.EventRecorder) reconcile.Reconciler {
				return &MiddlewareOperatorBaselineReconciler{Client: c, Recorder: r}
			},
		},
		{
			kind: "MiddlewareActionBaseline", description: "middleware action baseline", errorName: "MiddlewareActionBaseline",
			object: &v1.MiddlewareActionBaseline{
				Spec: v1.MiddlewareActionBaselineSpec{Steps: []v1.Step{{Name: "backup"}}},
			},
			controller: func(c client.Client, r record.EventRecorder) reconcile.Reconciler {
				return &MiddlewareActionBaselineReconciler{Client: c, Recorder: r}
			},
		},
		{
			kind: "MiddlewareConfiguration", description: "middleware configuration", errorName: "MiddlewareConfiguration",
			object: &v1.MiddlewareConfiguration{},
			controller: func(c client.Client, r record.EventRecorder) reconcile.Reconciler {
				return &MiddlewareConfigurationReconciler{Client: c, Recorder: r}
			},
		},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			obj := tc.object
			obj.SetName("definition")
			obj.SetGeneration(7)
			obj.SetResourceVersion("10")
			cached := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).Build()
			obj.SetResourceVersion("11")
			fresh := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).WithStatusSubresource(obj).Build()
			k8s.SetStatusAPIReader(fresh)
			t.Cleanup(func() { k8s.SetStatusAPIReader(nil) })
			writes := 0
			denied := errors.New("write denied")
			cli := interceptor.NewClient(cached, interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, _ client.Client, sub string, current client.Object, opts ...client.SubResourceUpdateOption) error {
					writes++
					if sub != "status" || current.GetName() != obj.GetName() {
						t.Fatalf("unexpected write to %s/%s", current.GetName(), sub)
					}
					switch writes {
					case 1:
						if current.GetResourceVersion() != "10" {
							t.Fatal("first attempt bypassed the cache")
						}
						return apierrors.NewConflict(schema.GroupResource{Resource: tc.kind}, obj.GetName(), denied)
					case 2:
						if current.GetResourceVersion() != "11" {
							t.Fatal("retry used stale resource version")
						}
						return fresh.Status().Update(ctx, current, opts...)
					default:
						return denied
					}
				},
			})
			recorder := record.NewFakeRecorder(4)
			r := tc.controller(cli, recorder)
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
			if result, err := r.Reconcile(t.Context(), req); err != nil || !result.IsZero() || writes != 2 {
				t.Fatalf("conflict retry: result=%v err=%v writes=%d", result, err, writes)
			}
			if err := fresh.Get(t.Context(), req.NamespacedName, obj); err != nil {
				t.Fatal(err)
			}
			fields, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
			if err != nil {
				t.Fatal(err)
			}
			status, ok := fields["status"].(map[string]any)
			if !ok || status["observedGeneration"] != int64(7) || status["state"] != string(v1.StateAvailable) {
				t.Fatalf("persisted status: %#v", status)
			}
			if result, err := tc.controller(fresh, recorder).Reconcile(t.Context(), req); err != nil || !result.IsZero() {
				t.Fatalf("repeat: %v %v", result, err)
			}
			rv := obj.GetResourceVersion()
			if err := fresh.Get(t.Context(), req.NamespacedName, obj); err != nil || rv != obj.GetResourceVersion() {
				t.Fatalf("repeat changed resource version: %v", err)
			}

			// Without a direct reader the stale cache is used again. A failed
			// status write must be returned and recorded exactly once.
			k8s.SetStatusAPIReader(nil)
			_, err = r.Reconcile(t.Context(), req)
			want := fmt.Sprintf("failed to update %s status: update %s status error: write denied", tc.errorName, tc.description)
			if !errors.Is(err, denied) || err.Error() != want {
				t.Fatalf("got %v, want %s", err, want)
			}
			// A failed initial read must not emit a validation event.
			readErr := errors.New("read denied")
			failing := interceptor.NewClient(cached, interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return readErr
				},
			})
			if _, err := tc.controller(failing, recorder).Reconcile(t.Context(), req); err != readErr {
				t.Fatalf("read error: %v", err)
			}
			req.Name = "missing"
			if result, err := r.Reconcile(t.Context(), req); err != nil || !result.IsZero() {
				t.Fatalf("missing: %v %v", result, err)
			}
			if len(recorder.Events) != 1 || <-recorder.Events != "Warning ValidationFailed "+want {
				t.Fatal("unexpected validation events")
			}
		})
	}
}
