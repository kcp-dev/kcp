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

package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	"k8s.io/apiserver/pkg/endpoints/request"
	kubernetesscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/virtual-workspace-framework/framework"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing/forward"

	"github.com/kcp-dev/kcp/pkg/index"
	"github.com/kcp-dev/kcp/pkg/logging"
	"github.com/kcp-dev/kcp/pkg/proxy/metrics"
	kcpproxy "github.com/kcp-dev/kcp/pkg/server/proxy"
	"github.com/kcp-dev/kcp/pkg/server/proxy/types"
)

// clusterWildcard is the path wildcard of a mapping path that holds the cluster.
const clusterWildcard = "{" + framework.ClusterWildcard + "}"

// NewHandler transports to the backends in the mappings made by newTransport.
//
// A request for a cluster only gets to a backend with the cluster resolved by idx.
// A request for no mapping and for a cluster idx does not resolve is rejected with 403.
//
// authenticate is put around the forwarding to every backend, behind the resolution
// of the cluster, which the workspace authentication depends on.
func NewHandler(
	ctx context.Context,
	mappings []types.PathMapping,
	idx index.Index,
	authenticate func(http.Handler) http.Handler,
	newTransport func(clientCert, clientKeyFile, caFile string) (http.RoundTripper, error),
	peers *Peers,
) (http.Handler, error) {
	logger := klog.FromContext(ctx)

	cluster := routing.ClusterSegment(routing.ClusterOptions{
		Index:       index.NewRoutingIndex(idx),
		AllowMounts: true,
	})
	segments := map[string]routing.Segment{framework.ClusterWildcard: cluster}

	mux := routing.NewMux(routing.MuxOptions{})
	for _, m := range mappings {
		logger.WithValues("mapping", m).V(2).Info("adding mapping")

		backend, err := url.Parse(m.Backend)
		if err != nil {
			return nil, fmt.Errorf("failed to create path mapping for path %q: failed to parse URL %q: %w", m.Path, m.Backend, err)
		}
		transport, err := newTransport(m.ProxyClientCert, m.ProxyClientKey, m.BackendServerCA)
		if err != nil {
			return nil, fmt.Errorf("failed to create path mapping for path %q: %w", m.Path, err)
		}

		// The mapping of the shards: its requests go to the shard of their cluster.
		if isShardMapping(m) {
			forwarder, err := newForwarder(logger, m, shardTarget(idx), transport)
			if err != nil {
				return nil, fmt.Errorf("failed to create path mapping for path %q: %w", m.Path, err)
			}
			// Behind the authentication: only a caller that showed valid
			// credentials may learn that a cluster was migrated.
			handler := authenticate(withMigration(idx, forwarder))
			mux.Handle("/clusters/"+clusterWildcard, segments, withResolved(handler))

			admin, err := newForwarder(logger, m, adminWorkspaceTarget, &peerFailoverRoundTripper{delegate: transport, peers: peers})
			if err != nil {
				return nil, fmt.Errorf("failed to create the Admin workspace route: %w", err)
			}
			mux.Handle(adminWorkspacePath, nil, authenticate(admin))
			continue
		}

		forwarder, err := newForwarder(logger, m, backendTarget(backend), transport)
		if err != nil {
			return nil, fmt.Errorf("failed to create path mapping for path %q: %w", m.Path, err)
		}
		if strings.Contains(m.Path, clusterWildcard) {
			mux.Handle(m.Path, segments, withResolved(authenticate(forwarder)))
			continue
		}
		// A mapping that names no cluster is forwarded without one.
		mux.Handle(m.Path, nil, authenticate(forwarder))
	}

	return mux, nil
}

func newForwarder(
	logger klog.Logger,
	m types.PathMapping,
	target func(*http.Request) (*url.URL, error),
	transport http.RoundTripper,
) (http.Handler, error) {
	options := forward.Options{
		Target:    target,
		Transport: transport,
		// The shards and the mounts behind them serve exec, attach and port-forward.
		AllowedHeaders: slices.Concat(forward.SafeAllowedHeaders(), forward.UpgradeAllowedHeaders()),
		ErrorHandler:   metrics.NewProxyErrorHandler(),
		ErrorLog:       logging.NewReverseProxyErrorLog(logger),
	}

	vouching, err := forward.NewRequestHeader(forward.RequestHeaderOptions{
		Options:           options,
		UserHeader:        m.UserHeader,
		GroupHeader:       m.GroupHeader,
		ExtraHeaderPrefix: m.ExtraHeaderPrefix,
		// The backend decides whether the caller may impersonate.
		PassImpersonation: true,
	})
	if err != nil {
		return nil, err
	}
	zeroTrust, err := forward.NewZeroTrust(forward.ZeroTrustOptions{Options: options})
	if err != nil {
		return nil, err
	}

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, authenticated := request.UserFrom(req.Context()); authenticated {
			vouching.ServeHTTP(w, req)
			return
		}
		zeroTrust.ServeHTTP(w, req)
	}), nil
}

// adminWorkspaceHost stands for the server of the Admin workspace in a target:
// which one a request goes to is decided when it is sent, see peerFailoverRoundTripper.
const adminWorkspaceHost = "admin-workspace.invalid"

// adminWorkspaceTarget returns the target of a request for the Admin workspace.
func adminWorkspaceTarget(req *http.Request) (*url.URL, error) {
	return &url.URL{
		Scheme:   "https",
		Host:     adminWorkspaceHost,
		Path:     req.URL.Path,
		RawQuery: req.URL.RawQuery,
	}, nil
}

// backendTarget returns the target of a request on the backend of a mapping:
// the path of the request below the URL of the backend.
func backendTarget(backend *url.URL) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		target := *backend
		target.Path = strings.TrimSuffix(backend.Path, "/") + req.URL.Path
		target.RawPath = ""
		target.RawQuery = req.URL.RawQuery
		return &target, nil
	}
}

// shardTarget returns the target of a request on the shard of its cluster.
func shardTarget(idx index.Index) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		ctx := req.Context()

		var segment string
		switch cluster, mount := request.ClusterFrom(ctx), routing.MountFrom(ctx); {
		case mount != nil:
			// A mount is served by the shard of its parent, as <parent cluster>:<name>.
			_, name := mount.Workspace.Split()
			segment = mount.ParentCluster.Path().Join(name).String()
		case cluster == nil || cluster.Name.Empty():
			return nil, errors.New("no cluster in request context")
		default:
			segment = cluster.Name.String()
		}

		shard := routing.ShardFrom(ctx)
		baseURL, found := idx.BaseURL(shard)
		if !found {
			return nil, fmt.Errorf("shard %q has no URL", shard)
		}
		base, err := url.Parse(baseURL)
		if err != nil {
			return nil, fmt.Errorf("parsing URL of shard %q: %w", shard, err)
		}

		// Not URL.JoinPath: it yields a path without leading slash for a base URL without a path.
		target := *base
		target.Path = strings.TrimSuffix(base.Path, "/") + "/clusters/" + segment
		if trail := req.PathValue(framework.TrailWildcard); trail != "" {
			target.Path += "/" + trail
		}
		target.RawPath = ""
		target.RawQuery = req.URL.RawQuery
		return &target, nil
	}
}

// withResolved copies the shard and the workspace type of the resolved cluster
// into the context of pkg/server/proxy, where the metrics and the workspace
// authentication still read them.
func withResolved(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx := req.Context()
		ctx = kcpproxy.WithShardName(ctx, routing.ShardFrom(ctx))
		ctx = kcpproxy.WithWorkspaceType(ctx, routing.WorkspaceTypeFrom(ctx))
		handler.ServeHTTP(w, req.WithContext(ctx))
	})
}

// withMigration makes a client start its watches over after its cluster moved
// to another shard, whose resource versions are not those of the old one,
// and ends the watches of a cluster when it moves or is deleted.
func withMigration(idx index.Index, delegate http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx := req.Context()

		// A mounted workspace has no cluster.
		cluster := request.ClusterFrom(ctx)
		if cluster == nil || cluster.Name.Empty() {
			delegate.ServeHTTP(w, req)
			return
		}

		// This is only required for watches.
		// Lists with a lower RV will get appropriate objects from the shard.
		// Lists with a higher RV will get a 504 from the shard.
		if idx.RecentlyMigrated(cluster.Name) && isInProgressWatch(req) {
			err := apierrors.NewResourceExpired("the logical cluster was recently migrated to another shard; watches with an explicit resourceVersion are temporarily denied to force a relist against the new shard")
			responsewriters.ErrorNegotiated(err, kubernetesscheme.Codecs, schema.GroupVersion{}, w, req)
			return
		}

		if isWatchRequest(req) {
			ctx, cancel := idx.ClusterContext(ctx, cluster.Name)
			defer cancel()
			req = req.WithContext(ctx)
		}

		delegate.ServeHTTP(w, req)
	})
}

func isWatchRequest(req *http.Request) bool {
	if info, ok := request.RequestInfoFrom(req.Context()); ok && info.IsResourceRequest {
		return info.Verb == "watch"
	}
	switch req.URL.Query().Get("watch") {
	case "true", "1":
		return true
	}
	return false
}

func isInProgressWatch(req *http.Request) bool {
	rv := req.URL.Query().Get("resourceVersion")
	if rv == "" || rv == "0" {
		return false
	}

	return isWatchRequest(req)
}
