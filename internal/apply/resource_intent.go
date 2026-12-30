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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	jsonpatch "gomodules.xyz/jsonpatch/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
	"sigs.k8s.io/structured-merge-diff/v6/typed"
	"sigs.k8s.io/structured-merge-diff/v6/value"
)

// Only record identifiers are stored in public resource metadata. Rendered credentials
// must never be copied into annotations, Events, or logs.
const AnnotationResourceIntent = "middleware.cn/resource-intent"
const LabelResourceIntentGCFence = "middleware.cn/resource-intent-gc-fence"
const intentRecordLabel = "middleware.cn/resource-intent-record"
const intentPublicationProtocol = 1

// Version 2 separates declared writes from historical deletion evidence and
// adds named-list composition inside schema-free resource subtrees.
const currentResourceIntentVersion = 2

func supportedResourceIntentVersion(version int) bool {
	return version == 1 || version == currentResourceIntentVersion
}

type resourceIntent struct {
	Version             int                        `json:"version"`
	PublicationProtocol int                        `json:"publicationProtocol,omitempty"`
	BaseResourceVersion string                     `json:"baseResourceVersion,omitempty"`
	OwnerUID            types.UID                  `json:"ownerUID"`
	ResourceUID         types.UID                  `json:"resourceUID"`
	Configuration       string                     `json:"configuration,omitempty"`
	SchemaHash          string                     `json:"schemaHash,omitempty"`
	Desired             *unstructured.Unstructured `json:"desired"`
	Effective           *unstructured.Unstructured `json:"effective,omitempty"`
	Preserved           []string                   `json:"preserved,omitempty"`
	// Retain the verified topology for older API versions still referenced by field managers or adopted patches.
	PreviousSchemas map[string]string `json:"previousSchemas,omitempty"`
	versionSource   *resourceIntent   // original confirmed history until the cross-version write has a receipt
	// DeletionBase keeps the previous successful declaration until the candidate
	// is verified. Legacy immutable records used an annotation for confirmation.
	DeletionBase *resourceIntent `json:"deletionBase,omitempty"`
	// Set only while reading an unconfirmed record; never serialized.
	pendingDeletion      bool
	atomicReleaseReceipt string         // preceding verified business write for a retry of the same declaration
	Attempt              *intentAttempt `json:"attempt,omitempty"`
	// Pause distinguishes an observed pause baseline from a rendered intent.
	Pause *reconcilePauseData `json:"pause,omitempty"`
}

func (r *resourceIntent) matchesSchema(hash string) bool {
	if r.Version == 1 {
		return r.SchemaHash == hash
	}
	return r.Version == currentResourceIntentVersion && r.SchemaHash == DeclaredResourceIntentSchemaHash(hash)
}

// intentObject defines the writable surface. Lifecycle metadata is handled by
// the existing ownership code, not interpreted as template field deletions.
func intentObject(obj *unstructured.Unstructured) *unstructured.Unstructured {
	result := cleanApplyObject(obj)
	// stringData is a write-only convenience API. Persist its canonical data
	// representation so later removals refer to the actual Secret fields.
	if result.GetAPIVersion() == "v1" && result.GetKind() == "Secret" {
		if values, ok := result.Object["stringData"].(map[string]any); ok {
			data, _ := result.Object["data"].(map[string]any)
			if data == nil {
				data = map[string]any{}
			}
			for key, value := range values {
				if str, ok := value.(string); ok {
					data[key] = base64.StdEncoding.EncodeToString([]byte(str))
				}
			}
			result.Object["data"] = data
			delete(result.Object, "stringData")
		}
	}
	metadata := map[string]any{"name": obj.GetName()}
	if obj.GetNamespace() != "" {
		metadata["namespace"] = obj.GetNamespace()
	}
	if labels := result.GetLabels(); len(labels) > 0 {
		metadata["labels"] = stringMapJSON(labels)
	}
	if annotations := result.GetAnnotations(); len(annotations) > 0 {
		metadata["annotations"] = stringMapJSON(annotations)
	}
	result.Object["metadata"] = metadata
	return result
}

func stringMapJSON(input map[string]string) map[string]any {
	out := make(map[string]any, len(input))
	for key, value := range input {
		out[key] = value
	}
	return out
}

func (w *ManagedResourceWriter) preflightResourceIntent(ctx context.Context, owner client.Object, desired *unstructured.Unstructured, configuration string) error {
	converter, hash, err := w.IntentSchemas.Resolve(ctx, desired.GroupVersionKind())
	if err != nil {
		return err
	}
	input := intentObject(desired)
	_, err = converter.ObjectToTyped(input)
	if err != nil {
		return formatSchemaValidationError("rendered intent does not match the resource schema", err)
	}
	if err := w.archiveCurrentSchema(ctx, owner, converter); err != nil {
		return err
	}
	// Validate both the resource and its compressed record with the API server.
	// Defaults may require Desired and Effective; the record has no application
	// size ceiling, and Kubernetes validates the actual stored Secret payload.
	preview := cleanApplyObject(desired)
	if err := w.Client.Create(ctx, preview, w.createFieldOwner(preview), client.DryRunAll); err != nil {
		return err
	}
	accepted := intentObject(preview)
	if err := ValidateDeclaredResourceIntent(converter, input, accepted); err != nil {
		return err
	}
	effective, err := CaptureResourceIntentDefaults(converter, input, input, input, accepted)
	if err != nil {
		return err
	}
	record := resourceIntent{Version: currentResourceIntentVersion, PublicationProtocol: intentPublicationProtocol, BaseResourceVersion: "18446744073709551615", OwnerUID: owner.GetUID(), ResourceUID: "00000000-0000-0000-0000-000000000000", Configuration: configuration, SchemaHash: DeclaredResourceIntentSchemaHash(hash), Desired: input}
	if !reflect.DeepEqual(input.Object, effective.Object) {
		record.Effective = effective
	}
	preview.SetUID(record.ResourceUID)
	record.Attempt = &intentAttempt{ID: string(uuid.NewUUID())}
	secret, err := buildIntentLedger(owner, preview, &record)
	if err != nil {
		return err
	}
	if err := w.Client.Create(ctx, secret, client.FieldOwner(v1.FieldOwner), client.DryRunAll); err != nil {
		return fmt.Errorf("validate resource intent Secret: %w", err)
	}
	return nil
}

// A snapshot is authority only for a resource belonging to this exact lifecycle.
// A matching name or generic field-manager name is never sufficient.
func verifyIntentIdentity(owner client.Object, live, desired *unstructured.Unstructured, configuration string) error {
	if configuration == "" {
		return VerifyManagedIdentity(owner, live)
	}
	if owner.GetUID() == "" || live.GetUID() == "" || live.GetDeletionTimestamp() != nil {
		return managedIdentityError(owner, live, configuration, "invalid configuration resource identity: owner UID=%q, resource UID=%q, resource deleting=%t",
			owner.GetUID(), live.GetUID(), live.GetDeletionTimestamp() != nil)
	}
	annotations := live.GetAnnotations()
	if annotations[v1.LabelConfigurations] != configuration {
		return managedIdentityError(owner, live, configuration, "%s",
			identityMarkerMismatch("annotation", v1.LabelConfigurations, annotations[v1.LabelConfigurations], configuration))
	}
	if ref := metav1.GetControllerOf(live); ref != nil {
		if err := VerifyManagedIdentity(owner, live); err != nil {
			return fmt.Errorf("%w; configuration=%q", err, configuration)
		}
		if uid := annotations[v1.AnnotationConfigurationOwnerUID]; uid != "" && uid != string(owner.GetUID()) {
			return managedIdentityError(owner, live, configuration, "%s",
				identityMarkerMismatch("annotation", v1.AnnotationConfigurationOwnerUID, uid, string(owner.GetUID())))
		}
		return nil
	}
	// Cross-namespace, cluster-scoped and orphan resources cannot rely on a
	// namespaced controller reference. Configuration NAME denotes the logical
	// source even when that cluster-scoped Configuration has been recreated.
	if live.GetLabels()[v1.LabelApp] != owner.GetName() || annotations[v1.AnnotationConfigurationOwnerUID] != string(owner.GetUID()) {
		var mismatches []string
		if app := live.GetLabels()[v1.LabelApp]; app != owner.GetName() {
			mismatches = append(mismatches, identityMarkerMismatch("label", v1.LabelApp, app, owner.GetName()))
		}
		if uid := annotations[v1.AnnotationConfigurationOwnerUID]; uid != string(owner.GetUID()) {
			mismatches = append(mismatches, identityMarkerMismatch("annotation", v1.AnnotationConfigurationOwnerUID, uid, string(owner.GetUID())))
		}
		return managedIdentityError(owner, live, configuration, "%s", strings.Join(mismatches, "; "))
	}
	return nil
}

// A single read supplies the last confirmed declaration, any pending write,
// and the Secret version used for optimistic concurrency.
type resourceHistory struct {
	confirmed *resourceIntent
	pending   *resourceIntent
	secret    *corev1.Secret
}

func (w *ManagedResourceWriter) loadResourceIntent(ctx context.Context, owner client.Object, live *unstructured.Unstructured, configuration string) (*resourceIntent, *corev1.Secret, error) {
	history, err := w.loadResourceHistory(ctx, owner, live, configuration, false)
	return history.confirmed, history.secret, err
}

// Adoption can encounter an old owner's pointer. Only history for this exact
// owner and target lifetime is eligible for use as deletion evidence.
func (w *ManagedResourceWriter) loadResourceHistory(ctx context.Context, owner client.Object, live *unstructured.Unstructured, configuration string, adopting bool) (resourceHistory, error) {
	stable := &corev1.Secret{}
	key := client.ObjectKey{Namespace: owner.GetNamespace(), Name: intentLedgerName(owner, live, configuration)}
	if err := w.Reader.Get(ctx, key, stable); err == nil {
		rec, err := readIntentLedger(stable, owner, live, configuration)
		if err != nil {
			return resourceHistory{}, err
		}
		if rec.Attempt != nil {
			return resourceHistory{confirmed: rec.DeletionBase, pending: rec, secret: stable}, nil
		}
		return resourceHistory{confirmed: rec, secret: stable}, nil
	} else if !apierrors.IsNotFound(err) {
		return resourceHistory{}, err
	}
	name := live.GetAnnotations()[AnnotationResourceIntent]
	if name == "" {
		return resourceHistory{}, nil
	}
	secret := &corev1.Secret{}
	if err := w.Reader.Get(ctx, client.ObjectKey{Namespace: owner.GetNamespace(), Name: name}, secret); err != nil {
		if adopting && name != key.Name && apierrors.IsNotFound(err) {
			return resourceHistory{}, nil
		}
		return resourceHistory{}, fmt.Errorf("read resource intent record %s: %w", name, err)
	}
	if adopting && !metav1.IsControlledBy(secret, owner) {
		return resourceHistory{}, nil
	}
	if secret.Immutable == nil || !*secret.Immutable || secret.Labels[intentRecordLabel] != string(owner.GetUID()) || secret.DeletionTimestamp != nil {
		return resourceHistory{}, managedWriteBlocked("invalid resource intent record")
	}
	ref := metav1.GetControllerOf(secret)
	expected, err := intentOwnerReference(owner)
	if err != nil {
		return resourceHistory{}, err
	}
	if ref == nil || ref.UID != expected.UID || ref.Name != expected.Name || ref.Kind != expected.Kind || ref.APIVersion != expected.APIVersion {
		return resourceHistory{}, managedWriteBlocked("resource intent record owner mismatch")
	}
	record, err := decodeResourceIntent(secret.Data)
	if err != nil || !supportedResourceIntentVersion(record.Version) || record.Desired == nil || record.Pause != nil {
		return resourceHistory{}, managedWriteBlocked("invalid resource intent record data")
	}
	if record.OwnerUID != owner.GetUID() || record.ResourceUID != live.GetUID() || record.Configuration != configuration || !sameIntentResource(record.Desired.GroupVersionKind(), live.GroupVersionKind()) || client.ObjectKeyFromObject(record.Desired) != client.ObjectKeyFromObject(live) {
		return resourceHistory{}, managedWriteBlocked("resource intent record identity mismatch")
	}
	effective, err := effectiveResourceIntent(record, secret)
	if err != nil {
		return resourceHistory{}, err
	}
	history := resourceHistory{confirmed: effective, secret: secret}
	if effective.pendingDeletion {
		history.pending = record
	}
	return history, nil
}

func intentOwnerReference(owner client.Object) (metav1.OwnerReference, error) {
	kind := ""
	switch owner.(type) {
	case *v1.Middleware:
		kind = "Middleware"
	case *v1.MiddlewareOperator:
		kind = "MiddlewareOperator"
	default:
		return metav1.OwnerReference{}, managedWriteBlocked("unsupported intent owner")
	}
	controller := true
	return metav1.OwnerReference{APIVersion: v1.GroupVersion.String(), Kind: kind, Name: owner.GetName(), UID: owner.GetUID(), Controller: &controller}, nil
}

func (w *ManagedResourceWriter) checkIntentWriteOwner(ctx context.Context, owner client.Object, live *unstructured.Unstructured, configuration string) error {
	fresh, err := w.freshWriteOwner(ctx, owner)
	if err != nil {
		return err
	}
	return w.verifyObservedSpecForWrite(ctx, fresh, live, configuration)
}

func buildResourceIntentSecret(owner client.Object, record resourceIntent) (*corev1.Secret, error) {
	data, err := encodeResourceIntent(record)
	if err != nil {
		return nil, err
	}
	ref, err := intentOwnerReference(owner)
	if err != nil {
		return nil, err
	}
	immutable := true
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{GenerateName: "opensaola-intent-", Namespace: owner.GetNamespace(), Labels: map[string]string{intentRecordLabel: string(owner.GetUID())}, OwnerReferences: []metav1.OwnerReference{ref}}, Immutable: &immutable, Type: corev1.SecretTypeOpaque, Data: data}
	return secret, nil
}

func (w *ManagedResourceWriter) discardIntentRecord(ctx context.Context, secret *corev1.Secret) {
	if secret == nil {
		return
	}
	uid, rv := secret.UID, secret.ResourceVersion
	if err := w.Client.Delete(ctx, secret, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}}); err != nil && !apierrors.IsNotFound(err) {
		log.FromContext(ctx).Error(err, "resource intent record cleanup deferred to background collection", "record", secret.Name)
	}
}

// During recovery, an existing GET result may include independent fields. Only
// the response to this writer's own creation provides evidence of API defaults.
func (w *ManagedResourceWriter) initializeResourceIntent(ctx context.Context, owner client.Object, live, desired *unstructured.Unstructured, configuration string, createdResponse bool) error {
	if err := verifyIntentIdentity(owner, live, desired, configuration); err != nil {
		return err
	}
	converter, hash, err := w.IntentSchemas.Resolve(ctx, desired.GroupVersionKind())
	if err != nil {
		return err
	}
	if err := w.archiveCurrentSchema(ctx, owner, converter); err != nil {
		return err
	}
	input := intentObject(desired)
	liveInput := intentObject(live)
	plan, err := PlanDeclaredResourceIntent(converter, nil, liveInput, input, input, nil)
	if err != nil {
		return err
	}
	effective := input
	if createdResponse {
		effective, err = CaptureResourceIntentDefaults(converter, input, input, input, liveInput)
		if err != nil {
			return err
		}
	}
	current := live.DeepCopy()
	for attempt := 0; attempt < 5; attempt++ {
		if err = verifyIntentIdentity(owner, current, desired, configuration); err != nil {
			return err
		}
		if err = plan.Validate(converter, intentObject(current)); err != nil {
			return err
		}
		history, err := w.loadResourceHistory(ctx, owner, current, configuration, false)
		if err != nil {
			return err
		}
		base, err := w.resolvePendingIntent(ctx, owner, current, desired, converter, hash, history)
		if err == nil && base != nil {
			return nil
		}
		if err == nil {
			candidate := newIntentCandidate(owner, current, input, effective, configuration, hash, nil)
			err = w.publishIntent(ctx, owner, current, current.DeepCopy(), candidate, base, history.secret, plan, converter, nil)
		}
		if !apierrors.IsConflict(err) {
			return err
		}
		if err = w.Reader.Get(ctx, client.ObjectKeyFromObject(live), current); err != nil {
			return err
		}
		if current.GetUID() != live.GetUID() {
			return managedWriteBlocked("resource replaced before history initialization")
		}
	}
	return managedWriteBlocked("resource changed during history initialization")
}

func (w *ManagedResourceWriter) foreignApplyFields(ctx context.Context, owner client.Object, live *unstructured.Unstructured, record *resourceIntent, converter managedfields.TypeConverter) (*fieldpath.Set, error) {
	protected := fieldpath.NewSet()
	for _, entry := range live.GetManagedFields() {
		if entry.Operation != metav1.ManagedFieldsOperationApply || entry.Manager == v1.FieldOwner || entry.Subresource != "" {
			continue
		}
		if entry.FieldsType != "FieldsV1" || entry.FieldsV1 == nil {
			return nil, managedWriteBlocked("cannot interpret external Apply field ownership in current API version")
		}
		fields := fieldpath.NewSet()
		if err := fields.FromJSON(bytes.NewReader(entry.FieldsV1.Raw)); err != nil {
			return nil, managedWriteBlocked("invalid external Apply fields")
		}
		if entry.APIVersion != live.GetAPIVersion() {
			if err := w.verifyForeignVersion(ctx, owner, live, record, entry.APIVersion, converter, fields); err != nil {
				return nil, err
			}
		}
		protected = protected.Union(fields)
	}
	return protected, nil
}

func (w *ManagedResourceWriter) reconcileResourceIntent(ctx context.Context, owner client.Object, live, desired *unstructured.Unstructured, configuration string, adopting bool) (retErr error) {
	if !adopting {
		if err := verifyIntentIdentity(owner, live, desired, configuration); err != nil {
			return err
		}
	}
	converter, schemaHash, err := w.IntentSchemas.Resolve(ctx, desired.GroupVersionKind())
	if err != nil {
		return err
	}
	history, err := w.loadResourceHistory(ctx, owner, live, configuration, adopting)
	if err != nil {
		return err
	}
	base := history.confirmed
	migrating := base != nil && (base.Desired.GroupVersionKind() != live.GroupVersionKind() || !base.matchesSchema(schemaHash))
	defer func() {
		if migrating && retErr != nil {
			retErr = fmt.Errorf("field topology migration: %w", retErr)
		}
	}()
	record, err := w.resolvePendingIntent(ctx, owner, live, desired, converter, schemaHash, history)
	if err != nil {
		return err
	}
	schemaRebase := record != nil && record.Desired.GroupVersionKind() == live.GroupVersionKind() && !record.matchesSchema(schemaHash) && !intentHasPendingDeletion(record)
	migrating = migrating || record != nil && !record.matchesSchema(schemaHash)
	if err := w.verifyIntentSchema(ctx, owner, converter, schemaHash, record, live, desired); err != nil {
		return err
	}
	if err := w.archiveCurrentSchema(ctx, owner, converter); err != nil {
		return err
	}
	input := intentObject(desired)
	if _, err := converter.ObjectToTyped(input); err != nil {
		return formatSchemaValidationError("rendered intent does not match the resource schema", err)
	}
	var before *unstructured.Unstructured
	effectiveInput := input
	protected := fieldpath.NewSet()
	if record != nil {
		protected, err = w.foreignApplyFields(ctx, owner, live, record, converter)
		if err != nil {
			return err
		}
		if !schemaRebase {
			before = record.Desired
			if record.Effective != nil {
				before = record.Effective
			}
			effectiveInput, err = CarryResourceIntentDefaults(converter, record.Desired, before, input)
			if err != nil {
				return err
			}
		}
	}
	mode := declaredUpdate
	if record != nil && record.atomicReleaseReceipt != "" {
		mode = retryAfterAtomicRelease
	}
	liveInput := intentObject(live)
	var approval *FieldConflict
	review := conflictReview{owner: owner, live: live, desired: input, configuration: configuration, schemaHash: schemaHash, base: record}
	// Retry planning at most once with precisely the reviewed withdrawal.
	var plan *DeclaredIntentMergeResult
	for {
		mergeLive := liveInput
		baseline := before
		var legacy *DeclaredIntentMergeResult
		if record != nil && record.Version == 1 && !schemaRebase {
			// Only the historical policy may authorize v1 withdrawals.
			legacy, err = planLegacyResourceIntentDeletions(converter, baseline, mergeLive, effectiveInput, protected, mode)
			if err != nil {
				return err
			}
			baseline, mergeLive = nil, legacy.Object
		}
		plan, err = planDeclaredResourceIntent(converter, baseline, mergeLive, effectiveInput, input, protected, mode)
		if err != nil {
			return err
		}
		if legacy != nil {
			plan.BlockedDeletions = append(plan.BlockedDeletions, legacy.BlockedDeletions...)
			plan.PreservedExternal = append(plan.PreservedExternal, legacy.PreservedExternal...)
			plan.DeletionChecks = append(plan.DeletionChecks, legacy.DeletionChecks...)
			plan.atomicReleases = append(plan.atomicReleases, legacy.atomicReleases...)
		}
		if blocked := plan.DeletionConflictError(); blocked != nil {
			if approval != nil || adopting {
				return blocked
			}
			before, approval, err = review.resolveDeletion(converter, before, plan, blocked)
			if err != nil {
				return err
			}
			continue
		}
		proof := record
		if approval != nil {
			copy := *record
			copy.Desired = before
			proof = &copy
		}
		if err := w.preserveAtomicFields(ctx, owner, converter, plan, mergeLive, proof, schemaRebase); err != nil {
			var loss *atomicFieldLoss
			if errors.As(err, &loss) {
				return review.describe(err, loss.path, "Replace")
			}
			return err
		}
		break
	}
	// Verify a retained field on both dry-run and the actual write without
	// adding the field to the next declaration.
	if approval != nil && approval.retained != nil {
		plan.assertions = append(plan.assertions, *approval.retained)
	}
	merged := plan.Object
	preserved := plan.PreservedExternal
	if err := plan.Validate(converter, merged); err != nil {
		return err
	}
	for _, path := range preserved {
		reportIntentPreserved(ctx, owner, live, "external or ambiguous field retained: "+path)
	}
	// Carry system and lifecycle metadata from live. The merge only authors the
	// rendered business surface and labels/annotations.
	after := live.DeepCopy()
	for key := range liveInput.Object {
		if key != "metadata" && key != "apiVersion" && key != "kind" {
			delete(after.Object, key)
		}
	}
	for key, value := range merged.Object {
		if key != "metadata" {
			after.Object[key] = value
		}
	}
	annotations := after.GetAnnotations()
	for key := range liveInput.GetAnnotations() {
		delete(annotations, key)
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	for key, value := range merged.GetAnnotations() {
		annotations[key] = value
	}
	after.SetAnnotations(annotations)
	labels := merged.GetLabels()
	if fence := live.GetLabels()[LabelResourceIntentGCFence]; fence != "" {
		if labels == nil {
			labels = map[string]string{}
		}
		labels[LabelResourceIntentGCFence] = fence
	}
	after.SetLabels(labels)
	var check func() error
	if approval != nil {
		check = func() error { return w.verifyApproval(ctx, owner, approval) }
	}
	if adopting {
		adoptConfigurationReferences(after, live, desired)
		if err := verifyIntentIdentity(owner, after, desired, configuration); err != nil {
			return err
		}
		check = func() error {
			_, err := w.configurationNeedsAdoption(ctx, owner, live, desired, configuration)
			return err
		}
	}
	previous := history.secret
	if !adopting && isIntentLedger(previous) && !ledgerPending(previous) && live.GetAnnotations()[AnnotationResourceIntent] == previous.Name && record != nil && record.versionSource == nil && record.Version == currentResourceIntentVersion && record.matchesSchema(schemaHash) &&
		value.Equals(value.NewValueInterface(record.Desired.Object), value.NewValueInterface(input.Object)) &&
		(value.Equals(value.NewValueInterface(live.Object), value.NewValueInterface(after.Object)) || declaredNativeObjectEquivalent(live, after)) {
		return nil
	}
	// Validate the COMPLETE business change before preparing any record. This
	// catches immutable fields and invalid value/valueFrom or volume transitions.
	accepted, err := w.validateIntentPatch(ctx, live, after)
	if err != nil {
		return err
	}
	acceptedInput := intentObject(accepted)
	if err := plan.Validate(converter, acceptedInput); err != nil {
		return err
	}
	effective, err := CaptureResourceIntentDefaults(converter, input, effectiveInput, intentObject(after), acceptedInput)
	if err != nil {
		return err
	}
	candidate := newIntentCandidate(owner, live, input, effective, configuration, schemaHash, preserved)
	if err := w.publishIntent(ctx, owner, live, after, candidate, record, previous, plan, converter, check); err != nil {
		return err
	}
	if record == nil {
		reportIntentPreserved(ctx, owner, live, "baseline established; omitted legacy fields remain unclaimed")
	}
	return nil
}

func intentPatch(live, after *unstructured.Unstructured) (client.Patch, error) {
	beforeJSON, err := json.Marshal(live.Object)
	if err != nil {
		return nil, err
	}
	afterJSON, err := json.Marshal(after.Object)
	if err != nil {
		return nil, err
	}
	operations, err := jsonpatch.CreatePatch(beforeJSON, afterJSON)
	if err != nil {
		return nil, err
	}
	preconditions := []jsonpatch.Operation{{Operation: "test", Path: "/metadata/uid", Value: string(live.GetUID())}, {Operation: "test", Path: "/metadata/resourceVersion", Value: live.GetResourceVersion()}}
	raw, err := json.Marshal(append(preconditions, operations...))
	return client.RawPatch(types.JSONPatchType, raw), err
}

func (w *ManagedResourceWriter) validateIntentPatch(ctx context.Context, live, after *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	patch, err := intentPatch(live, after)
	if err != nil {
		return nil, err
	}
	accepted := live.DeepCopy()
	err = w.Client.Patch(ctx, accepted, patch, client.FieldOwner(v1.FieldOwner), client.DryRunAll)
	return accepted, w.intentWriteError(ctx, live, err)
}

func (w *ManagedResourceWriter) commitIntentPatch(ctx context.Context, live, after *unstructured.Unstructured) error {
	patch, err := intentPatch(live, after)
	if err != nil {
		return err
	}
	err = w.Client.Patch(ctx, after, patch, client.FieldOwner(v1.FieldOwner))
	return w.intentWriteError(ctx, live, err)
}

func (w *ManagedResourceWriter) intentWriteError(ctx context.Context, live *unstructured.Unstructured, err error) error {
	if err == nil || !apierrors.IsInvalid(err) {
		return err
	}
	// JSON Patch test failures can be 422 rather than 409. Re-read instead of
	// treating every validation error as retryable.
	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(live.GroupVersionKind())
	if getErr := w.Reader.Get(ctx, client.ObjectKeyFromObject(live), current); getErr == nil && (current.GetUID() != live.GetUID() || current.GetResourceVersion() != live.GetResourceVersion()) {
		return apierrors.NewConflict(schema.GroupResource{Group: live.GroupVersionKind().Group, Resource: live.GetKind()}, live.GetName(), err)
	}
	return err
}

func reportIntentPreserved(ctx context.Context, owner client.Object, live *unstructured.Unstructured, reason string) {
	log.FromContext(ctx).Info("ResourceIntentPreserved", "kind", live.GetKind(), "namespace", live.GetNamespace(), "name", live.GetName(), "reason", reason)
	if recorder, ok := ctx.Value(intentRecorderKey{}).(record.EventRecorder); ok {
		recorder.Event(owner, "Warning", "ResourceIntentPreserved", fmt.Sprintf("%s %s/%s: %s", live.GetKind(), live.GetNamespace(), live.GetName(), reason))
	}
}

type intentRecorderKey struct{}

// WithResourceIntentEvents attaches the owning controller's recorder to writes.
func WithResourceIntentEvents(ctx context.Context, recorder record.EventRecorder) context.Context {
	if recorder == nil {
		return ctx
	}
	return context.WithValue(ctx, intentRecorderKey{}, recorder)
}

const maxSchemaValidationErrors = 8

// formatSchemaValidationError formats structured-merge-diff validation failures
// using redacted field paths and allowlisted reasons so credentials and values
// never leak into controller errors, Events, or Middleware status.
func formatSchemaValidationError(prefix string, err error) error {
	var validationErrs typed.ValidationErrors
	if !errors.As(err, &validationErrs) || len(validationErrs) == 0 {
		var single typed.ValidationError
		if !errors.As(err, &single) {
			return fmt.Errorf("%s", prefix)
		}
		validationErrs = typed.ValidationErrors{single}
	}

	seen := make(map[string]struct{}, len(validationErrs))
	parts := make([]string, 0, min(len(validationErrs), maxSchemaValidationErrors))
	extra := 0
	for _, ve := range validationErrs {
		entry := formatSchemaValidationEntry(ve)
		if _, dup := seen[entry]; dup {
			continue
		}
		seen[entry] = struct{}{}
		if len(parts) < maxSchemaValidationErrors {
			parts = append(parts, entry)
		} else {
			extra++
		}
	}
	if extra > 0 {
		parts = append(parts, fmt.Sprintf("... (+%d more)", extra))
	}
	return fmt.Errorf("%s: %s", prefix, strings.Join(parts, "; "))
}

func formatSchemaValidationEntry(ve typed.ValidationError) string {
	safePath := redactSchemaValidationPath(ve.Path)
	safeMsg := redactSchemaValidationMessage(ve.ErrorMessage)
	if safePath == "" {
		return safeMsg
	}
	return safePath + ": " + safeMsg
}

func redactSchemaValidationPath(path string) string {
	if path == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(path))
	for i := 0; i < len(path); {
		ch := path[i]
		if ch == ']' {
			return "<redacted-path>"
		}
		if ch != '[' {
			b.WriteByte(ch)
			i++
			continue
		}
		end, ok := findMatchingBracket(path, i)
		if !ok {
			return "<redacted-path>"
		}
		b.WriteString(redactBracketSegment(path[i+1 : end]))
		i = end + 1
	}
	return b.String()
}

func stepQuoteAndBracket(ch byte, inQuotes, escaped *bool, depth *int) (handled, valid bool) {
	if *inQuotes {
		if *escaped {
			*escaped = false
			return true, true
		}
		if ch == '\\' {
			*escaped = true
			return true, true
		}
		if ch == '"' {
			*inQuotes = false
		}
		return true, true
	}
	switch ch {
	case '"':
		*inQuotes = true
		return true, true
	case '[':
		*depth++
		return true, true
	case ']':
		*depth--
		return true, *depth >= 0
	default:
		return false, true
	}
}

func findMatchingBracket(s string, openIdx int) (int, bool) {
	depth, inQuotes, escaped := 0, false, false
	for i := openIdx; i < len(s); i++ {
		handled, valid := stepQuoteAndBracket(s[i], &inQuotes, &escaped, &depth)
		if !valid {
			return -1, false
		}
		if handled && !inQuotes && depth == 0 && s[i] == ']' {
			return i, true
		}
	}
	return -1, false
}

func redactBracketSegment(inside string) string {
	if inside == "" {
		return "[<redacted>]"
	}
	if isAllASCIIDigits(inside) {
		return "[" + inside + "]"
	}
	if strings.HasPrefix(inside, "=") {
		return "[set-item]"
	}
	pairs, ok := splitTopLevelCommas(inside)
	if !ok {
		return "[<redacted>]"
	}
	redactedPairs := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		eq := strings.IndexByte(pair, '=')
		if eq <= 0 {
			return "[<redacted>]"
		}
		key := pair[:eq]
		if !isSafeSchemaKeyName(key) {
			return "[<redacted>]"
		}
		redactedPairs = append(redactedPairs, key+"=<redacted>")
	}
	return "[" + strings.Join(redactedPairs, ",") + "]"
}

func splitTopLevelCommas(s string) ([]string, bool) {
	var parts []string
	start, depth, inQuotes, escaped := 0, 0, false, false
	for i := 0; i < len(s); i++ {
		handled, valid := stepQuoteAndBracket(s[i], &inQuotes, &escaped, &depth)
		if !valid {
			return nil, false
		}
		if !handled && depth == 0 && s[i] == ',' {
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	if inQuotes || depth != 0 {
		return nil, false
	}
	return append(parts, s[start:]), true
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isSafeSchemaKeyName(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		ch := key[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if !isAlpha && !isDigit && ch != '_' && ch != '.' && ch != '-' {
			return false
		}
	}
	return true
}

func redactSchemaValidationMessage(msg string) string {
	switch {
	case msg == "field not declared in schema":
		return "field not declared in schema"
	case strings.HasPrefix(msg, "expected numeric (int or float)"):
		return "expected numeric (int or float)"
	case strings.HasPrefix(msg, "expected string"):
		return "expected string"
	case strings.HasPrefix(msg, "expected boolean"):
		return "expected boolean"
	case strings.HasPrefix(msg, "expected any scalar"):
		return "expected any scalar"
	case strings.HasPrefix(msg, "expected list"):
		return "expected list"
	case strings.HasPrefix(msg, "expected map"):
		return "expected map"
	case strings.HasPrefix(msg, "duplicate entries for key"):
		return "duplicate entries for key"
	case strings.HasPrefix(msg, "element "):
		rest, _ := strings.CutPrefix(msg, "element ")
		if idx, elemRest, found := strings.Cut(rest, ": "); found && isAllASCIIDigits(idx) {
			return "element " + idx + ": " + redactElementValidationMessage(elemRest)
		}
		return "invalid list element"
	case strings.HasPrefix(msg, "schema error:") || strings.HasPrefix(msg, "unexpected scalar type in schema"):
		return "invalid schema definition"
	default:
		return "invalid value for schema"
	}
}

func redactElementValidationMessage(rest string) string {
	switch {
	case rest == "associative list with keys may not have a null element",
		rest == "associative list with keys may not have non-map elements",
		rest == "associative list without keys has an element that's a map type",
		rest == "not supported: associative list with lists as elements",
		rest == "associative list without keys has an element that's an explicit null",
		rest == "invalid indexing of non-associative list":
		return rest
	case strings.HasPrefix(rest, "associative list with keys has an element that omits all key fields "):
		return "missing associative list key fields"
	case strings.HasPrefix(rest, "couldn't find default value for "):
		return "missing associative list key default"
	default:
		return "invalid list element"
	}
}
