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

package middlewarepackage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	"github.com/harmonycloud/opensaola/internal/k8s"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	"github.com/harmonycloud/opensaola/internal/service/packages"
	"github.com/harmonycloud/opensaola/internal/service/status"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func packageReleaseDigest(secret *corev1.Secret) string {
	if secret == nil || len(secret.Data[packages.Release]) == 0 {
		return ""
	}
	return digestHex(secret.Data[packages.Release])
}

func digestHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func truncateBytes(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max]
}

func isTerminalInstallError(err error) bool {
	if err == nil {
		return false
	}
	// K8s API validation failures are content problems; should not tight-loop retry. Wait for package content change.
	if apiErrors.IsInvalid(err) || apiErrors.IsBadRequest(err) {
		return true
	}
	// Local parsing/conversion failures are also content problems
	msg := err.Error()
	return strings.Contains(msg, "error converting YAML to JSON") ||
		strings.Contains(msg, "yaml:") ||
		strings.Contains(msg, "invalid map key")
}

func normalizedPackageLabels(source map[string]string) map[string]string {
	labels := make(map[string]string, len(source)+1)
	maps.Copy(labels, source)
	labels[v1.LabelProject] = consts.ProjectOpenSaola
	return labels
}

func packageUsageMessage(ctx context.Context, cli client.Client, packageName string) (string, error) {
	selector := client.MatchingLabels{v1.LabelPackageName: packageName}
	reader := apply.ManagedResourceReader(cli)
	type usage struct{ key, description string }
	var usages []usage
	add := func(kind string, meta metav1.Object, baseline string, state v1.State) {
		name := meta.GetNamespace() + "/" + meta.GetName()
		var fields []string
		if baseline != "" {
			fields = append(fields, "baseline="+baseline)
		}
		if state != "" {
			fields = append(fields, "state="+string(state))
		}
		text := " " + kind + " " + name
		if len(fields) > 0 {
			text += "(" + strings.Join(fields, ",") + ")"
		}
		usages = append(usages, usage{kind + "/" + name, text})
	}
	var middlewares v1.MiddlewareList
	if err := reader.List(ctx, &middlewares, selector); err != nil {
		return "", fmt.Errorf("list Middleware by package %q: %w", packageName, err)
	}
	for i := range middlewares.Items {
		item := &middlewares.Items[i]
		add("middleware", item, item.Spec.Baseline, item.Status.State)
	}
	var operators v1.MiddlewareOperatorList
	if err := reader.List(ctx, &operators, selector); err != nil {
		return "", fmt.Errorf("list MiddlewareOperator by package %q: %w", packageName, err)
	}
	for i := range operators.Items {
		item := &operators.Items[i]
		add("middlewareoperator", item, item.Spec.Baseline, item.Status.State)
	}
	if len(usages) == 0 {
		return "", nil
	}
	sort.Slice(usages, func(i, j int) bool { return usages[i].key < usages[j].key })
	var b strings.Builder
	fmt.Fprintf(&b, "package %q is still used; uninstall deployed Middleware or MiddlewareOperator resources first:", packageName)
	for _, u := range usages {
		b.WriteString(u.description)
	}
	return b.String(), nil
}

// A requested uninstall consumes the request if blocked. Deleting the Secret
// must keep the finalizer and retry until the last user has gone.
func uninstallPackage(ctx context.Context, cli client.Client, secret *corev1.Secret, mp *v1.MiddlewarePackage) error {
	finalizing := secret.DeletionTimestamp != nil
	if finalizing && !controllerutil.ContainsFinalizer(secret, v1.FinalizerPackageSecret) {
		return nil
	}
	message, err := packageUsageMessage(ctx, cli, secret.Name)
	if err != nil {
		return err
	}
	if message != "" {
		message = truncateBytes(message, 1024)
		secret.Annotations = writableMetadata(secret.Annotations)
		secret.Annotations[v1.AnnotationUninstallError] = message
		if !finalizing {
			delete(secret.Annotations, v1.LabelUnInstall)
			markPackageProject(secret)
		}
		if err := k8s.UpdateSecret(ctx, cli, secret); err != nil {
			log.FromContext(ctx).Error(err, "failed to update package uninstall error", "name", secret.Name)
			return err
		}
		if finalizing {
			return errors.New(message)
		}
		return nil
	}

	var patch client.Patch
	if finalizing {
		// A retry may observe the package already gone after a successful cleanup.
		if mp != nil {
			if err := handlePackageResources(ctx, cli, consts.HandleActionDelete, mp); err != nil {
				return err
			}
			if err := client.IgnoreNotFound(k8s.DeleteMiddlewarePackage(ctx, cli, mp)); err != nil {
				return err
			}
		}
		patch = client.MergeFromWithOptions(secret.DeepCopy(), client.MergeFromWithOptimisticLock{})
	} else if err := HandleResource(ctx, cli, consts.HandleActionDelete, secret.Name); err != nil {
		return err
	}

	markPackageProject(secret)
	secret.Labels[v1.LabelEnabled] = "false"
	delete(secret.Annotations, v1.LabelUnInstall)
	delete(secret.Annotations, v1.AnnotationInstallDigest)
	delete(secret.Annotations, v1.AnnotationInstallError)
	delete(secret.Annotations, v1.AnnotationUninstallError)
	if finalizing {
		controllerutil.RemoveFinalizer(secret, v1.FinalizerPackageSecret)
		if err := cli.Patch(ctx, secret, patch); err != nil {
			return err
		}
	} else if err := k8s.UpdateSecret(ctx, cli, secret); err != nil {
		log.FromContext(ctx).Error(err, "failed to update package resource", "name", secret.Name)
		return err
	}
	packages.InvalidatePackageCache(secret.Name)
	return nil
}

func writableMetadata(values map[string]string) map[string]string {
	if values == nil {
		return map[string]string{}
	}
	return values
}

func markPackageProject(secret *corev1.Secret) {
	secret.Labels = writableMetadata(secret.Labels)
	secret.Labels[v1.LabelProject] = consts.ProjectOpenSaola
}

func packageCatalog(files map[string][]byte) v1.Catalog {
	var c v1.Catalog
	dirs := map[string]*[]string{
		"crds":           &c.Crds,
		"baselines":      &c.Baselines,
		"configurations": &c.Configurations,
		"actions":        &c.Actions,
	}
	for path := range files {
		dir, file, _ := strings.Cut(path, "/")
		if entries := dirs[dir]; entries != nil && file != "" {
			*entries = append(*entries, file)
		}
	}
	for _, entries := range dirs {
		slices.Sort(*entries)
	}
	return c
}

func Check(ctx context.Context, cli client.Client, mp *v1.MiddlewarePackage) error {
	if mp == nil {
		return nil
	}
	defer func() {
		log.FromContext(ctx).V(1).Info("finished checking MiddlewarePackage", "name", mp.Name)
	}()
	log.FromContext(ctx).V(1).Info("checking MiddlewarePackage", "name", mp.Name)

	conditionChecked := status.GetCondition(ctx, &mp.Status.Conditions, v1.CondTypeChecked)
	if conditionChecked.Status != metav1.ConditionTrue || conditionChecked.ObservedGeneration < mp.Generation {
		conditionChecked.Success(ctx, mp.Generation)
		return k8s.UpdateMiddlewarePackageStatus(ctx, cli, mp)
	}

	return nil
}

func HandleSecret(ctx context.Context, cli client.Client, secret *corev1.Secret, act consts.HandleAction) error {
	if act != consts.HandleActionDelete && (secret.DeletionTimestamp != nil || hasPackageRequest(secret)) {
		component := packageComponent(secret)
		unlock := lockPackageComponent(component)
		defer unlock()
		if secret.DeletionTimestamp == nil {
			fresh := new(corev1.Secret)
			if err := apply.ManagedResourceReader(cli).Get(ctx, client.ObjectKeyFromObject(secret), fresh); err != nil {
				return client.IgnoreNotFound(err)
			}
			if fresh.UID != secret.UID || packageComponent(fresh) != component {
				return fmt.Errorf("package %s changed during reconciliation", secret.Name)
			}
			secret = fresh
		}
		if secret.DeletionTimestamp != nil || (secret.Annotations[v1.LabelUnInstall] != "" && secret.Annotations[v1.LabelInstall] == "") {
			if err := settleBeforeUninstall(ctx, cli, secret); err != nil {
				return err
			}
		}
	}
	reader := client.Reader(cli)
	if secret.DeletionTimestamp != nil || act == consts.HandleActionDelete {
		reader = apply.ManagedResourceReader(cli)
	}
	mp := new(v1.MiddlewarePackage)
	err := reader.Get(ctx, client.ObjectKey{Name: secret.Name}, mp)
	if apiErrors.IsNotFound(err) {
		mp = nil
	} else if err != nil {
		return err
	}
	switch act {
	case consts.HandleActionPublish, consts.HandleActionUpdate:
		if secret.GetDeletionTimestamp() != nil {
			return uninstallPackage(ctx, cli, secret, mp)
		}

		// If MiddlewarePackage already registered and no install/uninstall
		// action pending, skip tarball decompression entirely. This avoids
		// loading all 600+ packages into memory on every pod restart.
		_, hasInstall := secret.Annotations[v1.LabelInstall]
		_, hasUnInstall := secret.Annotations[v1.LabelUnInstall]
		pending := secret.Annotations[pendingSwitch] != ""
		if mp != nil && !hasInstall && !hasUnInstall && !pending {
			return nil
		}

		// Recovery uses the recorded preimages, including when the archive no
		// longer parses. Registration was completed before pendingSwitch was set.
		if pending && (hasInstall || !hasUnInstall) {
			return activatePackage(ctx, cli, secret)
		}
		if hasInstall && secret.Annotations[v1.AnnotationInstallError] != "" && secret.Annotations[v1.AnnotationInstallDigest] == packageReleaseDigest(secret) {
			return nil
		}

		pkg, err := packages.Get(ctx, cli, secret.Name)
		if err == nil && (pkg.Metadata.Name == "" || pkg.Metadata.Version == "") {
			err = fmt.Errorf("%w: metadata.yaml requires name and version", packages.ErrInvalidArchive)
		}
		if err != nil {
			if hasInstall && errors.Is(err, packages.ErrInvalidArchive) {
				return recordInstallError(ctx, cli, secret, packageReleaseDigest(secret), err.Error())
			}
			return err
		}

		mp = &v1.MiddlewarePackage{
			TypeMeta: metav1.TypeMeta{
				Kind:       "MiddlewarePackage",
				APIVersion: "middleware.cn/v1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:   secret.Name,
				Labels: normalizedPackageLabels(secret.Labels),
			},
			Spec: v1.MiddlewarePackageSpec{
				Name:        pkg.Metadata.Name,
				Version:     pkg.Metadata.Version,
				Owner:       pkg.Metadata.Owner,
				Type:        pkg.Metadata.Type,
				Description: pkg.Metadata.Description,
				Catalog:     packageCatalog(pkg.Files),
			},
		}
		if err := k8s.CreateMiddlewarePackage(ctx, cli, mp); apiErrors.IsAlreadyExists(err) {
			if err := k8s.UpdateMiddlewarePackage(ctx, cli, mp); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}

		if hasInstall || pending {
			return activatePackage(ctx, cli, secret)
		}
		if hasUnInstall {
			return uninstallPackage(ctx, cli, secret, mp)
		}

	case consts.HandleActionDelete:
		if mp == nil {
			return nil
		}
		// An informer miss can also be a late event for a replaced Secret.
		// Confirm the package archive is gone before deleting its catalog entry.
		current := &metav1.PartialObjectMetadata{}
		current.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
		err = reader.Get(ctx, client.ObjectKey{Namespace: packages.DataNamespace, Name: secret.Name}, current)
		if !apiErrors.IsNotFound(err) {
			return err
		}
		message, err := packageUsageMessage(ctx, cli, mp.Name)
		if err != nil {
			return err
		}
		if message != "" {
			return errors.New(message)
		}
		if err := client.IgnoreNotFound(k8s.DeleteMiddlewarePackage(ctx, cli, mp)); err != nil {
			return err
		}
		packages.InvalidatePackageCache(secret.Name)
		return nil
	}

	return nil
}

func HandleResource(ctx context.Context, cli client.Client, act consts.HandleAction, secretName string) error {
	if act == consts.HandleActionPublish {
		secret := new(corev1.Secret)
		if err := apply.ManagedResourceReader(cli).Get(ctx, client.ObjectKey{Namespace: packages.DataNamespace, Name: secretName}, secret); err != nil {
			return err
		}
		before := secret.DeepCopy()
		secret.Annotations = writableMetadata(secret.Annotations)
		secret.Annotations[v1.LabelInstall] = "true"
		if err := cli.Patch(ctx, secret, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		return HandleSecret(ctx, cli, secret, act)
	}
	mp := new(v1.MiddlewarePackage)
	if err := apply.ManagedResourceReader(cli).Get(ctx, client.ObjectKey{Name: secretName}, mp); err != nil {
		return err
	}
	return handlePackageResources(ctx, cli, act, mp)
}

// The archive supplies the name only. Ownership and delete preconditions must
// come from the current API object, which may have been replaced by a newer package.
func deletePackageResource(ctx context.Context, cli client.Client, mp *v1.MiddlewarePackage, name string, live client.Object) error {
	if err := apply.ManagedResourceReader(cli).Get(ctx, client.ObjectKey{Name: name}, live); err != nil {
		return client.IgnoreNotFound(err)
	}
	return retireDefinition(ctx, cli, mp, live, false)
}

func retireDefinition(ctx context.Context, cli client.Client, mp *v1.MiddlewarePackage, live client.Object, dry bool) error {
	name := live.GetName()
	owned, err := packageOwnsDefinition(mp, live)
	if err != nil || !owned {
		return err
	}
	uid, rv := live.GetUID(), live.GetResourceVersion()
	if uid == "" || rv == "" {
		return fmt.Errorf("cannot verify identity of %T %q for deletion", live, name)
	}
	opts := []client.DeleteOption{client.Preconditions{UID: &uid, ResourceVersion: &rv}}
	if dry {
		opts = append(opts, client.DryRunAll)
	}
	if err := cli.Delete(ctx, live, opts...); err != nil && !apiErrors.IsNotFound(err) {
		return fmt.Errorf("delete %T %q owned by package %s: %w", live, name, mp.Name, err)
	}
	if !dry && len(live.GetFinalizers()) > 0 {
		// DELETE can be accepted while a finalizer still holds the old
		// definition. Keep the cleanup record until this UID is gone.
		gvk, err := cli.GroupVersionKindFor(live)
		if err != nil {
			return err
		}
		current := new(metav1.PartialObjectMetadata)
		current.SetGroupVersionKind(gvk)
		if err := apply.ManagedResourceReader(cli).Get(ctx, client.ObjectKeyFromObject(live), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID == uid {
			return fmt.Errorf("waiting for finalizers on %s %s owned by package %s", gvk.Kind, name, mp.Name)
		}
	}
	return nil
}

func packageOwnsDefinition(mp *v1.MiddlewarePackage, live client.Object) (bool, error) {
	name := live.GetName()
	owner := metav1.GetControllerOfNoCopy(live)
	labels := live.GetLabels()
	pkgName, version := labels[v1.LabelPackageName], labels[v1.LabelPackageVersion]
	gvk := k8s.MiddlewarePackageGroupVersionKind()
	if owner == nil || owner.Kind != gvk.Kind || owner.APIVersion != gvk.GroupVersion().String() || owner.UID == "" || owner.Name == "" || owner.Name != pkgName || version == "" {
		return false, fmt.Errorf("cannot verify package ownership of %T %q: controller=%v, package=%q, version=%q", live, name, owner, pkgName, version)
	}
	if owner.Name != mp.Name && owner.UID != mp.UID {
		return false, nil
	}
	if owner.Name != mp.Name || owner.UID != mp.UID || version != mp.Spec.Version {
		return false, fmt.Errorf("package ownership conflict for %T %q: observed %s (UID %s, version %s), uninstalling %s (UID %s, version %s)", live, name, pkgName, owner.UID, version, mp.Name, mp.UID, mp.Spec.Version)
	}
	return true, nil
}
