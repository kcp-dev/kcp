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

package builder

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"
	"slices"

	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/virtual-workspace-framework/framework"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/handler"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/rootapiserver"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing/forward"

	bootstrappolicy "github.com/kcp-dev/kcp/pkg/authorization/bootstrap"
	"github.com/kcp-dev/kcp/pkg/logging"
	"github.com/kcp-dev/kcp/pkg/virtual/migratingworkspaces"
)

func BuildVirtualWorkspace(
	cfg *rest.Config,
	rootPathPrefix string,
) ([]rootapiserver.NamedVirtualWorkspace, error) {
	// Build clients that talk directly to the local shard.
	localCfg := rest.CopyConfig(cfg)

	vw := &handler.VirtualWorkspace{
		RootPathResolver: framework.RootPathResolverFunc(resolveRootPath),
		Authorizer: authorizer.AuthorizerFunc(func(ctx context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
			if a.GetUser() == nil {
				return authorizer.DecisionDeny, "no user info", nil
			}
			if !slices.Contains(a.GetUser().GetGroups(), bootstrappolicy.SystemExternalLogicalClusterAdmin) {
				return authorizer.DecisionDeny, "user is not in group " + bootstrappolicy.SystemExternalLogicalClusterAdmin, nil
			}
			return authorizer.DecisionAllow, "", nil
		}),
		ReadyChecker: framework.ReadyFunc(func() error {
			return nil
		}),
		HandlerFactory: handler.HandlerFactory(func(rootAPIServerConfig genericapiserver.CompletedConfig) (http.Handler, error) {
			return newMigratingHandler(localCfg)
		}),
	}

	return []rootapiserver.NamedVirtualWorkspace{
		{
			Name:             migratingworkspaces.VirtualWorkspaceName,
			VirtualWorkspace: vw,
			Routes: []routing.Route{
				{
					Pattern: path.Join(rootPathPrefix, "clusters/{cluster}"),
					Segments: map[string]routing.Segment{
						framework.ClusterWildcard: routing.ClusterSegment(routing.ClusterOptions{}),
					},
				},
			},
		},
	}, nil
}

// resolveRootPath accepts requests for a specific cluster only.
func resolveRootPath(ctx context.Context, match framework.PathMatch) (accepted bool, prefixToStrip string, completedContext context.Context) {
	if cluster := genericapirequest.ClusterFrom(ctx); cluster == nil || cluster.Wildcard {
		return false, "", ctx
	}
	return true, match.PrefixToStrip(), ctx
}

// migratingHandler forwards the LogicalClusterDump endpoint to the local
// shard. Anything else under the VW prefix is rejected.
type migratingHandler struct {
	forwarder http.Handler
}

func newMigratingHandler(cfg *rest.Config) (http.Handler, error) {
	shard, err := url.Parse(cfg.Host)
	if err != nil {
		return nil, err
	}
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, err
	}

	// The caller is impersonated, so the dump handler sees the real user
	// (e.g. system:kcp:external-logical-cluster-admin), scopes and warrants included.
	forwarder, err := forward.NewImpersonating(forward.ImpersonatingOptions{
		Options: forward.Options{
			Target: func(req *http.Request) (*url.URL, error) {
				cluster := genericapirequest.ClusterFrom(req.Context())
				if cluster == nil || cluster.Name.Empty() {
					return nil, errors.New("no cluster in context")
				}
				return &url.URL{
					Scheme:   "https",
					Host:     shard.Host,
					Path:     cluster.Name.Path().RequestPath() + req.URL.Path,
					RawQuery: req.URL.RawQuery,
				}, nil
			},
			Transport:      transport,
			AllowedHeaders: forward.SafeAllowedHeaders(),
			ErrorLog:       logging.NewReverseProxyErrorLog(klog.Background()),
		},
	})
	if err != nil {
		return nil, err
	}
	return &migratingHandler{forwarder: forwarder}, nil
}

func (h *migratingHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	ctx := req.Context()

	cluster := genericapirequest.ClusterFrom(ctx)
	if cluster == nil || cluster.Name.Empty() {
		http.Error(w, "no cluster in context", http.StatusBadRequest)
		return
	}

	if !migratingworkspaces.IsHandlerPath(req.URL.Path) {
		http.NotFound(w, req)
		return
	}

	klog.FromContext(ctx).V(2).Info("migrating VW proxying dump", "cluster", cluster.Name)
	h.forwarder.ServeHTTP(w, req)
}
