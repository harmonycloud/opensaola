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

package watcher

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/customresource"
	"github.com/harmonycloud/opensaola/internal/service/synchronizer"
	"k8s.io/apimachinery/pkg/api/equality"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type CustomResourceWatcher struct {
	GVK       schema.GroupVersionKind // gvk
	Namespace string                  // namespace
	StopChan  chan struct{}           // stop channel

	done chan struct{}

	membersMu sync.Mutex
	members   map[string]struct{}
	stopped   bool
}

// Owner events route self-healing through pure desired-state rendering.
var middlewareReconcileEvents = make(chan event.GenericEvent, 128)

func MiddlewareReconcileEvents() <-chan event.GenericEvent { return middlewareReconcileEvents }

var CustomResourceWatcherMap sync.Map

type activeWatcherTarget struct {
	namespace string
	gvk       schema.GroupVersionKind
	crName    string
}

var (
	middlewareActiveGVKMu sync.Mutex
	middlewareActiveGVK   = make(map[string]activeWatcherTarget)
)

func middlewareWatcherKey(namespace, middlewareName string) string {
	return fmt.Sprintf("%s/%s", namespace, middlewareName)
}

func StopAllCRWatchers() {
	CustomResourceWatcherMap.Range(func(key, value any) bool {
		if cw, ok := value.(*CustomResourceWatcher); ok {
			cw.Stop()
			CustomResourceWatcherMap.CompareAndDelete(key, cw)
		}
		return true
	})
	middlewareActiveGVKMu.Lock()
	clear(middlewareActiveGVK)
	middlewareActiveGVKMu.Unlock()
}

func (w *CustomResourceWatcher) GetKey() string {
	return fmt.Sprintf("%s/%s", w.Namespace, w.GVK.String())
}

// NewCRWatcher creates a custom resource watcher
func NewCRWatcher(gvk schema.GroupVersionKind, ns string) *CustomResourceWatcher {
	cw := &CustomResourceWatcher{
		GVK:       gvk,
		Namespace: ns,
		StopChan:  make(chan struct{}),
		done:      make(chan struct{}),
		members:   make(map[string]struct{}),
	}
	return cw
}

// Done is closed once the informer supervisor has released this watcher.
func (w *CustomResourceWatcher) Done() <-chan struct{} {
	return w.done
}

// Stop is idempotent. The watcher owns StopChan; informer workers only receive
// from it and never close it.
func (w *CustomResourceWatcher) Stop() {
	if w == nil {
		return
	}
	w.membersMu.Lock()
	w.stopLocked()
	w.membersMu.Unlock()
}

func (w *CustomResourceWatcher) stopLocked() {
	if w.stopped {
		return
	}
	w.stopped = true
	close(w.StopChan)
}

func (w *CustomResourceWatcher) addMember(name string) bool {
	if w == nil || name == "" {
		return false
	}
	w.membersMu.Lock()
	defer w.membersMu.Unlock()
	if w.stopped {
		return false
	}
	w.members[name] = struct{}{}
	return true
}

func (w *CustomResourceWatcher) removeMember(name string) (removed, empty bool) {
	if w == nil || name == "" {
		return false, false
	}
	w.membersMu.Lock()
	defer w.membersMu.Unlock()
	if _, ok := w.members[name]; !ok {
		return false, len(w.members) == 0
	}
	delete(w.members, name)
	if len(w.members) == 0 {
		w.stopLocked()
		return true, true
	}
	return true, false
}

type informerRunner func(context.Context, client.Client, <-chan struct{}, schema.GroupVersionKind, string, cache.ResourceEventHandlerFuncs) error

// EnsureCRWatcher joins the namespace/GVK watcher for cr, creating a
// self-healing informer supervisor when needed. Membership is keyed by CR name,
// so releasing one Middleware cannot stop another CR sharing the watcher.
func EnsureCRWatcher(ctx context.Context, cli client.Client, cr *unstructured.Unstructured, middlewareName, middlewareNamespace string) (*CustomResourceWatcher, bool, error) {
	return ensureCRWatcherForMiddleware(
		ctx,
		cli,
		cr,
		middlewareName,
		middlewareNamespace,
		NewResourceEventHandlerFuncs(ctx, cli, middlewareName, middlewareNamespace),
		k8s.NewInformerOptUnit,
		k8s.CalcPanicBackoff,
	)
}

func ensureCRWatcherForMiddleware(ctx context.Context, cli client.Client, cr *unstructured.Unstructured, middlewareName, middlewareNamespace string, handler cache.ResourceEventHandlerFuncs, runInformer informerRunner, retryBackoff func(int) time.Duration) (*CustomResourceWatcher, bool, error) {
	cw, created, err := ensureCRWatcher(ctx, cli, cr, handler, runInformer, retryBackoff)
	if err != nil {
		return nil, false, err
	}

	if middlewareName != "" {
		ns := middlewareNamespace
		if ns == "" {
			ns = cr.GetNamespace()
		}
		midKey := middlewareWatcherKey(ns, middlewareName)
		nextTarget := activeWatcherTarget{
			namespace: cr.GetNamespace(),
			gvk:       cr.GroupVersionKind(),
			crName:    cr.GetName(),
		}

		middlewareActiveGVKMu.Lock()
		prevTarget, hadPrev := middlewareActiveGVK[midKey]
		middlewareActiveGVK[midKey] = nextTarget
		middlewareActiveGVKMu.Unlock()

		if hadPrev && prevTarget != nextTarget {
			log.FromContext(ctx).Info("releasing superseded CR watcher member",
				"middleware", midKey,
				"oldGVK", prevTarget.gvk.String(),
				"oldCR", prevTarget.crName,
				"newGVK", nextTarget.gvk.String(),
				"newCR", nextTarget.crName,
			)
			releaseWatcherTarget(ctx, prevTarget.namespace, prevTarget.gvk, prevTarget.crName)
		}
	}

	return cw, created, nil
}

func ensureCRWatcher(ctx context.Context, cli client.Client, cr *unstructured.Unstructured, handler cache.ResourceEventHandlerFuncs, runInformer informerRunner, retryBackoff func(int) time.Duration) (*CustomResourceWatcher, bool, error) {
	if cr == nil {
		return nil, false, errors.New("custom resource is nil")
	}
	if cr.GetName() == "" {
		return nil, false, errors.New("custom resource name is empty")
	}

	for {
		candidate := NewCRWatcher(cr.GroupVersionKind(), cr.GetNamespace())
		actual, loaded := CustomResourceWatcherMap.LoadOrStore(candidate.GetKey(), candidate)
		if loaded {
			existing, ok := actual.(*CustomResourceWatcher)
			if !ok {
				return nil, false, fmt.Errorf("custom resource watcher %s has unexpected type %T", candidate.GetKey(), actual)
			}
			if existing.addMember(cr.GetName()) {
				return existing, false, nil
			}
			CustomResourceWatcherMap.CompareAndDelete(candidate.GetKey(), existing)
			continue
		}

		if !candidate.addMember(cr.GetName()) {
			CustomResourceWatcherMap.CompareAndDelete(candidate.GetKey(), candidate)
			continue
		}
		log.FromContext(ctx).Info("creating CR watcher", "key", candidate.GetKey())
		go candidate.run(ctx, cli, handler, runInformer, retryBackoff)
		return candidate, true, nil
	}
}

func (w *CustomResourceWatcher) run(ctx context.Context, cli client.Client, handler cache.ResourceEventHandlerFuncs, runInformer informerRunner, retryBackoff func(int) time.Duration) {
	defer close(w.done)
	defer CustomResourceWatcherMap.CompareAndDelete(w.GetKey(), w)

	go func() {
		select {
		case <-ctx.Done():
			w.Stop()
		case <-w.StopChan:
		}
	}()

	for attempt := 1; ; attempt++ {
		select {
		case <-ctx.Done():
			return
		case <-w.StopChan:
			return
		default:
		}

		err := runInformer(ctx, cli, w.StopChan, w.GVK, w.Namespace, handler)
		select {
		case <-ctx.Done():
			return
		case <-w.StopChan:
			return
		default:
		}
		if err == nil {
			err = errors.New("custom resource informer exited unexpectedly")
		}
		log.FromContext(ctx).Error(err, "custom resource informer exited; retrying", "gvk", w.GVK, "namespace", w.Namespace, "attempt", attempt)

		delay := retryBackoff(attempt)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-w.StopChan:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-timer.C:
		}
	}
}

// StartCRWatcher starts the CR watcher
var (
	ensureCRWatcherFunc    = EnsureCRWatcher
	syncCustomResourceFunc = synchronizer.SyncCustomResourceV2

	startCRWatcherRetryDelay = 2 * time.Second
	startCRWatcherMaxRetries = 3
)

type pendingCRWatcher struct {
	cr  *unstructured.Unstructured
	mid *v1.Middleware
}

func StartCRWatcher(ctx context.Context, cli client.Client) error {
	return startCRWatcherImpl(ctx, cli, 0)
}

func startCRWatcherImpl(ctx context.Context, cli client.Client, attempt int) error {
	for currentAttempt := attempt; ; currentAttempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		recovered, err := runStartCRWatcherAttempt(ctx, cli)
		// Leader loss cancels this worker normally. It must not run global cleanup
		// after a replacement leader has started its own watcher sessions.
		if ctx.Err() != nil {
			return err
		}
		if err == nil && recovered == nil {
			return nil
		}

		log.FromContext(ctx).Error(fmt.Errorf("panic: %v error: %v", recovered, err), "StartCRWatcher panic")
		nextAttempt := currentAttempt + 1
		delay := k8s.CalcPanicBackoff(nextAttempt)
		log.FromContext(ctx).Info("StartCRWatcher panic backoff restart", "attempt", nextAttempt, "delay", delay)

		// Prevent informer/sync goroutine accumulation and stale global Map entries after panic restart.
		StopAllCRWatchers()
		synchronizer.StopAllSyncCustomResources()

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func runStartCRWatcherAttempt(ctx context.Context, cli client.Client) (recovered any, err error) {
	defer func() {
		if r := recover(); r != nil {
			recovered = r
			buf := make([]byte, 1024)
			n := runtime.Stack(buf, false)
			fmt.Printf("Stack trace:\n%s\n", string(buf[:n]))
		}
	}()

	// Initial list fetch: ensure apiserver is available before starting watch (supports ctx cancellation)
	log.FromContext(ctx).Info("start cr watcher waiting for initial list")
	var middlewares []v1.Middleware
	for {
		middlewares, err = k8s.ListMiddlewares(ctx, cli, "", nil)
		if err == nil {
			break
		}
		log.FromContext(ctx).Error(err, "get middlewares error")
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	log.FromContext(ctx).Info("start cr watcher initial list done")

	// Start watching
	log.FromContext(ctx).V(1).Info("watcher get middlewares", "count", len(middlewares), "middlewares", middlewareLogRefs(middlewares))
	var pendingWatchers []pendingCRWatcher
	for i := range middlewares {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		mid := middlewares[i]
		gvkPtr, gvkErr := customresource.HandleGvk(ctx, cli, &mid)
		if gvkErr != nil {
			log.FromContext(ctx).Error(gvkErr, "resolve custom resource GVK error", "namespace", mid.Namespace, "name", mid.Name)
			continue
		}
		gvk := *gvkPtr
		name := mid.Name
		namespace := mid.Namespace

		cr, crErr := k8s.GetCustomResource(ctx, cli, name, namespace, gvk)
		if crErr != nil {
			log.FromContext(ctx).Error(crErr, "get custom resource error", "namespace", namespace, "name", name, "gvk", gvk)
			continue
		}

		cr.SetGroupVersionKind(gvk)
		cr.SetName(name)
		cr.SetNamespace(namespace)
		log.FromContext(ctx).V(1).Info("found CR to watch", "gvk", gvk, "namespace", namespace, "name", name)

		// Sync registration and dynamic CR watching are independent goroutines. The
		// Add handler also notifies, so either ordering observes the initial state.
		crForSync := cr.DeepCopy()
		midCopy := mid.DeepCopy()
		go func() {
			if syncErr := syncCustomResourceFunc(ctx, cli, crForSync, midCopy); syncErr != nil {
				log.FromContext(ctx).Error(syncErr, "custom resource sync exited with error", "gvk", crForSync.GroupVersionKind(), "namespace", crForSync.GetNamespace(), "name", crForSync.GetName())
			}
		}()
		if _, _, watcherErr := ensureCRWatcherFunc(ctx, cli, cr, mid.Name, mid.Namespace); watcherErr != nil {
			log.FromContext(ctx).Error(watcherErr, "ensure CR watcher error", "namespace", namespace, "name", name, "gvk", gvk)
			pendingWatchers = append(pendingWatchers, pendingCRWatcher{
				cr:  cr.DeepCopy(),
				mid: midCopy,
			})
			continue
		}
	}

	for retryAttempt := 1; retryAttempt <= startCRWatcherMaxRetries && len(pendingWatchers) > 0; retryAttempt++ {
		timer := time.NewTimer(startCRWatcherRetryDelay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return nil, ctx.Err()
		case <-timer.C:
		}

		remaining := pendingWatchers[:0]
		for _, item := range pendingWatchers {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if _, _, watcherErr := ensureCRWatcherFunc(ctx, cli, item.cr, item.mid.Name, item.mid.Namespace); watcherErr != nil {
				log.FromContext(ctx).Error(watcherErr, "retry ensure CR watcher error",
					"attempt", retryAttempt,
					"namespace", item.mid.Namespace,
					"name", item.mid.Name,
					"gvk", item.cr.GroupVersionKind(),
				)
				remaining = append(remaining, item)
			}
		}
		pendingWatchers = remaining
	}
	return nil, nil
}

// ReleaseCRWatcher removes obj from its shared namespace/GVK watcher. A watcher
// is stopped only after its final member is released.
func ReleaseCRWatcher(ctx context.Context, obj *unstructured.Unstructured) {
	if obj == nil {
		return
	}
	releaseWatcherTarget(ctx, obj.GetNamespace(), obj.GroupVersionKind(), obj.GetName())
	clearMiddlewareActiveTarget(activeWatcherTarget{
		namespace: obj.GetNamespace(),
		gvk:       obj.GroupVersionKind(),
		crName:    obj.GetName(),
	})
}

// ReleaseCRWatcherForMiddleware releases obj and any active watcher membership
// recorded for the owning Middleware (including a prior GVK if mid-upgrade).
func ReleaseCRWatcherForMiddleware(ctx context.Context, namespace, middlewareName string, obj *unstructured.Unstructured) {
	if obj != nil {
		ReleaseCRWatcher(ctx, obj)
	}
	if middlewareName == "" {
		return
	}
	if namespace == "" && obj != nil {
		namespace = obj.GetNamespace()
	}
	midKey := middlewareWatcherKey(namespace, middlewareName)
	middlewareActiveGVKMu.Lock()
	prevTarget, hadPrev := middlewareActiveGVK[midKey]
	if hadPrev {
		delete(middlewareActiveGVK, midKey)
	}
	middlewareActiveGVKMu.Unlock()

	if hadPrev && (obj == nil || prevTarget.namespace != obj.GetNamespace() || prevTarget.gvk != obj.GroupVersionKind() || prevTarget.crName != obj.GetName()) {
		releaseWatcherTarget(ctx, prevTarget.namespace, prevTarget.gvk, prevTarget.crName)
	}
}

func releaseWatcherTarget(ctx context.Context, namespace string, gvk schema.GroupVersionKind, crName string) {
	if crName == "" {
		return
	}
	key := fmt.Sprintf("%s/%s", namespace, gvk.String())
	value, ok := CustomResourceWatcherMap.Load(key)
	if !ok {
		return
	}
	cw, ok := value.(*CustomResourceWatcher)
	if !ok {
		return
	}
	removed, empty := cw.removeMember(crName)
	if !removed || !empty {
		return
	}
	log.FromContext(ctx).Info("close cr watcher", "key", cw.GetKey())
	CustomResourceWatcherMap.CompareAndDelete(cw.GetKey(), cw)
}

func clearMiddlewareActiveTarget(target activeWatcherTarget) {
	middlewareActiveGVKMu.Lock()
	defer middlewareActiveGVKMu.Unlock()
	for key, active := range middlewareActiveGVK {
		if active == target {
			delete(middlewareActiveGVK, key)
		}
	}
}

// CloseCRWatcher is retained for callers that use the older name.
func CloseCRWatcher(ctx context.Context, obj *unstructured.Unstructured) {
	ReleaseCRWatcher(ctx, obj)
}

type customResourceUpdateNotifier func(namespace, middlewareName string)

// NewResourceEventHandlerFuncs creates resource event handler functions.
func NewResourceEventHandlerFuncs(ctx context.Context, cli client.Client, name, namespace string) cache.ResourceEventHandlerFuncs {
	return newResourceEventHandlerFuncs(ctx, cli, notifyCustomResourceSync)
}

func newResourceEventHandlerFuncs(ctx context.Context, cli client.Client, notify customResourceUpdateNotifier) cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			cr, ok := customResourceEventObject(obj)
			if !ok {
				return
			}
			if _, ok := cr.GetLabels()[v1.LabelPackageName]; !ok {
				return
			}

			log.FromContext(ctx).V(1).Info("CR CREATE event", customResourceLogFields("cr", cr)...)
			// Initial informer LIST objects arrive as Add events. Notify here so a
			// status transition between SyncV2's first read and LIST cannot be lost.
			notify(cr.GetNamespace(), middlewareNameForCustomResource(cr))
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			oldCR, ok := customResourceEventObject(oldObj)
			if !ok {
				return
			}
			newCR, ok := customResourceEventObject(newObj)
			if !ok {
				return
			}
			if _, ok := oldCR.GetLabels()[v1.LabelPackageName]; !ok {
				return
			}

			// Handle custom resource update event; oldObj is the old object, newObj is the updated object
			oldVersion := oldCR.GetResourceVersion()

			logFields := customResourceLogFields("new", newCR)
			logFields = append(logFields, "oldResourceVersion", oldVersion, "oldGeneration", oldCR.GetGeneration())
			log.FromContext(ctx).V(1).Info("CR UPDATE event", logFields...)

			// Compare versions
			if customResourceStatusChanged(oldCR, newCR) {
				notify(newCR.GetNamespace(), middlewareNameForCustomResource(newCR))
			}
		},
		DeleteFunc: func(obj interface{}) {
			cr, ok := customResourceEventObject(obj)
			if !ok {
				return
			}
			if _, ok := cr.GetLabels()[v1.LabelPackageName]; !ok {
				return
			}

			// Handle custom resource delete event
			// obj is the deleted custom resource object
			log.FromContext(ctx).V(1).Info("CR DELETE event", customResourceLogFields("cr", cr)...)

			ref := metav1.GetControllerOf(cr)
			if ref == nil || ref.Kind != "Middleware" || ref.UID == "" {
				return
			}
			gv, err := schema.ParseGroupVersion(ref.APIVersion)
			if err != nil || gv.Group != v1.GroupVersion.Group {
				return
			}
			mid := &v1.Middleware{}
			err = apply.NewManagedResourceWriter(cli).Reader.Get(ctx, client.ObjectKey{Namespace: cr.GetNamespace(), Name: ref.Name}, mid)
			if apiErrors.IsNotFound(err) {
				ReleaseCRWatcherForMiddleware(ctx, cr.GetNamespace(), ref.Name, cr)
				synchronizer.StopSyncCustomResource(synchronizer.SyncCustomResourceSessionKey(cr.GetNamespace(), ref.Name))
				return
			}
			if err != nil {
				log.FromContext(ctx).Error(err, "read owner for resource rebuild")
				return
			}
			if mid.UID != ref.UID || mid.DeletionTimestamp != nil || v1.IsMiddlewareReconcileWriteSuspended(mid.Annotations, mid.Status.Conditions) {
				return
			}
			select {
			case middlewareReconcileEvents <- event.GenericEvent{Object: mid}:
			case <-ctx.Done():
			default:
				// A full queue must never stall informer delivery. The owner's
				// periodic read-only existence check retries missing-resource recovery.
				log.FromContext(ctx).Info("middleware reconcile queue full, dropping CR rebuild request",
					"warning", true,
					"middleware", mid.Name,
					"namespace", mid.Namespace,
					"gvk", cr.GroupVersionKind().String(),
					"customResource", cr.GetName(),
				)
			}

		},
	}
}

func customResourceStatusChanged(oldCR, newCR *unstructured.Unstructured) bool {
	if oldCR.GetResourceVersion() == newCR.GetResourceVersion() {
		return false
	}
	return !equality.Semantic.DeepEqual(oldCR.Object["status"], newCR.Object["status"])
}

func middlewareNameForCustomResource(cr *unstructured.Unstructured) string {
	for _, reference := range cr.GetOwnerReferences() {
		if reference.Kind == "Middleware" && reference.APIVersion == v1.GroupVersion.String() && reference.Name != "" {
			return reference.Name
		}
	}
	return cr.GetName()
}

func notifyCustomResourceSync(namespace, middlewareName string) {
	if middlewareName != "" && synchronizer.NotifyMiddleware(namespace, middlewareName) {
		return
	}
	synchronizer.NotifyNamespace(namespace)
}

func customResourceEventObject(obj interface{}) (*unstructured.Unstructured, bool) {
	switch tombstone := obj.(type) {
	case cache.DeletedFinalStateUnknown:
		obj = tombstone.Obj
	case *cache.DeletedFinalStateUnknown:
		if tombstone == nil {
			return nil, false
		}
		obj = tombstone.Obj
	}
	cr, ok := obj.(*unstructured.Unstructured)
	return cr, ok
}

func customResourceLogFields(prefix string, cr *unstructured.Unstructured) []interface{} {
	if cr == nil {
		return []interface{}{prefix + "Nil", true}
	}
	labels := cr.GetLabels()
	return []interface{}{
		prefix + "APIVersion", cr.GetAPIVersion(),
		prefix + "Kind", cr.GetKind(),
		prefix + "Namespace", cr.GetNamespace(),
		prefix + "Name", cr.GetName(),
		prefix + "ResourceVersion", cr.GetResourceVersion(),
		prefix + "Generation", cr.GetGeneration(),
		prefix + "PackageName", labels[v1.LabelPackageName],
		prefix + "PackageVersion", labels[v1.LabelPackageVersion],
		prefix + "Component", labels[v1.LabelComponent],
		prefix + "Definition", labels["middleware.cn/definition"],
		prefix + "OwnerReferences", len(cr.GetOwnerReferences()),
	}
}

func middlewareLogRefs(middlewares []v1.Middleware) []string {
	const limit = 20
	count := len(middlewares)
	if count == 0 {
		return nil
	}
	logCount := count
	if logCount > limit {
		logCount = limit
	}
	refs := make([]string, 0, logCount+1)
	for i := 0; i < logCount; i++ {
		refs = append(refs, fmt.Sprintf("%s/%s", middlewares[i].Namespace, middlewares[i].Name))
	}
	if count > limit {
		refs = append(refs, fmt.Sprintf("...+%d", count-limit))
	}
	return refs
}
