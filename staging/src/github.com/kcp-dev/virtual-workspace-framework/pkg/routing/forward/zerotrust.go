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
	"net/http"
)

// ZeroTrustOptions configures a forwarder made with NewZeroTrust.
type ZeroTrustOptions struct {
	Options
}

// zeroTrust is the handler NewZeroTrust returns.
type zeroTrust struct {
	opts ZeroTrustOptions
}

// NewZeroTrust returns a handler that forwards requests to a backend without vouching for the caller.
//
// It hands the credentials and impersonation the client asked for (if
// any) to the backend and the backend must authenticate and authorize
// the caller itself.
func NewZeroTrust(opts ZeroTrustOptions) (http.Handler, error) {
	if err := opts.validate(); err != nil {
		return nil, err
	}

	return &zeroTrust{opts: opts}, nil
}

func (fwd *zeroTrust) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	send(w, req, fwd.opts.Options, nil, []string{authorizationHeader, impersonationPrefix})
}
