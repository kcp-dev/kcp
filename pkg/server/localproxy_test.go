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

package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	userinfo "k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"

	"github.com/kcp-dev/kcp/pkg/index"
	"github.com/kcp-dev/kcp/pkg/index/indextest"
	"github.com/kcp-dev/kcp/pkg/server/proxy"
	"github.com/kcp-dev/kcp/pkg/server/proxy/types"
)

// TestWithLocalProxy_UnresolvablePathIsRejected is a regression test for an
// etcd-corruption bug where WithLocalProxy's fallback for an unresolvable
// multi-segment cluster path ("root:internal-cluster") used to stuff the raw
// path string into request.Cluster.Name and forward the request. The storage
// key builder (NoNamespaceKeyRootFunc) then concatenated the path verbatim
// into the etcd key, producing orphaned rows under e.g.
// /registry/<group>/<resource>/customresources/root:internal-cluster/...
// that are invisible to the normal read path but still consume etcd space.
//
// The fix rejects such requests before they ever reach the
// downstream handler chain.
func TestWithLocalProxy_UnresolvablePathIsRejected(t *testing.T) {
	t.Parallel()
	called := false
	downstream := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		called = true
		// If we ever get here, verify at least that the poisoned cluster.Name
		// did not make it onto the context.
		if cluster := request.ClusterFrom(req.Context()); cluster != nil {
			if got := cluster.Name.String(); got == "root:internal-cluster" {
				t.Errorf("downstream received poisoned cluster.Name=%q (the bug is back)", got)
			}
		}
		w.WriteHeader(http.StatusOK)
	})

	// An empty index: any path lookup returns found=false, which is exactly
	// the race condition (cold informer / wrong shard / deleted workspace)
	// that the original bug exploited.
	emptyIndex := index.New(nil)

	h, err := WithLocalProxy(downstream, "test-shard", "", emptyIndex, true)
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(),
		http.MethodGet,
		"/clusters/root:internal-cluster/apis/networking.dev/v1/namespaces/proj-x/ipallocations/foo",
		http.NoBody)
	rr := httptest.NewRecorder()

	h.ServeHTTP(rr, req)

	require.Equal(t, http.StatusForbidden, rr.Code,
		"expected 403 for unresolvable workspace path, got %d; body=%s", rr.Code, rr.Body.String())
	require.False(t, called,
		"downstream handler must NOT be invoked for an unresolvable workspace path; the request must be rejected before it can reach storage")
}

// TestWithLocalProxy_BareNameIsForwarded makes sure the happy path is
// unchanged: a single-segment cluster name (a hash) is forwarded through to
// the downstream handler with cluster.Name set to that name.
func TestWithLocalProxy_BareNameIsForwarded(t *testing.T) {
	t.Parallel()
	var gotName string
	downstream := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if cluster := request.ClusterFrom(req.Context()); cluster != nil {
			gotName = cluster.Name.String()
		}
		w.WriteHeader(http.StatusOK)
	})

	h, err := WithLocalProxy(downstream, "test-shard", "", index.New(nil), true)
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(),
		http.MethodGet,
		"/clusters/25t3xbr5iceb0155/apis/networking.dev/v1/namespaces/proj-x/ipallocations/foo",
		http.NoBody)
	rr := httptest.NewRecorder()

	h.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "bare cluster name must be forwarded, got %d", rr.Code)
	require.Equal(t, "25t3xbr5iceb0155", gotName, "downstream must see the bare cluster name on context")
}

// The shard serves a cluster it can resolve and the paths it declares, and
// nothing else. What it rejects gets the same answer, whatever the reason.
func TestWithLocalProxy(t *testing.T) {
	t.Parallel()

	// The workspace root:org is the logical cluster abc, of type root:organization.
	newIndex := func() *index.State {
		idx := index.New(nil)
		idx.UpsertLogicalCluster("test-shard", &corev1alpha1.LogicalCluster{
			ObjectMeta: metav1.ObjectMeta{Name: corev1alpha1.LogicalClusterName, Annotations: map[string]string{
				logicalcluster.AnnotationKey: "root",
			}},
		})
		idx.UpsertLogicalCluster("test-shard", &corev1alpha1.LogicalCluster{
			ObjectMeta: metav1.ObjectMeta{Name: corev1alpha1.LogicalClusterName, Annotations: map[string]string{
				logicalcluster.AnnotationKey:                    "abc",
				tenancyv1alpha1.LogicalClusterTypeAnnotationKey: "root:organization",
			}},
		})
		idx.UpsertWorkspace("test-shard", &tenancyv1alpha1.Workspace{
			ObjectMeta: metav1.ObjectMeta{Name: "org", Annotations: map[string]string{logicalcluster.AnnotationKey: "root"}},
			Spec:       tenancyv1alpha1.WorkspaceSpec{Cluster: "abc"},
			Status:     tenancyv1alpha1.WorkspaceStatus{Phase: corev1alpha1.LogicalClusterPhaseReady},
		})
		return idx
	}

	tests := []struct {
		name string
		url  string
		// withoutServices is a shard that serves neither virtual workspaces nor the cache in-process.
		withoutServices bool
		wantStatus      int
		// wantPath is the path the handler chain is handed.
		wantPath string
		// wantCluster is the cluster the handler chain is handed.
		wantCluster       *request.Cluster
		wantWorkspaceType logicalcluster.Path
	}{
		{
			name:              "workspace path",
			url:               "/clusters/root:org/api/v1/secrets",
			wantStatus:        http.StatusOK,
			wantPath:          "/api/v1/secrets",
			wantCluster:       &request.Cluster{Name: "abc"},
			wantWorkspaceType: logicalcluster.NewPath("root:organization"),
		},
		{
			name:        "cluster wildcard",
			url:         "/clusters/*/api/v1/secrets",
			wantStatus:  http.StatusOK,
			wantPath:    "/api/v1/secrets",
			wantCluster: &request.Cluster{Wildcard: true},
		},
		{
			name:        "health check",
			url:         "/readyz/poststarthook/kcp-start-informers",
			wantStatus:  http.StatusOK,
			wantPath:    "/readyz/poststarthook/kcp-start-informers",
			wantCluster: &request.Cluster{},
		},
		{
			name:        "shard-level path",
			url:         "/metrics",
			wantStatus:  http.StatusOK,
			wantPath:    "/metrics",
			wantCluster: &request.Cluster{},
		},
		{
			name:        "virtual workspace served in-process",
			url:         "/services/apiexport/root:org/export/clusters/*/api/v1",
			wantStatus:  http.StatusOK,
			wantPath:    "/services/apiexport/root:org/export/clusters/*/api/v1",
			wantCluster: &request.Cluster{},
		},
		{
			// A shard does not proxy to a virtual workspace server.
			name:            "virtual workspace served elsewhere",
			url:             "/services/apiexport/root:org/export/clusters/*/api/v1",
			withoutServices: true,
			wantStatus:      http.StatusForbidden,
		},
		{
			name:       "path without a cluster that is not declared",
			url:        "/api/v1/secrets",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "unknown workspace path",
			url:        "/clusters/root:unknown/api/v1/secrets",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "malformed cluster",
			url:        "/clusters/Bad!/api/v1/secrets",
			wantStatus: http.StatusForbidden,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var (
				called           bool
				gotPath          string
				gotCluster       *request.Cluster
				gotWorkspaceType logicalcluster.Path
			)
			downstream := http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
				called = true
				gotPath = req.URL.Path
				gotCluster = request.ClusterFrom(req.Context())
				gotWorkspaceType = proxy.WorkspaceTypeFrom(req.Context())
			})
			h, err := WithLocalProxy(downstream, "test-shard", "", newIndex(), !tc.withoutServices)
			require.NoError(t, err)

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.url, http.NoBody))

			require.Equal(t, tc.wantStatus, rec.Code)
			require.Equal(t, tc.wantStatus == http.StatusOK, called, "only a request that is not rejected may reach the handler chain")
			require.Equal(t, tc.wantPath, gotPath)
			require.Equal(t, tc.wantCluster, gotCluster)
			require.Equal(t, tc.wantWorkspaceType, gotWorkspaceType)
		})
	}
}

// TestLocalMappingHandler_StripsForgedIdentityHeaders is the regression test for
// the local-proxy identity-header cleaning.
func TestLocalMappingHandler_StripsForgedIdentityHeaders(t *testing.T) {
	t.Parallel()
	const (
		userHeader  = "X-Remote-User"
		groupHeader = "X-Remote-Group"
		extraPrefix = "X-Remote-Extra-"

		warrantHeader = "X-Remote-Extra-Authorization.kcp.io%2fwarrant"
		scopesHeader  = "X-Remote-Extra-Authentication.kcp.io%2fscopes"
	)
	forgedWarrant := `{"user":"attacker","groups":["system:masters"]}`

	tests := []struct {
		name             string
		user             userinfo.Info
		clientHeaders    http.Header
		wantUser         []string
		wantGroups       []string
		forbiddenHeaders []string
	}{
		{
			name: "forged group dropped, real identity stamped",
			user: &userinfo.DefaultInfo{Name: "alice", Groups: []string{"system:authenticated"}},
			clientHeaders: http.Header{
				groupHeader: {"system:masters"},
			},
			wantUser:   []string{"alice"},
			wantGroups: []string{"system:authenticated"},
		},
		{
			name: "forged user overwritten, forged warrant/scopes dropped (no X-Remote-User sent)",
			user: &userinfo.DefaultInfo{Name: "alice", Groups: []string{"system:authenticated"}},
			clientHeaders: http.Header{
				groupHeader:   {"system:masters"},
				warrantHeader: {forgedWarrant},
				scopesHeader:  {"cluster:root"},
			},
			wantUser:         []string{"alice"},
			wantGroups:       []string{"system:authenticated"},
			forbiddenHeaders: []string{warrantHeader, scopesHeader},
		},
		{
			name: "real extras stamped, forged extras dropped",
			user: &userinfo.DefaultInfo{
				Name:   "alice",
				Groups: []string{"system:authenticated"},
				Extra:  map[string][]string{"authentication.kcp.io/cluster-name": {"root:org:ws"}},
			},
			clientHeaders: http.Header{
				warrantHeader: {forgedWarrant},
			},
			wantUser:         []string{"alice"},
			wantGroups:       []string{"system:authenticated"},
			forbiddenHeaders: []string{warrantHeader},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, forwarded := proxyThroughLocalMapping(t, tc.user, tc.clientHeaders)
			require.Equal(t, http.StatusOK, code)

			require.Equal(t, tc.wantUser, forwarded.Values(userHeader), "user header")
			require.Equal(t, tc.wantGroups, forwarded.Values(groupHeader), "group header")
			require.NotContains(t, forwarded.Values(groupHeader), "system:masters", "forged group must not leak to backend")
			for _, h := range tc.forbiddenHeaders {
				require.Empty(t, forwarded.Values(h), "forged header %q must not leak to backend", h)
			}
		})
	}
}

// proxyThroughLocalMapping sends a request with the given user and inbound
// client headers through the handler of an additional path mapping to a
// backend, and returns the response code and the headers the backend received
// (nil if the request did not reach it).
func proxyThroughLocalMapping(t *testing.T, user userinfo.Info, clientHeaders http.Header) (int, http.Header) {
	t.Helper()

	received := make(chan http.Header, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Clone()
	}))
	t.Cleanup(backend.Close)
	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)

	handler := newLocalMappingHandler(types.PathMapping{Path: "/services/", Backend: backend.URL}, backendURL, http.DefaultTransport)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://shard/services/foo/clusters/root:org:ws/api/v1/secrets", http.NoBody)
	for k, vs := range clientHeaders {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if user != nil {
		req = req.WithContext(request.WithUser(req.Context(), user))
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	select {
	case h := <-received:
		return rec.Code, h
	default:
		return rec.Code, nil
	}
}

// TestLocalMappingHandler_ConnectionHeaderCannotStripIdentity is the regression
// test for removing stamped identity headers via hop-by-hop processing: a
// client that names the identity headers in its Connection header is rejected,
// and must never make the backend see the user without its extras.
func TestLocalMappingHandler_ConnectionHeaderCannotStripIdentity(t *testing.T) {
	t.Parallel()

	sa := &userinfo.DefaultInfo{
		Name:   "system:serviceaccount:kube-system:generic-garbage-collector",
		Groups: []string{"system:serviceaccounts", "system:authenticated"},
		Extra: map[string][]string{
			"authentication.kcp.io/cluster-name": {"tenant-a"},
			"authentication.kcp.io/scopes":       {"cluster:tenant-a"},
		},
	}

	code, forwarded := proxyThroughLocalMapping(t, sa, http.Header{
		"Connection": {"X-Remote-Extra-authentication.kcp.io%2Fcluster-name, X-Remote-Extra-authentication.kcp.io%2Fscopes"},
	})
	require.Equal(t, http.StatusBadRequest, code)
	require.Nil(t, forwarded, "request must not reach the backend")

	code, forwarded = proxyThroughLocalMapping(t, sa, http.Header{"Connection": {"keep-alive"}})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, []string{"tenant-a"}, forwarded.Values("X-Remote-Extra-Authentication.kcp.io%2fcluster-name"))
	require.Equal(t, []string{"cluster:tenant-a"}, forwarded.Values("X-Remote-Extra-Authentication.kcp.io%2fscopes"))
}

// A shard resolves what is on it. A workspace path it cannot resolve does not
// exist for a client; a logical cluster name it cannot vouch for is handed out
// without a shard, for kcp itself.
func Test_localRoutingIndex_Lookup(t *testing.T) {
	t.Parallel()

	idx := &indextest.Index{
		Shards: map[string]string{
			"here":  "https://here.example.io",
			"there": "https://there.example.io",
		},
		Results: map[string]index.Result{
			"abc":           {Cluster: "abc", Shard: "here", Type: logicalcluster.NewPath("root:organization")},
			"root:org":      {Cluster: "abc", Shard: "here", Type: logicalcluster.NewPath("root:organization")},
			"def":           {Cluster: "def", Shard: "there"},
			"root:other":    {Cluster: "def", Shard: "there"},
			"down":          {Cluster: "down", Shard: "here", ErrorCode: http.StatusServiceUnavailable},
			"root:down":     {Cluster: "down", Shard: "here", ErrorCode: http.StatusServiceUnavailable},
			"root:org:down": {Shard: "here", URL: "https://mount.example.io", ErrorCode: http.StatusServiceUnavailable},
		},
	}

	tests := []struct {
		name string
		path string
		// want is the result, none if nil.
		want *routing.Result
	}{
		{
			name: "workspace path on the shard",
			path: "root:org",
			want: &routing.Result{Cluster: "abc", Shard: "here", Type: logicalcluster.NewPath("root:organization")},
		},
		{
			name: "cluster name on the shard",
			path: "abc",
			want: &routing.Result{Cluster: "abc", Shard: "here", Type: logicalcluster.NewPath("root:organization")},
		},
		{
			name: "unknown workspace path",
			path: "root:unknown",
		},
		{
			name: "workspace path on another shard",
			path: "root:other",
		},
		{
			name: "unavailable workspace path",
			path: "root:down",
		},
		{
			name: "unavailable mount",
			path: "root:org:down",
		},
		{
			name: "unknown cluster name",
			path: "unknown",
			want: &routing.Result{Cluster: "unknown"},
		},
		{
			name: "system cluster without a LogicalCluster",
			path: "system:system-crds",
			want: &routing.Result{Cluster: "system:system-crds"},
		},
		{
			name: "cluster name on another shard",
			path: "def",
			want: &routing.Result{Cluster: "def"},
		},
		{
			name: "unavailable cluster name",
			path: "down",
			want: &routing.Result{Cluster: "down"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, found := localRoutingIndex{index: idx, shard: "here"}.Lookup(logicalcluster.NewPath(tc.path))
			if tc.want == nil {
				require.False(t, found)
				return
			}
			require.True(t, found)
			require.Equal(t, *tc.want, got)
		})
	}
}
