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

package apply

import (
	"bytes"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func storedOverrideFixture(t *testing.T) (client.Client, *v1.Middleware, *corev1.Secret) {
	t.Helper()
	mid := intentUnitOwner()
	mid.Spec.ReconcileOverrides = &v1.ReconcileOverrides{
		GVK: v1.GVK{Group: "example.test", Version: "v1", Kind: "Cluster"}, Name: mid.Name, Namespace: mid.Namespace,
		BaseSpec:  runtime.RawExtension{Raw: []byte(`{"offset":9007199254740992,"defaulted":"old"}`)},
		SpecPatch: runtime.RawExtension{Raw: []byte(`{"offset":9007199254740993,"defaulted":null}`)},
	}
	cli := fake.NewClientBuilder().WithScheme(intentUnitClient(t).Scheme()).WithStatusSubresource(mid).WithObjects(mid).Build()
	ctx := t.Context()
	if err := cli.Get(ctx, client.ObjectKeyFromObject(mid), mid); err != nil {
		t.Fatal(err)
	}
	if err := SyncMiddlewareReconcileOverrides(ctx, cli, mid); err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{}
	if err := cli.Get(ctx, client.ObjectKey{Namespace: mid.Namespace, Name: mid.Status.ReconcileOverridesSecret}, secret); err != nil {
		t.Fatal(err)
	}
	return cli, mid, secret
}

func TestMiddlewareOverridesKeepNullsAndLargeIntegers(t *testing.T) {
	cli, mid, _ := storedOverrideFixture(t)
	ctx := t.Context()
	// A render-only caller must see the authoritative value even before repair.
	mid.Spec.ReconcileOverrides = nil
	if err := cli.Update(ctx, mid); err != nil {
		t.Fatal(err)
	}
	value, err := MiddlewareReconcileOverrides(ctx, cli, mid)
	if err != nil || value == nil || string(value.SpecPatch.Raw) != `{"defaulted":null,"offset":9007199254740993}` {
		t.Fatalf("lost a deletion or integer during migration: %#v, %v", value, err)
	}
	if err := SyncMiddlewareReconcileOverrides(ctx, cli, mid); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(value.SpecPatch.Raw, mid.Spec.ReconcileOverrides.SpecPatch.Raw) {
		t.Fatal("mirror lost the adopted patch")
	}
	rv := mid.ResourceVersion
	if err := SyncMiddlewareReconcileOverrides(ctx, cli, mid); err != nil || mid.ResourceVersion != rv {
		t.Fatalf("steady mirror was rewritten: %v", err)
	}
}

func TestMiddlewareOverridesRejectUnverifiedActiveRecord(t *testing.T) {
	for _, failure := range []string{"missing", "foreign owner", "damaged data"} {
		t.Run(failure, func(t *testing.T) {
			cli, mid, s := storedOverrideFixture(t)
			ctx := t.Context()
			switch failure {
			case "missing":
				if err := cli.Delete(ctx, s); err != nil {
					t.Fatal(err)
				}
			case "foreign owner":
				s.OwnerReferences[0].UID = "other-uid"
				if err := cli.Update(ctx, s); err != nil {
					t.Fatal(err)
				}
			case "damaged data":
				// Recreate an invalid record under the original name.
				if err := cli.Delete(ctx, s); err != nil {
					t.Fatal(err)
				}
				s.ResourceVersion, s.UID = "", ""
				s.Data[overrideDataKey] = []byte("not compressed")
				if err := cli.Create(ctx, s); err != nil {
					t.Fatal(err)
				}
			}
			rv := mid.ResourceVersion
			if err := SyncMiddlewareReconcileOverrides(ctx, cli, mid); err == nil {
				t.Fatal("silently used the mirror")
			}
			if _, err := MiddlewareReconcileOverrides(ctx, cli, mid); err == nil {
				t.Fatal("render accepted an invalid record")
			}
			fresh := &v1.Middleware{}
			if err := cli.Get(ctx, client.ObjectKeyFromObject(mid), fresh); err != nil {
				t.Fatal(err)
			}
			if fresh.ResourceVersion != rv || fresh.Status.ReconcileOverridesSecret != s.Name {
				t.Fatal("invalid record was replaced or detached")
			}
		})
	}
}

func TestMiddlewareOverrideCollectionFencesStalePublisher(t *testing.T) {
	cli, mid, active := storedOverrideFixture(t)
	ctx := t.Context()
	collector := NewResourceIntentCollector(cli, cli)
	// The fake API does not assign UIDs on Secret creation.
	stamp := func(s *corev1.Secret) {
		t.Helper()
		s.UID = "test-secret-uid"
		s.CreationTimestamp = metav1.Now()
		if err := cli.Update(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	stamp(active)
	if deleted, err := collector.collectMiddlewareOverrides(ctx, active); err != nil || deleted {
		t.Fatalf("active record collected: %v", err)
	}
	stale := mid.DeepCopy()
	mid.Annotations = map[string]string{"client": "updated"}
	if err := cli.Update(ctx, mid); err != nil {
		t.Fatal(err)
	}
	next := stale.Spec.ReconcileOverrides.DeepCopy()
	next.SpecPatch.Raw = []byte(`{"offset":7}`)
	if err := publishMiddlewareOverrides(ctx, cli, stale, next); !apierrors.IsConflict(err) {
		t.Fatalf("stale publisher was not fenced: %v", err)
	}
	raw, err := canonicalOverride(next)
	if err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: mid.Namespace, Name: overrideRecordName(mid.UID, stale.ResourceVersion, raw)}
	discarded := &corev1.Secret{}
	if err := cli.Get(ctx, key, discarded); err != nil {
		t.Fatal(err)
	}
	stamp(discarded)
	if deleted, err := collector.collectMiddlewareOverrides(ctx, discarded); err != nil || !deleted {
		t.Fatalf("superseded preparation retained: %v", err)
	}
	if err := cli.Get(ctx, key, discarded); !apierrors.IsNotFound(err) {
		t.Fatal("abandoned record survived collection")
	}
	if err := SyncMiddlewareReconcileOverrides(ctx, cli, mid); err != nil || mid.Status.ReconcileOverridesSecret != active.Name {
		t.Fatalf("active record no longer usable: %v", err)
	}
}
