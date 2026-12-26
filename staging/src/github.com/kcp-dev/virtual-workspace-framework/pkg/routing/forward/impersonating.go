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
	"errors"
	"fmt"
	"net/http"

	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
)

// ImpersonatingOptions configures a forwarder made with NewImpersonating.
type ImpersonatingOptions struct {
	Options

	// User returns the user to impersonate for a request.
	// The user of the request if nil.
	User func(req *http.Request) (*user.DefaultInfo, error)
}

// impersonating is the handler NewImpersonating returns.
type impersonating struct {
	opts ImpersonatingOptions
}

// NewImpersonating returns a handler that forwards requests to
// a backend and impersonates the user in the outgoing request.
//
// The forwarder has authenticated the caller and vouches for the callers identity.
// The backend must authorize.
//
// Requests without a user are rejected with 403, as the routing rejects a request.
// Anonymous requests are forwarded.
//
// The users credentials are not forwarded.
//
// A user cannot ask for impersonation through this forwarder.
func NewImpersonating(opts ImpersonatingOptions) (http.Handler, error) {
	if err := opts.validate(); err != nil {
		return nil, err
	}

	return &impersonating{opts: opts}, nil
}

func (fwd *impersonating) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	impersonated, _ := request.UserFrom(req.Context())
	if fwd.opts.User != nil {
		instead, err := fwd.opts.User(req)
		if err != nil {
			forbid(w, req, fmt.Errorf("getting the user to impersonate: %w", err))
			return
		}
		if instead == nil {
			forbid(w, req, errors.New("no user to impersonate"))
			return
		}
		impersonated = instead
	}

	// Without a user the backend would only see the identity of the transport.
	if impersonated == nil || impersonated.GetName() == "" {
		forbid(w, req, errors.New("no user to impersonate"))
		return
	}

	identity := http.Header{}
	identity.Set(authenticationv1.ImpersonateUserHeader, impersonated.GetName())
	if uid := impersonated.GetUID(); uid != "" {
		identity.Set(authenticationv1.ImpersonateUIDHeader, uid)
	}
	for _, group := range impersonated.GetGroups() {
		identity.Add(authenticationv1.ImpersonateGroupHeader, group)
	}
	for key, values := range impersonated.GetExtra() {
		for _, value := range values {
			identity.Add(authenticationv1.ImpersonateUserExtraHeaderPrefix+headerKeyEscape(key), value)
		}
	}

	send(w, req, fwd.opts.Options, identity, nil)
}
