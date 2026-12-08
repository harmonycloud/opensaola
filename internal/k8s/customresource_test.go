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

package k8s

import (
	"context"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestFieldOwnerConstant verifies the FieldOwner constant is set.
func TestFieldOwnerConstant(t *testing.T) {
	if v1.FieldOwner == "" {
		t.Error("FieldOwner constant should not be empty")
	}
}

func TestDeleteCustomResourceUsesBackgroundPropagation(t *testing.T) {
	t.Parallel()
	cr := &unstructured.Unstructured{}
	cr.SetGroupVersionKind(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "StatefulSet"})
	cr.SetNamespace("middleware")
	cr.SetName("demo")

	scheme := runtime.NewScheme()
	var observed []client.DeleteOptions
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).Build()
	cli := interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			observed = append(observed, *(&client.DeleteOptions{}).ApplyOptions(opts))
			return next.Delete(ctx, obj, opts...)
		},
	})

	if err := DeleteCustomResource(context.Background(), cli, cr); err != nil {
		t.Fatalf("DeleteCustomResource() error = %v", err)
	}
	if len(observed) != 1 {
		t.Fatalf("expected 1 Delete call, got %d", len(observed))
	}
	if observed[0].PropagationPolicy == nil || *observed[0].PropagationPolicy != metav1.DeletePropagationBackground {
		t.Fatalf("expected DeletePropagationBackground, got %v", observed[0].PropagationPolicy)
	}
}
