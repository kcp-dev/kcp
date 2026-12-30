/*
Copyright 2025 The kcp Authors.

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
	"fmt"
	"net/http"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"
)

type key int

var identityKey key

// WithIdentity adds an APIExport identity to the context.
func WithIdentity(ctx context.Context, identity string) context.Context {
	return context.WithValue(ctx, identityKey, identity)
}

// IdentityFromContext retrieves the APIExport identity from the context, if any.
func IdentityFromContext(ctx context.Context) string {
	s, _ := ctx.Value(identityKey).(string)
	return s
}

// WithResourceIdentity moves an APIExport identity from the resource in the path into the request context.
// E.g. /api/v1/services:identityabcd1234/default/my-service
// It must wrap every handler that derives the request info from the path, so authentication, audit,
// authorization, admission and dispatch all see the resource without the identity.
func WithResourceIdentity(handler http.Handler, resolver request.RequestInfoResolver) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// The path of a mounted workspace belongs to the mount target.
		if routing.MountFrom(req.Context()) != nil {
			handler.ServeHTTP(w, req)
			return
		}

		updatedReq, err := processResourceIdentity(req, resolver)
		if err != nil {
			responsewriters.ErrorNegotiated(
				apierrors.NewBadRequest(err.Error()),
				errorCodecs, schema.GroupVersion{}, w, req,
			)

			return
		}

		handler.ServeHTTP(w, updatedReq)
	})
}

// WithBoundResourceIdentity rejects requests whose APIExport identity does not belong to the requested resource.
// isBound reports whether the cluster binds the resource with the identity.
func WithBoundResourceIdentity(handler http.Handler, isBound func(cluster *request.Cluster, gr schema.GroupResource, identity string) (bool, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		identity := IdentityFromContext(req.Context())
		if identity == "" {
			handler.ServeHTTP(w, req)
			return
		}

		requestInfo, ok := request.RequestInfoFrom(req.Context())
		if !ok {
			responsewriters.ErrorNegotiated(
				apierrors.NewInternalError(fmt.Errorf("missing requestInfo")),
				errorCodecs, schema.GroupVersion{}, w, req,
			)
			return
		}
		gv := schema.GroupVersion{Group: requestInfo.APIGroup, Version: requestInfo.APIVersion}
		gr := schema.GroupResource{Group: requestInfo.APIGroup, Resource: requestInfo.Resource}

		bound := false
		if cluster := request.ClusterFrom(req.Context()); cluster != nil {
			var err error
			bound, err = isBound(cluster, gr, identity)
			if err != nil {
				responsewriters.ErrorNegotiated(apierrors.NewInternalError(err), errorCodecs, gv, w, req)
				return
			}
		}
		if !bound {
			responsewriters.ErrorNegotiated(apierrors.NewNotFound(gr, requestInfo.Name), errorCodecs, gv, w, req)
			return
		}

		handler.ServeHTTP(w, req)
	})
}

func processResourceIdentity(req *http.Request, resolver request.RequestInfoResolver) (*http.Request, error) {
	if !strings.Contains(req.URL.Path, ":") {
		return req, nil
	}

	requestInfo, err := resolver.NewRequestInfo(req)
	if err != nil {
		return nil, err
	}
	if !requestInfo.IsResourceRequest {
		return req, nil
	}

	resource, identity, found := strings.Cut(requestInfo.Resource, ":")
	if !found {
		return req, nil
	}
	if resource == "" {
		return nil, fmt.Errorf("invalid resource %q: missing resource", requestInfo.Resource)
	}
	if identity == "" || strings.Contains(identity, ":") {
		return nil, fmt.Errorf("invalid resource %q: invalid identity", requestInfo.Resource)
	}

	// Replace the resource segment by position, as a namespace or name may equal it.
	path := strings.TrimRight(req.URL.Path, "/")
	segments := strings.Split(path, "/")
	i := len(segments) - len(requestInfo.Parts)
	if i < 0 || segments[i] != requestInfo.Resource {
		return nil, fmt.Errorf("invalid resource %q: not found in path", requestInfo.Resource)
	}
	segments[i] = resource

	req = req.Clone(WithIdentity(req.Context(), identity))
	req.URL.Path = strings.Join(segments, "/") + req.URL.Path[len(path):]
	// A stale RawPath is ignored in favour of Path, drop it to keep both consistent.
	req.URL.RawPath = ""

	return req, nil
}
