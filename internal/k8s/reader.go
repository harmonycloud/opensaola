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
	"sync"

	"github.com/harmonycloud/opensaola/internal/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// statusAPIReader is the API reader used inside RetryOnConflict for status updates.
// It bypasses the informer cache to always fetch the latest resourceVersion,
// preventing stale-cache 409 loops under high concurrency.
var (
	statusAPIReaderMu sync.RWMutex
	statusAPIReader   client.Reader
)

// SetStatusAPIReader sets the API reader for status update retries.
// Call this once after the controller-runtime manager is created, passing mgr.GetAPIReader().
func SetStatusAPIReader(r client.Reader) {
	statusAPIReaderMu.Lock()
	statusAPIReader = r
	statusAPIReaderMu.Unlock()
}

func getStatusAPIReader() client.Reader {
	statusAPIReaderMu.RLock()
	r := statusAPIReader
	statusAPIReaderMu.RUnlock()
	return r
}

func statusReader(fallback client.Reader) client.Reader {
	if direct := getStatusAPIReader(); direct != nil {
		return direct
	}
	return fallback
}

type objectPointer[T any] interface {
	*T
	client.Object
}

func getObject[T any, P objectPointer[T]](ctx context.Context, reader client.Reader, key client.ObjectKey) (P, error) {
	obj := P(new(T))
	if err := reader.Get(ctx, key, obj); err != nil {
		return nil, err
	}
	return obj, nil
}

type ownerPointer[T any] interface {
	objectPointer[T]
	DeepCopy() *T
}

// Only ordinary owner reads populate the legacy delete cache. A direct
// status read must never replace the cached snapshot.
func getOwner[T any, P ownerPointer[T]](ctx context.Context, cli client.Client, key client.ObjectKey, store *cache.Store[string, T]) (P, error) {
	obj, err := getObject[T, P](ctx, cli, key)
	if err == nil {
		store.Set(key.String(), *obj.DeepCopy())
	}
	return obj, err
}
