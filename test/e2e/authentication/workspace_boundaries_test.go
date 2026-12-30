/*
Copyright 2026 The kcp Authors.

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

package authentication

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xrstf/mockoidc"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"

	"github.com/kcp-dev/kcp/test/e2e/fixtures/authfixtures"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// boundaryWorkspace is a workspace on the root shard admitting tokens of mock without any claim prefix.
type boundaryWorkspace struct {
	mock *mockoidc.MockOIDC
	// targets are the ways to reach the workspace: the front-proxy and its shard.
	targets    map[string]*rest.Config
	secretPath string
}

// setupBoundaryWorkspace creates a workspace with a Secret readable by the user
// alice@example.com and the group "Domain Users", and waits until every target admits alice.
func setupBoundaryWorkspace(t *testing.T) boundaryWorkspace {
	t.Helper()

	server := kcptesting.SharedKcpServer(t)
	if len(server.ShardNames()) < 2 {
		t.Skip("This test requires a multi-shard setup with a front-proxy.")
	}

	kcpConfig := server.BaseConfig(t)
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(kcpConfig)
	require.NoError(t, err)
	kcpClusterClient, err := kcpclientset.NewForConfig(kcpConfig)
	require.NoError(t, err)

	basePath, _ := kcptesting.NewWorkspaceFixture(t, server, logicalcluster.NewPath("root"), kcptesting.WithNamePrefix("oidc-boundaries"), kcptesting.WithRootShard())
	mock, ca := authfixtures.StartMockOIDC(t, server)

	_, err = kcpClusterClient.Cluster(basePath).TenancyV1alpha1().WorkspaceAuthenticationConfigurations().Create(t.Context(), &tenancyv1alpha1.WorkspaceAuthenticationConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "unprefixed"},
		Spec: tenancyv1alpha1.WorkspaceAuthenticationConfigurationSpec{
			JWT: []tenancyv1alpha1.JWTAuthenticator{authfixtures.MockJWTAuthenticator(t, mock, ca, "", "")},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	wsType := authfixtures.CreateWorkspaceType(t, t.Context(), kcpClusterClient, basePath, "with-oidc", "unprefixed")
	path, ws := kcptesting.NewWorkspaceFixture(t, server, basePath, kcptesting.WithRootShard(), kcptesting.WithType(basePath, tenancyv1alpha1.WorkspaceTypeName(wsType)))

	_, err = kubeClusterClient.Cluster(path).CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "boundaries"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = kubeClusterClient.Cluster(path).CoreV1().Secrets("boundaries").Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "protected"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	authfixtures.GrantWorkspaceAccess(t, t.Context(), kubeClusterClient, path, "grant-oidc-user", "cluster-admin", []rbacv1.Subject{
		{Kind: "User", Name: "alice@example.com"},
		{Kind: "Group", Name: "Domain Users"},
	})

	w := boundaryWorkspace{
		mock: mock,
		targets: map[string]*rest.Config{
			"front-proxy": kcpConfig,
			"shard":       server.ShardSystemMasterBaseConfig(t, corev1alpha1.RootShard),
		},
		secretPath: "/clusters/" + ws.Spec.Cluster + "/api/v1/namespaces/boundaries/secrets/protected",
	}

	token := authfixtures.CreateOIDCToken(t, mock, "alice", "alice@example.com", nil)
	for name, cfg := range w.targets {
		t.Logf("Waiting for the %s to admit a valid token...", name)
		require.Eventually(t, func() bool {
			return getWithToken(t, cfg, token, w.secretPath, false) == http.StatusOK
		}, wait.ForeverTestTimeout, 500*time.Millisecond)
	}

	return w
}

// getWithToken returns the status code of a GET request for path.
// upgrade sends it as a websocket upgrade request.
func getWithToken(t *testing.T, cfg *rest.Config, token, path string, upgrade bool) int {
	t.Helper()

	client, err := rest.HTTPClientFor(framework.ConfigWithToken(token, cfg))
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, cfg.Host+path, http.NoBody)
	require.NoError(t, err)
	if upgrade {
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
	}

	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	return resp.StatusCode
}

// requireStatus sends token to every target, with and without an upgrade.
func (w boundaryWorkspace) requireStatus(t *testing.T, token, path string, expected int) {
	t.Helper()

	for name, cfg := range w.targets {
		for _, upgrade := range []bool{false, true} {
			assert.Equal(t, expected, getWithToken(t, cfg, token, path, upgrade), "GET %s via %s, upgrade=%v", path, name, upgrade)
		}
	}
}

func TestWorkspaceOIDCUntrimmedIdentity(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	w := setupBoundaryWorkspace(t)

	testcases := map[string]struct {
		email    string
		groups   []string
		expected int
	}{
		"valid user": {
			email:    "alice@example.com",
			expected: http.StatusOK,
		},
		"valid group with inner space": {
			email:    "bob@example.com",
			groups:   []string{"Domain Users"},
			expected: http.StatusOK,
		},
		"group without access": {
			email:    "bob@example.com",
			groups:   []string{"team-a"},
			expected: http.StatusForbidden,
		},
		"group with leading space": {
			email:    "bob@example.com",
			groups:   []string{" Domain Users"},
			expected: http.StatusUnauthorized,
		},
		"group with leading tab": {
			email:    "bob@example.com",
			groups:   []string{"\tDomain Users"},
			expected: http.StatusUnauthorized,
		},
		"group with trailing space": {
			email:    "bob@example.com",
			groups:   []string{"Domain Users "},
			expected: http.StatusUnauthorized,
		},
		"username with leading space": {
			email:    " alice@example.com",
			expected: http.StatusUnauthorized,
		},
		"username with leading tab": {
			email:    "\talice@example.com",
			expected: http.StatusUnauthorized,
		},
		"username with trailing space": {
			email:    "alice@example.com ",
			expected: http.StatusUnauthorized,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			token := authfixtures.CreateOIDCToken(t, w.mock, "subject", tc.email, tc.groups)
			w.requireStatus(t, token, w.secretPath, tc.expected)
		})
	}
}

func TestWorkspaceOIDCAudiences(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	w := setupBoundaryWorkspace(t)
	workspaceAudience := w.mock.Config().ClientID

	testcases := map[string]struct {
		audiences []string
		expected  int
	}{
		"both audiences": {
			audiences: []string{workspaceAudience, authfixtures.KcpAudience},
			expected:  http.StatusOK,
		},
		"both and an unrelated one": {
			audiences: []string{"other", authfixtures.KcpAudience, workspaceAudience},
			expected:  http.StatusOK,
		},
		"only the workspace audience": {
			audiences: []string{workspaceAudience},
			expected:  http.StatusUnauthorized,
		},
		"only the global audience": {
			audiences: []string{authfixtures.KcpAudience},
			expected:  http.StatusUnauthorized,
		},
		"unrelated audience": {
			audiences: []string{"other"},
			expected:  http.StatusUnauthorized,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			token := authfixtures.CreateOIDCTokenWithAudiences(t, w.mock, "alice", "alice@example.com", nil, tc.audiences)
			w.requireStatus(t, token, w.secretPath, tc.expected)
		})
	}
}
