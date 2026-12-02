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
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"

	"github.com/kcp-dev/kcp/pkg/server/proxy"
)

var teamWorkspaceType = logicalcluster.NewPath("root:team")

type singleTypeAuthenticatorIndex struct {
	workspaceType logicalcluster.Path
	authenticator authenticator.Request
}

func (i singleTypeAuthenticatorIndex) Lookup(wsType logicalcluster.Path) (authenticator.Request, bool) {
	if wsType != i.workspaceType {
		return nil, false
	}
	return i.authenticator, true
}

func fixedUserAuthenticator(extra map[string][]string) authenticator.Request {
	return authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
		return &authenticator.Response{
			User: &user.DefaultInfo{Name: "alice", Extra: extra},
		}, true, nil
	})
}

func ancestorsInTree(cluster logicalcluster.Name) []logicalcluster.Name {
	tree := map[logicalcluster.Name][]logicalcluster.Name{
		"three": {"two", "one", "root"},
		"two":   {"one", "root"},
		"one":   {"root"},
	}
	return tree[cluster]
}

func resolvedRequest(t *testing.T, authIndex AuthenticatorIndex, ancestors func(logicalcluster.Name) []logicalcluster.Name, cluster logicalcluster.Name) *http.Request {
	t.Helper()
	ctx := request.WithCluster(t.Context(), request.Cluster{Name: cluster})
	ctx = proxy.WithWorkspaceType(ctx, teamWorkspaceType)
	incoming := httptest.NewRequestWithContext(ctx, http.MethodGet, "/clusters/"+cluster.String()+"/api", http.NoBody)

	var resolved *http.Request
	handler := WithWorkspaceAuthResolver(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		resolved = req
	}), authIndex, ancestors)
	handler.ServeHTTP(httptest.NewRecorder(), incoming)

	require.NotNil(t, resolved, "the resolver did not pass the request on")
	return resolved
}

func TestWorkspaceAuthenticatorClusterExtras(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		ancestors func(logicalcluster.Name) []logicalcluster.Name
		cluster   logicalcluster.Name
		userExtra map[string][]string
		wantExtra map[string][]string
	}{
		{
			name:      "a user logging in to a nested cluster gets its ancestors, parent first",
			ancestors: ancestorsInTree,
			cluster:   "three",
			wantExtra: map[string][]string{
				"authentication.kcp.io/scopes":            {"cluster:three"},
				"authentication.kcp.io/cluster-name":      {"three"},
				"authentication.kcp.io/cluster-ancestors": {"two", "one", "root"},
			},
		},
		{
			name:      "a user logging in to another cluster of the tree gets the ancestors of that cluster",
			ancestors: ancestorsInTree,
			cluster:   "two",
			wantExtra: map[string][]string{
				"authentication.kcp.io/scopes":            {"cluster:two"},
				"authentication.kcp.io/cluster-name":      {"two"},
				"authentication.kcp.io/cluster-ancestors": {"one", "root"},
			},
		},
		{
			name:      "a user logging in to a cluster without ancestors has no ancestors key",
			ancestors: ancestorsInTree,
			cluster:   "root",
			wantExtra: map[string][]string{
				"authentication.kcp.io/scopes":       {"cluster:root"},
				"authentication.kcp.io/cluster-name": {"root"},
			},
		},
		{
			name:    "without an ancestors function the user has no ancestors key",
			cluster: "three",
			wantExtra: map[string][]string{
				"authentication.kcp.io/scopes":       {"cluster:three"},
				"authentication.kcp.io/cluster-name": {"three"},
			},
		},
		{
			name:      "an ancestors value already on the user is replaced by the ancestors of the cluster",
			ancestors: ancestorsInTree,
			cluster:   "three",
			userExtra: map[string][]string{
				"authentication.kcp.io/cluster-ancestors": {"elsewhere"},
			},
			wantExtra: map[string][]string{
				"authentication.kcp.io/scopes":            {"cluster:three"},
				"authentication.kcp.io/cluster-name":      {"three"},
				"authentication.kcp.io/cluster-ancestors": {"two", "one", "root"},
			},
		},
		{
			name:      "an ancestors value already on the user is removed when the cluster has no ancestors",
			ancestors: ancestorsInTree,
			cluster:   "root",
			userExtra: map[string][]string{
				"authentication.kcp.io/cluster-ancestors": {"elsewhere"},
			},
			wantExtra: map[string][]string{
				"authentication.kcp.io/scopes":       {"cluster:root"},
				"authentication.kcp.io/cluster-name": {"root"},
			},
		},
		{
			name:    "an ancestors value already on the user is removed without an ancestors function",
			cluster: "three",
			userExtra: map[string][]string{
				"authentication.kcp.io/cluster-ancestors": {"elsewhere"},
			},
			wantExtra: map[string][]string{
				"authentication.kcp.io/scopes":       {"cluster:three"},
				"authentication.kcp.io/cluster-name": {"three"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			authIndex := singleTypeAuthenticatorIndex{
				workspaceType: teamWorkspaceType,
				authenticator: fixedUserAuthenticator(tc.userExtra),
			}
			req := resolvedRequest(t, authIndex, tc.ancestors, tc.cluster)

			response, authenticated, err := NewWorkspaceAuthenticator().AuthenticateRequest(req)

			require.NoError(t, err)
			require.True(t, authenticated, "the workspace authenticator did not authenticate the user")
			require.Equal(t, tc.wantExtra, response.User.GetExtra(), "unexpected extras for a user logging in to %q", tc.cluster)
		})
	}
}

func TestWorkspaceAuthenticatorPassesOnARejectedRequestUnchanged(t *testing.T) {
	t.Parallel()
	errRejected := errors.New("token rejected")
	authIndex := singleTypeAuthenticatorIndex{
		workspaceType: teamWorkspaceType,
		authenticator: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
			return nil, false, errRejected
		}),
	}
	req := resolvedRequest(t, authIndex, ancestorsInTree, "three")

	response, authenticated, err := NewWorkspaceAuthenticator().AuthenticateRequest(req)

	require.ErrorIs(t, err, errRejected, "the error of the delegate was not passed on")
	require.False(t, authenticated, "a request the delegate rejected came back authenticated")
	require.Nil(t, response, "a request the delegate rejected came back with a response")
}
