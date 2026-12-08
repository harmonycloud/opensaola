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

package packages

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
)

const maxSecretDigestHistory = 4

type rvDigest struct {
	resourceVersion string
	digest          [sha256.Size]byte
}

type secretDigestHistory struct {
	mu      sync.Mutex
	entries []rvDigest
}

// secretDigests stores recent Secret.Data digests per Secret UID (capped at
// maxSecretDigestHistory RVs) so informer predicates can still detect Data
// changes after SecretCacheOptions().Transform strips Secret.Data = nil.
var secretDigests sync.Map

func secretDigestKey(secret *corev1.Secret) string {
	if secret == nil {
		return ""
	}
	if secret.UID != "" {
		return "uid:" + string(secret.UID)
	}
	if secret.Namespace != "" || secret.Name != "" {
		return "nsname:" + secret.Namespace + "/" + secret.Name
	}
	return ""
}

func hashSecretData(data map[string][]byte) [sha256.Size]byte {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	h := sha256.New()
	var lenBuf [8]byte
	for _, k := range keys {
		v := data[k]
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(k)))
		h.Write(lenBuf[:])
		h.Write([]byte(k))
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(v)))
		h.Write(lenBuf[:])
		h.Write(v)
	}
	var out [sha256.Size]byte
	copy(out[:], h.Sum(nil))
	return out
}

// RecordSecretDataDigest records a deterministic SHA-256 digest of secret.Data
// for (UID, ResourceVersion) before cache Transform strips secret.Data = nil.
func RecordSecretDataDigest(secret *corev1.Secret) {
	if secret == nil || secret.ResourceVersion == "" {
		return
	}
	key := secretDigestKey(secret)
	if key == "" {
		return
	}
	hasData := secret.Data != nil
	digest := hashSecretData(secret.Data)

	raw, _ := secretDigests.LoadOrStore(key, &secretDigestHistory{})
	hist, ok := raw.(*secretDigestHistory)
	if !ok {
		return
	}
	hist.mu.Lock()
	defer hist.mu.Unlock()

	for i := range hist.entries {
		if hist.entries[i].resourceVersion == secret.ResourceVersion {
			if hasData {
				hist.entries[i].digest = digest
			}
			return
		}
	}

	hist.entries = append(hist.entries, rvDigest{
		resourceVersion: secret.ResourceVersion,
		digest:          digest,
	})
	if len(hist.entries) > maxSecretDigestHistory {
		excess := len(hist.entries) - maxSecretDigestHistory
		copy(hist.entries, hist.entries[excess:])
		clear(hist.entries[maxSecretDigestHistory:])
		hist.entries = hist.entries[:maxSecretDigestHistory]
	}
}

func lookupSecretDataDigest(secret *corev1.Secret) ([sha256.Size]byte, bool) {
	if secret == nil || secret.ResourceVersion == "" {
		return [sha256.Size]byte{}, false
	}
	key := secretDigestKey(secret)
	if key == "" {
		return [sha256.Size]byte{}, false
	}
	raw, ok := secretDigests.Load(key)
	if !ok {
		return [sha256.Size]byte{}, false
	}
	hist, ok := raw.(*secretDigestHistory)
	if !ok {
		return [sha256.Size]byte{}, false
	}
	hist.mu.Lock()
	defer hist.mu.Unlock()

	for i := len(hist.entries) - 1; i >= 0; i-- {
		if hist.entries[i].resourceVersion == secret.ResourceVersion {
			return hist.entries[i].digest, true
		}
	}
	return [sha256.Size]byte{}, false
}

// SecretDataDigestChanged compares Secret.Data directly when unstripped, and
// falls back to recorded (UID, ResourceVersion) digests when Secret.Data was
// stripped by the informer cache Transform.
func SecretDataDigestChanged(oldSecret, newSecret *corev1.Secret) bool {
	if oldSecret == nil || newSecret == nil {
		return true
	}
	if !equality.Semantic.DeepEqual(oldSecret.Data, newSecret.Data) {
		return true
	}
	if oldSecret.Data != nil && newSecret.Data != nil {
		return false
	}
	if oldSecret.ResourceVersion == "" || newSecret.ResourceVersion == "" {
		return false
	}
	oldDigest, okOld := lookupSecretDataDigest(oldSecret)
	newDigest, okNew := lookupSecretDataDigest(newSecret)
	if okOld && okNew {
		return oldDigest != newDigest
	}
	if okOld != okNew && oldSecret.ResourceVersion != newSecret.ResourceVersion {
		return true
	}
	return false
}

// ForgetSecretDataDigest removes stored digests when a Secret is deleted.
func ForgetSecretDataDigest(secret *corev1.Secret) {
	key := secretDigestKey(secret)
	if key == "" {
		return
	}
	secretDigests.Delete(key)
}
