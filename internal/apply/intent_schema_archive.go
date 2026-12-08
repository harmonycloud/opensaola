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
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"go.yaml.in/yaml/v3"
	corev1 "k8s.io/api/core/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/controller/openapi/builder"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"sigs.k8s.io/controller-runtime/pkg/client"
	smd "sigs.k8s.io/structured-merge-diff/v6/schema"
)

// HistoricalCRDs visits retained package definitions until one reproduces the recorded hash.
type HistoricalCRDs func(context.Context, client.Client, schema.GroupVersionKind, func(*ext.CustomResourceDefinition) (bool, error)) error

type resolvedIntentModel struct {
	managedfields.TypeConverter
	topology *smd.Schema
	root     string
	gvk      schema.GroupVersionKind
	raw      []byte // exact canonical bytes used by v1.5.2
	hash     string
	archived sync.Map // successful immutable publications, scoped to this discovery revision and namespace
}

func (w *ManagedResourceWriter) archiveNamespace(owner client.Object) string {
	if w.SchemaArchiveNamespace != "" {
		return w.SchemaArchiveNamespace
	}
	return owner.GetNamespace()
}

func modelArchiveKey(ns string, gvk schema.GroupVersionKind, policyHash string) client.ObjectKey {
	digest := sha256.Sum256([]byte(gvk.String() + "\x00" + policyHash))
	return client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("opensaola-schema-%x", digest)}
}

func (w *ManagedResourceWriter) archiveCurrentSchema(ctx context.Context, owner client.Object, c managedfields.TypeConverter) error {
	model, ok := c.(*resolvedIntentModel)
	if !ok {
		return nil
	} // injected converters without a discovery model cannot authorize cross-schema migration
	return w.saveIntentModel(ctx, w.archiveNamespace(owner), model)
}

func (w *ManagedResourceWriter) saveIntentModel(ctx context.Context, ns string, model *resolvedIntentModel) error {
	if _, exists := model.archived.Load(ns); exists {
		return nil
	}
	key := modelArchiveKey(ns, model.gvk, DeclaredResourceIntentSchemaHash(model.hash))
	cm := new(corev1.ConfigMap)
	err := w.Reader.Get(ctx, key, cm)
	if apierrors.IsNotFound(err) {
		enc, err := intentEncoder()
		if err != nil {
			return err
		}
		immutable := true
		cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns}, Immutable: &immutable,
			Data: map[string]string{"root": model.root, "gvk": model.gvk.String()}, BinaryData: map[string][]byte{"topology.zst": enc.EncodeAll(model.raw, nil)}}
		if err = w.Client.Create(ctx, cm); apierrors.IsAlreadyExists(err) {
			err = w.Reader.Get(ctx, key, cm)
		}
		if err != nil {
			return fmt.Errorf("archive field topology for %s: %w", model.gvk, err)
		}
	} else if err != nil {
		return err
	}
	raw, err := archivedTopologyBytes(cm, model.gvk)
	if err != nil {
		return err
	}
	if cm.Data["root"] != model.root || !bytes.Equal(raw, model.raw) {
		return managedWriteBlocked("field topology archive %s differs from discovery", key)
	}
	model.archived.Store(ns, true)
	return nil
}

func archivedTopologyBytes(cm *corev1.ConfigMap, gvk schema.GroupVersionKind) ([]byte, error) {
	if cm.Immutable == nil || !*cm.Immutable || cm.DeletionTimestamp != nil || cm.Data["gvk"] != gvk.String() || cm.Data["root"] == "" {
		return nil, managedWriteBlocked("invalid field topology archive %s", cm.Name)
	}
	dec, err := intentDecoder()
	if err != nil {
		return nil, err
	}
	raw, err := dec.DecodeAll(cm.BinaryData["topology.zst"], nil)
	if err != nil {
		return nil, managedWriteBlocked("invalid compressed field topology archive %s", cm.Name)
	}
	return raw, nil
}

func (w *ManagedResourceWriter) historicalModel(ctx context.Context, ns string, record *resourceIntent, current *ext.CustomResourceDefinition) (*resolvedIntentModel, error) {
	gvk := record.Desired.GroupVersionKind()
	policyHash := record.SchemaHash
	if record.Version == 1 {
		policyHash = DeclaredResourceIntentSchemaHash(policyHash)
	}
	key := modelArchiveKey(ns, gvk, policyHash)
	cm := new(corev1.ConfigMap)
	if err := w.Reader.Get(ctx, key, cm); err == nil {
		return decodeHistoricalModel(cm, record)
	} else if !apierrors.IsNotFound(err) {
		return nil, err
	}

	var found *resolvedIntentModel
	accept := func(entry *intentSchemaCacheEntry) (bool, error) {
		c, h, err := entry.lookup(gvk)
		if err != nil || !record.matchesSchema(h) {
			return false, nil
		}
		resolved, ok := c.(*resolvedIntentModel)
		if !ok {
			return false, fmt.Errorf("unexpected intent schema entry type %T", c)
		}
		found = resolved
		return true, w.saveIntentModel(ctx, ns, found)
	}
	// A supplied discovery document also covers native Kubernetes version changes.
	sourceName := "opensaola-source-" + strings.TrimPrefix(record.SchemaHash, "sha256:")
	source := new(corev1.ConfigMap)
	var sourceErr error
	if err := w.Reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: sourceName}, source); err == nil {
		entry, err := parseHistoricalSource(source)
		if err == nil {
			matched, err := accept(entry)
			if matched || err != nil {
				return found, err
			}
		}
		sourceErr = managedWriteBlocked("historical field topology for %s in %s does not match %s", gvk, sourceName, record.SchemaHash)
	} else if !apierrors.IsNotFound(err) {
		return nil, err
	}

	tryCRD := func(crd *ext.CustomResourceDefinition) (bool, error) {
		normalized := crd.DeepCopy()
		ext.SetDefaults_CustomResourceDefinitionSpec(&normalized.Spec)
		doc, err := builder.BuildOpenAPIV3(normalized, gvk.Version, builder.Options{IncludeSelectableFields: true})
		if err != nil {
			return false, nil
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			return false, err
		}
		entry, err := parseIntentSchema(raw, "package", false)
		if err != nil {
			return false, nil
		}
		return accept(entry)
	}
	if current != nil {
		if matched, err := tryCRD(current); matched || err != nil {
			return found, err
		}
	}
	if w.HistoricalCRDs != nil {
		err := w.HistoricalCRDs(ctx, w.Client, gvk, tryCRD)
		if err != nil || found != nil {
			return found, err
		}
	}
	if sourceErr != nil {
		return nil, sourceErr
	}
	return nil, managedWriteBlocked("missing historical field topology for %s (%s); provide the original OpenAPI in ConfigMap %s/%s", gvk, record.SchemaHash, ns, sourceName)
}

func decodeHistoricalModel(cm *corev1.ConfigMap, record *resourceIntent) (*resolvedIntentModel, error) {
	gvk := record.Desired.GroupVersionKind()
	raw, err := archivedTopologyBytes(cm, gvk)
	if err != nil {
		return nil, err
	}
	var defs map[string]smd.TypeDef
	if !record.matchesSchema(topologyDigest(raw)) || yaml.Unmarshal(raw, &defs) != nil {
		return nil, managedWriteBlocked("invalid recorded field topology %s for %s", cm.Name, gvk)
	}
	model := &resolvedIntentModel{root: cm.Data["root"], topology: &smd.Schema{}, gvk: gvk}
	for name, def := range defs {
		if def.Name != name {
			return nil, managedWriteBlocked("invalid field topology definition in %s", cm.Name)
		}
		model.topology.Types = append(model.topology.Types, def)
	}
	verified, err := intentMergeTopologyHash(model.topology, model.root)
	if err != nil || !record.matchesSchema(verified) {
		return nil, managedWriteBlocked("invalid field topology root in %s", cm.Name)
	}
	return model, nil
}

func parseHistoricalSource(cm *corev1.ConfigMap) (*intentSchemaCacheEntry, error) {
	raw := []byte(cm.Data["openapi.json"])
	if zipped := cm.BinaryData["openapi.json.gz"]; len(zipped) > 0 {
		reader, err := gzip.NewReader(bytes.NewReader(zipped))
		if err != nil {
			return nil, err
		}
		defer func() { _ = reader.Close() }()
		const maxDocument = 64 << 20
		raw, err = io.ReadAll(io.LimitReader(reader, maxDocument+1))
		if err != nil {
			return nil, err
		}
		if len(raw) > maxDocument {
			return nil, fmt.Errorf("historical OpenAPI exceeds %d bytes", maxDocument)
		}
	}
	var version struct{ Swagger string }
	if err := json.Unmarshal(raw, &version); err != nil {
		return nil, err
	}
	return parseIntentSchema(raw, "historical", version.Swagger == "2.0")
}
