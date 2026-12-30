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

package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"

	"github.com/kcp-dev/kcp/pkg/index"
	"github.com/kcp-dev/kcp/pkg/index/indextest"
	"github.com/kcp-dev/kcp/pkg/server/proxy/types"
)

// newTestIndex knows the workspace root:org as logical cluster abc on shard one,
// with a mounted workspace below it, and a few workspaces a client must not reach.
func newTestIndex() *indextest.Index {
	org := index.Result{
		Cluster: "abc",
		Shard:   "one",
		Type:    logicalcluster.NewPath("root:organization"),
	}
	return &indextest.Index{
		Shards: map[string]string{
			"one": "https://shard-one.example.io/base",
			// As shards are usually reached: at the root of their host.
			"two": "https://shard-two.example.io",
		},
		Results: map[string]index.Result{
			"abc":      org,
			"root:org": org,
			"root:org:mounted": {
				Shard: "one",
				URL:   "https://mount.example.io/target",
			},
			"root:other": {
				Cluster: "def",
				Shard:   "two",
			},
			"root:org:badmount": {
				Shard: "one",
				URL:   "http://mount.example.io/target",
			},
			"root:orphan:mounted": {
				Shard: "one",
				URL:   "https://mount.example.io/target",
			},
			"root:down": {
				Cluster:   "down",
				Shard:     "one",
				ErrorCode: http.StatusServiceUnavailable,
			},
			"root:elsewhere": {
				Cluster: "elsewhere",
				Shard:   "gone",
			},
			"system:admin": {
				Cluster: "system:admin",
				Shard:   "one",
			},
		},
	}
}

// served is what became of a request sent through the handler of the front-proxy.
type served struct {
	// target is the URL the request was forwarded to, empty if it was not forwarded.
	target string
	// header are the headers the backend got, without those every forwarder adds.
	header http.Header
	// cluster, shard and workspaceType are what the authentication was handed.
	cluster       *request.Cluster
	shard         string
	workspaceType logicalcluster.Path
}

// recordingTransport records into got the request it is given instead of sending it.
type recordingTransport struct {
	got *served
}

func (r recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.got.target = req.URL.String()
	r.got.header = req.Header.Clone()
	// What every forwarder adds on its own.
	for _, name := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Kcp-Hops", "User-Agent"} {
		r.got.header.Del(name)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       http.NoBody,
		Request:    req,
	}, nil
}

// serve sends a request for requestURL through the handler of a front-proxy
// with the shards, a mapping that names a cluster, one that does not,
// and one whose backend reads the caller from other headers.
// caller is who the front-proxy authenticated, nobody if nil.
func serve(t *testing.T, idx index.Index, caller user.Info, requestURL string) (*httptest.ResponseRecorder, served) {
	t.Helper()

	mappings := []types.PathMapping{
		{Path: "/clusters/"},
		{Path: "/services/org/clusters/{cluster}", Backend: "https://backend.example.io/base"},
		{Path: "/services/plain", Backend: "https://backend.example.io/base"},
		{
			Path:              "/services/custom",
			Backend:           "https://backend.example.io/base",
			UserHeader:        "X-Backend-User",
			GroupHeader:       "X-Backend-Group",
			ExtraHeaderPrefix: "X-Backend-Extra-",
		},
	}

	var got served
	authenticate := func(handler http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := req.Context()
			got.cluster = request.ClusterFrom(ctx)
			got.shard = routing.ShardFrom(ctx)
			got.workspaceType = routing.WorkspaceTypeFrom(ctx)
			if caller != nil {
				req = req.WithContext(request.WithUser(ctx, caller))
			}
			handler.ServeHTTP(w, req)
		})
	}
	newTransport := func(string, string, string) (http.RoundTripper, error) {
		return recordingTransport{got: &got}, nil
	}

	// The virtual workspace server of the one shard that was discovered.
	peers := testPeers(t, "https://seed.example.io")
	require.NoError(t, peers.UpsertShard("one", "https://virtual-workspaces.example.io"))

	handler, err := NewHandler(t.Context(), mappings, idx, authenticate, newTransport, peers)
	require.NoError(t, err)

	// A client that tries to pass for bob in every way a backend could believe.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, requestURL, http.NoBody)
	req.Header = http.Header{
		"Accept":           {"application/json"},
		"Authorization":    {"Bearer token"},
		"Impersonate-User": {"bob"},
		"X-Remote-User":    {"bob"},
		"X-Remote-Group":   {"system:masters"},
		"X-Backend-User":   {"bob"},
		"Cookie":           {"session=bob"},
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec, got
}

// A request must end up at the backend of its mapping, for the shards
// at the shard of its cluster, with the cluster resolved before the authentication.
func TestNewHandler(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		url  string
		// wantTarget is the URL the request is forwarded to.
		wantTarget string
		// wantCluster, wantShard and wantWorkspaceType are what the authentication is handed.
		wantCluster       *request.Cluster
		wantShard         string
		wantWorkspaceType logicalcluster.Path
	}{
		{
			name:              "workspace path goes to the shard of its cluster, by the name of the cluster",
			url:               "/clusters/root:org/api/v1/secrets?limit=5",
			wantTarget:        "https://shard-one.example.io/base/clusters/abc/api/v1/secrets?limit=5",
			wantCluster:       &request.Cluster{Name: "abc"},
			wantShard:         "one",
			wantWorkspaceType: logicalcluster.NewPath("root:organization"),
		},
		{
			name:              "cluster name goes to the shard of the cluster",
			url:               "/clusters/abc/api/v1/secrets",
			wantTarget:        "https://shard-one.example.io/base/clusters/abc/api/v1/secrets",
			wantCluster:       &request.Cluster{Name: "abc"},
			wantShard:         "one",
			wantWorkspaceType: logicalcluster.NewPath("root:organization"),
		},
		{
			name:        "shard at the root of its host",
			url:         "/clusters/root:other/api/v1/secrets",
			wantTarget:  "https://shard-two.example.io/clusters/def/api/v1/secrets",
			wantCluster: &request.Cluster{Name: "def"},
			wantShard:   "two",
		},
		{
			name:              "nothing below the cluster",
			url:               "/clusters/root:org",
			wantTarget:        "https://shard-one.example.io/base/clusters/abc",
			wantCluster:       &request.Cluster{Name: "abc"},
			wantShard:         "one",
			wantWorkspaceType: logicalcluster.NewPath("root:organization"),
		},
		{
			name:       "mounted workspace goes to the shard of its parent, below the cluster of the parent",
			url:        "/clusters/root:org:mounted/api/v1/secrets",
			wantTarget: "https://shard-one.example.io/base/clusters/abc:mounted/api/v1/secrets",
			wantShard:  "one",
		},
		{
			name:              "mapping that names a cluster gets it resolved and keeps its path",
			url:               "/services/org/clusters/root:org/apis/v1?limit=5",
			wantTarget:        "https://backend.example.io/base/services/org/clusters/root:org/apis/v1?limit=5",
			wantCluster:       &request.Cluster{Name: "abc"},
			wantShard:         "one",
			wantWorkspaceType: logicalcluster.NewPath("root:organization"),
		},
		{
			// Never to a shard: a shard must not proxy to a virtual workspace server.
			name:       "Admin workspace goes to the virtual workspace server of a shard",
			url:        "/services/admin/clusters/root/apis/core.kcp.io/v1alpha1/shards?limit=5",
			wantTarget: "https://virtual-workspaces.example.io/services/admin/clusters/root/apis/core.kcp.io/v1alpha1/shards?limit=5",
		},
		{
			name:       "mapping that names no cluster gets none, whatever its path says",
			url:        "/services/plain/clusters/root:org/apis/v1",
			wantTarget: "https://backend.example.io/base/services/plain/clusters/root:org/apis/v1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rec, got := serve(t, newTestIndex(), nil, tc.url)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, tc.wantTarget, got.target)
			require.Equal(t, tc.wantCluster, got.cluster)
			require.Equal(t, tc.wantShard, got.shard)
			require.Equal(t, tc.wantWorkspaceType, got.workspaceType)
		})
	}
}

// What a backend of the front-proxy gets of a request: the caller where the
// front-proxy has to vouch for it, the credentials of the caller where the
// backend can authenticate them itself, and nothing else the client claims.
func TestNewHandlerIdentity(t *testing.T) {
	t.Parallel()

	alice := &user.DefaultInfo{
		Name:   "alice",
		Groups: []string{"team-a"},
	}

	tests := []struct {
		name string
		url  string
		// caller is who the front-proxy authenticated, nobody if nil.
		caller user.Info
		want   http.Header
	}{
		{
			name:   "caller the front-proxy authenticated",
			url:    "/clusters/abc/api/v1",
			caller: alice,
			want: http.Header{
				"X-Remote-User":    {"alice"},
				"X-Remote-Group":   {"team-a"},
				"Impersonate-User": {"bob"},
				"Accept":           {"application/json"},
			},
		},
		{
			name: "caller the front-proxy did not authenticate",
			url:  "/clusters/abc/api/v1",
			want: http.Header{
				"Authorization":    {"Bearer token"},
				"Impersonate-User": {"bob"},
				"Accept":           {"application/json"},
			},
		},
		{
			name:   "backend that reads the caller from other headers",
			url:    "/services/custom/apis/v1",
			caller: alice,
			want: http.Header{
				"X-Backend-User":   {"alice"},
				"X-Backend-Group":  {"team-a"},
				"Impersonate-User": {"bob"},
				"Accept":           {"application/json"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rec, got := serve(t, newTestIndex(), tc.caller, tc.url)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, tc.want, got.header)
		})
	}
}

// A client must not learn from the front-proxy which clusters exist:
// every rejection is the same answer.
func TestNewHandlerRejects(t *testing.T) {
	t.Parallel()

	reference, _ := serve(t, newTestIndex(), nil, "/clusters/root:nothing/api/v1")
	require.Equal(t, http.StatusForbidden, reference.Code)

	tests := map[string]string{
		"unknown workspace path":                  "/clusters/root:unknown/api/v1",
		"unknown cluster name":                    "/clusters/unknown/api/v1",
		"cluster wildcard":                        "/clusters/*/api/v1",
		"system cluster the index knows":          "/clusters/system:admin/api/v1",
		"unavailable workspace":                   "/clusters/root:down/api/v1",
		"cluster on a shard without a URL":        "/clusters/root:elsewhere/api/v1",
		"mount with a target that is not allowed": "/clusters/root:org:badmount/api/v1",
		"mount whose parent is unknown":           "/clusters/root:orphan:mounted/api/v1",
		"no cluster":                              "/clusters",
		"no mapping":                              "/api/v1",
		"mapping with an unknown cluster":         "/services/org/clusters/root:unknown/apis/v1",
		"mapping with the cluster wildcard":       "/services/org/clusters/*/apis/v1",

		// The targets are built from the decoded path: none of these may get that far.
		"escaped slash in the cluster":           "/clusters/root%2Forg/api/v1",
		"escaped parent element below a cluster": "/clusters/abc/%2e%2e/root:other/api/v1",
		"parent element below a mapping":         "/services/plain/../../clusters/abc/api/v1",
		"empty element":                          "/clusters//abc/api/v1",
	}

	for name, requestURL := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			rec, got := serve(t, newTestIndex(), nil, requestURL)
			require.Equal(t, http.StatusForbidden, rec.Code)
			require.Empty(t, got.target, "a rejected request must not be forwarded")
			require.Equal(t, reference.Body.String(), rec.Body.String(), "every rejection must give the same answer")
		})
	}
}

// After a migration a watch has to start over, since the resource versions
// of the new shard are not those of the old one.
func TestNewHandlerMigration(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		migrated      bool
		url           string
		wantStatus    int
		wantForwarded bool
		// wantRegistered is how many cluster contexts the index handed out.
		wantRegistered int
	}{
		{
			name:       "migrated, watch from a resource version",
			migrated:   true,
			url:        "/clusters/abc/api/v1/secrets?watch=true&resourceVersion=8326",
			wantStatus: http.StatusGone,
		},
		{
			name:           "migrated, watch from the start",
			migrated:       true,
			url:            "/clusters/abc/api/v1/secrets?watch=true",
			wantStatus:     http.StatusOK,
			wantForwarded:  true,
			wantRegistered: 1,
		},
		{
			name:          "migrated, list from a resource version",
			migrated:      true,
			url:           "/clusters/abc/api/v1/secrets?resourceVersion=8326",
			wantStatus:    http.StatusOK,
			wantForwarded: true,
		},
		{
			name:           "not migrated, watch from a resource version",
			url:            "/clusters/abc/api/v1/secrets?watch=true&resourceVersion=8326",
			wantStatus:     http.StatusOK,
			wantForwarded:  true,
			wantRegistered: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			idx := newTestIndex()
			idx.RecentlyMigratedClusters = map[logicalcluster.Name]bool{"abc": tc.migrated}

			rec, got := serve(t, idx, nil, tc.url)
			require.Equal(t, tc.wantStatus, rec.Code)
			require.Equal(t, tc.wantForwarded, got.target != "", "only a request that is not answered here may reach a backend")
			require.Equal(t, "one", got.shard, "the authentication must come before any answer about a migration")
			require.NotContains(t, rec.Body.String(), "abc", "the answer must not name the logical cluster a path resolves to")
			require.Equal(t, tc.wantRegistered, int(idx.Registered.Load()), "a forwarded watch must be bound to the context of its cluster")
		})
	}
}
