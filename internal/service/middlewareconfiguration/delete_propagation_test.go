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

package middlewareconfiguration

import (
	"context"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func jobPropagationTestResource(name, policy string, uid types.UID) v1.RenderedConfigurationResource {
	return v1.RenderedConfigurationResource{
		ConfigurationName: "setup-job",
		ConfigurationUID:  types.UID("configuration-uid"),
		OwnerUID:          types.UID("owner-uid"),
		ResourceUID:       uid,
		Group:             "batch",
		Version:           "v1",
		Kind:              "Job",
		Namespaced:        true,
		Namespace:         "middleware",
		Name:              name,
		DisablePolicy:     policy,
	}
}

func jobPropagationTestClient(t *testing.T, objects []client.Object, observed *[]client.DeleteOptions) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{v1.AddToScheme, corev1.AddToScheme, batchv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatalf("add scheme: %v", err)
		}
	}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	return interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, next client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			applied := (&client.DeleteOptions{}).ApplyOptions(opts)
			*observed = append(*observed, *applied)
			return next.Delete(ctx, obj, opts...)
		},
	})
}

func assertBackgroundPropagationDelete(t *testing.T, opts client.DeleteOptions, wantUID types.UID, wantRV string) {
	t.Helper()
	if opts.PropagationPolicy == nil || *opts.PropagationPolicy != metav1.DeletePropagationBackground {
		t.Fatalf("expected DeletePropagationBackground, got %v", opts.PropagationPolicy)
	}
	if opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != wantUID ||
		opts.Preconditions.ResourceVersion == nil || *opts.Preconditions.ResourceVersion != wantRV {
		t.Fatalf("expected UID=%q and ResourceVersion=%q preconditions, got %#v", wantUID, wantRV, opts.Preconditions)
	}
}

func TestRetireConfigurationResourceUsesBackgroundPropagationForJob(t *testing.T) {
	t.Parallel()
	owner := inventoryTestOwner()
	deleteRecord := jobPropagationTestResource("setup-delete", v1.ConfigurationDisablePolicyDelete, types.UID("job-delete-uid"))
	orphanRecord := jobPropagationTestResource("setup-orphan", v1.ConfigurationDeletePolicyOrphan, types.UID("job-orphan-uid"))

	deleteJob := inventoryLiveObject(owner, deleteRecord, deleteRecord.ResourceUID, true)
	deleteJob.SetResourceVersion("42")
	orphanJob := inventoryLiveObject(owner, orphanRecord, orphanRecord.ResourceUID, true)
	orphanJob.SetResourceVersion("43")

	var observed []client.DeleteOptions
	cli := jobPropagationTestClient(t, []client.Object{deleteJob, orphanJob}, &observed)

	res, err := retireConfigurationResource(context.Background(), cli, owner, deleteJob, &v1.MiddlewareConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: deleteRecord.ConfigurationName},
	})
	if err != nil {
		t.Fatalf("retire delete job: %v", err)
	}
	if res != deleteByNameDeleted {
		t.Fatalf("expected result %q, got %q", deleteByNameDeleted, res)
	}
	if len(observed) != 1 {
		t.Fatalf("expected 1 delete call, got %d", len(observed))
	}
	assertBackgroundPropagationDelete(t, observed[0], deleteJob.GetUID(), deleteJob.GetResourceVersion())

	res, err = retireConfigurationResource(context.Background(), cli, owner, orphanJob, &v1.MiddlewareConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:        orphanRecord.ConfigurationName,
			Annotations: map[string]string{v1.AnnotationConfigurationDeletePolicy: v1.ConfigurationDeletePolicyOrphan},
		},
	})
	if err != nil {
		t.Fatalf("retire orphan job: %v", err)
	}
	if res != deleteByNameSkipped {
		t.Fatalf("expected result %q for orphan policy, got %q", deleteByNameSkipped, res)
	}
	if len(observed) != 1 {
		t.Fatalf("orphan policy must not call Delete, got %d calls", len(observed))
	}
}

func TestDeleteDisabledRenderedResourceUsesBackgroundPropagationForJob(t *testing.T) {
	t.Parallel()
	owner := inventoryTestOwner()
	record := jobPropagationTestResource("setup-disabled", v1.ConfigurationDisablePolicyDelete, types.UID("job-disabled-uid"))
	liveJob := inventoryLiveObject(owner, record, record.ResourceUID, true)
	liveJob.SetResourceVersion("7")

	var observed []client.DeleteOptions
	cli := jobPropagationTestClient(t, []client.Object{liveJob}, &observed)

	if err := DeleteDisabledRenderedConfigurationResources(context.Background(), cli, owner, []v1.RenderedConfigurationResource{record}, nil); err != nil {
		t.Fatalf("delete disabled job: %v", err)
	}
	if len(observed) != 1 {
		t.Fatalf("expected 1 delete call, got %d", len(observed))
	}
	assertBackgroundPropagationDelete(t, observed[0], liveJob.GetUID(), liveJob.GetResourceVersion())
	if err := getInventoryObject(context.Background(), cli, record); !apierrors.IsNotFound(err) {
		t.Fatalf("expected disabled Job to be deleted, got %v", err)
	}
}
