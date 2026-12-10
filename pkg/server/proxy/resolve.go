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

package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	"k8s.io/apiserver/pkg/endpoints/request"
	kubernetesscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/logicalcluster/v3"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"

	kcpauthorization "github.com/kcp-dev/kcp/pkg/authorization"
	"github.com/kcp-dev/kcp/pkg/index"
	"github.com/kcp-dev/kcp/pkg/mounts"
)

const clustersPrefix = "/clusters/"

// WithClusterResolutionAndStrip resolves the /clusters/<segment> prefix of the
// request URL against idx, strips it from the URL and stores the result in
// the request context.
//
// Requests without a /clusters/ prefix pass through unchanged.
func WithClusterResolutionAndStrip(handler http.Handler, idx index.Index) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasPrefix(req.URL.Path, clustersPrefix) {
			handler.ServeHTTP(w, req)
			return
		}
		segment, rest, ok := splitClustersPath(req.URL)
		if !ok {
			responsewriters.ErrorNegotiated(
				apierrors.NewBadRequest("invalid cluster path: percent-encoded slashes in the cluster segment and dot segments are not allowed"),
				kubernetesscheme.Codecs, schema.GroupVersion{}, w, req,
			)
			return
		}

		ctx, ok := resolveCluster(w, req, idx, segment)
		if !ok {
			return
		}

		req = req.WithContext(ctx)
		u := *req.URL
		u.Path = "/" + rest
		u.RawPath = ""
		req.URL = &u

		handler.ServeHTTP(w, req)
	})
}

// splitClustersPath splits the path of u, which must start with /clusters/,
// into the cluster segment and the decoded path following it.
//
// The segment boundaries are taken from the escaped path, so that a
// percent-encoded slash cannot end the cluster segment early: /clusters/a%2Fb
// yields the segment "a/b", which is not a valid cluster, and not the cluster
// "a" with the trail "b".
//
// Returns false if the escaped path does not carry the /clusters/ prefix
// literally, or if the path following the segment contains a "." or ".."
// segment once decoded. The path is later appended to the shard URL and
// would otherwise leave the resolved cluster again when it is cleaned.
func splitClustersPath(u *url.URL) (segment, rest string, ok bool) {
	escaped, found := strings.CutPrefix(u.EscapedPath(), clustersPrefix)
	if !found {
		return "", "", false
	}
	escapedSegment, escapedRest, _ := strings.Cut(escaped, "/")

	segment, err := url.PathUnescape(escapedSegment)
	if err != nil {
		return "", "", false
	}
	rest, err = url.PathUnescape(escapedRest)
	if err != nil {
		return "", "", false
	}
	for part := range strings.SplitSeq(rest, "/") {
		if part == "." || part == ".." {
			return "", "", false
		}
	}

	return segment, rest, true
}

// WithClusterResolution resolves the cluster segment matched by
// the mux pattern wildcard named pathValue against idx and stores the
// result in the request context.
// Without a matched wildcard the first /clusters/<segment> in the URL
// path is resolved.
//
// The URL is left unchanged. This differs from
// WithClusterResolutionAndStrip since this is used e.g. for the mounted
// front-proxy services, where the path needs to be retained.
//
// Requests without a cluster segment pass through unchanged.
func WithClusterResolution(handler http.Handler, idx index.Index, pathValue string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		segment := req.PathValue(pathValue)
		if segment == "" {
			segment = clusterSegmentFromPath(req.URL.Path)
		}
		if segment == "" {
			handler.ServeHTTP(w, req)
			return
		}

		ctx, ok := resolveCluster(w, req, idx, segment)
		if !ok {
			return
		}

		handler.ServeHTTP(w, req.WithContext(ctx))
	})
}

// clusterSegmentFromPath returns the segment following the first /clusters/
// in path, or "" if there is none.
func clusterSegmentFromPath(path string) string {
	_, rest, found := strings.Cut(path, clustersPrefix)
	if !found {
		return ""
	}
	segment, _, _ := strings.Cut(rest, "/")
	return segment
}

// resolveCluster resolves a cluster segment against idx.
// Returns the request context extended with the result,
// and false if a response was written.
//
// A malformed segment is rejected with 400,
// a segment unknown to idx with 403.
func resolveCluster(w http.ResponseWriter, req *http.Request, idx index.Index, segment string) (context.Context, bool) {
	ctx := req.Context()
	logger := klog.FromContext(ctx)

	if segment == logicalcluster.Wildcard.String() {
		ctx = request.WithCluster(ctx, request.Cluster{Wildcard: true})
		return ctx, true
	}

	path := logicalcluster.NewPath(segment)
	if path.Empty() || !path.IsValid() {
		responsewriters.ErrorNegotiated(
			apierrors.NewBadRequest(fmt.Sprintf("invalid cluster: %q is not a recognize cluster notation", segment)),
			kubernetesscheme.Codecs, schema.GroupVersion{}, w, req,
		)
		return nil, false
	}

	result, found := idx.Lookup(path)
	if !found {
		logger.WithValues("path", path).V(4).Info("unknown cluster")
		forbidden(w, req, path)
		return nil, false
	}
	if result.ErrorCode != 0 {
		http.Error(w, "Not available.", result.ErrorCode)
		return nil, false
	}

	switch {
	case result.IsMount():
		target, err := mounts.ValidateURL(result.URL)
		if err != nil {
			logger.WithValues("path", path, "url", result.URL).Error(err, "mount target URL is invalid")
			responsewriters.ErrorNegotiated(
				apierrors.NewServiceUnavailable(fmt.Sprintf("the mount target of workspace %q is invalid", path)),
				kubernetesscheme.Codecs, schema.GroupVersion{}, w, req,
			)
			return nil, false
		}

		parentPath, _ := path.Split()
		parent, found := idx.Lookup(parentPath)
		if !found || parent.Cluster.Empty() {
			logger.WithValues("path", path, "parent", parentPath).V(4).Info("parent of mounted workspace not found")
			forbidden(w, req, path)
			return nil, false
		}

		ctx = WithMount(ctx, &Mount{
			URL:           target,
			Workspace:     path,
			ParentCluster: parent.Cluster,
		})
		ctx = WithShardName(ctx, result.Shard)

	default:
		if result.Cluster.Path() != path {
			logger.WithValues("from", path, "to", result.Cluster).V(4).Info("rewriting cluster")
		}
		ctx = request.WithCluster(ctx, request.Cluster{Name: result.Cluster})
		ctx = WithWorkspaceType(ctx, result.Type)
		ctx = WithShardName(ctx, result.Shard)
	}

	return ctx, true
}

func forbidden(w http.ResponseWriter, req *http.Request, path logicalcluster.Path) {
	responsewriters.ErrorNegotiated(
		apierrors.NewForbidden(
			schema.GroupResource{
				Group:    tenancyv1alpha1.SchemeGroupVersion.Group,
				Resource: "workspaces",
			},
			path.String(),
			errors.New(kcpauthorization.WorkspaceAccessNotPermittedReason),
		),
		kubernetesscheme.Codecs, schema.GroupVersion{}, w, req,
	)
}
