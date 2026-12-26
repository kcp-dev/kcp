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
	"strings"

	"k8s.io/apiserver/pkg/endpoints/request"
)

// RequestHeaderOptions configures a forwarder made with NewRequestHeader.
type RequestHeaderOptions struct {
	Options

	// UserHeader, GroupHeader and ExtraHeaderPrefix name the headers the backend reads the caller from.
	// They default to X-Remote-User, X-Remote-Group and X-Remote-Extra-.
	// Headers starting with X-Remote- are never forwarded, regardless of what is set here.
	UserHeader        string
	GroupHeader       string
	ExtraHeaderPrefix string

	// PassImpersonation forwards the impersonation headers of the client.
	// The backend must separately validate and authorize that a user is
	// allowed to perform the requested impersonation.
	PassImpersonation bool
}

// requestHeader is the handler NewRequestHeader returns.
type requestHeader struct {
	opts RequestHeaderOptions
}

// NewRequestHeader returns a handler that forwards requests to a backend
// and sends the user in request headers.
//
// The forwarder has authenticated the caller and vouches for the callers identity.
// The backend must authorize.
//
// Requests without a user are rejected with 403, as the routing rejects a request.
// Anonymous requests are forwarded.
//
// The users credentials are not forwarded.
func NewRequestHeader(opts RequestHeaderOptions) (http.Handler, error) {
	if opts.UserHeader == "" {
		opts.UserHeader = requestHeaderPrefix + "User"
	}
	opts.UserHeader = http.CanonicalHeaderKey(opts.UserHeader)

	if opts.GroupHeader == "" {
		opts.GroupHeader = requestHeaderPrefix + "Group"
	}
	opts.GroupHeader = http.CanonicalHeaderKey(opts.GroupHeader)

	if opts.ExtraHeaderPrefix == "" {
		opts.ExtraHeaderPrefix = requestHeaderPrefix + "Extra-"
	}
	opts.ExtraHeaderPrefix = http.CanonicalHeaderKey(opts.ExtraHeaderPrefix)

	for _, header := range []string{opts.UserHeader, opts.GroupHeader, opts.ExtraHeaderPrefix} {
		name := http.CanonicalHeaderKey(header)
		// X-Remote-* is allowed
		if strings.HasPrefix(name, requestHeaderPrefix) {
			continue
		}
		// check if the configured headers are in other reserved headers
		if anyPrefix(reservedHeaders, name) {
			return nil, fmt.Errorf("invalid forwarder options: request header %q cannot be used", name)
		}
	}

	// An extra of the user must not end up in the header of its name or groups.
	if opts.UserHeader == opts.GroupHeader ||
		strings.HasPrefix(opts.UserHeader, opts.ExtraHeaderPrefix) ||
		strings.HasPrefix(opts.GroupHeader, opts.ExtraHeaderPrefix) {
		return nil, errors.New("invalid forwarder options: the request headers for user, group and extras must differ")
	}

	if err := opts.validate(opts.UserHeader, opts.GroupHeader, opts.ExtraHeaderPrefix); err != nil {
		return nil, err
	}

	return &requestHeader{opts: opts}, nil
}

func (fwd *requestHeader) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	// Without a user the backend would only see the identity of the transport.
	user, ok := request.UserFrom(req.Context())
	if !ok || user.GetName() == "" {
		forbid(w, req, errors.New("no user to tell the backend about"))
		return
	}

	identity := http.Header{}
	identity.Set(fwd.opts.UserHeader, user.GetName())
	for _, group := range user.GetGroups() {
		identity.Add(fwd.opts.GroupHeader, group)
	}
	for key, values := range user.GetExtra() {
		for _, value := range values {
			identity.Add(fwd.opts.ExtraHeaderPrefix+headerKeyEscape(key), value)
		}
	}

	var allowedHeaders []string
	if fwd.opts.PassImpersonation {
		allowedHeaders = []string{impersonationPrefix}
	}

	send(w, req, fwd.opts.Options, identity, allowedHeaders)
}
