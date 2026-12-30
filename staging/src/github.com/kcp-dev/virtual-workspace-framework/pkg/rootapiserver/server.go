/*
Copyright 2023 The kcp Authors.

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

package rootapiserver

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	kaudit "k8s.io/apiserver/pkg/audit"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	"k8s.io/apiserver/pkg/endpoints/request"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/apiserver/pkg/warning"
	componentbaseversion "k8s.io/component-base/version"

	"github.com/kcp-dev/sdk/apis/core"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	"github.com/kcp-dev/virtual-workspace-framework/framework"
	virtualcontext "github.com/kcp-dev/virtual-workspace-framework/pkg/context"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/hops"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"
)

type auditClusterKeyType int

const auditClusterKey auditClusterKeyType = iota

var (
	errorScheme = runtime.NewScheme()
	errorCodecs = serializer.NewCodecFactory(errorScheme)
)

func init() {
	errorScheme.AddUnversionedTypes(metav1.Unversioned,
		&metav1.Status{},
	)
}

// Server is only responsible for serving the APIs for the virtual workspace
// at a given root path or root path family
// It does NOT expose oauth, related oauth endpoints, or any kube APIs.
type Server struct {
	GenericAPIServer *genericapiserver.GenericAPIServer
}

func NewServer(c CompletedConfig, delegationTarget genericapiserver.DelegationTarget) (*Server, error) {
	if err := validateRoutes(c.Extra.VirtualWorkspaces); err != nil {
		return nil, err
	}

	delegateAPIServer := delegationTarget
	for _, vw := range c.Extra.VirtualWorkspaces {
		var err error
		delegateAPIServer, err = vw.Register(vw.Name, c.Generic, delegateAPIServer)
		if err != nil {
			return nil, err
		}
	}

	c.Generic.BuildHandlerChainFunc = getRootHandlerChain(c, delegateAPIServer)
	c.Generic.ReadyzChecks = append(c.Generic.ReadyzChecks, asHealthChecks(c.Extra.VirtualWorkspaces)...)

	genericServer, err := c.Generic.New("virtual-workspaces-root-apiserver", delegateAPIServer)
	if err != nil {
		return nil, err
	}

	s := &Server{
		GenericAPIServer: genericServer,
	}

	return s, nil
}

func getRootHandlerChain(c CompletedConfig, delegateAPIServer genericapiserver.DelegationTarget) func(http.Handler, *genericapiserver.Config) http.Handler {
	return func(apiHandler http.Handler, genericConfig *genericapiserver.Config) http.Handler {
		auditAnnotationWrapper := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if cluster, ok := req.Context().Value(auditClusterKey).(*request.Cluster); ok {
				if cluster != nil && !cluster.Name.Empty() && c.Extra.KcpClusterClient != nil {
					var canonicalPath string
					logicalCluster, err := c.Extra.KcpClusterClient.Cluster(cluster.Name).Lister().Get(corev1alpha1.LogicalClusterName)
					if err == nil {
						if path, found := logicalCluster.Annotations[core.LogicalClusterPathAnnotationKey]; found && path != "" {
							canonicalPath = path
						}
					}

					kaudit.AddAuditAnnotation(req.Context(), core.LogicalClusterPathAnnotationKey, canonicalPath)
					kaudit.AddAuditAnnotation(req.Context(), "tenancy.kcp.io/workspace", cluster.Name.String())
					kaudit.AddAuditAnnotation(req.Context(), "kcp.io/cluster", cluster.Name.String())
				}
			}

			if _, virtualWorkspaceNameExists := virtualcontext.VirtualWorkspaceNameFrom(req.Context()); virtualWorkspaceNameExists {
				delegatedHandler := delegateAPIServer.UnprotectedHandler()
				if delegatedHandler != nil {
					delegatedHandler.ServeHTTP(w, req)
				}
				return
			}
			apiHandler.ServeHTTP(w, req)
		})

		// Record how far this request has already travelled, so that anything
		// this virtual workspace does on its behalf carries the count onwards.
		delegateAfterDefaultHandlerChain := genericapiserver.DefaultBuildHandlerChain(
			hops.WithRequestHops(auditAnnotationWrapper), c.Generic.Config)

		router := newPatternRouter(c.Extra.VirtualWorkspaces, delegateAfterDefaultHandlerChain)

		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			// detect old kubectl plugins and inject warning headers
			if req.UserAgent() == "Go-http-client/2.0" {
				// TODO(sttts): in the future compare the plugin version to the server version and warn outside of skew compatibility guarantees.
				warning.AddWarning(req.Context(), "",
					fmt.Sprintf("You are using an old kubectl-kcp plugin. Please update to a version matching the kcp server version %q.", componentbaseversion.Get().GitVersion))
			}

			router.ServeHTTP(w, req)
		})
	}
}

// newPatternRouter routes requests by the virtual workspaces' path patterns
// and to some endpoints of the root server itself.
// Every other request is rejected with 403.
// Panics on malformed or conflicting patterns.
func newPatternRouter(vws []NamedVirtualWorkspace, delegate http.Handler) http.Handler {
	forbidden := routing.Forbidden()
	mux := routing.NewMux(routing.MuxOptions{})

	// The root server serves more than this, e.g. an index of its paths
	// and discovery but these should not be necessary for a virtual
	// workspace.
	for _, pattern := range []string{"/healthz", "/livez", "/readyz", "/metrics", "/version"} {
		mux.Handle(pattern, nil, delegate)
	}
	for _, vw := range vws {
		mux.HandleRoutes(vw.Routes, newResolveHandler([]NamedVirtualWorkspace{vw}, delegate, forbidden))
	}
	for pattern, vws := range byPattern(vws) {
		mux.Handle(pattern, patternSegments(pattern), newResolveHandler(vws, delegate, forbidden))
	}

	return mux
}

// pathWildcard is a copy of routing.pathWildcard - this is only
// required for a deprecated function.
// Instead of adding to the exported api surface ist just copied over.
//
// Deprecated: goes with NamedVirtualWorkspace.Patterns.
var pathWildcard = regexp.MustCompile(`\{([^{}]*)\}`)

// patternSegments returns the segments of a pattern declared without them.
//
// Deprecated: goes with NamedVirtualWorkspace.Patterns.
func patternSegments(pattern string) map[string]routing.Segment {
	segments := map[string]routing.Segment{}
	matches := pathWildcard.FindAllStringSubmatch(pattern, -1)
	for _, match := range matches {
		segments[match[1]] = unvalidated
	}
	if _, ok := segments[framework.ClusterWildcard]; ok {
		segments[framework.ClusterWildcard] = routing.ClusterSegment(routing.ClusterOptions{AllowWildcard: true})
	}
	return segments
}

// unvalidated is the segment of a path wildcard of a pattern declared without segments.
//
// Deprecated: goes with NamedVirtualWorkspace.Patterns.
func unvalidated(ctx context.Context, _ string) (context.Context, error) {
	return ctx, nil
}

// validateRoutes rejects virtual workspaces without a path,
// which would never be routed to, and with paths declared in both ways.
func validateRoutes(vws []NamedVirtualWorkspace) error {
	for _, vw := range vws {
		if len(vw.Routes) == 0 && len(vw.Patterns) == 0 {
			return fmt.Errorf("virtual workspace %q has no routes", vw.Name)
		}
		if len(vw.Routes) > 0 && len(vw.Patterns) > 0 {
			return fmt.Errorf("virtual workspace %q has routes and path patterns, which exclude each other", vw.Name)
		}
	}
	return nil
}

// byPattern groups virtual workspaces by path pattern,
// preserving registration order within a pattern.
//
// Deprecated: goes with NamedVirtualWorkspace.Patterns.
func byPattern(vws []NamedVirtualWorkspace) map[string][]NamedVirtualWorkspace {
	grouped := make(map[string][]NamedVirtualWorkspace, len(vws))
	for _, vw := range vws {
		for _, pattern := range vw.Patterns {
			grouped[pattern] = append(grouped[pattern], vw)
		}
	}
	return grouped
}

// newResolveHandler lets the first accepting virtual workspace claim the request before delegating.
// Requests no virtual workspace accepts are rejected with 403.
func newResolveHandler(vws []NamedVirtualWorkspace, delegate, forbidden http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx := req.Context()
		match := framework.PathMatchFromRequest(req)

		for _, vw := range vws {
			accepted, prefixToStrip, completedContext := vw.ResolveRootPath(ctx, match)
			if !accepted {
				continue
			}

			req.URL.Path = strings.TrimPrefix(req.URL.Path, prefixToStrip)
			newURL, err := url.Parse(req.URL.String())
			if err != nil {
				responsewriters.ErrorNegotiated(
					apierrors.NewInternalError(fmt.Errorf("unable to resolve %s, err %w", req.URL.Path, err)),
					errorCodecs, schema.GroupVersion{},
					w, req)
				return
			}
			req.URL = newURL

			if cluster := request.ClusterFrom(completedContext); cluster != nil && !cluster.Name.Empty() {
				completedContext = context.WithValue(completedContext, auditClusterKey, cluster)
			}

			req = req.WithContext(virtualcontext.WithVirtualWorkspaceName(completedContext, vw.Name))
			delegate.ServeHTTP(w, req)
			return
		}

		forbidden.ServeHTTP(w, req)
	})
}
