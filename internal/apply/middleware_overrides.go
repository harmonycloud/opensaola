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
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	overrideSecretPrefix                   = "opensaola-overrides-"
	overrideRecordLabel                    = "middleware.cn/reconcile-overrides-for"
	overridePreparedRV                     = "middleware.cn/prepared-resource-version"
	overrideSecretType   corev1.SecretType = "middleware.cn/reconcile-overrides.v1"
	overrideDataKey                        = "overrides.json.zst"
)

// SyncMiddlewareReconcileOverrides imports v1.4 data on first use. Once the
// status pointer is published, only the referenced record can repair the mirror.
// Called before capturing a pause, rendering, rebuilding or publishing a primary.
func SyncMiddlewareReconcileOverrides(ctx context.Context, cli client.Client, mid *v1.Middleware) error {
	name := mid.Status.ReconcileOverridesSecret
	if name == "" {
		if mid.Spec.ReconcileOverrides == nil {
			return nil
		}
		return publishMiddlewareOverrides(ctx, cli, mid, mid.Spec.ReconcileOverrides)
	}
	raw, err := readOverrideRecord(ctx, cli, mid, name)
	if err != nil {
		return err
	}
	mirror, err := canonicalOverride(mid.Spec.ReconcileOverrides)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, mirror) {
		authoritative, err := decodeOverrideData(raw)
		if err != nil {
			return err
		}
		// Update replaces the whole mirror, including literal null deletion
		// markers inside specPatch. JSON Merge Patch would consume those nulls.
		next := mid.DeepCopy()
		next.Spec.ReconcileOverrides = authoritative
		if err := updateOverrideMirror(ctx, cli, next); err != nil {
			return fmt.Errorf("restore v1.4 override mirror: %w", err)
		}
		mid.ObjectMeta = next.ObjectMeta
		mid.Spec.ReconcileOverrides = authoritative
	}
	if mid.Spec.ReconcileOverrides == nil {
		// An interrupted withdrawal cannot re-import a stale nonempty mirror:
		// the null record stays authoritative until the mirror is also empty.
		return setOverrideReference(ctx, cli, mid, "")
	}
	return nil
}

// MiddlewareReconcileOverrides also serves render-only callers that have not
// run the controller's mirror repair. An active reference is never optional.
func MiddlewareReconcileOverrides(ctx context.Context, cli client.Client, mid *v1.Middleware) (*v1.ReconcileOverrides, error) {
	if mid.Status.ReconcileOverridesSecret == "" {
		return mid.Spec.ReconcileOverrides, nil
	}
	raw, err := readOverrideRecord(ctx, cli, mid, mid.Status.ReconcileOverridesSecret)
	if err != nil {
		return nil, err
	}
	return decodeOverrideData(raw)
}

func decodeOverrideData(raw []byte) (*v1.ReconcileOverrides, error) {
	var overrides *v1.ReconcileOverrides
	if err := json.Unmarshal(raw, &overrides); err != nil {
		return nil, fmt.Errorf("invalid override Secret payload")
	}
	return overrides, nil
}

func updateOverrideMirror(ctx context.Context, cli client.Client, mid *v1.Middleware) error {
	expected, err := canonicalOverride(mid.Spec.ReconcileOverrides)
	if err != nil {
		return err
	}
	if err := cli.Update(ctx, mid); err != nil {
		return err
	}
	// Read into a fresh object: a client decoding the response into the
	// request can retain fields that admission or the installed CRD omitted.
	stored := &v1.Middleware{}
	if err := ManagedResourceReader(cli).Get(ctx, client.ObjectKeyFromObject(mid), stored); err != nil {
		return err
	}
	if stored.UID != mid.UID || stored.Generation != mid.Generation || stored.Status.ReconcileOverridesSecret != mid.Status.ReconcileOverridesSecret {
		return fmt.Errorf("Middleware changed before its override mirror could be verified")
	}
	actual, err := canonicalOverride(stored.Spec.ReconcileOverrides)
	if err != nil || !bytes.Equal(actual, expected) {
		return fmt.Errorf("Middleware did not retain the v1.4 override mirror")
	}
	return nil
}

// Each preparation belongs to exactly one owner resourceVersion. Publishing
// it with the same RV means a stale writer cannot attach a collected record.
func publishMiddlewareOverrides(ctx context.Context, cli client.Client, mid *v1.Middleware, overrides *v1.ReconcileOverrides) error {
	if mid.Status.ReconcileOverridesSecret == "" && mid.Spec.ReconcileOverrides == nil && overrides == nil {
		return nil
	}
	if mid.UID == "" || mid.ResourceVersion == "" {
		return fmt.Errorf("override publication requires a persisted Middleware identity")
	}
	raw, err := canonicalOverride(overrides)
	if err != nil {
		return err
	}
	if current := mid.Status.ReconcileOverridesSecret; current != "" {
		published, err := readOverrideRecord(ctx, cli, mid, current)
		if err != nil || bytes.Equal(published, raw) {
			return err
		}
	}
	name := overrideRecordName(mid.UID, mid.ResourceVersion, raw)
	ref, err := intentOwnerReference(mid)
	if err != nil {
		return err
	}
	encoder, err := intentEncoder()
	if err != nil {
		return err
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: mid.Namespace,
			Labels:          map[string]string{overrideRecordLabel: string(mid.UID)},
			Annotations:     map[string]string{overridePreparedRV: mid.ResourceVersion},
			OwnerReferences: []metav1.OwnerReference{ref}},
		Type: overrideSecretType, Immutable: ptr.To(true),
		Data: map[string][]byte{overrideDataKey: encoder.EncodeAll(raw, nil)},
	}
	if err := cli.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("prepare override Secret %s: %w", name, err)
	}
	verified, err := readOverrideRecord(ctx, cli, mid, name)
	if err != nil {
		return err
	}
	if !bytes.Equal(verified, raw) {
		return fmt.Errorf("override Secret %s did not retain the prepared record", name)
	}
	return setOverrideReference(ctx, cli, mid, name)
}

func setOverrideReference(ctx context.Context, cli client.Client, mid *v1.Middleware, name string) error {
	next := mid.DeepCopy()
	next.Status.ReconcileOverridesSecret = name
	if err := cli.Status().Update(ctx, next); err != nil {
		return fmt.Errorf("publish override Secret reference: %w", err)
	}
	stored := &v1.Middleware{}
	if err := ManagedResourceReader(cli).Get(ctx, client.ObjectKeyFromObject(mid), stored); err != nil {
		return err
	}
	if stored.UID != mid.UID || stored.Generation != mid.Generation || stored.DeletionTimestamp != nil {
		return fmt.Errorf("Middleware changed before its override reference could be verified")
	}
	if stored.Status.ReconcileOverridesSecret != name {
		return fmt.Errorf("Middleware CRD did not retain status.reconcileOverridesSecret; install the matching CRD")
	}
	mid.ResourceVersion = next.ResourceVersion
	mid.Status.ReconcileOverridesSecret = name
	return nil
}

func readOverrideRecord(ctx context.Context, cli client.Client, mid *v1.Middleware, name string) ([]byte, error) {
	if !strings.HasPrefix(name, overrideSecretPrefix) {
		return nil, fmt.Errorf("invalid override Secret reference")
	}
	secret := &corev1.Secret{}
	if err := ManagedResourceReader(cli).Get(ctx, client.ObjectKey{Namespace: mid.Namespace, Name: name}, secret); err != nil {
		return nil, fmt.Errorf("read override Secret %s: %w", name, err)
	}
	return verifiedOverrideData(secret, mid)
}

func verifiedOverrideData(secret *corev1.Secret, mid *v1.Middleware) ([]byte, error) {
	ref := metav1.GetControllerOf(secret)
	rv := secret.Annotations[overridePreparedRV]
	if mid.UID == "" || ref == nil || ref.UID != mid.UID || ref.Name != mid.Name ||
		ref.Kind != "Middleware" || ref.APIVersion != v1.GroupVersion.String() ||
		secret.Namespace != mid.Namespace || secret.Labels[overrideRecordLabel] != string(mid.UID) ||
		secret.Type != overrideSecretType || !ptr.Deref(secret.Immutable, false) || secret.DeletionTimestamp != nil || rv == "" {
		return nil, fmt.Errorf("invalid ownership or metadata of override Secret %s", secret.Name)
	}
	decoder, err := intentDecoder()
	if err != nil {
		return nil, err
	}
	data, err := decoder.DecodeAll(secret.Data[overrideDataKey], nil)
	if err != nil || !json.Valid(data) || secret.Name != overrideRecordName(mid.UID, rv, data) {
		return nil, fmt.Errorf("invalid contents of override Secret %s", secret.Name)
	}
	return data, nil
}

func overrideRecordName(uid types.UID, rv string, data []byte) string {
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "%s\x00%s\x00", uid, rv)
	_, _ = hash.Write(data)
	return fmt.Sprintf("%s%x", overrideSecretPrefix, hash.Sum(nil)[:20])
}

// Kubernetes can reorder keys in RawExtensions. Canonicalize without a
// float64 conversion so large integers and explicit JSON nulls round-trip.
func canonicalOverride(overrides *v1.ReconcileOverrides) ([]byte, error) {
	raw, err := json.Marshal(overrides)
	if err != nil {
		return nil, fmt.Errorf("cannot encode reconcile override")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var normalized any
	if err := dec.Decode(&normalized); err != nil {
		return nil, fmt.Errorf("invalid reconcile override")
	}
	return json.Marshal(normalized)
}

// Only the preparation's exact owner RV may publish it. With a newer RV
// and a different active reference, no delayed publisher can reattach it.
func (c *ResourceIntentCollector) collectMiddlewareOverrides(ctx context.Context, secret *corev1.Secret) (bool, error) {
	ref := metav1.GetControllerOf(secret)
	if ref == nil || ref.Kind != "Middleware" || ref.APIVersion != v1.GroupVersion.String() || ref.Name == "" ||
		secret.UID == "" || secret.ResourceVersion == "" {
		return false, fmt.Errorf("invalid override Secret collection identity")
	}
	mid := &v1.Middleware{}
	err := c.Reader.Get(ctx, client.ObjectKey{Namespace: secret.Namespace, Name: ref.Name}, mid)
	if err != nil || mid.UID != ref.UID || mid.DeletionTimestamp != nil {
		return false, client.IgnoreNotFound(err) // Kubernetes collects deleted owners.
	}
	if mid.Status.ReconcileOverridesSecret == secret.Name || mid.ResourceVersion == secret.Annotations[overridePreparedRV] {
		return false, nil
	}
	if _, err := verifiedOverrideData(secret, mid); err != nil {
		return false, err
	}
	return c.deleteRecord(ctx, secret)
}
