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
	"net/http"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"

	"github.com/kcp-dev/kcp/pkg/authorization/bootstrap"
	"github.com/kcp-dev/kcp/pkg/authorization/shardpaths"
)

// unknownClusterGroups are the groups of kcp itself,
// which may address a logical cluster the index does not know.
var unknownClusterGroups = sets.New(
	// The loopback client during bootstrap, for system clusters.
	bootstrap.SystemMastersGroup,
	// The workspace scheduler creating the LogicalCluster of a new workspace.
	bootstrap.SystemLogicalClusterAdmin,
	// The workspace controllers managing the LogicalCluster of a workspace on another shard.
	// TODO(ntnn): Goes away once scheduling moved to a front-proxy service.
	bootstrap.SystemExternalLogicalClusterAdmin,
	// The virtual workspace server sending TokenReviews and SubjectAccessReviews for a cluster on another shard.
	// TODO(ntnn): This feels wrong. Even system:kcp:admin shouldn't bypass the index check.
	// The VW probably needs some changes.
	bootstrap.SystemKcpAdminGroup,
)

// WithRejectUnknownCluster rejects a request for a logical cluster name the
// index of the shard did not resolve, unless kcp itself makes it.
//
// It must run behind the authentication and in front of the impersonation,
// to decide on the caller and not on who the caller acts as.
func WithRejectUnknownCluster(handler http.Handler) http.Handler {
	forbidden := routing.Forbidden()

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx := req.Context()

		// Delegate if the lc in the context is nil (== request not for
		// a cluster), a wildcard request or a mount.
		cluster := request.ClusterFrom(ctx)
		if cluster == nil || cluster.Wildcard || cluster.Name.Empty() {
			handler.ServeHTTP(w, req)
			return
		}

		// The cluster has been resolved by the index.
		if routing.ShardFrom(ctx) != "" {
			handler.ServeHTTP(w, req)
			return
		}

		// Delegate for paths like /metrics
		// TODO(ntnn): Not quite sure if this is right. To me this feels wrong.
		// Static routes like /metrics should be an early handler after authn/authz
		// and before dynamic routing like clusters happens.
		if shardpaths.Paths.Has(req.URL.Path) {
			handler.ServeHTTP(w, req)
			return
		}

		// Delegate if the user is authorized to bypass the unknown
		// cluster check.
		if user, ok := request.UserFrom(ctx); ok && unknownClusterGroups.HasAny(user.GetGroups()...) {
			handler.ServeHTTP(w, req)
			return
		}

		klog.FromContext(ctx).V(4).Info("rejecting request for a logical cluster the index does not know", "cluster", cluster.Name)
		forbidden.ServeHTTP(w, req)
	})
}
