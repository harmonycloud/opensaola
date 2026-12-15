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

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestMiddlewareOperatorNameFromDeployment(t *testing.T) {
	t.Run("returns error when ownerReferences missing", func(t *testing.T) {
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
		}

		_, err := middlewareOperatorOwnerFromDeployment(deployment)
		if err == nil {
			t.Fatal("expected error when ownerReferences are missing")
		}
	})

	t.Run("returns owner name when ownerReference valid", func(t *testing.T) {
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "demo",
				Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{{
					Kind: "MiddlewareOperator",
					Name: "demo-mo",
				}},
			},
		}

		got, err := middlewareOperatorOwnerFromDeployment(deployment)
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if got.Name != "demo-mo" {
			t.Fatalf("middlewareOperatorOwnerFromDeployment() = %q, want %q", got.Name, "demo-mo")
		}
	})

	t.Run("returns controller MiddlewareOperator owner when extra non-controller ownerReferences exist", func(t *testing.T) {
		controller := true
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "demo",
				Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "StatefulSet", Name: "foo"},
					{Kind: "MiddlewareOperator", Name: "demo-mo", Controller: &controller},
				},
			},
		}
		got, err := middlewareOperatorOwnerFromDeployment(deployment)
		if err != nil {
			t.Fatalf("expected extra non-controller owner to be tolerated, got %v", err)
		}
		if got.Name != "demo-mo" {
			t.Fatalf("middlewareOperatorOwnerFromDeployment() = %q, want %q", got.Name, "demo-mo")
		}
	})

	t.Run("returns error when multiple controller MiddlewareOperator ownerReferences exist", func(t *testing.T) {
		controller := true
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "demo",
				Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "MiddlewareOperator", Name: "demo-mo-a", Controller: &controller},
					{Kind: "MiddlewareOperator", Name: "demo-mo-b", Controller: &controller},
				},
			},
		}
		_, err := middlewareOperatorOwnerFromDeployment(deployment)
		if err == nil {
			t.Fatal("expected error when multiple controller owners are present")
		}
	})
}

func TestDeploymentRuntimeStatusChanged(t *testing.T) {
	oldDeployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{
				Kind: "MiddlewareOperator",
				Name: "demo-mo",
			}},
		},
		Status: appsv1.DeploymentStatus{Replicas: 1, ReadyReplicas: 0},
	}

	newDeployment := oldDeployment.DeepCopy()
	newDeployment.Status.ReadyReplicas = 1
	if !deploymentRuntimeStatusChanged(oldDeployment, newDeployment) {
		t.Fatal("expected runtime status change to be detected")
	}

	newDeployment = oldDeployment.DeepCopy()
	if deploymentRuntimeStatusChanged(oldDeployment, newDeployment) {
		t.Fatal("expected identical deployment runtime state to be ignored")
	}
}

func TestDeploymentRuntimeStatusChanged_OnOwnerReferenceChange(t *testing.T) {
	oldDeployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{
				Kind: "MiddlewareOperator",
				Name: "demo-mo",
			}},
		},
		Status: appsv1.DeploymentStatus{Replicas: 1, ReadyReplicas: 0},
	}
	newDeployment := oldDeployment.DeepCopy()
	newDeployment.OwnerReferences[0].Name = "demo-mo-2"

	if !deploymentRuntimeStatusChanged(oldDeployment, newDeployment) {
		t.Fatal("expected owner reference change to be handled")
	}
}

func TestHasMiddlewareOperatorOwner(t *testing.T) {
	t.Run("returns false when no ownerReferences", func(t *testing.T) {
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}
		if hasMiddlewareOperatorOwner(d) {
			t.Fatal("expected false for deployment with no ownerReferences")
		}
	})

	t.Run("returns false when owner kind is not MiddlewareOperator", func(t *testing.T) {
		d := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "foo"}},
			},
		}
		if hasMiddlewareOperatorOwner(d) {
			t.Fatal("expected false for non-MiddlewareOperator owner")
		}
	})

	t.Run("returns true when single owner is MiddlewareOperator", func(t *testing.T) {
		d := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				OwnerReferences: []metav1.OwnerReference{{Kind: "MiddlewareOperator", Name: "demo-mo"}},
			},
		}
		if !hasMiddlewareOperatorOwner(d) {
			t.Fatal("expected true for MiddlewareOperator owner")
		}
	})

	// Multiple owners with one being MiddlewareOperator: predicate lets it through,
	// Reconcile will log the anomaly via middlewareOperatorOwnerFromDeployment.
	t.Run("returns true when one of multiple owners is MiddlewareOperator", func(t *testing.T) {
		d := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "StatefulSet", Name: "foo"},
					{Kind: "MiddlewareOperator", Name: "demo-mo"},
				},
			},
		}
		if !hasMiddlewareOperatorOwner(d) {
			t.Fatal("expected true when one owner is MiddlewareOperator")
		}
	})
}

func newRuntimeUnitScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{v1.AddToScheme, appsv1.AddToScheme, corev1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestRuntimeReconcile_OnDemandAPIReaderAndRequeue(t *testing.T) {
	t.Parallel()
	scheme := newRuntimeUnitScheme(t)

	newFixtures := func(ready bool, terminating bool) (*v1.MiddlewareOperator, *appsv1.Deployment, *corev1.Pod, runtimeDeploymentRequest) {
		controller := true
		mo := &v1.MiddlewareOperator{
			ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "ns", UID: "mo-uid-1"},
			Spec:       v1.MiddlewareOperatorSpec{Baseline: "test"},
		}
		dep := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "op",
				Namespace:  "ns",
				Generation: 1,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: v1.GroupVersion.String(),
					Kind:       "MiddlewareOperator",
					Name:       mo.Name,
					UID:        mo.UID,
					Controller: &controller,
				}},
			},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "op"}},
			},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: 1,
				Replicas:           1,
			},
		}
		if ready {
			dep.Status.UpdatedReplicas = 1
			dep.Status.ReadyReplicas = 1
			dep.Status.AvailableReplicas = 1
		} else {
			dep.Status.UnavailableReplicas = 1
		}
		if terminating {
			now := metav1.Now()
			dep.DeletionTimestamp = &now
			dep.Finalizers = []string{"test/finalizer"}
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "op-pod-0",
				Namespace: "ns",
				Labels:    map[string]string{"app": "op"},
			},
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "manager",
					Image: "example.local/op:1",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
						Reason:  "ImagePullBackOff",
						Message: "pull failed",
					}},
				}},
			},
		}
		req := runtimeDeploymentRequest{
			Deployment: client.ObjectKeyFromObject(dep),
			OwnerName:  mo.Name,
			OwnerUID:   mo.UID,
			Primary:    true,
		}
		return mo, dep, pod, req
	}

	noListClient := func(t *testing.T, objs ...client.Object) client.Client {
		t.Helper()
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&v1.MiddlewareOperator{}).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return errors.New("unexpected List call")
				},
			}).Build()
	}

	t.Run("healthy primary skips List calls and does not requeue", func(t *testing.T) {
		t.Parallel()
		mo, dep, pod, req := newFixtures(true, false)
		cli := noListClient(t, mo, dep, pod)
		r := &MiddlewareOperatorRuntimeReconciler{Client: cli, APIReader: cli, Scheme: scheme}
		res, err := r.Reconcile(t.Context(), req)
		if err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if res.RequeueAfter != 0 {
			t.Fatalf("expected RequeueAfter=0 for ready deployment, got %v", res.RequeueAfter)
		}
		var updated v1.MiddlewareOperator
		if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &updated); err != nil {
			t.Fatal(err)
		}
		if !updated.Status.Ready || updated.Status.Runtime != "Ready" || updated.Status.OperatorAvailable != "1/1" {
			t.Fatalf("unexpected healthy MO status: %#v", updated.Status)
		}
	})

	t.Run("unready primary collects diagnostics from APIReader and requeues", func(t *testing.T) {
		t.Parallel()
		mo, dep, pod, req := newFixtures(false, false)
		// Cached Client rejects List calls; APIReader serves Pods/Events/PVCs/ReplicaSets on demand.
		cachedCli := noListClient(t, mo, dep)
		apiReader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mo, dep, pod).Build()
		r := &MiddlewareOperatorRuntimeReconciler{Client: cachedCli, APIReader: apiReader, Scheme: scheme}
		res, err := r.Reconcile(t.Context(), req)
		if err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if res.RequeueAfter != operatorRuntimeDiagnosticRequeueInterval {
			t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, operatorRuntimeDiagnosticRequeueInterval)
		}
		var updated v1.MiddlewareOperator
		if err := cachedCli.Get(t.Context(), client.ObjectKeyFromObject(mo), &updated); err != nil {
			t.Fatal(err)
		}
		if updated.Status.Ready || !strings.Contains(updated.Status.Runtime, "ImagePullBackOff") {
			t.Fatalf("expected ImagePullBackOff diagnostic, got ready=%t runtime=%q", updated.Status.Ready, updated.Status.Runtime)
		}
	})

	t.Run("terminating primary sets DeploymentTerminating without List or requeue", func(t *testing.T) {
		t.Parallel()
		mo, dep, pod, req := newFixtures(false, true)
		cli := noListClient(t, mo, dep, pod)
		r := &MiddlewareOperatorRuntimeReconciler{Client: cli, APIReader: cli, Scheme: scheme}
		res, err := r.Reconcile(t.Context(), req)
		if err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if res.RequeueAfter != 0 {
			t.Fatalf("expected RequeueAfter=0 for terminating deployment, got %v", res.RequeueAfter)
		}
		var updated v1.MiddlewareOperator
		if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &updated); err != nil {
			t.Fatal(err)
		}
		if updated.Status.Ready || updated.Status.Runtime != "DeploymentTerminating" {
			t.Fatalf("unexpected terminating MO status: %#v", updated.Status)
		}
	})

	t.Run("scaled to zero primary sets Scaled to Zero without List or requeue", func(t *testing.T) {
		t.Parallel()
		mo, dep, pod, req := newFixtures(false, false)
		zero := int32(0)
		dep.Spec.Replicas = &zero
		dep.Status.Replicas = 0
		dep.Status.UnavailableReplicas = 0

		cli := noListClient(t, mo, dep, pod)
		r := &MiddlewareOperatorRuntimeReconciler{Client: cli, APIReader: cli, Scheme: scheme}
		res, err := r.Reconcile(t.Context(), req)
		if err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if res.RequeueAfter != 0 {
			t.Fatalf("expected RequeueAfter=0 for scaled-to-zero deployment, got %v", res.RequeueAfter)
		}
		var updated v1.MiddlewareOperator
		if err := cli.Get(t.Context(), client.ObjectKeyFromObject(mo), &updated); err != nil {
			t.Fatal(err)
		}
		if updated.Status.Ready || updated.Status.Runtime != "Scaled to Zero" || updated.Status.OperatorAvailable != "0/0" {
			t.Fatalf("unexpected scaled-to-zero MO status: %#v", updated.Status)
		}
	})

	t.Run("partial list failures retain pod diagnostics and both errors", func(t *testing.T) {
		t.Parallel()
		mo, dep, pod, _ := newFixtures(false, false)
		rsErr, eventErr := errors.New("replicasets denied"), errors.New("events denied")
		reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					switch list.(type) {
					case *appsv1.ReplicaSetList:
						return rsErr
					case *corev1.EventList:
						return eventErr
					}
					return c.List(ctx, list, opts...)
				},
			}).Build()

		snapshot := new(MiddlewareOperatorRuntimeReconciler).collectRuntimeObjects(t.Context(), reader, dep)
		if !errors.Is(snapshot.err, rsErr) || !errors.Is(snapshot.err, eventErr) {
			t.Fatalf("expected both collection errors, got %v", snapshot.err)
		}
		got := deriveRuntimeDiagnostic(mo.Name, dep, snapshot.replicaSets, snapshot.pods, snapshot.pvcs, snapshot.events, snapshot.err)
		if !strings.Contains(got, "ImagePullBackOff") || !strings.Contains(got, pod.Name) {
			t.Fatalf("expected the pod image pull failure to take priority, got %q", got)
		}
	})

	t.Run("unready primary uses selector on RS/Pod lists and skips unnecessary PVC list", func(t *testing.T) {
		t.Parallel()
		mo, dep, pod, req := newFixtures(false, false)
		cachedCli := noListClient(t, mo, dep)

		var rsListOpts, podListOpts client.ListOptions
		var rsLists, podLists, pvcLists int
		backing := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mo, dep, pod).Build()
		apiReader := fake.NewClientBuilder().
			WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					return backing.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					switch list.(type) {
					case *appsv1.ReplicaSetList:
						rsLists++
						for _, opt := range opts {
							opt.ApplyToList(&rsListOpts)
						}
					case *corev1.PodList:
						podLists++
						for _, opt := range opts {
							opt.ApplyToList(&podListOpts)
						}
					case *corev1.PersistentVolumeClaimList:
						pvcLists++
					}
					return backing.List(ctx, list, opts...)
				},
			}).
			Build()

		r := &MiddlewareOperatorRuntimeReconciler{Client: cachedCli, APIReader: apiReader, Scheme: scheme}
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if rsLists != 1 || rsListOpts.LabelSelector == nil || rsListOpts.LabelSelector.Empty() {
			t.Fatalf("expected selector-filtered ReplicaSet List, got count=%d selector=%v", rsLists, rsListOpts.LabelSelector)
		}
		if podLists != 1 || podListOpts.LabelSelector == nil || podListOpts.LabelSelector.Empty() {
			t.Fatalf("expected selector-filtered Pod List, got count=%d selector=%v", podLists, podListOpts.LabelSelector)
		}
		if pvcLists != 0 {
			t.Fatalf("expected PVC List to be skipped when no PVC volumes exist, got %d", pvcLists)
		}
	})

	t.Run("unready primary lists PVCs when pod references PVC", func(t *testing.T) {
		t.Parallel()
		mo, dep, pod, req := newFixtures(false, false)
		pod.Spec.Volumes = []corev1.Volume{{
			Name: "data",
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "op-data"},
			},
		}}
		cachedCli := noListClient(t, mo, dep)

		var pvcLists int
		backing := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mo, dep, pod).Build()
		apiReader := fake.NewClientBuilder().
			WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					return backing.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*corev1.PersistentVolumeClaimList); ok {
						pvcLists++
					}
					return backing.List(ctx, list, opts...)
				},
			}).
			Build()

		r := &MiddlewareOperatorRuntimeReconciler{Client: cachedCli, APIReader: apiReader, Scheme: scheme}
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if pvcLists != 1 {
			t.Fatalf("expected 1 PVC List when pod references PVC, got %d", pvcLists)
		}
	})
}
