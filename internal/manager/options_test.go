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

package manager

import (
	"testing"
	"time"

	v1 "github.com/harmonycloud/opensaola/api/v1"
	"github.com/harmonycloud/opensaola/internal/service/consts"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/rest"
)

func TestNewScheme(t *testing.T) {
	t.Parallel()
	s := NewScheme()
	if !s.Recognizes(corev1.SchemeGroupVersion.WithKind("Secret")) {
		t.Fatal("expected scheme to recognize corev1 Secret")
	}
	if !s.Recognizes(appsv1.SchemeGroupVersion.WithKind("Deployment")) {
		t.Fatal("expected scheme to recognize appsv1 Deployment")
	}
	if !s.Recognizes(apiextensionsv1.SchemeGroupVersion.WithKind("CustomResourceDefinition")) {
		t.Fatal("expected scheme to recognize apiextensionsv1 CustomResourceDefinition")
	}
	if !s.Recognizes(v1.GroupVersion.WithKind("Middleware")) {
		t.Fatal("expected scheme to recognize middleware.cn/v1 Middleware")
	}
}

func TestValidateLeaderElection(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{
			name: "disabled ignores invalid timings",
			cfg: Config{
				EnableLeaderElection:        false,
				LeaderElectionLeaseDuration: 10 * time.Second,
				LeaderElectionRenewDeadline: 20 * time.Second,
				LeaderElectionRetryPeriod:   30 * time.Second,
			},
			wantErr: false,
		},
		{
			name: "valid production defaults",
			cfg: Config{
				EnableLeaderElection:        true,
				LeaderElectionLeaseDuration: 60 * time.Second,
				LeaderElectionRenewDeadline: 45 * time.Second,
				LeaderElectionRetryPeriod:   15 * time.Second,
			},
			wantErr: false,
		},
		{
			name: "renew equal to lease rejected",
			cfg: Config{
				EnableLeaderElection:        true,
				LeaderElectionLeaseDuration: 30 * time.Second,
				LeaderElectionRenewDeadline: 30 * time.Second,
				LeaderElectionRetryPeriod:   10 * time.Second,
			},
			wantErr: true,
		},
		{
			name: "retry equal to renew rejected",
			cfg: Config{
				EnableLeaderElection:        true,
				LeaderElectionLeaseDuration: 60 * time.Second,
				LeaderElectionRenewDeadline: 20 * time.Second,
				LeaderElectionRetryPeriod:   20 * time.Second,
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateLeaderElection(tc.cfg)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateLeaderElection() err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestBuildRESTConfigs(t *testing.T) {
	t.Parallel()
	base := &rest.Config{
		Host:    "https://example.invalid:6443",
		QPS:     12,
		Burst:   24,
		Timeout: 5 * time.Second,
	}
	cfg := Config{
		KubeQPS:                     100,
		KubeBurst:                   200,
		KubeTimeout:                 20 * time.Second,
		EnableLeaderElection:        true,
		LeaderElectionRenewDeadline: 45 * time.Second,
	}

	biz, leader := BuildRESTConfigs(base, cfg)
	if base.QPS != 12 || base.Burst != 24 || base.Timeout != 5*time.Second {
		t.Fatalf("base config was mutated: %+v", base)
	}
	if biz.QPS != 100 || biz.Burst != 200 || biz.Timeout != 20*time.Second {
		t.Fatalf("unexpected business config: qps=%v burst=%d timeout=%s", biz.QPS, biz.Burst, biz.Timeout)
	}
	if leader.QPS != 5 || leader.Burst != 10 || leader.Timeout != 10*time.Second {
		t.Fatalf("unexpected leader config: qps=%v burst=%d timeout=%s", leader.QPS, leader.Burst, leader.Timeout)
	}

	cfg.LeaderElectionRetryPeriod = 3 * time.Second
	_, shortLeader := BuildRESTConfigs(base, cfg)
	if shortLeader.Timeout != 3*time.Second {
		t.Fatalf("leader.Timeout = %s, want capped at RetryPeriod 3s", shortLeader.Timeout)
	}
}

func TestSecretCacheOptions(t *testing.T) {
	t.Parallel()
	byObj := SecretCacheOptions()
	if byObj.Label == nil {
		t.Fatal("expected label selector on Secret cache")
	}
	if !byObj.Label.Matches(labels.Set{v1.LabelProject: consts.ProjectOpenSaola}) {
		t.Fatal("expected OpenSaola project label to match Secret cache selector")
	}
	if byObj.Label.Matches(labels.Set{"other": "value"}) {
		t.Fatal("expected unrelated label not to match Secret cache selector")
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "pkg-redis",
			Namespace:   "opensaola-data",
			Labels:      map[string]string{v1.LabelProject: consts.ProjectOpenSaola},
			Annotations: map[string]string{"keep": "yes"},
		},
		Data: map[string][]byte{"package": []byte("secret-bytes")},
	}
	transformed, err := byObj.Transform(secret)
	if err != nil {
		t.Fatalf("Transform() error = %v", err)
	}
	out, ok := transformed.(*corev1.Secret)
	if !ok {
		t.Fatalf("expected *corev1.Secret, got %T", transformed)
	}
	if out.Data != nil {
		t.Fatalf("expected Secret.Data to be stripped, got %v", out.Data)
	}
	if out.Annotations["keep"] != "yes" {
		t.Fatalf("expected annotations to survive Transform, got %v", out.Annotations)
	}
}

func TestBuildManagerOptions(t *testing.T) {
	t.Parallel()
	scheme := NewScheme()
	leaderCfg := &rest.Config{Host: "https://example.invalid"}
	cfg := Config{
		MetricsAddr:                   "0",
		ProbeAddr:                     ":8080",
		EnableLeaderElection:          true,
		LeaderElectionLeaseDuration:   60 * time.Second,
		LeaderElectionRenewDeadline:   45 * time.Second,
		LeaderElectionRetryPeriod:     15 * time.Second,
		LeaderElectionReleaseOnCancel: true,
	}

	opts := BuildManagerOptions(scheme, leaderCfg, cfg)
	if opts.LeaderElectionID != leaderElectionID {
		t.Fatalf("unexpected LeaderElectionID = %q", opts.LeaderElectionID)
	}
	if opts.MapperProvider == nil {
		t.Fatal("expected MapperProvider to be set")
	}
	if !opts.LeaderElection || !opts.LeaderElectionReleaseOnCancel {
		t.Fatal("expected leader election options to propagate")
	}
	if opts.LeaseDuration == nil || *opts.LeaseDuration != 60*time.Second {
		t.Fatalf("unexpected LeaseDuration = %v", opts.LeaseDuration)
	}
	var foundSecretCache bool
	for obj, byObj := range opts.Cache.ByObject {
		if _, ok := obj.(*corev1.Secret); ok {
			foundSecretCache = byObj.Transform != nil && byObj.Label != nil
		}
	}
	if !foundSecretCache {
		t.Fatal("expected Secret ByObject cache config")
	}
}

func TestBuildWatchHTTPClientAndManagerForwarding(t *testing.T) {
	t.Parallel()
	base := &rest.Config{
		Host:    "https://example.invalid:6443",
		Timeout: 30 * time.Second,
	}
	watchClient, err := BuildWatchHTTPClient(base)
	if err != nil {
		t.Fatalf("BuildWatchHTTPClient() error = %v", err)
	}
	if watchClient == nil {
		t.Fatal("expected non-nil watch HTTP client")
	}
	if base.Timeout != 30*time.Second {
		t.Fatalf("BuildWatchHTTPClient mutated base.Timeout = %s, want 30s", base.Timeout)
	}
	if watchClient.Timeout != 0 {
		t.Fatalf("watchClient.Timeout = %s, want 0", watchClient.Timeout)
	}

	opts := BuildManagerOptions(NewScheme(), &rest.Config{Host: "https://example.invalid"}, Config{
		WatchHTTPClient: watchClient,
	})
	if opts.Cache.HTTPClient != watchClient {
		t.Fatalf("opts.Cache.HTTPClient = %p, want %p", opts.Cache.HTTPClient, watchClient)
	}
}
