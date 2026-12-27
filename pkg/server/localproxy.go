/*
Copyright 2021 The kcp Authors.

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
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"

	"sigs.k8s.io/yaml"

	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/tools/cache"
	"k8s.io/component-base/metrics/legacyregistry"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/logicalcluster/v3"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	corev1alpha1informers "github.com/kcp-dev/sdk/client/informers/externalversions/core/v1alpha1"
	tenancyv1alpha1informers "github.com/kcp-dev/sdk/client/informers/externalversions/tenancy/v1alpha1"
	"github.com/kcp-dev/virtual-workspace-framework/framework"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/impersonation"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"

	virtualcommandoptions "github.com/kcp-dev/kcp/cmd/virtual-workspaces/options"
	"github.com/kcp-dev/kcp/pkg/authorization/shardpaths"
	kcpfeatures "github.com/kcp-dev/kcp/pkg/features"
	"github.com/kcp-dev/kcp/pkg/index"
	indexrewriters "github.com/kcp-dev/kcp/pkg/index/rewriters"
	"github.com/kcp-dev/kcp/pkg/logging"
	"github.com/kcp-dev/kcp/pkg/proxy/authheaders"
	"github.com/kcp-dev/kcp/pkg/server/filters"
	"github.com/kcp-dev/kcp/pkg/server/proxy"
	"github.com/kcp-dev/kcp/pkg/server/proxy/types"
)

func newLocalClusterIndex(
	shardName, shardBaseURL string,
	workspaceInformer tenancyv1alpha1informers.WorkspaceClusterInformer,
	logicalClusterInformer corev1alpha1informers.LogicalClusterClusterInformer,
) *index.State {
	var pathRewriters []index.PathRewriter
	if kcpfeatures.DefaultFeatureGate.Enabled(kcpfeatures.HomeWorkspaces) {
		pathRewriters = append(pathRewriters, indexrewriters.UserRewriter)
	}
	indexState := index.New(pathRewriters)
	indexState.UpsertShard(shardName, shardBaseURL)

	_, _ = workspaceInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			ws := obj.(*tenancyv1alpha1.Workspace)
			indexState.UpsertWorkspace(shardName, ws)
		},
		UpdateFunc: func(old, obj interface{}) {
			ws := obj.(*tenancyv1alpha1.Workspace)
			indexState.UpsertWorkspace(shardName, ws)
		},
		DeleteFunc: func(obj interface{}) {
			if final, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = final.Obj
			}
			ws := obj.(*tenancyv1alpha1.Workspace)
			indexState.DeleteWorkspace(shardName, ws)
		},
	})

	_, _ = logicalClusterInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			logicalCluster := obj.(*corev1alpha1.LogicalCluster)
			indexState.UpsertLogicalCluster(shardName, logicalCluster)
		},
		UpdateFunc: func(old, obj interface{}) {
			logicalCluster := obj.(*corev1alpha1.LogicalCluster)
			indexState.UpsertLogicalCluster(shardName, logicalCluster)
		},
		DeleteFunc: func(obj interface{}) {
			if final, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = final.Obj
			}
			logicalCluster := obj.(*corev1alpha1.LogicalCluster)
			indexState.DeleteLogicalCluster(shardName, logicalCluster)
		},
	})

	return indexState
}

// unscopedPaths are the paths the shard serves, with everything below them, without a logical cluster.
var unscopedPaths = append([]string{
	"/healthz",
	"/livez",
	"/readyz",
	"/version",
}, shardpaths.Paths.UnsortedList()...)

// WithLocalProxy returns a handler that resolves the logical cluster of a
// request with the data on the local shard, as a front-proxy would for all shards.
// This is mainly interesting for standalone mode, without a real front-proxy in-front.
//
// It serves /clusters/<cluster>, the unscoped paths, and rejects everything else with 403,
// as it does a cluster it cannot resolve.
// servesServices tells whether the shard serves virtual workspaces or the cache
// in-process; only then it serves /services.
// A logical cluster name the index does not know passes, see WithRejectUnknownCluster.
//
// Requests for mounted workspaces are not forwarded here: this handler runs in
// front of the shard's authentication filter. It only resolves the mount, and
// WithMountProxy forwards the request once it has been authenticated, audited
// and flow-controlled.
func WithLocalProxy(
	handler http.Handler,
	shardName, additionalMappingsFile string,
	clusterIndex *index.State,
	servesServices bool,
) (http.Handler, error) {
	cluster := filters.WithPartialMetadata(routing.ClusterSegment(routing.ClusterOptions{
		Index:         localRoutingIndex{index: clusterIndex, shard: shardName},
		AllowWildcard: true,
		AllowMounts:   true,
	}))

	mux := routing.NewMux(routing.MuxOptions{StripPrefix: true})
	mux.Handle(
		"/clusters/{"+framework.ClusterWildcard+"}",
		map[string]routing.Segment{framework.ClusterWildcard: cluster},
		withResolvedCluster(handler),
	)
	for _, path := range unscopedPaths {
		mux.Handle(path, nil, withoutCluster(handler))
	}
	// Only what the shard serves in-process: a shard never proxies to
	// a virtual workspace server or a cache server.
	if servesServices {
		mux.Handle(virtualcommandoptions.DefaultRootPathPrefix, nil, withoutCluster(handler))
	}
	var defaultHandlerFunc http.Handler = mux

	// if no additional mappings are provided, do not start local-only mini-front-proxy.
	// TODO(ntnn): shard should not accept a mapping file.
	// virtual-workspaces would make sense, but not shard itself.
	if additionalMappingsFile == "" {
		return defaultHandlerFunc, nil
	}

	// If additional mappings file is provided, read it and add the mappings to the handler
	handlers, err := NewLocalProxyHandler(defaultHandlerFunc, additionalMappingsFile)
	if err != nil {
		return nil, fmt.Errorf("failed to create local proxy handler: %w", err)
	}

	return handlers, nil
}

// localRoutingIndex is the index the cluster segment of a shard resolves clusters with.
//
// A logical cluster name the index cannot vouch for is handed out without a shard:
// kcp itself has to reach clusters before they are known, to create the
// LogicalCluster of a new workspace, and system clusters that never are.
// WithRejectUnknownCluster restricts such a request to kcp itself.
type localRoutingIndex struct {
	index index.Index
	shard string
}

// Lookup resolves a path to its logical cluster on the shard or its mount.
// Returns false for a workspace path that is unknown, unavailable,
// on another shard or a broken mount.
func (r localRoutingIndex) Lookup(path logicalcluster.Path) (routing.Result, bool) {
	result, found := r.index.Lookup(path)
	if found && result.ErrorCode == 0 {
		if result.IsMount() {
			return index.ResolveMount(r.index, path, result)
		}
		if result.Shard == r.shard {
			return routing.Result{
				Cluster: result.Cluster,
				Shard:   result.Shard,
				Type:    result.Type,
			}, true
		}
	}
	if name, isName := path.Name(); isName {
		return routing.Result{Cluster: name}, true
	}
	return routing.Result{}, false
}

// withResolvedCluster hands a request for a cluster to handler
// with what the handler chain reads of the resolved cluster.
func withResolvedCluster(handler http.Handler) http.Handler {
	forbidden := routing.Forbidden()

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx := req.Context()

		// Impersonation needs a logical cluster to authorize against,
		// which a mount does not have.
		if routing.MountFrom(ctx) != nil && impersonation.HasHeaders(req.Header) {
			klog.FromContext(ctx).V(4).Info("rejecting request", "reason", "impersonation is not supported for mounted workspaces")
			forbidden.ServeHTTP(w, req)
			return
		}

		ctx = proxy.WithWorkspaceType(ctx, routing.WorkspaceTypeFrom(ctx))
		handler.ServeHTTP(w, req.WithContext(ctx))
	})
}

// withoutCluster hands a request for an unscoped path to handler
// with the empty cluster the handler chain expects for it.
func withoutCluster(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx := request.WithCluster(req.Context(), request.Cluster{
			PartialMetadataRequest: filters.IsPartialMetadataRequest(req.Context()),
		})
		handler.ServeHTTP(w, req.WithContext(ctx))
	})
}

// NewLocalProxyHandler returns a handler with a local-only mini-front-proxy.
// This function is very similar to proxy/mapping.go.NewHandler.
// If we want to re-use that code, we basically would be merging proxy with server packages.
// Which is not desirable at the point of writing (2024-10-26), but might be in the future.
func NewLocalProxyHandler(defaultHandler http.Handler, additionalMappingsFile string) (http.Handler, error) {
	mapping := []types.PathMapping{}
	if additionalMappingsFile != "" {
		mappingData, err := os.ReadFile(additionalMappingsFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read mapping file %q: %w", additionalMappingsFile, err)
		}

		if err = yaml.Unmarshal(mappingData, &mapping); err != nil {
			return nil, fmt.Errorf("failed to unmarshal mapping file %q: %w", additionalMappingsFile, err)
		}
	}

	handlers := proxy.HttpHandler{
		Mappings: types.HttpHandlerMappings{
			{
				Weight:  0,
				Path:    "/metrics",
				Handler: legacyregistry.Handler(),
			},
		},
		DefaultHandler: defaultHandler,
	}

	for _, m := range mapping {
		u, err := url.Parse(m.Backend)
		if err != nil {
			return nil, fmt.Errorf("failed to create path mapping for path %q: failed to parse URL %q: %w", m.Path, m.Backend, err)
		}

		// This is insecure, but just don't tell it to anyone :)
		transport, err := newInsecureTransport()
		if err != nil {
			return nil, fmt.Errorf("failed to create path mapping for path %q: %w", m.Path, err)
		}

		handlers.Mappings = append(handlers.Mappings, types.HttpHandlerMapping{
			Weight:  len(m.Path),
			Path:    m.Path,
			Handler: newLocalMappingHandler(m, u, transport),
		})
	}

	handlers.Mappings.Sort()

	return &handlers, nil
}

// newLocalMappingHandler returns the handler that reverse-proxies the requests
// of one additional path mapping to its backend, forwarding the authenticated
// identity in the mapping's request headers.
func newLocalMappingHandler(m types.PathMapping, backend *url.URL, transport http.RoundTripper) http.Handler {
	headers := authheaders.ForMapping(m)

	p := httputil.NewSingleHostReverseProxy(backend)
	// Stamp the identity in the transport, after httputil.ReverseProxy has
	// removed the hop-by-hop headers the client named in its Connection header.
	p.Transport = headers.RoundTripper(transport)
	p.ErrorLog = logging.NewReverseProxyErrorLog(klog.Background())
	return headers.Guard(p)
}

func newInsecureTransport() (*http.Transport, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{
		InsecureSkipVerify: true,
	}
	return transport, nil
}
