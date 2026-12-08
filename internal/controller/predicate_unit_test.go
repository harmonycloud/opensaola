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
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestMiddlewareUpdatePredicate(t *testing.T) {
	t.Parallel()
	pred := middlewareUpdatePredicate()
	now := metav1.Now()

	cases := []struct {
		name   string
		oldObj *v1.Middleware
		newObj *v1.Middleware
		want   bool
	}{
		{
			name:   "status only update is skipped",
			oldObj: &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "ns"}, Status: v1.MiddlewareStatus{State: v1.StateUpdating}},
			newObj: &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "ns"}, Status: v1.MiddlewareStatus{State: v1.StateAvailable}},
			want:   false,
		},
		{
			name:   "spec change with unchanged status passes",
			oldObj: &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "ns", Generation: 1}},
			newObj: &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "ns", Generation: 2}, Spec: v1.MiddlewareSpec{Baseline: "redis"}},
			want:   true,
		},
		{
			name:   "annotation change with unchanged status passes",
			oldObj: &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "ns"}},
			newObj: &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "ns", Annotations: map[string]string{v1.LabelUpdate: "2.0.0"}}},
			want:   true,
		},
		{
			name:   "coalesced status and spec or deletion change passes",
			oldObj: &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "ns", Generation: 1}, Status: v1.MiddlewareStatus{State: v1.StateUpdating}},
			newObj: &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "ns", Generation: 2, DeletionTimestamp: &now}, Status: v1.MiddlewareStatus{State: v1.StateAvailable}},
			want:   true,
		},
		{
			name:   "coalesced status and annotation change passes",
			oldObj: &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "ns"}, Status: v1.MiddlewareStatus{State: v1.StateUpdating}},
			newObj: &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "ns", Annotations: map[string]string{v1.LabelUpdate: "2.0.0"}}, Status: v1.MiddlewareStatus{State: v1.StateAvailable}},
			want:   true,
		},
		{
			name:   "spec change without generation bump passes",
			oldObj: &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "ns"}, Spec: v1.MiddlewareSpec{Baseline: "redis-a"}, Status: v1.MiddlewareStatus{State: v1.StateUpdating}},
			newObj: &v1.Middleware{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "ns"}, Spec: v1.MiddlewareSpec{Baseline: "redis-b"}, Status: v1.MiddlewareStatus{State: v1.StateAvailable}},
			want:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := pred.Update(event.UpdateEvent{ObjectOld: tc.oldObj, ObjectNew: tc.newObj})
			if got != tc.want {
				t.Fatalf("Update() = %t, want %t", got, tc.want)
			}
		})
	}

	if !pred.Update(event.UpdateEvent{ObjectOld: &corev1.ConfigMap{}, ObjectNew: &corev1.ConfigMap{}}) {
		t.Fatal("expected non-Middleware object update to pass")
	}
}

func TestMiddlewareOperatorUpdatePredicate(t *testing.T) {
	t.Parallel()
	pred := middlewareOperatorUpdatePredicate()

	cases := []struct {
		name   string
		oldObj *v1.MiddlewareOperator
		newObj *v1.MiddlewareOperator
		want   bool
	}{
		{
			name:   "status only update is skipped",
			oldObj: &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "mo", Namespace: "ns"}, Status: v1.MiddlewareOperatorStatus{State: v1.StateUpdating}},
			newObj: &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "mo", Namespace: "ns"}, Status: v1.MiddlewareOperatorStatus{State: v1.StateAvailable}},
			want:   false,
		},
		{
			name:   "update annotation passes",
			oldObj: &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "mo", Namespace: "ns"}},
			newObj: &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "mo", Namespace: "ns", Annotations: map[string]string{v1.LabelUpdate: "2.0.0"}}},
			want:   true,
		},
		{
			name:   "spec change with unchanged status passes",
			oldObj: &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "mo", Namespace: "ns", Generation: 1}},
			newObj: &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "mo", Namespace: "ns", Generation: 2}},
			want:   true,
		},
		{
			name:   "coalesced status and update annotation passes",
			oldObj: &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "mo", Namespace: "ns"}, Status: v1.MiddlewareOperatorStatus{State: v1.StateUpdating}},
			newObj: &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "mo", Namespace: "ns", Annotations: map[string]string{v1.LabelUpdate: "2.0.0"}}, Status: v1.MiddlewareOperatorStatus{State: v1.StateAvailable}},
			want:   true,
		},
		{
			name:   "coalesced status and spec change passes",
			oldObj: &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "mo", Namespace: "ns", Generation: 1}, Status: v1.MiddlewareOperatorStatus{State: v1.StateUpdating}},
			newObj: &v1.MiddlewareOperator{ObjectMeta: metav1.ObjectMeta{Name: "mo", Namespace: "ns", Generation: 2}, Status: v1.MiddlewareOperatorStatus{State: v1.StateAvailable}},
			want:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := pred.Update(event.UpdateEvent{ObjectOld: tc.oldObj, ObjectNew: tc.newObj})
			if got != tc.want {
				t.Fatalf("Update() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestMiddlewarePackageSecretPredicate(t *testing.T) {
	t.Parallel()
	r := &MiddlewarePackageReconciler{}
	pred := r.secretPredicate()
	now := metav1.Now()

	openSaolaSecret := func() *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "pkg-redis",
				Namespace:       "opensaola-system",
				ResourceVersion: "1",
				Labels:          map[string]string{v1.LabelProject: consts.ProjectOpenSaola},
			},
		}
	}

	otherSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Labels: map[string]string{"app": "other"}}}
	if pred.Create(event.CreateEvent{Object: otherSecret}) {
		t.Fatal("expected unrelated secret create to be ignored")
	}
	if pred.Delete(event.DeleteEvent{Object: otherSecret}) {
		t.Fatal("expected unrelated secret delete to be ignored")
	}
	if !pred.Create(event.CreateEvent{Object: openSaolaSecret()}) {
		t.Fatal("expected OpenSaola secret create to pass")
	}
	if !pred.Delete(event.DeleteEvent{Object: openSaolaSecret()}) {
		t.Fatal("expected OpenSaola secret delete to pass")
	}

	t.Run("metadata only resourceVersion bump is skipped", func(t *testing.T) {
		t.Parallel()
		oldS := openSaolaSecret()
		newS := openSaolaSecret()
		newS.ResourceVersion = "2"
		if pred.Update(event.UpdateEvent{ObjectOld: oldS, ObjectNew: newS}) {
			t.Fatal("expected metadata-only update to be skipped")
		}
	})

	t.Run("deletion timestamp addition passes", func(t *testing.T) {
		t.Parallel()
		oldS := openSaolaSecret()
		newS := openSaolaSecret()
		newS.DeletionTimestamp = &now
		if !pred.Update(event.UpdateEvent{ObjectOld: oldS, ObjectNew: newS}) {
			t.Fatal("expected DeletionTimestamp transition to pass")
		}
	})

	t.Run("install and uninstall annotations pass", func(t *testing.T) {
		t.Parallel()
		oldS := openSaolaSecret()
		newInstall := openSaolaSecret()
		newInstall.Annotations = map[string]string{v1.LabelInstall: "true"}
		if !pred.Update(event.UpdateEvent{ObjectOld: oldS, ObjectNew: newInstall}) {
			t.Fatal("expected install annotation change to pass")
		}
		newUninstall := openSaolaSecret()
		newUninstall.Annotations = map[string]string{v1.LabelUnInstall: "true"}
		if !pred.Update(event.UpdateEvent{ObjectOld: oldS, ObjectNew: newUninstall}) {
			t.Fatal("expected uninstall annotation change to pass")
		}
	})

	t.Run("stripped Secret Data change detected via recorded digest", func(t *testing.T) {
		t.Parallel()
		uid := types.UID("uid-predicate-stripped-secret")
		oldS := openSaolaSecret()
		oldS.UID = uid
		oldS.ResourceVersion = "1"
		oldS.Data = map[string][]byte{"package": []byte("v1")}
		packages.RecordSecretDataDigest(oldS)
		oldS.Data = nil
		t.Cleanup(func() { packages.ForgetSecretDataDigest(oldS) })

		sameDataNewS := openSaolaSecret()
		sameDataNewS.UID = uid
		sameDataNewS.ResourceVersion = "2"
		sameDataNewS.Data = map[string][]byte{"package": []byte("v1")}
		packages.RecordSecretDataDigest(sameDataNewS)
		sameDataNewS.Data = nil
		if pred.Update(event.UpdateEvent{ObjectOld: oldS, ObjectNew: sameDataNewS}) {
			t.Fatal("expected metadata-only RV bump with identical Data digest to be skipped")
		}

		changedDataNewS := openSaolaSecret()
		changedDataNewS.UID = uid
		changedDataNewS.ResourceVersion = "3"
		changedDataNewS.Data = map[string][]byte{"package": []byte("v2")}
		packages.RecordSecretDataDigest(changedDataNewS)
		changedDataNewS.Data = nil
		if !pred.Update(event.UpdateEvent{ObjectOld: sameDataNewS, ObjectNew: changedDataNewS}) {
			t.Fatal("expected stripped Secret Data change to trigger update via recorded digest")
		}
	})
}

func TestOperatorDeploymentUpdatePredicate(t *testing.T) {
	t.Parallel()
	pred := operatorDeploymentUpdatePredicate()
	now := metav1.Now()
	replicasOne := int32(1)
	replicasTwo := int32(2)

	cases := []struct {
		name   string
		oldObj *appsv1.Deployment
		newObj *appsv1.Deployment
		want   bool
	}{
		{
			name:   "status only update is skipped",
			oldObj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "ns", Generation: 1}, Status: appsv1.DeploymentStatus{ReadyReplicas: 0}},
			newObj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "ns", Generation: 1}, Status: appsv1.DeploymentStatus{ReadyReplicas: 1}},
			want:   false,
		},
		{
			name:   "spec change passes",
			oldObj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "ns", Generation: 1}, Spec: appsv1.DeploymentSpec{Replicas: &replicasOne}},
			newObj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "ns", Generation: 2}, Spec: appsv1.DeploymentSpec{Replicas: &replicasTwo}},
			want:   true,
		},
		{
			name:   "labels change passes",
			oldObj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "ns", Generation: 1}},
			newObj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "ns", Generation: 1, Labels: map[string]string{"app": "op"}}},
			want:   true,
		},
		{
			name:   "annotations change passes",
			oldObj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "ns", Generation: 1}},
			newObj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "ns", Generation: 1, Annotations: map[string]string{"hash": "abc"}}},
			want:   true,
		},
		{
			name:   "deletion timestamp change passes",
			oldObj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "ns", Generation: 1}},
			newObj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "ns", Generation: 1, DeletionTimestamp: &now}},
			want:   true,
		},
		{
			name:   "finalizers change passes",
			oldObj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "ns", Generation: 1}},
			newObj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "ns", Generation: 1, Finalizers: []string{"test/finalizer"}}},
			want:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := pred.Update(event.UpdateEvent{ObjectOld: tc.oldObj, ObjectNew: tc.newObj})
			if got != tc.want {
				t.Fatalf("Update() = %t, want %t", got, tc.want)
			}
		})
	}
}
