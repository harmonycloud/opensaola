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

package packages

import (
	"bytes"
	"context"
	"errors"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
	nativescheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/harmonycloud/opensaola/api/v1"
)

// VisitHistoricalCRDs includes disabled versions. A package is only a source
// of candidates; the writer must reproduce the exact recorded discovery hash.
func VisitHistoricalCRDs(ctx context.Context, cli client.Client, gvk schema.GroupVersionKind, visit func(*ext.CustomResourceDefinition) (bool, error)) error {
	if gvk.Group == "" || nativescheme.Scheme.Recognizes(gvk) || gvk.Group == ext.GroupName {
		return nil
	}
	var list corev1.SecretList
	if err := cli.List(ctx, &list, client.InNamespace(DataNamespace), compatibleProjectListOption()); err != nil {
		return err
	}
	for _, secret := range list.Items {
		pkg, err := Get(ctx, cli, secret.Name)
		if apierrors.IsNotFound(err) || errors.Is(err, ErrInvalidArchive) {
			continue
		}
		if err != nil {
			return err
		}
		for name, data := range pkg.Files {
			dir, _, _ := strings.Cut(name, "/")
			ext := strings.ToLower(path.Ext(name))
			if (dir != "crds" && dir != "configurations") || (ext != ".yaml" && ext != ".yml") {
				continue
			}
			done, err := visitCRDDocuments(data, gvk, visit, true)
			if err != nil || done {
				return err
			}
		}
	}
	return nil
}

func visitCRDDocuments(data []byte, gvk schema.GroupVersionKind, visit func(*ext.CustomResourceDefinition) (bool, error), allowWrapper bool) (bool, error) {
	reader := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		var doc unstructured.Unstructured
		// A template can require instance-specific input. Only a concrete CRD
		// is evidence; keep looking in the remaining files and versions.
		if err := reader.Decode(&doc.Object); err != nil {
			return false, nil
		}
		if allowWrapper && doc.GroupVersionKind() == v1.GroupVersion.WithKind("MiddlewareConfiguration") {
			template, _, _ := unstructured.NestedString(doc.Object, "spec", "template")
			done, err := visitCRDDocuments([]byte(template), gvk, visit, false)
			if err != nil || done {
				return done, err
			}
		}
		if doc.GroupVersionKind() != ext.SchemeGroupVersion.WithKind("CustomResourceDefinition") {
			continue
		}
		var crd ext.CustomResourceDefinition
		if runtime.DefaultUnstructuredConverter.FromUnstructured(doc.Object, &crd) != nil || crd.Spec.Group != gvk.Group || crd.Spec.Names.Kind != gvk.Kind {
			continue
		}
		for _, version := range crd.Spec.Versions {
			if version.Name == gvk.Version && version.Served && version.Schema != nil {
				done, err := visit(&crd)
				if done || err != nil {
					return done, err
				}
				break
			}
		}
	}
}
