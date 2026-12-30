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

package forward

import (
	"fmt"
	"net/http"
	"net/http/httputil"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/virtual-workspace-framework/pkg/hops"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"
)

// forbid rejects a request without a caller to vouch for, with the answer
// every rejected request gets: what a client cannot tell apart it cannot probe.
func forbid(w http.ResponseWriter, req *http.Request, reason error) {
	klog.FromContext(req.Context()).V(4).Info("rejecting request", "reason", reason.Error())
	routing.Forbidden().ServeHTTP(w, req)
}

// refuse refuses a request with the error logged and a generic message for the client.
func refuse(w http.ResponseWriter, req *http.Request, reason error) {
	klog.FromContext(req.Context()).Error(reason, "refusing to forward request")
	respond(w, req, http.StatusInternalServerError, "unable to forward the request")
}

// respond answers a request with the given error code and message.
func respond(w http.ResponseWriter, req *http.Request, code int32, message string) {
	scheme := runtime.NewScheme()
	scheme.AddUnversionedTypes(metav1.Unversioned, &metav1.Status{})

	responsewriters.ErrorNegotiated(
		&apierrors.StatusError{
			ErrStatus: metav1.Status{
				Status:  metav1.StatusFailure,
				Code:    code,
				Message: message,
			},
		},
		serializer.NewCodecFactory(scheme), schema.GroupVersion{}, w, req,
	)
}

// send forwards req to the target configured in opts.
//
// The request is built from scratch based on the sanitized request from [httputil.ReverseProxy].
func send(w http.ResponseWriter, req *http.Request, opts Options, identity http.Header, allowedHeaders []string) {
	logger := klog.FromContext(req.Context())

	inboundHops := hops.From(req.Header)
	if hops.Exceeded(inboundHops) {
		// When the hops are exceeded the request is answered with
		// a generic 403 to prevent a malicious caller gaining knowledge
		// of existing mounts, workspaces, etc.pp. by inspecting the
		// difference in the returned error codes and values.
		logger.Info("refusing to forward request: forwarded too often, the targets likely form a loop", "hops", inboundHops)
		routing.Forbidden().ServeHTTP(w, req)
		return
	}

	target, err := opts.target(req)
	if err != nil {
		refuse(w, req, err)
		return
	}

	proxy := &httputil.ReverseProxy{
		Transport:    opts.Transport,
		ErrorHandler: opts.ErrorHandler,
		ErrorLog:     opts.ErrorLog,
		Rewrite: func(pr *httputil.ProxyRequest) {
			// allowed headers as configured in the forwarder
			header := copyHeaders(pr.Out.Header, opts.AllowedHeaders, allowedHeaders)
			// identity headers
			for name, values := range identity {
				header[name] = values
			}
			// hop tracking
			hops.Set(header, inboundHops+1)

			fresh := &http.Request{
				Method: pr.In.Method,
				URL:    target,
				Header: header,
				// As httputil.ReverseProxy prepared them: no body for an empty one.
				Body:          pr.Out.Body,
				ContentLength: pr.Out.ContentLength,
			}
			*pr.Out = *fresh.WithContext(pr.Out.Context())

			pr.SetXForwarded()
		},
	}

	if !opts.AllowRedirects {
		proxy.ModifyResponse = rejectRedirects
	}

	proxy.ServeHTTP(w, req)
}

// rejectRedirects refuses redirects of a backend.
// A client following one would present its own credentials wherever the backend points it.
func rejectRedirects(resp *http.Response) error {
	if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.StatusCode != http.StatusNotModified {
		return fmt.Errorf("the backend answered with a redirect (status %d)", resp.StatusCode)
	}
	return nil
}
