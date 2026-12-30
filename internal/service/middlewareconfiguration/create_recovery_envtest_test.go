//go:build envtest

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

package middlewareconfiguration

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestConfigurationFirstCreateRecovery(t *testing.T) {
	shared := getSharedConfigEnv(t)
	cli := shared.Client
	resolver, err := apply.NewIntentSchemaResolver(shared.Config)
	if err != nil {
		t.Fatal(err)
	}
	apply.ConfigureResourceIntents(resolver)
	t.Cleanup(func() { apply.ConfigureResourceIntents(nil) })
	ctx := t.Context()
	for _, kind := range []string{"MID", "MO"} {
		t.Run(kind, func(t *testing.T) {
			f := newPartialInventoryFixture(t, ctx, cli, kind, "delete")
			// Use a CR with a list of nested objects. The first render is from
			// the package, before the API returns the Configuration UID.
			f.a.Spec.Template = `apiVersion: middleware.cn/v1
kind: Middleware
metadata: {name: child}
spec:
  baseline: example
  configurations: [{name: profile, values: {enabled: true}}]
`
			if err := cli.Update(ctx, f.a); err != nil {
				t.Fatal(err)
			}
			initial := f.a.DeepCopy()
			initial.UID = ""
			key := client.ObjectKey{Namespace: f.owner.GetNamespace(), Name: "child"}
			gvk := v1.GroupVersion.WithKind("Middleware")
			interrupted := errors.New("interrupted history pointer patch")
			interrupt := func(cfg *v1.MiddlewareConfiguration) {
				t.Helper()
				fault := &adoptionAPIClient{Client: cli, key: key, beforeCommit: func(context.Context) error { return interrupted }}
				if _, err := f.apply(fault, consts.HandleActionPublish, cfg); !errors.Is(err, interrupted) {
					t.Fatalf("expected injected failure, got %v", err)
				}
			}
			interrupt(initial)
			live, err := readConfigurationTarget(ctx, cli, key, gvk)
			if err != nil {
				t.Fatal(err)
			}
			_, pending, _ := partialInventoryStatus(f.reload())
			if pending == nil || !apply.HasConfigurationCreateReceipt(live, pending.ID) || live.GetAnnotations()[apply.AnnotationResourceIntent] != "" {
				t.Fatal("missing unconfirmed create")
			}
			// A downstream controller updates the same list member between
			// attempts, including after a second lost pointer write.
			for i := range 2 {
				if i != 0 {
					interrupt(f.a)
				}
				patch := fmt.Sprintf(`[{"op":"add","path":"/spec/configurations/0/values/external","value":{"id":"keep-%d","settings":{}}}]`, i)
				if err := cli.Patch(ctx, live, client.RawPatch(types.JSONPatchType, []byte(patch)), client.FieldOwner("downstream")); err != nil {
					t.Fatal(err)
				}
			}
			var rv string
			for i := range 2 {
				if _, err := f.apply(cli, consts.HandleActionPublish, f.a); err != nil {
					t.Fatalf("retry %d: %v", i+1, err)
				}
				got, err := readConfigurationTarget(ctx, cli, key, gvk)
				if err != nil {
					t.Fatal(err)
				}
				if got.GetUID() != live.GetUID() || !reflect.DeepEqual(got.Object["spec"], live.Object["spec"]) {
					t.Fatalf("retry %d replaced the target or changed its spec: %v", i+1, got.Object["spec"])
				}
				if got.GetAnnotations()[apply.AnnotationResourceIntent] == "" || got.GetAnnotations()[v1.AnnotationConfigurationUID] != string(f.a.UID) {
					t.Fatal("missing history pointer or Configuration UID")
				}
				saved, pending, generation := partialInventoryStatus(f.reload())
				if pending != nil || generation != f.owner.GetGeneration() || len(saved) != 1 || saved[0].ResourceUID != live.GetUID() || saved[0].ConfigurationUID != f.a.UID {
					t.Fatalf("unconfirmed inventory: %+v, pending=%+v", saved, pending)
				}
				if i > 0 && got.GetResourceVersion() != rv {
					t.Fatal("replay wrote the target again")
				}
				rv = got.GetResourceVersion()
			}
		})
	}
}
