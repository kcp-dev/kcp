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
	"slices"
	"strings"

	"github.com/kcp-dev/virtual-workspace-framework/pkg/hops"
)

// SafeAllowedHeaders returns the request headers that can be considered safe and useful to forward.
// They may be used as a base for consumers of forward.
func SafeAllowedHeaders() []string {
	return []string{
		// Content negotiation - requested encoding, tables, partial object metadata.
		"Accept",
		"Accept-Encoding",

		// The encoding of the request body, and the kind of patch.
		"Content-Type",

		// Flow control, audit and metrics tell clients apart by it.
		"User-Agent",

		// Conditional requests - discovery and OpenAPI answer 304 for a document the client has cached.
		"If-None-Match",
		"If-Modified-Since",
		"If-Match",

		// Partial downloads and resumed event streams.
		"Range",

		// The audit ID of the request, so every server on its way logs the same one.
		"Audit-Id",
		// The request ID of clients and load balancers, for the same reason.
		"X-Request-Id",
		// The W3C trace context, so every server on its way reports to the same trace.
		"Traceparent",
		"Tracestate",
	}
}

// UpgradeAllowedHeaders returns the request headers of the handshake of a protocol upgrade:
// exec, attach, port-forward and watches over a websocket.
// They are for a forwarder in front of a backend that serves those.
// Connection and Upgrade are forwarded either way.
func UpgradeAllowedHeaders() []string {
	return []string{
		"Sec-Websocket-Key",
		"Sec-Websocket-Version",
		"Sec-Websocket-Protocol",
		"Sec-Websocket-Extensions",
		"X-Stream-Protocol-Version",
	}
}

const (
	authorizationHeader = "Authorization"
	impersonationPrefix = "Impersonate-"
	requestHeaderPrefix = "X-Remote-"
)

// sanitizedHeaders are headers that are sanitized by [httputil.ReverseProxy]
// and automatically set on the outgoing request.
var sanitizedHeaders = []string{
	"Connection",
	"Upgrade",
	"Te",
}

// reservedHeaders are headers and prefixes that must not be configured as allowed headers.
//
// A forwarder may still configure these itself, but they must be coming
// from the forwarded request directly.
//
// This list is used only as prefixes regardless of a trailing `-`, this is deliberate.
var reservedHeaders = append(
	[]string{
		authorizationHeader,
		impersonationPrefix,
		requestHeaderPrefix,
		hops.Header,
	},
	sanitizedHeaders...,
)

// anyPrefix reports whether s starts with any of prefixes.
func anyPrefix(prefixes []string, s string) bool {
	return slices.IndexFunc(
		prefixes,
		func(prefix string) bool {
			return strings.HasPrefix(s, prefix)
		},
	) >= 0
}

// validateAllowedHeaders validates that each header in allowed is not
// in [reservedHeaders] or reserved.
func validateAllowedHeaders(allowed, reserved []string) ([]string, error) {
	reserved = slices.Concat(reservedHeaders, reserved)

	names := make([]string, 0, len(allowed))
	for _, name := range allowed {
		name = http.CanonicalHeaderKey(name)
		for _, taken := range reserved {
			if strings.HasPrefix(name, taken) {
				return nil, fmt.Errorf("header %q cannot be allowed", name)
			}
		}
		names = append(names, name)
	}

	return names, nil
}

// copyHeaders returns a new http.Header with the headers of src that are
// named in allowedHeaders or allowedPrefixes. A name in allowedPrefixes
// that ends in a dash stands for every header starting with it.
func copyHeaders(src http.Header, allowedHeaders, allowedPrefixes []string) http.Header {
	header := http.Header{}

	for _, allowedHeader := range allowedHeaders {
		if values, ok := src[allowedHeader]; ok {
			header[allowedHeader] = values
		}
	}

	// Set by httputil.ReverseProxy after it removed what the client sent.
	for _, name := range sanitizedHeaders {
		if values, ok := src[name]; ok {
			header[name] = values
		}
	}

	for _, allowedPrefix := range allowedPrefixes {
		if !strings.HasSuffix(allowedPrefix, "-") {
			if values, ok := src[allowedPrefix]; ok {
				header[allowedPrefix] = values
			}
			continue
		}
		for candidate, values := range src {
			if strings.HasPrefix(candidate, allowedPrefix) {
				header[candidate] = values
			}
		}
	}

	return header
}

// headerKeyEscape %-encodes every byte of an extra key that is not legal
// in a header name, and '%' itself, so that the backend's url.PathUnescape restores the key.
//
// This and legalHeaderKeyByte are copies of k8s.io/client-go/transport's unexported versions.
// url.PathEscape leaves ':', '@' and '=', which the transport refuses in a header name.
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
