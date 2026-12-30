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

package filters

import (
	"context"
	"net/http"

	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"
)

// WithScopedBypass sends requests for a logical cluster, the cluster wildcard
// or a mounted workspace straight into chain, and only the others through mux.
//
// The mux in front of the shard's handler chain registers path
// prefixes, e.g. `/services/...` for the virtual workspaces and the
// cache server.
// These must not capture a request for a cluster.
func WithScopedBypass(mux, chain http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if IsScoped(req.Context()) {
			chain.ServeHTTP(w, req)
			return
		}
		mux.ServeHTTP(w, req)
	})
}

// IsScoped reports whether the request of ctx is for a logical cluster,
// the cluster wildcard or a mounted workspace.
func IsScoped(ctx context.Context) bool {
	if routing.MountFrom(ctx) != nil {
		return true
	}
	cluster := request.ClusterFrom(ctx)
	return cluster != nil && (cluster.Wildcard || !cluster.Name.Empty())
}
