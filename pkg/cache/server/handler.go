/*
Copyright 2022 The kcp Authors.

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
	"fmt"
	"net/http"
	"time"

	"k8s.io/apiserver/pkg/audit"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/virtual-workspace-framework/framework"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/hops"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"

	"github.com/kcp-dev/kcp/pkg/authorization/shardpaths"
	"github.com/kcp-dev/kcp/pkg/server/filters"
)

// servicePrefix is the path the cache server is also reached below,
// when it runs inside a shard.
const servicePrefix = "/services/cache"

// WithScope routes requests by shard and cluster and puts both into the context.
// The handler gets the path below the cluster.
//
// For example:
//
// /shards/*/clusters/*/apis/apis.kcp.io/v1alpha1/apiexports
//
// /shards/amber/clusters/*/apis/apis.kcp.io/v1alpha1/apiexports
//
// /services/cache/shards/amber/clusters/system:amber/apis/apis.kcp.io/v1alpha1/apiexports
//
// Without shard and cluster only the health endpoints and the paths declared
// shard-level in pkg/authorization/shardpaths (e.g. /metrics) are served,
// so that probes and scrapers can reach the cache server directly.
// Every other request is rejected with 403.
func WithScope(handler http.Handler) http.Handler {
	mux := routing.NewMux(routing.MuxOptions{StripPrefix: true})
	segments := map[string]routing.Segment{
		"shard": shardSegment,
		framework.ClusterWildcard: filters.WithPartialMetadata(
			routing.ClusterSegment(routing.ClusterOptions{AllowWildcard: true}),
		),
	}

	unscoped := append([]string{"/livez", "/readyz", "/healthz"}, shardpaths.Paths.UnsortedList()...)

	mux.Handle("/shards/{shard}/clusters/{cluster}", segments, handler)
	mux.Handle(servicePrefix+"/shards/{shard}/clusters/{cluster}", segments, handler)
	for _, path := range unscoped {
		mux.Handle(path, nil, handler)
		mux.Handle(servicePrefix+path, nil, http.StripPrefix(servicePrefix, handler))
	}

	return mux
}

// shardSegment puts the shard of a request into the context.
// A shard is named like a logical cluster, or is `*` for every shard.
func shardSegment(ctx context.Context, value string) (context.Context, error) {
	shard, ok := routing.Parse(value)
	if ok {
		_, ok = routing.Cluster(shard)
	}
	if !ok {
		return nil, fmt.Errorf("shard %q is malformed", value)
	}
	return request.WithShard(ctx, request.Shard(value)), nil
}

// WithCacheShardLevelPaths enforces that shard-level URLs (see
// pkg/authorization/shardpaths) are not reachable via a shard- or
// workspace-scoped cache server URL such as
// /services/cache/shards/<sh>/clusters/<ws>/metrics. The data exposed at these
// paths is process-wide and has no per-shard or per-workspace meaning.
//
// Must run AFTER WithScope so the request context
// reflects whether either prefix was present in the original URL.
func WithCacheShardLevelPaths(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !shardpaths.Paths.Has(req.URL.Path) {
			handler.ServeHTTP(w, req)
			return
		}
		shardScope := request.ShardFrom(req.Context())
		cluster := request.ClusterFrom(req.Context())
		if !shardScope.Empty() || (cluster != nil && !cluster.Name.Empty()) {
			audit.AddAuditAnnotation(req.Context(), "shardpaths.kcp.io/rejected", req.URL.Path)
			http.Error(w, "shard-level endpoint not available at shard or workspace scope", http.StatusNotImplemented)
			return
		}
		handler.ServeHTTP(w, req)
	})
}

// WithRejectForwardedRequests rejects any request that a kcp component forwarded,
// which a request carrying a hop header was, e.g. through a workspace mount.
// The cache server is never a legitimate target of forwarding.
func WithRejectForwardedRequests(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if hops.Forwarded(req.Header) {
			audit.AddAuditAnnotation(req.Context(), "mount.tenancy.kcp.io/rejected", req.URL.Path)
			http.Error(w, "the cache server cannot be the target of forwarding, such as a workspace mount", http.StatusBadRequest)
			return
		}
		handler.ServeHTTP(w, req)
	})
}

// WithSyntheticDelay injects a synthetic delay to calls, to exacerbate timing issues and expose inconsistent client behavior.
func WithSyntheticDelay(handler http.Handler, delay time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		time.Sleep(delay)
		handler.ServeHTTP(w, req)
	})
}
