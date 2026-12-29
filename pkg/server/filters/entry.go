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
	"bytes"
	"maps"
	"net/http"

	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/filters"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/endpoints/responsewriter"
	"k8s.io/klog/v2"
	rbacregistryvalidation "k8s.io/kubernetes/pkg/registry/rbac/validation"

	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"
)

// WithUniformEntryRefusal returns a uniform 403 from [routing.Forbidden] when
// a request's response is 403 and the user has no access to the workspace the
// request was made for.
//
// Without this guard a user could "port knock" for workspaces and logical clusters
// they have no access to.
//
// A user that is allowed access to the workspace still receives the same response.
func WithUniformEntryRefusal(handler http.Handler, authz authorizer.Authorizer) http.Handler {
	forbidden := routing.Forbidden()

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		before := maps.Clone(w.Header())

		// delegate the request, the forbiddenWriter records the
		// response if it is 403
		held := &forbiddenWriter{ResponseWriter: w}
		handler.ServeHTTP(responsewriter.WrapForHTTP1Or2(held), req)

		// the response is not 403, nothing to do
		if !held.forbidden {
			return
		}

		// check if the user is authorized to access the targeted workspace (if any)
		if mayEnter(req, authz) {
			// user is authorized, respond with the original body
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write(held.body.Bytes())
			return
		}

		// user is not authorized, log the original response body
		klog.FromContext(req.Context()).V(4).Info("user requested url in workspace they have no access to", "answer", held.body.String())

		// reset the headers, in case something further in the chain set
		// a response header that could leak details back to the user.
		header := w.Header()
		clear(header)
		maps.Copy(header, before)

		// and respond with a generic 403
		forbidden.ServeHTTP(w, req)
	})
}

// mayEnter reports whether the caller of req may use the workspace req is for.
func mayEnter(req *http.Request, authz authorizer.Authorizer) bool {
	ctx := req.Context()

	// Not a request for a workspace.
	cluster := request.ClusterFrom(ctx)
	if cluster == nil || cluster.Wildcard || cluster.Name.Empty() {
		return true
	}

	user, ok := request.UserFrom(ctx)
	if !ok {
		return false
	}

	// A service account of the workspace is in it without the permission asked for below.
	// This is because a serviceaccount is effectively implicitly
	// getting the access verb on the workspace it originates from.
	if rbacregistryvalidation.IsServiceAccount(user) && rbacregistryvalidation.IsInScope(user, cluster.Name) {
		return true
	}

	// Do a SAR for the user to check if they are authorized to access the workspace.
	decision, _, err := authz.Authorize(ctx, authorizer.AttributesRecord{
		User: user,
		Verb: "access",
		Path: "/",
	})
	if err == nil && decision == authorizer.DecisionAllow {
		return true
	}

	// The virtual workspaces forward requests with a synthetic group that is authorized for single requests and never for the access verb.
	// If this request is authorized the 403 is from behind the authorization, e.g. from admission.
	attributes, err := filters.GetAuthorizerAttributes(ctx)
	if err != nil {
		return false
	}
	decision, _, err = authz.Authorize(ctx, attributes)
	return err == nil && decision == authorizer.DecisionAllow
}

// forbiddenWriter records a response if it is 403.
type forbiddenWriter struct {
	http.ResponseWriter
	forbidden bool
	body      bytes.Buffer
}

var _ responsewriter.UserProvidedDecorator = &forbiddenWriter{}

func (w *forbiddenWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *forbiddenWriter) WriteHeader(code int) {
	if w.forbidden {
		return
	}
	if code == http.StatusForbidden {
		w.forbidden = true
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *forbiddenWriter) Write(p []byte) (int, error) {
	if w.forbidden {
		return w.body.Write(p)
	}
	return w.ResponseWriter.Write(p)
}
