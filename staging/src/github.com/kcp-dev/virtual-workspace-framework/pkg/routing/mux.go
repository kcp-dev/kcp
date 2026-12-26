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
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"k8s.io/klog/v2"

	"github.com/kcp-dev/virtual-workspace-framework/framework"
)

// Segment validates the value of a path wildcard, e.g. of `{cluster}` in a pattern.
// Returns the context for the handler, to which it may add
// what the value stands for, or an error to reject the request.
type Segment func(ctx context.Context, value string) (context.Context, error)

// MuxOptions configures a Mux.
type MuxOptions struct {
	// StripPrefix hands the handler the path below the pattern.
	// A pattern without a path wildcard is a fixed endpoint and keeps its path.
	StripPrefix bool
}

// Mux routes requests to the handlers of declared patterns.
//
// The value of every path wildcard of a pattern is validated by its [Segment],
// so a handler only sees values its route was told to expect.
//
// A request that matches no pattern or fails a Segment gets the answer of Forbidden.
type Mux struct {
	opts      MuxOptions
	mux       *http.ServeMux
	forbidden http.Handler
}

// NewMux returns a Mux without any pattern.
func NewMux(opts MuxOptions) *Mux {
	return &Mux{
		opts:      opts,
		mux:       http.NewServeMux(),
		forbidden: Forbidden(),
	}
}

// pathWildcard matches the path wildcards of a pattern.
var pathWildcard = regexp.MustCompile(`\{([^{}]*)\}`)

// Handle registers handler for pattern and every path below it.
//
// pattern is a [http.ServeMux] pattern without method, host, multi-element path wildcard or {$}.
// segments validate the path wildcards of pattern, by name, e.g. [ClusterSegment] for clusters.
//
// Panics on a pattern without a leading slash, on a path wildcard that has no [Segment]
// and on a Segment the pattern has no path wildcard for.
// Panics on a malformed or conflicting pattern, as http.ServeMux does.
func (mux *Mux) Handle(pattern string, segments map[string]Segment, handler http.Handler) {
	// http.ServeMux would take the first element as a host and never match.
	if !strings.HasPrefix(pattern, "/") {
		panic(fmt.Sprintf("routing: pattern %q must start with a slash", pattern))
	}

	// check that each path wildcard has a segment.
	matches := pathWildcard.FindAllStringSubmatch(pattern, -1)
	names := make([]string, 0, len(matches))
	for _, match := range matches {
		name := match[1]
		if _, ok := segments[name]; !ok {
			panic(fmt.Sprintf("routing: pattern %q has the path wildcard %q, which has no segment", pattern, name))
		}
		names = append(names, name)
	}

	// check that each segment has a path wildcard.
	for name := range segments {
		if !slices.Contains(names, name) {
			panic(fmt.Sprintf("routing: pattern %q has no path wildcard %q, which has a segment", pattern, name))
		}
	}

	handler = mux.route(handler, names, segments)
	pattern = strings.TrimRight(pattern, "/")

	// "/" is covered by the pattern below it.
	if pattern != "" {
		mux.mux.Handle(pattern, handler)
	}
	mux.mux.Handle(pattern+"/{"+framework.TrailWildcard+"...}", handler)
}

// Route is a helper to group a pattern and its segments.
type Route struct {
	// Pattern is the path pattern.
	Pattern string
	// Segments validate the path wildcards of Pattern, by name.
	Segments map[string]Segment
}

// HandleRoute is a wrapper combining [Route] and [Mux.Handle].
func (mux *Mux) HandleRoute(route Route, handler http.Handler) {
	mux.Handle(route.Pattern, route.Segments, handler)
}

// HandleRoutes is a wrapper around [Mux.HandleRoute] adding multiple [Route] on the same handler.
func (mux *Mux) HandleRoutes(routes []Route, handler http.Handler) {
	for _, route := range routes {
		mux.HandleRoute(route, handler)
	}
}

// ServeHTTP routes the request to the handler of the pattern it matches.
func (mux *Mux) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if !hasPlainElements(req.URL) {
		mux.forbidden.ServeHTTP(w, req)
		return
	}
	if _, pattern := mux.mux.Handler(req); pattern == "" {
		mux.forbidden.ServeHTTP(w, req)
		return
	}
	mux.mux.ServeHTTP(w, req)
}

// route returns handler behind the segments of the path wildcards with these names.
func (mux *Mux) route(handler http.Handler, names []string, segments map[string]Segment) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx := req.Context()
		for _, name := range names {
			var err error
			ctx, err = segments[name](ctx, req.PathValue(name)) //nolint:fatcontext // one per path wildcard of the pattern
			if err != nil {
				klog.FromContext(req.Context()).V(4).Info("rejecting request", "segment", name, "reason", err.Error())
				mux.forbidden.ServeHTTP(w, req)
				return
			}
		}

		req = req.WithContext(ctx)
		if mux.opts.StripPrefix && len(names) > 0 {
			stripped := *req.URL
			stripped.Path = "/" + req.PathValue(framework.TrailWildcard)
			stripped.RawPath = ""
			req.URL = &stripped
		}

		handler.ServeHTTP(w, req)
	})
}

// hasPlainElements checks that a URLs elements match between the
// escaped and unescaped URLs and that no element is empty, "." or ".."
// or holds a slash.
func hasPlainElements(u *url.URL) bool {
	// An escaped slash is a separator only in the decoded path.
	if strings.Count(u.Path, "/") != strings.Count(u.EscapedPath(), "/") {
		return false
	}
	if u.Path == "/" {
		return true
	}
	// fs.ValidPath has the rule wanted here, for an unrooted path without trailing slash.
	return strings.HasPrefix(u.Path, "/") && fs.ValidPath(strings.TrimSuffix(u.Path[1:], "/"))
}
