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

package authorization

import (
	"net/http"
	"strings"

	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
)

// LifecycleProxyPathEscapesWorkspace reports whether reqPath — as seen by an
// initializing/terminating virtual workspace content proxy, which retains the kcp
// "/clusters/<id>/" prefix so the request can be reverse-proxied verbatim — targets
// another virtual workspace by re-entering "/services/".
func LifecycleProxyPathEscapesWorkspace(reqPath string) bool {
	rest := reqPath
	if after, ok := strings.CutPrefix(reqPath, "/clusters/"); ok {
		// Drop the "<id>" segment, keeping whatever path follows it.
		if i := strings.Index(after, "/"); i >= 0 {
			rest = after[i:]
		} else {
			rest = "/"
		}
	}
	return rest == "/services" || strings.HasPrefix(rest, "/services/")
}

// RequestUserInfo is a convenience accessor that returns the authenticated user from
// the given request context, or nil if the context has no user attached.
func RequestUserInfo(req *http.Request) user.Info {
	u, _ := request.UserFrom(req.Context())
	return u
}
