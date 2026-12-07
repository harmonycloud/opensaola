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
	"fmt"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestSecretDataDigestLifecycle(t *testing.T) {
	t.Parallel()

	uid := types.UID("uid-lifecycle-" + t.Name())
	makeSecret := func(rv string, data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "pkg-redis",
				Namespace:       "opensaola-system",
				UID:             uid,
				ResourceVersion: rv,
			},
			Data: data,
		}
	}
	t.Cleanup(func() {
		ForgetSecretDataDigest(makeSecret("", nil))
	})

	// Simulates Transform on RV=1 then RV=2 with identical Data -> unchanged.
	s1 := makeSecret("1", map[string][]byte{"pkg": []byte("payload-v1"), "meta": []byte("a")})
	RecordSecretDataDigest(s1)
	s1.Data = nil

	s2 := makeSecret("2", map[string][]byte{"pkg": []byte("payload-v1"), "meta": []byte("a")})
	RecordSecretDataDigest(s2)
	s2.Data = nil

	if SecretDataDigestChanged(s1, s2) {
		t.Fatal("expected metadata-only RV bump with identical Data digest to report unchanged")
	}

	// Simulates Transform on RV=3 with modified Data -> changed.
	s3 := makeSecret("3", map[string][]byte{"pkg": []byte("payload-v2"), "meta": []byte("a")})
	RecordSecretDataDigest(s3)
	s3.Data = nil

	if !SecretDataDigestChanged(s2, s3) {
		t.Fatal("expected modified Data across RV bump after Transform stripping to report changed")
	}

	// Unambiguous key/value boundary hashing: {"ab":"c"} vs {"a":"bc"}.
	sBoundaryA := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns", UID: uid + "-b", ResourceVersion: "1"},
		Data:       map[string][]byte{"ab": []byte("c")},
	}
	sBoundaryB := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns", UID: uid + "-b", ResourceVersion: "2"},
		Data:       map[string][]byte{"a": []byte("bc")},
	}
	t.Cleanup(func() { ForgetSecretDataDigest(sBoundaryA) })
	RecordSecretDataDigest(sBoundaryA)
	sBoundaryA.Data = nil
	RecordSecretDataDigest(sBoundaryB)
	sBoundaryB.Data = nil
	if !SecretDataDigestChanged(sBoundaryA, sBoundaryB) {
		t.Fatal("expected length-prefixed hash to distinguish key/value boundaries")
	}

	// History capped at maxSecretDigestHistory (4): recording 6 RVs retains RVs 3..6 and evicts 1..2.
	for i := 4; i <= 7; i++ {
		s := makeSecret(fmt.Sprintf("%d", i), map[string][]byte{"pkg": []byte(fmt.Sprintf("v-%d", i))})
		RecordSecretDataDigest(s)
	}
	key := secretDigestKey(s1)
	raw, ok := secretDigests.Load(key)
	if !ok {
		t.Fatal("expected history entry to exist before Forget")
	}
	hist, ok := raw.(*secretDigestHistory)
	if !ok {
		t.Fatalf("expected *secretDigestHistory, got %T", raw)
	}
	hist.mu.Lock()
	gotLen := len(hist.entries)
	firstRV := hist.entries[0].resourceVersion
	lastRV := hist.entries[gotLen-1].resourceVersion
	hist.mu.Unlock()
	if gotLen != maxSecretDigestHistory {
		t.Fatalf("history len = %d, want %d", gotLen, maxSecretDigestHistory)
	}
	if firstRV != "4" || lastRV != "7" {
		t.Fatalf("unexpected retained RV window [%s..%s], want [4..7]", firstRV, lastRV)
	}

	// Forget removes all tracking for the UID.
	ForgetSecretDataDigest(s3)
	if _, ok := secretDigests.Load(key); ok {
		t.Fatal("expected ForgetSecretDataDigest to remove UID entry")
	}
}

func TestSecretDataDigestConcurrent(t *testing.T) {
	t.Parallel()
	const workers = 16
	uid := types.UID("uid-concurrent")
	t.Cleanup(func() {
		ForgetSecretDataDigest(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{UID: uid}})
	})

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(id int) {
			defer wg.Done()
			for step := range 20 {
				rv := fmt.Sprintf("%d-%d", id, step)
				s := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "pkg", Namespace: "ns", UID: uid, ResourceVersion: rv},
					Data:       map[string][]byte{"k": []byte(rv)},
				}
				RecordSecretDataDigest(s)
				s.Data = nil
				_ = SecretDataDigestChanged(s, s)
			}
		}(i)
	}
	wg.Wait()
}
