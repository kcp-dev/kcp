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
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"

	"github.com/kcp-dev/kcp/pkg/server/filters"
)

// scoped is what the handler behind WithScope was called with.
type scoped struct {
	called  bool
	path    string
	shard   request.Shard
	cluster *request.Cluster
}

func serveWithScope(t *testing.T, url string, header http.Header) (int, scoped) {
	t.Helper()

	var got scoped
	next := http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		got = scoped{
			called:  true,
			path:    req.URL.Path,
			shard:   request.ShardFrom(req.Context()),
			cluster: request.ClusterFrom(req.Context()),
		}
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://cache.example"+url, http.NoBody)
	req.Header = header
	rec := httptest.NewRecorder()
	filters.WithAcceptHeader(WithScope(next)).ServeHTTP(rec, req)

	return rec.Code, got
}

func TestWithScope(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		url         string
		wantPath    string
		wantShard   request.Shard
		wantCluster *request.Cluster
	}{
		{
			name:        "shard and cluster",
			url:         "/shards/amber/clusters/abc/apis/apis.kcp.io/v1alpha1/apiexports",
			wantPath:    "/apis/apis.kcp.io/v1alpha1/apiexports",
			wantShard:   "amber",
			wantCluster: &request.Cluster{Name: "abc"},
		},
		{
			name:        "every shard and every cluster",
			url:         "/shards/*/clusters/*/apis/apis.kcp.io/v1alpha1/apiexports",
			wantPath:    "/apis/apis.kcp.io/v1alpha1/apiexports",
			wantShard:   "*",
			wantCluster: &request.Cluster{Wildcard: true},
		},
		{
			name:        "system cluster",
			url:         "/shards/sapphire/clusters/system:sapphire/apis",
			wantPath:    "/apis",
			wantShard:   "sapphire",
			wantCluster: &request.Cluster{Name: "system:sapphire"},
		},
		{
			name:        "below the service prefix",
			url:         "/services/cache/shards/amber/clusters/abc/apis",
			wantPath:    "/apis",
			wantShard:   "amber",
			wantCluster: &request.Cluster{Name: "abc"},
		},
		{
			name:        "nothing below the cluster",
			url:         "/shards/amber/clusters/abc",
			wantPath:    "/",
			wantShard:   "amber",
			wantCluster: &request.Cluster{Name: "abc"},
		},
		{
			// WithCacheShardLevelPaths rejects it by the shard it comes with.
			name:        "shard-level path below a cluster keeps its scope",
			url:         "/shards/amber/clusters/abc/metrics",
			wantPath:    "/metrics",
			wantShard:   "amber",
			wantCluster: &request.Cluster{Name: "abc"},
		},
		{
			name:     "liveness without a scope",
			url:      "/livez",
			wantPath: "/livez",
		},
		{
			name:     "readiness sub-check without a scope",
			url:      "/readyz/ping",
			wantPath: "/readyz/ping",
		},
		{
			name:     "health without a scope",
			url:      "/healthz",
			wantPath: "/healthz",
		},
		{
			name:     "metrics without a scope",
			url:      "/metrics",
			wantPath: "/metrics",
		},
		{
			name:     "readiness below the service prefix",
			url:      "/services/cache/readyz",
			wantPath: "/readyz",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			code, got := serveWithScope(t, tc.url, nil)
			require.Equal(t, http.StatusOK, code)
			require.True(t, got.called)
			require.Equal(t, tc.wantPath, got.path)
			require.Equal(t, tc.wantShard, got.shard)
			require.Equal(t, tc.wantCluster, got.cluster)
		})
	}
}

func TestWithScopeRejects(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"no shard":                      "/clusters/abc/apis",
		"neither shard nor cluster":     "/apis/apis.kcp.io/v1alpha1/apiexports",
		"root":                          "/",
		"shard without anything":        "/shards/amber",
		"shard without a cluster":       "/shards/amber/apis/apis.kcp.io/v1alpha1/apiexports",
		"workspace path as cluster":     "/shards/amber/clusters/root:org/apis",
		"invalid cluster":               "/shards/amber/clusters/Bad!/apis",
		"invalid shard":                 "/shards/Bad!/clusters/abc/apis",
		"workspace path as shard":       "/shards/root:org/clusters/abc/apis",
		"service prefix alone":          "/services/cache",
		"other service":                 "/services/other/shards/amber/clusters/abc/apis",
		"path that starts like a probe": "/livezz",
	}

	for name, url := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			code, got := serveWithScope(t, url, nil)
			require.Equal(t, http.StatusForbidden, code)
			require.False(t, got.called, "a rejected request must not reach the handler")
		})
	}
}

// The storage layer needs to know about a partial metadata request
// to read the cluster from the storage keys of a request for the cluster wildcard.
func TestWithScopePartialMetadata(t *testing.T) {
	t.Parallel()

	header := http.Header{
		"Accept": {"application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1"},
	}
	code, got := serveWithScope(t, "/shards/*/clusters/*/apis/apis.kcp.io/v1alpha1/apiexports", header)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, &request.Cluster{Wildcard: true, PartialMetadataRequest: true}, got.cluster)
}

func TestWithCacheShardLevelPaths(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		path           string
		shard          request.Shard
		cluster        *request.Cluster
		wantStatus     int
		wantNextCalled bool
	}{
		{
			name:           "non-shard path passes through",
			path:           "/apis/apis.kcp.io/v1alpha1/apiexports",
			shard:          request.Shard("amber"),
			cluster:        &request.Cluster{Name: logicalcluster.Name("ws-1234")},
			wantStatus:     http.StatusOK,
			wantNextCalled: true,
		},
		{
			name:           "metrics with no shard and no cluster passes through",
			path:           "/metrics",
			wantStatus:     http.StatusOK,
			wantNextCalled: true,
		},
		{
			name:           "metrics with shard set is rejected with 501",
			path:           "/metrics",
			shard:          request.Shard("amber"),
			wantStatus:     http.StatusNotImplemented,
			wantNextCalled: false,
		},
		{
			name:           "metrics with cluster set is rejected with 501",
			path:           "/metrics",
			cluster:        &request.Cluster{Name: logicalcluster.Name("ws-1234")},
			wantStatus:     http.StatusNotImplemented,
			wantNextCalled: false,
		},
		{
			name:           "metrics with both shard and cluster set is rejected",
			path:           "/metrics",
			shard:          request.Shard("amber"),
			cluster:        &request.Cluster{Name: logicalcluster.Name("ws-1234")},
			wantStatus:     http.StatusNotImplemented,
			wantNextCalled: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			nextCalled := false
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				nextCalled = true
				w.WriteHeader(http.StatusOK)
			})

			h := WithCacheShardLevelPaths(next)

			ctx := context.Background()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "https://cache.example"+tc.path, http.NoBody)
			if !tc.shard.Empty() {
				ctx = request.WithShard(ctx, tc.shard)
			}
			if tc.cluster != nil {
				ctx = request.WithCluster(ctx, *tc.cluster)
			}
			req = req.WithContext(ctx)
			rec := httptest.NewRecorder()

			h.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Errorf("status: got %d, want %d", rec.Code, tc.wantStatus)
			}
			if nextCalled != tc.wantNextCalled {
				t.Errorf("nextCalled: got %v, want %v", nextCalled, tc.wantNextCalled)
			}
		})
	}
}
