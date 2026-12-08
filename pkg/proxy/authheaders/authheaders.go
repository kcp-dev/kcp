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

// Package authheaders contains helpers for stamping the request-header
// identity headers (X-Remote-User / X-Remote-Group / X-Remote-Extra-*) that
// kcp proxies use to forward an authenticated identity to a backend shard or
// virtual workspace. The backend trusts these headers verbatim over the
// proxy's mutually-authenticated connection, so the stamping must always strip
// any client-supplied copies first.
//
// A reverse proxy must stamp on the outbound request, in ReverseProxy.Rewrite
// or in its transport (see Headers.RoundTripper), never on the inbound request:
// httputil.ReverseProxy deletes the headers named in the client's Connection
// header after Director runs and before Rewrite and the transport run, so
// anything set on the inbound request is under the client's control.
package authheaders

import (
	"fmt"
	"net/http"
	"strings"

	utilnet "k8s.io/apimachinery/pkg/util/net"
	userinfo "k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/kcp/pkg/server/proxy/types"
)

// The header names a backend is conventionally configured to trust, matching
// the --requestheader-username-headers, --requestheader-group-headers and
// --requestheader-extra-headers-prefix that kcp starts its shards and virtual
// workspace servers with.
const (
	DefaultUserHeader        = "X-Remote-User"
	DefaultGroupHeader       = "X-Remote-Group"
	DefaultExtraHeaderPrefix = "X-Remote-Extra-"
	// front-proxy doesn't stamp uid header, only strips it
	// The uid header is informational but webhooks can receive it and
	// make decisions on it.
	DefaultUIDHeader = "X-Remote-Uid"
)

// Headers names the request-header identity headers a backend trusts.
type Headers struct {
	User        string
	Group       string
	ExtraPrefix string
}

// Default returns the set of identity headers kcp's shards and virtual
// workspace servers trust by default.
func Default() Headers {
	return Headers{
		User:        DefaultUserHeader,
		Group:       DefaultGroupHeader,
		ExtraPrefix: DefaultExtraHeaderPrefix,
	}
}

// ForMapping returns the identity headers configured for a path mapping, with
// the defaults for the ones it leaves unset.
func ForMapping(m types.PathMapping) Headers {
	h := Default()
	if m.UserHeader != "" {
		h.User = m.UserHeader
	}
	if m.GroupHeader != "" {
		h.Group = m.GroupHeader
	}
	if m.ExtraHeaderPrefix != "" {
		h.ExtraPrefix = m.ExtraHeaderPrefix
	}
	return h
}

// Clear deletes any copies of the identity headers.
func (h Headers) Clear(header http.Header) {
	header.Del(h.User)
	header.Del(DefaultUIDHeader)
	header.Del(h.Group)
	lowerPrefix := strings.ToLower(h.ExtraPrefix)
	for key := range header {
		if strings.HasPrefix(strings.ToLower(key), lowerPrefix) {
			header.Del(key)
		}
	}
}

// Set stamps the given authenticated user's identity onto the headers, after
// deleting any copies of the identity headers already present.
//
// This mirrors k8s.io/client-go/transport.SetAuthProxyHeaders and the upstream
// requestheader authenticator's ClearAuthenticationHeaders.
func (h Headers) Set(header http.Header, user userinfo.Info) {
	h.Clear(header)

	header.Set(h.User, user.GetName())

	for _, group := range user.GetGroups() {
		header.Add(h.Group, group)
	}

	for k, values := range user.GetExtra() {
		// Key must be encoded to enable e.g authentication.kcp.io/cluster-name
		// This is decoded in the RequestHeader auth handler.
		encodedKey := headerKeyEscape(k)
		for _, v := range values {
			header.Add(h.ExtraPrefix+encodedKey, v)
		}
	}
}

// headerKeyEscape %-encodes every byte of an extra key that is not legal in an
// HTTP header name, and '%' itself, so that the request-header authenticator's
// url.PathUnescape restores the key. It is a copy of the unexported
// headerKeyEscape that k8s.io/client-go/transport.SetAuthProxyHeaders uses.
// url.PathEscape is not a substitute: it leaves ':', '@' and '=' as they are,
// and the transport refuses to send a header whose name contains one of them.
func headerKeyEscape(key string) string {
	buf := strings.Builder{}
	for i := range len(key) {
		b := key[i]
		if !legalHeaderKeyByte(b) || b == '%' {
			fmt.Fprintf(&buf, "%%%02X", b)
			continue
		}
		buf.WriteByte(b)
	}
	return buf.String()
}

// legalHeaderKeyByte reports whether b is an RFC 7230 token character.
func legalHeaderKeyByte(b byte) bool {
	switch {
	case 'a' <= b && b <= 'z', 'A' <= b && b <= 'Z', '0' <= b && b <= '9':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", b) >= 0
}

// Stamp is Set for a user that may be nil (no authenticated user): then it only
// deletes any copies of the identity headers.
func (h Headers) Stamp(header http.Header, user userinfo.Info) {
	if user == nil {
		h.Clear(header)
		return
	}
	h.Set(header, user)
}

// protectedHeaderNamedInConnection returns the first header named in the
// Connection header that carries identity or credentials: the identity
// headers, Authorization, or an Impersonate-* header.
//
// httputil.ReverseProxy deletes every header the client lists in Connection
// (hop-by-hop processing) from the outbound request. The identity headers are
// stamped after that, in the proxy's Rewrite or transport, so a client cannot
// remove them this way. Rejecting such a request is defense in depth: it keeps
// that true for a proxy that stamps too early, and no legitimate client names
// these headers in Connection.
func (h Headers) protectedHeaderNamedInConnection(header http.Header) (string, bool) {
	lowerExtraPrefix := strings.ToLower(h.ExtraPrefix)
	for _, value := range header.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			name := strings.TrimSpace(token)
			if name == "" {
				continue
			}
			lower := strings.ToLower(name)
			switch {
			case strings.EqualFold(name, h.User),
				strings.EqualFold(name, h.Group),
				strings.EqualFold(name, DefaultUIDHeader),
				strings.EqualFold(name, "Authorization"),
				strings.HasPrefix(lower, lowerExtraPrefix),
				strings.HasPrefix(lower, "impersonate-"):
				return name, true
			}
		}
	}
	return "", false
}

// Guard returns a handler that protects the identity headers of a request that
// delegate reverse-proxies to a backend: it rejects a request whose Connection
// header names an identity or credential header, and deletes any inbound copies
// of the identity headers. The identity itself is stamped on the outbound
// request by the proxy's Rewrite or transport (see RoundTripper).
func (h Headers) Guard(delegate http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if name, ok := h.protectedHeaderNamedInConnection(r.Header); ok {
			http.Error(w, fmt.Sprintf("the Connection header must not name %q", name), http.StatusBadRequest)
			return
		}

		h.Clear(r.Header)

		delegate.ServeHTTP(w, r)
	})
}

// RoundTripper returns a round tripper that stamps the identity of the user in
// the request context onto every outgoing request (see Stamp). A reverse proxy
// that has no Rewrite of its own, such as one from NewSingleHostReverseProxy,
// stamps here, after httputil.ReverseProxy has removed the hop-by-hop headers
// the client named in its Connection header.
func (h Headers) RoundTripper(delegate http.RoundTripper) http.RoundTripper {
	return &stampingRoundTripper{headers: h, delegate: delegate}
}

type stampingRoundTripper struct {
	headers  Headers
	delegate http.RoundTripper
}

var _ utilnet.RoundTripperWrapper = &stampingRoundTripper{}

func (rt *stampingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	// A RoundTripper must not modify the request it is given.
	req = utilnet.CloneRequest(req)
	user, _ := request.UserFrom(req.Context())
	rt.headers.Stamp(req.Header, user)
	return rt.delegate.RoundTrip(req)
}

func (rt *stampingRoundTripper) WrappedRoundTripper() http.RoundTripper {
	return rt.delegate
}
