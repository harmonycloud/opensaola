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

package middlewareaction

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/apply"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const upgradeActionSecretType corev1.SecretType = "middleware.cn/upgrade-pre-actions"

type upgradeActionJournal struct {
	cli            client.Client
	owner          client.ObjectKey
	secret         *corev1.Secret
	primaryPending bool
	legacy         bool
}

// Keep only the latest upgrade's step results for this MID. A revision uses
// its own selection and generation. CUE output and exposed command output can
// contain credentials, so they never enter annotations, status, or events.
func HandleUpgradePreActions(ctx context.Context, cli client.Client, mid *v1.Middleware, id string, primaryPending, legacy bool) error {
	if len(mid.Spec.PreActions) == 0 {
		return nil
	}
	sum := sha256.Sum256([]byte(mid.UID))
	key := client.ObjectKey{Namespace: mid.Namespace, Name: fmt.Sprintf("opensaola-upgrade-%x", sum[:16])}
	scope := fmt.Sprintf("%s/%d/%s/%s/%s", id, mid.Generation, mid.Labels[v1.LabelPackageName], mid.Labels[v1.LabelPackageVersion], mid.Spec.Baseline)
	secret := new(corev1.Secret)
	err := apply.ManagedResourceReader(cli).Get(ctx, key, secret)
	switch {
	case apierrors.IsNotFound(err):
		secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(mid, v1.GroupVersion.WithKind("Middleware"))}}, Type: upgradeActionSecretType}
	case err != nil:
		return err
	case secret.Type != upgradeActionSecretType || !metav1.IsControlledBy(secret, mid):
		return fmt.Errorf("upgrade receipt Secret %s belongs to another owner", key)
	}
	if oldScope := string(secret.Data["scope"]); oldScope != scope {
		if strings.HasPrefix(oldScope, id+"/") && len(secret.Data["running"]) != 0 {
			return fmt.Errorf("outcome of an earlier command in this upgrade is unconfirmed; verify its effect before requesting another upgrade")
		}
		secret.Data = map[string][]byte{"scope": []byte(scope)}
	}
	journal := &upgradeActionJournal{cli: cli, owner: client.ObjectKeyFromObject(mid), secret: secret, primaryPending: primaryPending, legacy: legacy}
	return handlePreActions(ctx, cli, mid, false, journal)
}

func (j *upgradeActionJournal) save(ctx context.Context) error {
	live := new(v1.Middleware)
	if err := apply.ManagedResourceReader(j.cli).Get(ctx, j.owner, live); err != nil {
		return err
	}
	if err := apply.CheckMiddlewareUpgradeOwner(ctx, live); err != nil {
		return err
	}
	// resourceVersion prevents a stale worker from claiming a command or
	// replacing the receipt of a concurrent publication.
	if j.secret.ResourceVersion == "" {
		return j.cli.Create(ctx, j.secret)
	}
	return j.cli.Update(ctx, j.secret)
}

func (j *upgradeActionJournal) runCommand(ctx context.Context, key string, step v1.Step, cmd *exec.Cmd) ([]byte, error) {
	key = "cmd." + key
	if j.legacy && !j.primaryPending {
		return nil, fmt.Errorf("outcome of legacy pre-action command %q is unconfirmed; verify its effect before requesting another upgrade", step.Name)
	}
	if j.primaryPending {
		return nil, fmt.Errorf("confirmed pre-action %q has no saved command result; verify the previous upgrade before requesting it again", step.Name)
	}
	if pending := string(j.secret.Data["running"]); pending != "" {
		return nil, fmt.Errorf("outcome of pre-action command %q (receipt %s) is unconfirmed; verify its effect before requesting another upgrade", step.Name, pending)
	}
	j.secret.Data["running"] = []byte(key)
	if err := j.save(ctx); err != nil {
		return nil, err
	}
	output, runErr := cmd.CombinedOutput()
	delete(j.secret.Data, "running")
	if runErr == nil {
		// A non-exposed command only needs a durable success receipt.
		j.secret.Data[key] = []byte{}
		if step.Output.Expose {
			j.secret.Data[key] = output
		}
	}
	if saveErr := j.save(ctx); saveErr != nil {
		return nil, errors.Join(runErr, saveErr)
	}
	return output, runErr
}
