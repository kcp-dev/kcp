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

package rootapiserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/virtual-workspace-framework/framework"
	virtualcontext "github.com/kcp-dev/virtual-workspace-framework/pkg/context"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"
)

// resolverVW is a VirtualWorkspace with only a RootPathResolver.
type resolverVW struct {
	framework.VirtualWorkspace
	resolve framework.RootPathResolverFunc
}

func (v resolverVW) ResolveRootPath(ctx context.Context, match framework.PathMatch) (bool, string, context.Context) {
	return v.resolve(ctx, match)
}

// named returns a virtual workspace that declares its paths as patterns, the deprecated way.
func named(name string, resolve framework.RootPathResolverFunc, patterns ...string) NamedVirtualWorkspace {
	return NamedVirtualWorkspace{
		Name:             name,
		Patterns:         patterns,
		VirtualWorkspace: resolverVW{resolve: resolve},
	}
}

// routed returns a virtual workspace that declares its paths as routes.
func routed(name string, resolve framework.RootPathResolverFunc, routes ...routing.Route) NamedVirtualWorkspace {
	return NamedVirtualWorkspace{
		Name:             name,
		Routes:           routes,
		VirtualWorkspace: resolverVW{resolve: resolve},
	}
}

func acceptAll(ctx context.Context, match framework.PathMatch) (bool, string, context.Context) {
	return true, match.PrefixToStrip(), ctx
}

type claimed struct {
	called  bool
	path    string
	vw      string
	cluster *request.Cluster
}

func capture(got *claimed) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		vw, _ := virtualcontext.VirtualWorkspaceNameFrom(req.Context())
		*got = claimed{
			called:  true,
			path:    req.URL.Path,
			vw:      vw,
			cluster: request.ClusterFrom(req.Context()),
		}
	})
}

func TestPatternRouter(t *testing.T) {
	t.Parallel()

	vws := []NamedVirtualWorkspace{
		named("apiexport", acceptAll, "/services/apiexport/{exportCluster}/{exportName}/clusters/{cluster}"),
		named("wildcardOnly", func(ctx context.Context, match framework.PathMatch) (bool, string, context.Context) {
			if !request.ClusterFrom(ctx).Wildcard {
				return false, "", ctx
			}
			return true, match.PrefixToStrip(), ctx
		}, "/services/init/{initializer}/clusters/{cluster}"),
		named("keepCluster", func(ctx context.Context, match framework.PathMatch) (bool, string, context.Context) {
			// as the lifecycle content virtual workspaces do
			return true, strings.TrimSuffix(match.PrefixToStrip(), request.ClusterFrom(ctx).Name.Path().RequestPath()), ctx
		}, "/services/init/{initializer}/clusters/{cluster}"),
		named("admin", acceptAll, "/services/admin", "/services/admin/clusters/{cluster}"),
	}

	tests := map[string]struct {
		url         string
		wantVW      string
		wantPath    string
		wantCluster *request.Cluster
	}{
		"export named clusters": {
			url:         "/services/apiexport/root:org/clusters/clusters/abc/apis/v1/things",
			wantVW:      "apiexport",
			wantPath:    "/apis/v1/things",
			wantCluster: &request.Cluster{Name: "abc"},
		},
		"no trail": {
			url:         "/services/apiexport/root:org/export/clusters/abc",
			wantVW:      "apiexport",
			wantPath:    "",
			wantCluster: &request.Cluster{Name: "abc"},
		},
		"trailing slash, no trail": {
			url:         "/services/apiexport/root:org/export/clusters/abc/",
			wantVW:      "apiexport",
			wantPath:    "/",
			wantCluster: &request.Cluster{Name: "abc"},
		},
		"wildcard": {
			url:         "/services/apiexport/root:org/export/clusters/*/apis/v1",
			wantVW:      "apiexport",
			wantPath:    "/apis/v1",
			wantCluster: &request.Cluster{Wildcard: true},
		},
		"first accepting VW wins": {
			url:         "/services/init/foo/clusters/*/apis/v1",
			wantVW:      "wildcardOnly",
			wantPath:    "/apis/v1",
			wantCluster: &request.Cluster{Wildcard: true},
		},
		"later VW claims and keeps cluster prefix": {
			url:         "/services/init/foo/clusters/abc/apis/v1",
			wantVW:      "keepCluster",
			wantPath:    "/clusters/abc/apis/v1",
			wantCluster: &request.Cluster{Name: "abc"},
		},
		"later VW keeps cluster prefix, trailing slash": {
			url:         "/services/init/foo/clusters/abc/",
			wantVW:      "keepCluster",
			wantPath:    "/clusters/abc/",
			wantCluster: &request.Cluster{Name: "abc"},
		},
		"clusterless pattern, trailing slash": {
			url:      "/services/admin/",
			wantVW:   "admin",
			wantPath: "/",
		},
		"clusterless pattern": {
			url:      "/services/admin/apis/v1",
			wantVW:   "admin",
			wantPath: "/apis/v1",
		},
		"clusterless pattern, bare clusters segment": {
			url:      "/services/admin/clusters",
			wantVW:   "admin",
			wantPath: "/clusters",
		},
		"cluster pattern wins over clusterless": {
			url:         "/services/admin/clusters/abc/apis/v1",
			wantVW:      "admin",
			wantPath:    "/apis/v1",
			wantCluster: &request.Cluster{Name: "abc"},
		},
		"endpoint of the root server passes unclaimed": {
			url:      "/healthz",
			wantPath: "/healthz",
		},
		"path below an endpoint of the root server passes unclaimed": {
			url:      "/readyz/ping",
			wantPath: "/readyz/ping",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var got claimed
			router := newPatternRouter(vws, capture(&got))

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.url, http.NoBody))

			require.Equal(t, http.StatusOK, rec.Code)
			require.True(t, got.called)
			require.Equal(t, tc.wantVW, got.vw)
			require.Equal(t, tc.wantPath, got.path)
			require.Equal(t, tc.wantCluster, got.cluster)
		})
	}
}

func TestPatternRouterMatch(t *testing.T) {
	t.Parallel()

	var got framework.PathMatch
	vws := []NamedVirtualWorkspace{
		named("apiexport", func(ctx context.Context, match framework.PathMatch) (bool, string, context.Context) {
			got = match
			return true, match.PrefixToStrip(), ctx
		}, "/services/apiexport/{exportCluster}/{exportName}/clusters/{cluster}"),
	}
	router := newPatternRouter(vws, http.NotFoundHandler())

	url := "/services/apiexport/root:org/export/clusters/abc/apis/v1/things"
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody))

	require.Equal(t, url, got.Path)
	require.Equal(t, "apis/v1/things", got.Trail)
	require.Equal(t, "root:org", got.Value("exportCluster"))
	require.Equal(t, "export", got.Value("exportName"))
	require.Equal(t, "abc", got.Value("cluster"))
	require.Empty(t, got.Value("unknown"))
	require.Equal(t, "/services/apiexport/root:org/export/clusters/abc", got.PrefixToStrip())
}

func TestPatternRouterPanicsOnInvalidPattern(t *testing.T) {
	t.Parallel()

	vws := []NamedVirtualWorkspace{
		named("a", acceptAll, "/services/x/{a}/{a}/clusters/{cluster}"),
	}
	require.Panics(t, func() { newPatternRouter(vws, http.NotFoundHandler()) })
}

func TestValidateRoutes(t *testing.T) {
	t.Parallel()

	both := routed("both", acceptAll, routing.Route{Pattern: "/services/a"})
	both.Patterns = []string{"/services/b"}

	tests := map[string]struct {
		vw      NamedVirtualWorkspace
		wantErr bool
	}{
		"routes": {
			vw: routed("a", acceptAll, routing.Route{Pattern: "/services/a"}),
		},
		"path patterns": {
			vw: named("a", acceptAll, "/services/a"),
		},
		"neither routes nor path patterns": {
			vw:      named("a", acceptAll),
			wantErr: true,
		},
		"routes and path patterns": {
			vw:      both,
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := validateRoutes([]NamedVirtualWorkspace{tc.vw})
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

// upperCase is the segment of a path wildcard that holds an upper-case value.
func upperCase(ctx context.Context, value string) (context.Context, error) {
	if value != strings.ToUpper(value) {
		return nil, errors.New("not upper case")
	}
	return ctx, nil
}

// A request for a route must pass the segments the virtual workspace declares,
// and the virtual workspace gets it only then.
func TestPatternRouterRoutes(t *testing.T) {
	t.Parallel()

	strict := routed("strict", acceptAll, routing.Route{
		Pattern: "/services/strict/{name}/clusters/{cluster}",
		Segments: map[string]routing.Segment{
			"name":                    upperCase,
			framework.ClusterWildcard: routing.ClusterSegment(routing.ClusterOptions{}),
		},
	})

	refusing := routed("refusing", func(ctx context.Context, _ framework.PathMatch) (bool, string, context.Context) {
		return false, "", ctx
	}, routing.Route{Pattern: "/services/refusing"})

	vws := []NamedVirtualWorkspace{strict, refusing}

	tests := []struct {
		name        string
		url         string
		wantStatus  int
		wantVW      string
		wantPath    string
		wantCluster *request.Cluster
	}{
		{
			name:        "values the segments accept",
			url:         "/services/strict/A/clusters/abc/apis/v1",
			wantStatus:  http.StatusOK,
			wantVW:      "strict",
			wantPath:    "/apis/v1",
			wantCluster: &request.Cluster{Name: "abc"},
		},
		{
			name:       "value its segment rejects",
			url:        "/services/strict/a/clusters/abc/apis/v1",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "virtual workspace that does not accept the request",
			url:        "/services/refusing/apis/v1",
			wantStatus: http.StatusForbidden,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var got claimed
			router := newPatternRouter(vws, capture(&got))

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.url, http.NoBody))

			require.Equal(t, tc.wantStatus, rec.Code)
			require.Equal(t, tc.wantStatus == http.StatusOK, got.called)
			require.Equal(t, tc.wantVW, got.vw)
			require.Equal(t, tc.wantPath, got.path)
			require.Equal(t, tc.wantCluster, got.cluster)
		})
	}
}

func TestPatternRouterRejects(t *testing.T) {
	t.Parallel()

	vws := []NamedVirtualWorkspace{
		named("apiexport", acceptAll, "/services/apiexport/{exportCluster}/{exportName}/clusters/{cluster}"),
		named("wildcardOnly", func(ctx context.Context, match framework.PathMatch) (bool, string, context.Context) {
			if !request.ClusterFrom(ctx).Wildcard {
				return false, "", ctx
			}
			return true, match.PrefixToStrip(), ctx
		}, "/services/init/{initializer}/clusters/{cluster}"),
	}

	tests := map[string]string{
		"no pattern matches":                           "/services/other/clusters/abc/apis/v1",
		"no virtual workspace accepts":                 "/services/init/foo/clusters/abc/apis/v1",
		"endpoint of the root server that is not open": "/apis",
	}

	serve := func(t *testing.T, url string) *httptest.ResponseRecorder {
		t.Helper()

		var got claimed
		router := newPatternRouter(vws, capture(&got))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, url, http.NoBody))
		require.False(t, got.called, "a rejected request must not reach the delegate")
		return rec
	}

	reference := serve(t, "/services/apiexport/root:org/export/clusters/Other!/apis/v1")
	require.Equal(t, http.StatusForbidden, reference.Code)

	for name, url := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			rec := serve(t, url)
			require.Equal(t, http.StatusForbidden, rec.Code)
			require.Equal(t, reference.Body.String(), rec.Body.String(), "every rejection must give the same answer")
			require.Equal(t, reference.Header(), rec.Header(), "every rejection must give the same answer")
		})
	}
}
