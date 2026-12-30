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

package apply

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const labelIntentLedger = "middleware.cn/field-history"
const AnnotationResourceIntentOperation = "middleware.cn/resource-intent-operation"

// Versioned independently from the v2 field semantics in the payload. Old writers
// reject the mutable Secret. Its name binds one target lifetime to one owner/source.
func intentLedgerName(owner client.Object, target *unstructured.Unstructured, configuration string) string {
	id := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s", owner.GetUID(), configuration, target.GetUID(), target.GetNamespace(), target.GetName())
	return fmt.Sprintf("opensaola-history-%x", sha256.Sum256([]byte(id)))
}

type intentAttempt struct {
	// The pre-image ignores status and server metadata. A rejected submit or a
	// byte-equivalent business object is safe to replan after the RV fence.
	BeforeDigest      string `json:"beforeDigest,omitempty"`
	Rejected          bool   `json:"rejected,omitempty"`
	ID                string `json:"id"`
	AtomicWithdrawals bool   `json:"atomicWithdrawals,omitempty"`
	// A matching operation on the target proves the atomic value was submitted
	// with its released keys omitted. Keep that evidence if a retry is prepared
	// but stops before it reaches the target.
	AtomicReleaseOperation string                `json:"atomicReleaseOperation,omitempty"`
	Deletions              []StoredDeletionCheck `json:"deletions,omitempty"`
	NamedEmptyLists        [][]string            `json:"namedEmptyLists,omitempty"`
}

func isIntentLedger(secret *corev1.Secret) bool {
	return secret != nil && secret.Labels[labelIntentLedger] == "v1"
}
func ledgerPending(secret *corev1.Secret) bool {
	return isIntentLedger(secret) && secret.Annotations[AnnotationResourceIntentOperation] != ""
}

func newIntentCandidate(owner client.Object, live, input, effective *unstructured.Unstructured, configuration, hash string, preserved []string) *resourceIntent {
	r := &resourceIntent{Version: currentResourceIntentVersion, PublicationProtocol: intentPublicationProtocol, BaseResourceVersion: live.GetResourceVersion(), OwnerUID: owner.GetUID(), ResourceUID: live.GetUID(), Configuration: configuration, SchemaHash: DeclaredResourceIntentSchemaHash(hash), Desired: intentObject(input), Preserved: preserved}
	if effective != nil && !reflect.DeepEqual(r.Desired.Object, effective.Object) {
		r.Effective = intentObject(effective)
	}
	return r
}

func buildIntentLedger(owner client.Object, live *unstructured.Unstructured, candidate *resourceIntent) (*corev1.Secret, error) {
	ledger, err := buildResourceIntentSecret(owner, *candidate)
	if err != nil {
		return nil, err
	}
	ledger.Name = intentLedgerName(owner, live, candidate.Configuration)
	ledger.GenerateName = ""
	ledger.Immutable = nil
	ledger.Labels[labelIntentLedger] = "v1"
	ledger.Annotations = map[string]string{AnnotationResourceIntentOperation: candidate.Attempt.ID}
	return ledger, nil
}

func readIntentLedger(s *corev1.Secret, owner client.Object, live *unstructured.Unstructured, config string) (*resourceIntent, error) {
	ref := metav1.GetControllerOf(s)
	expected, err := intentOwnerReference(owner)
	if err != nil {
		return nil, err
	}
	if !isIntentLedger(s) || s.Name != intentLedgerName(owner, live, config) || s.Namespace != owner.GetNamespace() || s.DeletionTimestamp != nil || s.Type != corev1.SecretTypeOpaque || s.Immutable != nil && *s.Immutable || s.Labels[intentRecordLabel] != string(owner.GetUID()) || ref == nil || ref.UID != expected.UID || ref.Kind != expected.Kind || ref.Name != expected.Name || ref.APIVersion != expected.APIVersion {
		return nil, managedWriteBlocked("field history identity mismatch")
	}
	r, err := decodeResourceIntent(s.Data)
	if err != nil || r.Version != currentResourceIntentVersion || r.Desired == nil || r.Pause != nil || r.OwnerUID != owner.GetUID() || r.ResourceUID != live.GetUID() || r.Configuration != config || r.SchemaHash == "" || r.BaseResourceVersion == "" || r.PublicationProtocol != intentPublicationProtocol || !sameIntentResource(r.Desired.GroupVersionKind(), live.GroupVersionKind()) || client.ObjectKeyFromObject(r.Desired) != client.ObjectKeyFromObject(live) {
		return nil, managedWriteBlocked("invalid field history")
	}
	if r.Attempt == nil {
		if ledgerPending(s) || r.DeletionBase != nil {
			return nil, managedWriteBlocked("inconsistent confirmed field history")
		}
	} else {
		if r.Attempt.ID == "" || r.Attempt.ID != s.Annotations[AnnotationResourceIntentOperation] {
			return nil, managedWriteBlocked("inconsistent pending field history")
		}
		if r.DeletionBase != nil && r.DeletionBase.Attempt != nil {
			return nil, managedWriteBlocked("nested pending field history")
		}
		if _, err := effectiveResourceIntent(r, s); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func ledgerConflict(name string) error {
	return apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, name, fmt.Errorf("field transaction changed; recompute from fresh reads"))
}

// A CAS guards every change of candidate; a UID/RV guard independently fences
// the business write. Neither an annotation nor this process's memory is the
// sole means of recovering an operation after its target request loses a response.
func (w *ManagedResourceWriter) publishIntent(ctx context.Context, owner client.Object, live, after *unstructured.Unstructured, candidate, base *resourceIntent, previous *corev1.Secret, plan *DeclaredIntentMergeResult, converter managedfields.TypeConverter, check func() error) error {
	if live.GetUID() == "" || live.GetResourceVersion() == "" {
		return managedWriteBlocked("intent publication requires resource UID and resourceVersion")
	}
	checks, err := StoreDeletionChecks(plan.DeletionChecks)
	if err != nil {
		return err
	}
	candidate.Attempt = &intentAttempt{ID: string(uuid.NewUUID()), Deletions: checks, NamedEmptyLists: plan.NamedEmptyLists(), AtomicWithdrawals: true}
	if base != nil && base.atomicReleaseReceipt != "" {
		candidate.Attempt.AtomicReleaseOperation = base.atomicReleaseReceipt
	} else if len(plan.atomicReleases) > 0 {
		candidate.Attempt.AtomicReleaseOperation = candidate.Attempt.ID
	}
	// The previous *confirmed* intent is evidence, including on a schema
	// change. The planner independently decides whether it authorizes deletion.
	candidate.DeletionBase = base
	if base == nil {
		candidate.Attempt.BeforeDigest, err = businessDigest(live)
		if err != nil {
			return err
		}
	}
	if base != nil {
		candidate.PreviousSchemas = base.PreviousSchemas
		if base.versionSource != nil {
			candidate.DeletionBase = base.versionSource
		}
	}
	ledger, err := buildIntentLedger(owner, live, candidate)
	if err != nil {
		return err
	}
	name := ledger.Name
	submittedData := ledger.DeepCopy().Data
	if isIntentLedger(previous) {
		// Preserve unrelated Secret metadata, and never overwrite another candidate
		// based on a refreshed Secret version.
		ledgerData := ledger.Data
		ledger = previous.DeepCopy()
		ledger.Data = ledgerData
		if ledger.Annotations == nil {
			ledger.Annotations = map[string]string{}
		}
		ledger.Annotations[AnnotationResourceIntentOperation] = candidate.Attempt.ID
		err = w.Client.Update(ctx, ledger)
	} else {
		err = w.Client.Create(ctx, ledger)
		if apierrors.IsAlreadyExists(err) {
			return ledgerConflict(name)
		}
	}
	if err != nil {
		return fmt.Errorf("register field transaction: %w", err)
	}
	if _, err := readIntentLedger(ledger, owner, live, candidate.Configuration); err != nil {
		return err
	}
	if !reflect.DeepEqual(submittedData, ledger.Data) || ledger.Annotations[AnnotationResourceIntentOperation] != candidate.Attempt.ID {
		return managedWriteBlocked("field transaction was not persisted as submitted")
	}
	if err := w.checkIntentWriteOwner(ctx, owner, live, candidate.Configuration); err != nil {
		return err
	}
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	a := after.GetAnnotations()
	if a == nil {
		a = map[string]string{}
	}
	a[AnnotationResourceIntent] = name
	a[AnnotationResourceIntentOperation] = candidate.Attempt.ID
	after.SetAnnotations(a)
	if err := w.commitIntentPatch(ctx, live, after); err != nil {
		// A 409 or 422 did not commit this business PATCH. Remember that fact
		// under the same Secret RV. Never infer rejection from a timeout or a
		// failed pointer installation following a successful POST.
		if (apierrors.IsConflict(err) || apierrors.IsInvalid(err)) && !strings.HasPrefix(live.GetAnnotations()[AnnotationResourceIntentOperation], "create-") {
			candidate.Attempt.Rejected = true
			data, encodeErr := encodeResourceIntent(*candidate)
			if encodeErr != nil {
				return encodeErr
			}
			ledger.Data = data
			if updateErr := w.Client.Update(ctx, ledger); updateErr != nil {
				return fmt.Errorf("record rejected field transaction: %w", updateErr)
			}
		}
		return err
	}
	if after.GetUID() != live.GetUID() {
		return managedWriteBlocked("resource identity changed in write response")
	}
	if err := verifyIntentIdentity(owner, after, candidate.Desired, candidate.Configuration); err != nil {
		return err
	}
	if err := plan.Validate(converter, intentObject(after)); err != nil {
		return err
	}
	if after.GetAnnotations()[AnnotationResourceIntent] != name || after.GetAnnotations()[AnnotationResourceIntentOperation] != candidate.Attempt.ID {
		return managedWriteBlocked("resource intent receipt was not accepted")
	}
	if err := w.finishLedger(ctx, owner, live, ledger, candidate); err != nil {
		return err
	}
	if previous != nil && !isIntentLedger(previous) {
		w.discardIntentRecord(ctx, previous)
	}
	return nil
}

func (w *ManagedResourceWriter) finishLedger(ctx context.Context, owner client.Object, live *unstructured.Unstructured, ledger *corev1.Secret, candidate *resourceIntent) error {
	flat := *candidate
	flat.Attempt = nil
	flat.DeletionBase = nil
	flat.pendingDeletion = false
	data, err := encodeResourceIntent(flat)
	if err != nil {
		return err
	}
	old := ledger.DeepCopy()
	ledger.Data = data
	expectedData := ledger.DeepCopy().Data
	delete(ledger.Annotations, AnnotationResourceIntentOperation)
	if err := w.Client.Patch(ctx, ledger, client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("confirm field transaction: %w", err)
	}
	if !reflect.DeepEqual(expectedData, ledger.Data) || ledgerPending(ledger) {
		return managedWriteBlocked("field history confirmation was not accepted")
	}
	_, err = readIntentLedger(ledger, owner, live, candidate.Configuration)
	return err
}

func businessDigest(live *unstructured.Unstructured) (string, error) {
	raw, err := json.Marshal(intentObject(live).Object)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

func (w *ManagedResourceWriter) resolvePendingIntent(ctx context.Context, owner client.Object, live, desired *unstructured.Unstructured, converter managedfields.TypeConverter, hash string, history resourceHistory) (*resourceIntent, error) {
	base, err := w.historyForVersion(ctx, owner, converter, hash, history.confirmed, live, desired)
	if err != nil || history.pending == nil {
		return base, err
	}
	previous := history.secret
	if !isIntentLedger(previous) {
		return w.resolveLegacyPending(ctx, owner, converter, hash, live, desired, base, history.pending)
	}
	pending, err := w.historyForVersion(ctx, owner, converter, hash, history.pending, live, desired)
	if err != nil {
		return nil, fmt.Errorf("pending field topology migration: %w", err)
	}
	if err := w.verifyIntentSchema(ctx, owner, converter, hash, base, live, pending.Desired); err != nil {
		return nil, fmt.Errorf("pending field topology migration: %w", err)
	}
	if err := w.verifyIntentSchema(ctx, owner, converter, hash, pending, live, pending.Desired); err != nil {
		return nil, fmt.Errorf("pending field topology migration: %w", err)
	}
	// The original live read preceded the ledger read. Only a fresh observation
	// can prove a target resourceVersion fence was crossed.
	actual := live.DeepCopy()
	if err = w.Reader.Get(ctx, client.ObjectKeyFromObject(live), actual); err != nil {
		return nil, err
	}
	if actual.GetResourceVersion() != live.GetResourceVersion() || actual.GetUID() != live.GetUID() {
		return nil, ledgerConflict(previous.Name)
	}
	if live.GetResourceVersion() == pending.BaseResourceVersion {
		// A timed-out request may still commit. Expire its RV before replacing
		// the pending slot (including when the user withdrew the change).
		if err := w.checkIntentWriteOwner(ctx, owner, live, pending.Configuration); err != nil {
			return nil, err
		}
		fence := previous.DeepCopy()
		fence.UID = types.UID(pending.Attempt.ID)
		gc := ResourceIntentCollector{Client: w.Client, Reader: w.Reader}
		if err := gc.fencePublication(ctx, live, fence); err != nil {
			return nil, err
		}
		return nil, ledgerConflict(previous.Name)
	}
	checks, err := RestoreDeletionChecks(pending.Attempt.Deletions)
	if err != nil {
		return nil, err
	}
	// Older pending attempts relied on whole-value comparison for withdrawn
	// atomic children. Recover those obligations from the two immutable raw
	// snapshots before evaluating their receipt under projection semantics.
	if !pending.Attempt.AtomicWithdrawals && base != nil {
		var history *DeclaredIntentMergeResult
		if base.Version == 1 {
			history, err = PlanLegacyResourceIntentDeletions(converter, base.Desired, base.Desired, pending.Desired, nil)
		} else {
			history, err = PlanDeclaredResourceIntent(converter, base.Desired, base.Desired, pending.Desired, pending.Desired, nil)
		}
		if err != nil {
			return nil, err
		}
		checks = append(checks, history.atomicReleases...)
	}
	plan, err := NewDeclaredValidationPlan(converter, pending.Desired, checks, pending.Attempt.NamedEmptyLists...)
	if err != nil {
		return nil, err
	}
	operation := live.GetAnnotations()[AnnotationResourceIntentOperation]
	identityOK := verifyIntentIdentity(owner, live, pending.Desired, pending.Configuration) == nil
	if operation == pending.Attempt.ID && identityOK && plan.Validate(converter, intentObject(live)) == nil {
		if pending.versionSource != nil {
			if err := w.archiveCurrentSchema(ctx, owner, converter); err != nil {
				return nil, err
			}
		}
		if err := w.finishLedger(ctx, owner, live, previous, pending); err != nil {
			return nil, err
		}
		pending.Attempt = nil
		pending.versionSource = nil
		pending.DeletionBase = nil
		return pending, nil
	}
	// No target receipt and the RV was fenced by our own recovery, or a
	// competing write expired the original RV before any business write.
	fenced := live.GetLabels()[LabelResourceIntentGCFence] == pending.Attempt.ID
	next := intentObject(desired)
	sameDeclaration := reflect.DeepEqual(next.Object, pending.Desired.Object)
	if base != nil && sameDeclaration && identityOK && pending.Attempt.AtomicReleaseOperation != "" &&
		(operation == pending.Attempt.ID || operation == pending.Attempt.AtomicReleaseOperation) {
		// Only the released atomic keys may use this receipt on retry. Keep the
		// old confirmed baseline for every outstanding granular/whole deletion.
		retryBase := *base
		retryBase.atomicReleaseReceipt = operation
		return &retryBase, nil
	}
	if !fenced && !sameDeclaration {
		if identityOK && operation != pending.Attempt.ID {
			if pending.Attempt.Rejected {
				return base, nil
			}
			if pending.Attempt.BeforeDigest != "" {
				digest, err := businessDigest(live)
				if err != nil {
					return nil, err
				}
				if digest == pending.Attempt.BeforeDigest {
					return base, nil
				}
			}
		}
		// The POST succeeded, but the first pointer patch lost its RV race.
		// There is no confirmed history to withdraw. Replan from live without
		// promoting the unverified candidate or replaying its old patch.
		if base == nil && identityOK && pending.versionSource == nil &&
			len(checks) == 0 && pending.Attempt.AtomicReleaseOperation == "" &&
			strings.HasPrefix(operation, "create-") && live.GetAnnotations()[AnnotationResourceIntent] == "" &&
			canRetryInitialCreate(converter, plan, pending, live, next) {
			return nil, nil
		}
		if !previousProjectionSatisfied(converter, base, pending, live) {
			return nil, managedWriteBlocked("pending field transaction only partially verified; restore the previous or pending declaration before retrying")
		}
	}
	return base, nil
}

func canRetryInitialCreate(c managedfields.TypeConverter, plan *DeclaredIntentMergeResult, pending *resourceIntent, live, next *unstructured.Unstructured) bool {
	if pending.Configuration == "" {
		return onlyAddsIntentMetadata(pending.Desired, next)
	}

	// Only the live POST's field manager proves creation. Both the pending
	// attempt and the next inventory checkpoint may already be retries.
	current := live.GetAnnotations()
	old := pending.Desired.GetAnnotations()
	want := next.GetAnnotations()
	const writeID, uid = v1.AnnotationConfigurationWriteID, v1.AnnotationConfigurationUID
	if !HasConfigurationCreateReceipt(live, current[writeID]) || old[writeID] == "" || want[writeID] == "" ||
		old[v1.LabelConfigurations] != pending.Configuration || old[v1.AnnotationConfigurationOwnerUID] != string(pending.OwnerUID) {
		return false
	}

	// A package-local Configuration can acquire a UID once published to the
	// API. An existing UID must never be replaced or withdrawn on this path.
	if old[uid] != "" && old[uid] != want[uid] {
		return false
	}
	// A retry may already declare the UID while the original POST lacks it.
	if current[uid] != old[uid] && (current[uid] != "" || current[writeID] == old[writeID]) {
		return false
	}

	// Compare declarations exactly and verify the live projection. Normalize
	// only the checkpoint markers on private copies, preserving external fields.
	normalize := func(obj *unstructured.Unstructured) {
		a := obj.GetAnnotations()
		a[writeID] = old[writeID]
		if old[uid] == "" {
			delete(a, uid)
		} else {
			a[uid] = old[uid]
		}
		obj.SetAnnotations(a)
	}
	retry := next.DeepCopy()
	normalize(retry)
	observed := intentObject(live)
	normalize(observed)
	return reflect.DeepEqual(pending.Desired.Object, retry.Object) && plan.Validate(c, observed) == nil
}

// Compare the entire declared surface except for newly added metadata keys.
// In particular, dropping a key with an empty value is still a withdrawal.
func onlyAddsIntentMetadata(previous, next *unstructured.Unstructured) bool {
	contains := func(old, current map[string]string) bool {
		for key, value := range old {
			if got, ok := current[key]; !ok || got != value {
				return false
			}
		}
		return true
	}
	if !contains(previous.GetLabels(), next.GetLabels()) || !contains(previous.GetAnnotations(), next.GetAnnotations()) {
		return false
	}
	extended := previous.DeepCopy()
	extended.SetLabels(next.GetLabels())
	extended.SetAnnotations(next.GetAnnotations())
	return reflect.DeepEqual(extended.Object, next.Object)
}

// Accept a changed declaration after a failed mixed write only if even the
// candidate-only fields would already be absent under the confirmed baseline.
func previousProjectionSatisfied(c managedfields.TypeConverter, base, pending *resourceIntent, live *unstructured.Unstructured) bool {
	if base == nil {
		return false
	}
	liveInput := intentObject(live)
	p, err := PlanDeclaredResourceIntent(c, pending.Desired, liveInput, base.Desired, base.Desired, nil)
	if err != nil {
		return false
	}
	p.DeletionChecks = append(p.DeletionChecks, p.atomicReleases...)
	return p.Validate(c, liveInput) == nil
}

// An old v2 pending payload predates persisted checks. Reconstruct only the
// obligations justified by the original baseline and its topology.
func (w *ManagedResourceWriter) resolveLegacyPending(ctx context.Context, owner client.Object, c managedfields.TypeConverter, hash string, live, desired *unstructured.Unstructured, base, candidate *resourceIntent) (*resourceIntent, error) {
	candidate, err := w.historyForVersion(ctx, owner, c, hash, candidate, live, desired)
	if err != nil {
		return nil, err
	}
	if err := w.verifyIntentSchema(ctx, owner, c, hash, base, live, candidate.Desired); err != nil {
		return nil, fmt.Errorf("legacy pending field topology migration: %w", err)
	}
	if err := w.verifyIntentSchema(ctx, owner, c, hash, candidate, live, candidate.Desired); err != nil {
		return nil, fmt.Errorf("legacy pending field topology migration: %w", err)
	}
	before := base.Desired
	if base.Effective != nil {
		before = base.Effective
	}
	effective := candidate.Desired
	if candidate.Effective != nil {
		effective = candidate.Effective
	}
	var plan *DeclaredIntentMergeResult
	if base.Version == 1 {
		legacy, e := PlanLegacyResourceIntentDeletions(c, before, before, effective, nil)
		if e != nil {
			return nil, e
		}
		plan, err = NewDeclaredValidationPlan(c, candidate.Desired, append(legacy.DeletionChecks, legacy.atomicReleases...))
	} else {
		plan, err = PlanDeclaredResourceIntent(c, before, before, effective, candidate.Desired, nil)
	}
	if err != nil {
		return nil, err
	}
	plan.DeletionChecks = append(plan.DeletionChecks, plan.atomicReleases...)
	if plan.Validate(c, intentObject(live)) == nil {
		candidate.DeletionBase = nil
		if candidate.versionSource != nil {
			candidate.versionSource.DeletionBase = nil
		}
		return candidate, nil
	}
	if !reflect.DeepEqual(intentObject(desired).Object, candidate.Desired.Object) && !previousProjectionSatisfied(c, base, candidate, live) {
		return nil, managedWriteBlocked("legacy pending field transaction is only partially verified")
	}
	return base, nil
}
