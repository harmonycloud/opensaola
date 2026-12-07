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

package k8s

import (
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
)

type fakeServerResourcesClient struct {
	discovery.ServerResourcesInterface
	lists map[string]*metav1.APIResourceList
}

func (f *fakeServerResourcesClient) ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error) {
	list, ok := f.lists[groupVersion]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: groupVersion}, groupVersion)
	}
	return list, nil
}

func TestGetGroupVersionResource_SkipsSubresources(t *testing.T) {
	t.Parallel()

	fakeClient := &fakeServerResourcesClient{
		lists: map[string]*metav1.APIResourceList{
			"apps/v1": {
				GroupVersion: "apps/v1",
				APIResources: []metav1.APIResource{
					{Name: "deployments/scale", Kind: "Scale"},
					{Name: "deployments/status", Kind: "Deployment"},
					{Name: "deployments", Kind: "Deployment"},
				},
			},
			"redis.cn/v1": {
				GroupVersion: "redis.cn/v1",
				APIResources: []metav1.APIResource{
					{Name: "redisfailovers/status", Kind: "RedisFailover"},
				},
			},
		},
	}

	gvr, err := GetGroupVersionResource(fakeClient, schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"})
	if err != nil {
		t.Fatalf("GetGroupVersionResource() error = %v", err)
	}
	want := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	if gvr != want {
		t.Fatalf("GetGroupVersionResource() = %v, want %v (must skip subresources like deployments/status)", gvr, want)
	}

	if _, err := GetGroupVersionResource(fakeClient, schema.GroupVersionKind{Group: "redis.cn", Version: "v1", Kind: "RedisFailover"}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected NotFound when only subresource exists, got %v", err)
	}

	if _, err := GetGroupVersionResource(fakeClient, schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Missing"}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected NotFound for unknown kind, got %v", err)
	}
}
