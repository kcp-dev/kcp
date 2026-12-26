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

package routing

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
)

// mapIndex is an Index over a fixed set of paths.
type mapIndex map[string]Result

func (index mapIndex) Lookup(path logicalcluster.Path) (Result, bool) {
	result, ok := index[path.String()]
	return result, ok
}

// testIndex knows the workspace root:org as logical cluster abc on shard one,
// and the mounted workspace root:org:mounted.
func testIndex(t *testing.T) mapIndex {
	t.Helper()

	mountURL, err := url.Parse("https://mount.example.io/base")
	require.NoError(t, err)

	org := Result{
		Cluster: "abc",
		Shard:   "one",
		Type:    logicalcluster.NewPath("root:organization"),
	}
	return mapIndex{
		"abc":      org,
		"root:org": org,
		"root:org:mounted": {
			Shard: "one",
			Mount: &Mount{
				URL:           mountURL,
				Workspace:     logicalcluster.NewPath("root:org:mounted"),
				ParentCluster: "abc",
			},
		},
		"root:broken": {
			Cluster: "root:broken",
			Shard:   "one",
		},
	}
}

// routed is what a handler behind the Mux was called with.
type routed struct {
	called  bool
	path    string
	cluster *request.Cluster
	shard   string
	wsType  logicalcluster.Path
	mount   *Mount
}

func record(got *routed) http.Handler {
	return http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		ctx := req.Context()
		*got = routed{
			called:  true,
			path:    req.URL.Path,
			cluster: request.ClusterFrom(ctx),
			shard:   ShardFrom(ctx),
			wsType:  WorkspaceTypeFrom(ctx),
			mount:   MountFrom(ctx),
		}
	})
}

// serve sends a request for url through a Mux with the patterns
// /clusters/{cluster}, whose cluster segment has the options cluster,
// and /healthz, and returns the answer and what the handler was called with.
func serve(t *testing.T, opts MuxOptions, cluster ClusterOptions, url string) (*httptest.ResponseRecorder, routed) {
	t.Helper()

	var got routed
	mux := NewMux(opts)
	mux.Handle("/clusters/{cluster}", map[string]Segment{"cluster": ClusterSegment(cluster)}, record(&got))
	mux.Handle("/healthz", nil, record(&got))

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody))
	return rec, got
}

func TestMux_ServeHTTP_StripPrefix(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		url  string
		path string
	}{
		"path below the cluster": {
			url:  "/clusters/abc/apis/v1",
			path: "/apis/v1",
		},
		"nothing below the cluster": {
			url:  "/clusters/abc",
			path: "/",
		},
		"trailing slash": {
			url:  "/clusters/abc/",
			path: "/",
		},
		"a second cluster prefix is left alone": {
			url:  "/clusters/abc/clusters/def/apis",
			path: "/clusters/def/apis",
		},
		"a pattern without a path wildcard keeps its path": {
			url:  "/healthz/ping",
			path: "/healthz/ping",
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			rec, got := serve(t, MuxOptions{StripPrefix: true}, ClusterOptions{}, cas.url)
			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, cas.path, got.path)
		})
	}
}

// Every rejection must be the same answer, so that a caller learns nothing
// about which clusters exist or how they are laid out.
func TestMux_ServeHTTP_Rejects(t *testing.T) {
	t.Parallel()

	cluster := ClusterOptions{Index: testIndex(t)}

	reference, _ := serve(t, MuxOptions{}, cluster, "/clusters/unknown/apis/v1")
	require.Equal(t, http.StatusForbidden, reference.Code)

	cases := map[string]string{
		"unknown workspace path":            "/clusters/root:unknown/apis/v1",
		"unknown child of a known cluster":  "/clusters/abc:unknown/apis/v1",
		"parent of a known cluster":         "/clusters/abc:../apis/v1",
		"parent of a known workspace":       "/clusters/root:org:../apis/v1",
		"invalid characters":                "/clusters/Bad!/apis/v1",
		"cluster wildcard":                  "/clusters/*/apis/v1",
		"mounted workspace":                 "/clusters/root:org:mounted/apis/v1",
		"index hands out a path as cluster": "/clusters/root:broken/apis/v1",

		"no pattern matches":          "/apis/v1",
		"root":                        "/",
		"cluster prefix alone":        "/clusters",
		"cluster prefix, no segment":  "/clusters/",
		"pattern is not a path start": "/other/clusters/abc/apis/v1",

		"empty element":                 "/clusters//abc/apis/v1",
		"self element":                  "/clusters/abc/./apis/v1",
		"parent element":                "/clusters/abc/../root:org/apis/v1",
		"escaped self element":          "/clusters/abc/%2e/apis/v1",
		"escaped parent element":        "/clusters/abc/%2e%2e/root:org/apis/v1",
		"escaped parent as the cluster": "/clusters/%2e%2e/apis/v1",
		"escaped slash in the cluster":  "/clusters/root%2Forg/apis/v1",
		"escaped slash below":           "/clusters/abc/a%2Fb",
		"escaped slash, no cluster":     "/healthz%2Fping",
	}

	for title, url := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			rec, got := serve(t, MuxOptions{}, cluster, url)
			require.Equal(t, http.StatusForbidden, rec.Code)
			assert.False(t, got.called, "a rejected request must not reach a handler")
			assert.Equal(t, reference.Body.String(), rec.Body.String(), "every rejection must give the same answer")
			assert.Equal(t, reference.Header(), rec.Header(), "every rejection must give the same answer")
		})
	}
}

// A pattern must serve its own path and every path below it, and nothing else.
func TestMux_Handle(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		pattern string
		url     string
		served  bool
	}{
		"the path of the pattern": {
			pattern: "/services/admin",
			url:     "/services/admin",
			served:  true,
		},
		"a path below the pattern": {
			pattern: "/services/admin",
			url:     "/services/admin/apis/v1",
			served:  true,
		},
		"a path that only starts like the pattern": {
			pattern: "/services/admin",
			url:     "/services/administrator",
			served:  false,
		},
		"pattern with a trailing slash, path without": {
			pattern: "/services/admin/",
			url:     "/services/admin",
			served:  true,
		},
		"pattern with a trailing slash, path below": {
			pattern: "/services/admin/",
			url:     "/services/admin/apis/v1",
			served:  true,
		},
		"root pattern, root path": {
			pattern: "/",
			url:     "/",
			served:  true,
		},
		"root pattern, any path": {
			pattern: "/",
			url:     "/services/admin/apis/v1",
			served:  true,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			var got routed
			mux := NewMux(MuxOptions{})
			mux.Handle(cas.pattern, nil, record(&got))

			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, cas.url, http.NoBody))

			assert.Equal(t, cas.served, got.called)
		})
	}
}

// The value of every path wildcard must go through its segment before the handler sees it.
func TestMux_ServeHTTP_Segments(t *testing.T) {
	t.Parallel()

	type seenKey string

	// upper accepts an upper-case value and hands it to the handler under name.
	upper := func(name string) Segment {
		return func(ctx context.Context, value string) (context.Context, error) {
			if value != strings.ToUpper(value) {
				return nil, errors.New("not upper case")
			}
			return context.WithValue(ctx, seenKey(name), value), nil
		}
	}

	cases := map[string]struct {
		url  string
		code int
		// first and second are what the segments handed to the handler.
		first  string
		second string
	}{
		"both segments accept": {
			url:    "/first/A/second/B/apis",
			code:   http.StatusOK,
			first:  "A",
			second: "B",
		},
		"first segment rejects": {
			url:  "/first/a/second/B/apis",
			code: http.StatusForbidden,
		},
		"second segment rejects": {
			url:  "/first/A/second/b/apis",
			code: http.StatusForbidden,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			called := false
			var first, second any
			segments := map[string]Segment{
				"first":  upper("first"),
				"second": upper("second"),
			}
			mux := NewMux(MuxOptions{})
			mux.Handle("/first/{first}/second/{second}", segments, http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
				called = true
				first = req.Context().Value(seenKey("first"))
				second = req.Context().Value(seenKey("second"))
			}))

			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, cas.url, http.NoBody))

			require.Equal(t, cas.code, rec.Code)
			if cas.code != http.StatusOK {
				assert.False(t, called, "a rejected request must not reach the handler")
				return
			}
			assert.Equal(t, cas.first, first)
			assert.Equal(t, cas.second, second)
		})
	}
}

// A handler must not get the value of a path wildcard nothing validated,
// and a segment that validates nothing is a mistake in the route.
func TestMux_Handle_PanicsOnMismatchedSegments(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		pattern string
		// segments are the names of the path wildcards a segment is passed for.
		segments []string
	}{
		"path wildcard without a segment": {
			pattern: "/services/{name}",
		},
		"path wildcard without a segment next to one with": {
			pattern:  "/services/{name}/clusters/{cluster}",
			segments: []string{"cluster"},
		},
		"path wildcard for the rest": {
			pattern: "/services/{rest...}",
		},
		"end of the path": {
			pattern: "/services/{$}",
		},
		"the mux's own path wildcard for the rest": {
			pattern: "/services/{trail}",
		},
		"segment without a path wildcard": {
			pattern:  "/services/admin",
			segments: []string{"cluster"},
		},
		"segment for a path wildcard of another name": {
			pattern:  "/clusters/{cluster}",
			segments: []string{"cluster", "clusters"},
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			segments := map[string]Segment{}
			for _, name := range cas.segments {
				segments[name] = ClusterSegment(ClusterOptions{})
			}

			mux := NewMux(MuxOptions{})
			require.Panics(t, func() {
				mux.Handle(cas.pattern, segments, http.NotFoundHandler())
			})
		})
	}
}

// http.ServeMux reads a pattern without a leading slash as a host or a method
// and would never match a request with it.
func TestMux_Handle_PanicsWithoutLeadingSlash(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"no leading slash": "services/admin",
		"method":           "GET /services/admin",
		"host":             "example.io/services/admin",
	}

	for title, pattern := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			mux := NewMux(MuxOptions{})
			require.Panics(t, func() {
				mux.Handle(pattern, nil, http.NotFoundHandler())
			})
		})
	}
}
