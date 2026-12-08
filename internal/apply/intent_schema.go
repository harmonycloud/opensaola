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
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.yaml.in/yaml/v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/kube-openapi/pkg/handler3"
	"k8s.io/kube-openapi/pkg/schemaconv"
	"k8s.io/kube-openapi/pkg/validation/spec"
	"sigs.k8s.io/controller-runtime/pkg/log"
	smdschema "sigs.k8s.io/structured-merge-diff/v6/schema"
)

const intentSchemaTimeout = 15 * time.Second

// DeclaredResourceIntentSchemaHash binds the API topology to the platform's
// declaration-first semantics. Resolve deliberately keeps returning the legacy
// topology hash so version-one records can be validated and migrated without
// interpreting their deletion history under the new rules. The topology hash
// already includes the named __untyped_deduced_ references that select opaque
// list compatibility; typed atomic arrays use different references.
func DeclaredResourceIntentSchemaHash(legacyHash string) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("opensaola-declared-intent-v2\x00"+legacyHash)))
}

// IntentSchemaResolver returns the API server's current merge topology. The hash
// binds a saved intent to that topology; a mismatch must not be guessed through.
type IntentSchemaResolver interface {
	Resolve(context.Context, schema.GroupVersionKind) (managedfields.TypeConverter, string, error)
}

type intentSchemaIndexCache struct {
	etag  string
	paths map[string]handler3.OpenAPIV3DiscoveryGroupVersion
}

type intentSchemaCacheEntry struct {
	version   string // discovery URL, or a body digest for unversioned documents
	etag      string // HTTP ETag for conditional revalidation
	converter managedfields.TypeConverter
	topology  *smdschema.Schema
	roots     map[schema.GroupVersionKind][]string
	modelsMu  sync.RWMutex
	models    map[schema.GroupVersionKind]*resolvedIntentModel
}

type intentSchemaGroup struct {
	users int // protected by the resolver mutex
	gate  chan struct{}
	entry atomic.Pointer[intentSchemaCacheEntry]
}

// LiveIntentSchemaResolver provides schema lookup and manager startup preloading.
type LiveIntentSchemaResolver struct {
	client     rest.Interface
	httpClient *http.Client
	index      atomic.Pointer[intentSchemaIndexCache]
	mu         sync.RWMutex
	groups     map[schema.GroupVersion]*intentSchemaGroup
}

// NewIntentSchemaResolver creates a cache scoped to one API server.
func NewIntentSchemaResolver(config *rest.Config) (*LiveIntentSchemaResolver, error) {
	if config == nil {
		return nil, fmt.Errorf("intent schema resolver requires a REST config")
	}
	config = rest.CopyConfig(config)
	if config.Timeout <= 0 || config.Timeout > intentSchemaTimeout {
		config.Timeout = intentSchemaTimeout
	}
	// NewDiscoveryClientForConfig normally sets this before constructing
	// the transport. Keep the same identity in API server audit records.
	if config.UserAgent == "" {
		config.UserAgent = rest.DefaultKubernetesUserAgent()
	}
	httpClient, err := rest.HTTPClientFor(config)
	if err != nil {
		return nil, err
	}
	// A stale discovery hash redirects to the new revision. Never store that
	// response under the obsolete URL; the next lookup reads the current index.
	discoveryHTTP := *httpClient
	discoveryHTTP.CheckRedirect = func(_ *http.Request, via []*http.Request) error {
		if via[0].URL.Query().Get("hash") != "" {
			return apierrors.NewServiceUnavailable("OpenAPI document changed during lookup; retry discovery")
		}
		if len(via) >= 10 {
			return fmt.Errorf("too many discovery redirects")
		}
		return nil
	}
	client, err := discovery.NewDiscoveryClientForConfigAndClient(config, &discoveryHTTP)
	if err != nil {
		return nil, fmt.Errorf("create intent schema discovery client: %w", err)
	}
	return &LiveIntentSchemaResolver{
		client:     client.RESTClient(),
		httpClient: &discoveryHTTP,
		groups:     make(map[schema.GroupVersion]*intentSchemaGroup),
	}, nil
}

// NeedLeaderElection allows each replica to warm its own read-only cache at startup.
func (*LiveIntentSchemaResolver) NeedLeaderElection() bool { return false }

// Start preloads common native schemas alongside the manager's controllers.
// On-demand lookups use the same cache and retry failed preloads independently.
func (r *LiveIntentSchemaResolver) Start(ctx context.Context) error {
	for _, gvk := range []schema.GroupVersionKind{
		{Version: "v1", Kind: "ConfigMap"},
		{Group: "apps", Version: "v1", Kind: "StatefulSet"},
	} {
		if ctx.Err() != nil {
			break
		}
		if _, _, err := r.Resolve(ctx, gvk); err != nil && ctx.Err() == nil {
			log.FromContext(ctx).Error(err, "OpenAPI preload failed; will retry on demand", "groupVersion", gvk.GroupVersion().String())
		}
	}
	return nil
}

func (r *LiveIntentSchemaResolver) cachedGroup(gv schema.GroupVersion) *intentSchemaGroup {
	r.mu.RLock()
	group := r.groups[gv]
	r.mu.RUnlock()
	return group
}

// Serialize discovery and publication within one group so a delayed old
// response cannot replace a newer converter. Failed lookups for unknown GVs
// leave no cache entries. A canceled waiter does not cancel the active fetch.
func (r *LiveIntentSchemaResolver) acquire(ctx context.Context, gv schema.GroupVersion) (*intentSchemaGroup, func(), error) {
	r.mu.Lock()
	group := r.groups[gv]
	if group == nil {
		group = &intentSchemaGroup{gate: make(chan struct{}, 1)}
		r.groups[gv] = group
	}
	group.users++
	r.mu.Unlock()
	release := func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		group.users--
		if group.users == 0 && group.entry.Load() == nil {
			delete(r.groups, gv)
		}
	}
	select {
	case group.gate <- struct{}{}:
		return group, func() {
			<-group.gate
			release()
		}, nil
	case <-ctx.Done():
		release()
		return nil, nil, ctx.Err()
	}
}

func (r *LiveIntentSchemaResolver) doGetWithETag(ctx context.Context, restReq *rest.Request, ifNoneMatch string) (int, []byte, string, error) {
	reqURL := restReq.URL()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL.String(), nil)
	if err != nil {
		return 0, nil, "", err
	}
	httpReq.Header.Set("Accept", "application/json")
	if ifNoneMatch != "" {
		httpReq.Header.Set("If-None-Match", ifNoneMatch)
	}
	resp, err := r.httpClient.Do(httpReq)
	if err != nil {
		var statusErr *apierrors.StatusError
		if errors.As(err, &statusErr) {
			return 0, nil, "", statusErr
		}
		return 0, nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	respETag := resp.Header.Get("ETag")
	if resp.StatusCode == http.StatusNotModified {
		return http.StatusNotModified, nil, respETag, nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, respETag, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var status metav1.Status
		if jsonErr := json.Unmarshal(raw, &status); jsonErr == nil && status.Status != "" {
			return resp.StatusCode, nil, respETag, &apierrors.StatusError{ErrStatus: status}
		}
		return resp.StatusCode, nil, respETag, &apierrors.StatusError{ErrStatus: metav1.Status{
			Status:  metav1.StatusFailure,
			Code:    int32(resp.StatusCode),
			Reason:  intentStatusReasonForCode(resp.StatusCode),
			Message: strings.TrimSpace(string(raw)),
		}}
	}
	return resp.StatusCode, raw, respETag, nil
}

func intentStatusReasonForCode(code int) metav1.StatusReason {
	switch code {
	case http.StatusNotFound:
		return metav1.StatusReasonNotFound
	case http.StatusForbidden:
		return metav1.StatusReasonForbidden
	case http.StatusServiceUnavailable:
		return metav1.StatusReasonServiceUnavailable
	default:
		return metav1.StatusReasonUnknown
	}
}

func (r *LiveIntentSchemaResolver) loadOpenAPIV3Paths(ctx context.Context, gvk schema.GroupVersionKind) (map[string]handler3.OpenAPIV3DiscoveryGroupVersion, bool, error) {
	cached := r.index.Load()
	ifNoneMatch := ""
	if cached != nil {
		ifNoneMatch = cached.etag
	}
	statusCode, raw, respETag, err := r.doGetWithETag(ctx, r.client.Get().AbsPath("/openapi/v3"), ifNoneMatch)
	if apierrors.IsNotFound(err) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read OpenAPI index for %s: %w", gvk, err)
	}
	if statusCode == http.StatusNotModified && cached != nil {
		if respETag != "" && respETag != cached.etag {
			r.index.Store(&intentSchemaIndexCache{etag: respETag, paths: cached.paths})
		}
		return cached.paths, false, nil
	}
	var index handler3.OpenAPIV3Discovery
	if err := json.Unmarshal(raw, &index); err != nil {
		return nil, false, fmt.Errorf("decode OpenAPI index: %w", err)
	}
	if index.Paths == nil {
		return nil, false, fmt.Errorf("OpenAPI index is missing paths")
	}
	if respETag != "" {
		r.index.Store(&intentSchemaIndexCache{etag: respETag, paths: index.Paths})
	} else {
		r.index.Store(nil)
	}
	return index.Paths, false, nil
}

func (r *LiveIntentSchemaResolver) Resolve(ctx context.Context, gvk schema.GroupVersionKind) (managedfields.TypeConverter, string, error) {
	if gvk.Version == "" || gvk.Kind == "" {
		return nil, "", fmt.Errorf("intent schema requires a complete GVK: %s", gvk)
	}
	ctx, cancel := context.WithTimeout(ctx, intentSchemaTimeout)
	defer cancel()

	// client-go's OpenAPIV3 helpers use context.TODO. Keep caller deadlines.
	paths, useV2, err := r.loadOpenAPIV3Paths(ctx, gvk)
	if err != nil {
		return nil, "", err
	}
	if useV2 {
		// v2 has a single cluster-wide document; retain only one converter.
		v2, unlockV2, err := r.acquire(ctx, schema.GroupVersion{})
		if err != nil {
			return nil, "", err
		}
		defer unlockV2()
		return v2.resolve(ctx, r, gvk, r.client.Get().AbsPath("/openapi/v2"), "", true)
	}
	key := "api/" + gvk.Version
	if gvk.Group != "" {
		key = "apis/" + gvk.GroupVersion().String()
	}
	item, ok := paths[key]
	if !ok {
		return nil, "", apierrors.NewServiceUnavailable(fmt.Sprintf("OpenAPI v3 schema for %s is not published yet; retry after discovery catches up", gvk))
	}
	locator, err := url.ParseRequestURI(item.ServerRelativeURL)
	if err != nil || !strings.HasPrefix(item.ServerRelativeURL, "/") || strings.HasPrefix(item.ServerRelativeURL, "//") {
		return nil, "", fmt.Errorf("invalid OpenAPI document URL for %s", gvk)
	}
	// Discovery behind a proxy may include the configured client prefix.
	prefix := strings.TrimSuffix(r.client.Get().AbsPath("/").URL().Path, "/")
	if prefix != "" && strings.HasPrefix(locator.Path, prefix+"/") {
		locator.Path = strings.TrimPrefix(locator.Path, prefix)
	}
	version := ""
	if locator.Query().Get("hash") != "" {
		version = item.ServerRelativeURL
	}

	// Lock-free fast path when the immutable discovery hash already matches a
	// cached schema entry for this group.
	if version != "" {
		if group := r.cachedGroup(gvk.GroupVersion()); group != nil {
			if entry := group.entry.Load(); entry != nil && entry.version == version {
				return entry.lookup(gvk)
			}
		}
	}

	group, unlock, err := r.acquire(ctx, gvk.GroupVersion())
	if err != nil {
		return nil, "", err
	}
	defer unlock()

	request := r.client.Get().RequestURI(locator.RequestURI())
	return group.resolve(ctx, r, gvk, request, version, false)
}

func (g *intentSchemaGroup) resolve(ctx context.Context, r *LiveIntentSchemaResolver, gvk schema.GroupVersionKind, request *rest.Request, version string, v2 bool) (managedfields.TypeConverter, string, error) {
	current := g.entry.Load()
	if version != "" && current != nil && current.version == version {
		return current.lookup(gvk)
	}
	ifNoneMatch := ""
	if version == "" && current != nil && current.etag != "" {
		ifNoneMatch = current.etag
	}
	statusCode, raw, respETag, err := r.doGetWithETag(ctx, request, ifNoneMatch)
	if !v2 && apierrors.IsNotFound(err) {
		return nil, "", apierrors.NewServiceUnavailable(fmt.Sprintf("OpenAPI v3 schema for %s is not published yet; retry after discovery catches up", gvk))
	}
	if err != nil {
		return nil, "", fmt.Errorf("read intent schema for %s: %w", gvk, err)
	}
	if statusCode == http.StatusNotModified && current != nil {
		if respETag != "" && respETag != current.etag {
			updated := &intentSchemaCacheEntry{
				version:   current.version,
				etag:      respETag,
				converter: current.converter,
				topology:  current.topology,
				roots:     current.roots,
				models:    make(map[schema.GroupVersionKind]*resolvedIntentModel),
			}
			g.entry.Store(updated)
			return updated.lookup(gvk)
		}
		return current.lookup(gvk)
	}
	if version == "" {
		version = fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
		if current != nil && current.version == version {
			if respETag != current.etag {
				updated := &intentSchemaCacheEntry{
					version:   current.version,
					etag:      respETag,
					converter: current.converter,
					topology:  current.topology,
					roots:     current.roots,
					models:    make(map[schema.GroupVersionKind]*resolvedIntentModel),
				}
				g.entry.Store(updated)
				return updated.lookup(gvk)
			}
			return current.lookup(gvk)
		}
	}
	entry, err := parseIntentSchema(raw, version, v2)
	if err != nil {
		return nil, "", fmt.Errorf("parse intent schema for %s: %w", gvk, err)
	}
	entry.etag = respETag
	converter, hash, err := entry.lookup(gvk)
	if err == nil {
		g.entry.Store(entry)
	}
	return converter, hash, err
}

func (e *intentSchemaCacheEntry) lookup(gvk schema.GroupVersionKind) (managedfields.TypeConverter, string, error) {
	e.modelsMu.RLock()
	model := e.models[gvk]
	e.modelsMu.RUnlock()
	if model != nil {
		return model, model.hash, nil
	}

	e.modelsMu.Lock()
	defer e.modelsMu.Unlock()
	if model := e.models[gvk]; model != nil {
		return model, model.hash, nil
	}
	roots := e.roots[gvk]
	if len(roots) != 1 {
		return nil, "", fmt.Errorf("expected exactly one OpenAPI model for %s, found %d", gvk, len(roots))
	}
	raw, err := intentMergeTopology(e.topology, roots[0])
	if err != nil {
		return nil, "", err
	}
	model = &resolvedIntentModel{TypeConverter: e.converter, topology: e.topology, root: roots[0], gvk: gvk, raw: raw, hash: topologyDigest(raw)}
	e.models[gvk] = model
	return model, model.hash, nil
}

func parseIntentSchema(raw []byte, version string, v2 bool) (*intentSchemaCacheEntry, error) {
	var document struct {
		Components struct {
			Schemas map[string]*spec.Schema `json:"schemas"`
		} `json:"components"`
		Definitions map[string]*spec.Schema `json:"definitions"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		return nil, err
	}
	models := document.Components.Schemas
	if v2 {
		models = document.Definitions
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("OpenAPI schemas missing")
	}
	roots, err := intentSchemaRoots(models)
	if err != nil {
		return nil, err
	}
	converter, err := managedfields.NewTypeConverter(models, false)
	if err != nil {
		return nil, fmt.Errorf("convert intent schema: %w", err)
	}
	topology, err := schemaconv.ToSchemaFromOpenAPI(models, false)
	if err != nil {
		return nil, fmt.Errorf("convert intent topology: %w", err)
	}
	if err := validateDeclaredOpaqueTopology(topology); err != nil {
		return nil, err
	}
	for i := range topology.Types {
		sortIntentSchemaFields(&topology.Types[i].Atom)
	}
	return &intentSchemaCacheEntry{version: version, converter: converter, topology: topology, roots: roots, models: make(map[schema.GroupVersionKind]*resolvedIntentModel)}, nil
}

// The converter's named untyped reference is the provenance marker used by the
// declaration merger. Fail closed if a dependency changes this representation,
// instead of silently treating opaque named lists as whole-value replacements.
func validateDeclaredOpaqueTopology(topology *smdschema.Schema) error {
	definition, ok := topology.FindNamedType("__untyped_deduced_")
	if !ok || definition.Scalar == nil || *definition.Scalar != smdschema.Untyped || definition.Map == nil || definition.List == nil ||
		definition.Map.ElementRelationship != smdschema.Separable || definition.List.ElementRelationship != smdschema.Atomic ||
		definition.Map.ElementType.NamedType == nil || *definition.Map.ElementType.NamedType != "__untyped_deduced_" ||
		definition.List.ElementType.NamedType == nil || *definition.List.ElementType.NamedType != "__untyped_atomic_" {
		return fmt.Errorf("unsupported untyped schema representation for declared resource merging")
	}
	return nil
}

func intentSchemaRoots(models map[string]*spec.Schema) (map[schema.GroupVersionKind][]string, error) {
	roots := make(map[schema.GroupVersionKind][]string)
	for name, model := range models {
		if model == nil {
			return nil, fmt.Errorf("OpenAPI contains a null schema for %s", name)
		}
		extension, exists := model.Extensions["x-kubernetes-group-version-kind"]
		if !exists {
			continue
		}
		raw, err := json.Marshal(extension)
		if err != nil {
			return nil, fmt.Errorf("encode intent schema GVK: %w", err)
		}
		var kinds []schema.GroupVersionKind
		if err := json.Unmarshal(raw, &kinds); err != nil {
			return nil, fmt.Errorf("decode intent schema GVK: %w", err)
		}
		for _, candidate := range kinds {
			roots[candidate] = append(roots[candidate], name)
		}
	}
	return roots, nil
}

func sortIntentSchemaFields(atom *smdschema.Atom) {
	if atom.Map != nil {
		sort.Slice(atom.Map.Fields, func(i, j int) bool { return atom.Map.Fields[i].Name < atom.Map.Fields[j].Name })
		for i := range atom.Map.Fields {
			// OpenAPI v3 retains defaults on object references (metadata: {},
			// for example) that v2 drops. SMD only uses defaults for scalar
			// associative-list keys; collection defaults cannot affect its merge.
			switch atom.Map.Fields[i].Default.(type) {
			case map[string]any, []any:
				atom.Map.Fields[i].Default = nil
			}
			sortIntentSchemaFields(&atom.Map.Fields[i].Type.Inlined)
		}
		sortIntentSchemaFields(&atom.Map.ElementType.Inlined)
	}
	if atom.List != nil {
		sortIntentSchemaFields(&atom.List.ElementType.Inlined)
	}
}

// Hash the same type model used by the merger, limited to the requested GVK's
// reachable types. Documentation and unrelated Kinds cannot invalidate an intent.
// Validation-only changes remain enforced by the API server's dry-run validation.
func intentMergeTopologyHash(topology *smdschema.Schema, root string) (string, error) {
	raw, err := intentMergeTopology(topology, root)
	if err != nil {
		return "", err
	}
	return topologyDigest(raw), nil
}

func topologyDigest(raw []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
}

func intentMergeTopology(topology *smdschema.Schema, root string) ([]byte, error) {
	closure := make(map[string]smdschema.TypeDef)
	var visitNamed func(string) error
	var visitAtom func(smdschema.Atom) error
	visitRef := func(ref smdschema.TypeRef) error {
		if ref.NamedType != nil {
			return visitNamed(*ref.NamedType)
		}
		return visitAtom(ref.Inlined)
	}
	visitAtom = func(atom smdschema.Atom) error {
		if atom.Map != nil {
			for _, field := range atom.Map.Fields {
				if err := visitRef(field.Type); err != nil {
					return err
				}
			}
			if err := visitRef(atom.Map.ElementType); err != nil {
				return err
			}
		}
		if atom.List != nil {
			return visitRef(atom.List.ElementType)
		}
		return nil
	}
	visitNamed = func(name string) error {
		if _, ok := closure[name]; ok {
			return nil
		}
		definition, ok := topology.FindNamedType(name)
		if !ok {
			return fmt.Errorf("intent merge topology references missing type %s", name)
		}
		closure[name] = definition
		return visitAtom(definition.Atom)
	}
	if err := visitNamed(root); err != nil {
		return nil, err
	}
	// SMD's model has YAML inline tags and anonymous Map/List members whose
	// promoted JSON field names collide. JSON-marshaling it directly silently
	// loses merge relationships. Round-trip its supported YAML shape first.
	model, err := yaml.Marshal(closure)
	if err != nil {
		return nil, fmt.Errorf("encode intent merge topology: %w", err)
	}
	var normalized any
	if err := yaml.Unmarshal(model, &normalized); err != nil {
		return nil, fmt.Errorf("normalize intent merge topology: %w", err)
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return nil, fmt.Errorf("hash intent merge topology: %w", err)
	}
	return raw, nil
}
