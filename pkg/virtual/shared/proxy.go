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

// Package shared contains helpers reused by the initializing and terminating
// workspace virtual workspaces. Both VWs implement the same lifecycle content
// proxy pattern, so they share their HTTP plumbing here to keep behaviour in
// lockstep.
package shared

import (
	"net/http"
	"net/url"

	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing/forward"

	"github.com/kcp-dev/kcp/pkg/logging"
)

// NewContentForwarder returns the handler that forwards the requests of a
// lifecycle controller to the content of a workspace, on the shard of cfg.
//
// impersonated returns the user a request is forwarded as: the controller
// with a synthetic group, or the owner of the workspace. A request it returns
// an error or no user for is rejected with 403.
// The credentials of the client and an impersonation it asks for are not forwarded.
func NewContentForwarder(cfg *rest.Config, impersonated func(*http.Request) (*user.DefaultInfo, error)) (http.Handler, error) {
	shard, err := url.Parse(cfg.Host)
	if err != nil {
		return nil, err
	}
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, err
	}

	return forward.NewImpersonating(forward.ImpersonatingOptions{
		Options: forward.Options{
			Target: func(req *http.Request) (*url.URL, error) {
				return &url.URL{
					Scheme:   shard.Scheme,
					Host:     shard.Host,
					Path:     req.URL.Path,
					RawQuery: req.URL.RawQuery,
				}, nil
			},
			Transport:      transport,
			AllowedHeaders: forward.SafeAllowedHeaders(),
			ErrorLog:       logging.NewReverseProxyErrorLog(klog.Background()),
		},
		User: impersonated,
	})
}
