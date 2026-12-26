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
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/virtual-workspace-framework/pkg/hops"
)

// backend is a transport that records the request it is given
// instead of sending it.
type backend struct {
	got *http.Request
	// body is what the request carried.
	body string
}

func (b *backend) RoundTrip(req *http.Request) (*http.Response, error) {
	b.got = req
	if req.Body != nil {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		b.body = string(body)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       http.NoBody,
		Request:    req,
	}, nil
}

// header returns the headers of the request the backend got.
func (b *backend) header(t *testing.T) http.Header {
	t.Helper()

	require.NotNil(t, b.got, "the request must reach the backend")
	header := b.got.Header.Clone()
	// httputil.ReverseProxy sets it to keep the transport from adding its own.
	if header.Get("User-Agent") == "" {
		header.Del("User-Agent")
	}
	return header
}

// toBackend is a Target that sends every request to the same URL.
func toBackend(*http.Request) (*url.URL, error) {
	return url.Parse("https://backend.example.io/base/apis/v1?watch=true")
}

// alice is the user of the requests in these tests.
func alice() user.Info {
	return &user.DefaultInfo{
		Name:   "alice",
		UID:    "uid-alice",
		Groups: []string{"team-a", "team-b"},
		Extra: map[string][]string{
			"authentication.kcp.io/scopes": {"cluster:abc"},
		},
	}
}

// aliceInRequestHeaders is what a backend gets for alice from a request header forwarder.
func aliceInRequestHeaders() http.Header {
	return http.Header{
		"X-Remote-User":  {"alice"},
		"X-Remote-Group": {"team-a", "team-b"},
		"X-Remote-Extra-Authentication.kcp.io%2fscopes": {"cluster:abc"},
	}
}

// aliceImpersonated is what a backend gets for alice from an impersonating forwarder.
func aliceImpersonated() http.Header {
	return http.Header{
		"Impersonate-User":  {"alice"},
		"Impersonate-Uid":   {"uid-alice"},
		"Impersonate-Group": {"team-a", "team-b"},
		"Impersonate-Extra-Authentication.kcp.io%2fscopes": {"cluster:abc"},
	}
}

// inbound returns a request for the forwarder under test.
// u is the authenticated user, none if nil.
func inbound(t *testing.T, u user.Info, header http.Header) *http.Request {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://front.example.io/clusters/abc/apis/v1?watch=false", http.NoBody)
	req.Header = header
	if u != nil {
		req = req.WithContext(request.WithUser(req.Context(), u))
	}
	return req
}

// spoofed returns the headers of a client that tries to pass for bob
// in every way a backend could believe.
func spoofed() http.Header {
	return http.Header{
		"Accept":                        {"application/json"},
		"User-Agent":                    {"kubectl"},
		"Authorization":                 {"Bearer token"},
		"Impersonate-User":              {"bob"},
		"Impersonate-Group":             {"system:masters"},
		"Impersonate-Uid":               {"uid-bob"},
		"Impersonate-Extra-Scopes":      {"all"},
		"X-Remote-User":                 {"bob"},
		"X-Remote-Group":                {"system:masters"},
		"X-Remote-Uid":                  {"uid-bob"},
		"X-Remote-Extra-Scopes":         {"all"},
		"X-Backend-User":                {"bob"},
		"X-Backend-Group":               {"system:masters"},
		"X-Backend-Extra-Scopes":        {"all"},
		"X-Forwarded-For":               {"198.51.100.1"},
		"X-Forwarded-Host":              {"evil.example.io"},
		hops.Header:                     {"0"},
		"X-Something-Nobody-Thought-Of": {"value"},
		"Cookie":                        {"session=bob"},
		"Proxy-Authorization":           {"Basic Ym9i"},
		"X-Remote-Extra-Authentication.kcp.io%2fscopes": {"cluster:other"},
	}
}

// forwarded is what a forwarder sets on every request:
// the address, host and scheme of the test client, and the first hop.
func forwarded() http.Header {
	return http.Header{
		hops.Header:         {"1"},
		"X-Forwarded-For":   {"192.0.2.1"},
		"X-Forwarded-Host":  {"front.example.io"},
		"X-Forwarded-Proto": {"https"},
	}
}

// with returns base extended by the other headers.
func with(base http.Header, others ...http.Header) http.Header {
	merged := base.Clone()
	for _, other := range others {
		for name, values := range other {
			merged[name] = values
		}
	}
	return merged
}

// options returns the options every forwarder in these tests is made with.
func options(recorder *backend, allowed ...string) Options {
	return Options{
		Target:         toBackend,
		Transport:      recorder,
		AllowedHeaders: allowed,
	}
}

// clientImpersonation is the impersonation the spoofing client asks for.
func clientImpersonation() http.Header {
	return http.Header{
		"Impersonate-User":         {"bob"},
		"Impersonate-Group":        {"system:masters"},
		"Impersonate-Uid":          {"uid-bob"},
		"Impersonate-Extra-Scopes": {"all"},
	}
}

// The backend gets a request built from nothing:
// what is not copied on purpose does not arrive.
func Test_send_Request(t *testing.T) {
	t.Parallel()

	recorder := &backend{}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "https://front.example.io/clusters/abc/apis/v1?watch=false", strings.NewReader("the body"))
	req.Trailer = http.Header{"X-Remote-User": {"bob"}}
	req.TransferEncoding = []string{"chunked"}

	rec := httptest.NewRecorder()
	send(rec, req, options(recorder), nil, nil)

	require.Equal(t, http.StatusOK, rec.Code)
	got := recorder.got
	require.NotNil(t, got, "the request must reach the backend")

	assert.Equal(t, http.MethodPatch, got.Method)
	assert.Equal(t, "https://backend.example.io/base/apis/v1?watch=true", got.URL.String(), "the request must go to the target and nowhere else")
	assert.Equal(t, "the body", recorder.body)
	assert.Equal(t, int64(len("the body")), got.ContentLength)

	assert.Empty(t, got.Host, "the Host header must be the one of the target")
	assert.Empty(t, got.Trailer, "trailers must not be forwarded")
	assert.Empty(t, got.TransferEncoding, "the transport must decide how to send the body, not the client")
}

// The headers a backend gets are those the forwarder decided on:
// its identity headers win, and of the client only what is allowed or passed.
func Test_send_Headers(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		// client are the headers of the request on top of the spoofed ones.
		client   http.Header
		allowed  []string
		identity http.Header
		pass     []string
		expected http.Header
	}{
		"nothing allowed, nothing passed": {
			expected: forwarded(),
		},
		"allowed headers": {
			allowed: []string{"Accept", "User-Agent"},
			expected: with(forwarded(), http.Header{
				"Accept":     {"application/json"},
				"User-Agent": {"kubectl"},
			}),
		},
		"passed header and passed prefix": {
			pass: []string{"Authorization", "Impersonate-"},
			expected: with(forwarded(), clientImpersonation(), http.Header{
				"Authorization": {"Bearer token"},
			}),
		},
		"identity wins over what the client sent": {
			identity: http.Header{"X-Remote-User": {"alice"}},
			expected: with(forwarded(), http.Header{
				"X-Remote-User": {"alice"},
			}),
		},
		// Naming a header in Connection makes a proxy delete it.
		"identity the client names in Connection": {
			client: http.Header{
				"Connection": {"X-Remote-User, X-Kcp-Hops, X-Forwarded-For"},
			},
			identity: http.Header{"X-Remote-User": {"alice"}},
			expected: with(forwarded(), http.Header{
				"X-Remote-User": {"alice"},
			}),
		},
		// The client removes its own credentials: the same as sending none.
		"passed header the client names in Connection": {
			client: http.Header{
				"Connection": {"Authorization"},
			},
			pass:     []string{"Authorization"},
			expected: forwarded(),
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			recorder := &backend{}
			rec := httptest.NewRecorder()
			send(rec, inbound(t, alice(), with(spoofed(), cas.client)), options(recorder, cas.allowed...), cas.identity, cas.pass)

			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, cas.expected, recorder.header(t))
		})
	}
}

// A request that went through too many forwarders is in a loop.
func Test_send_Hops(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		// inbound are the headers of the request.
		inbound http.Header
		code    int
		// outbound is the hop header the backend gets, empty if it gets no request.
		outbound string
	}{
		"first hop": {
			inbound:  http.Header{},
			code:     http.StatusOK,
			outbound: "1",
		},
		"a hop is added to the count of the request": {
			inbound:  http.Header{hops.Header: {"2"}},
			code:     http.StatusOK,
			outbound: "3",
		},
		"a request at the limit is not forwarded": {
			inbound: http.Header{hops.Header: {"4"}},
			code:    http.StatusForbidden,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			recorder := &backend{}
			rec := httptest.NewRecorder()
			send(rec, inbound(t, alice(), cas.inbound), options(recorder), nil, nil)

			require.Equal(t, cas.code, rec.Code)
			if cas.outbound == "" {
				assert.Nil(t, recorder.got, "the request must not reach the backend")
				return
			}
			assert.Equal(t, cas.outbound, recorder.header(t).Get(hops.Header))
		})
	}
}

// A request without a target a backend can be reached at is not forwarded,
// and the client does not learn why.
func Test_send_TargetRefused(t *testing.T) {
	t.Parallel()

	recorder := &backend{}
	opts := options(recorder)
	opts.Target = func(*http.Request) (*url.URL, error) {
		return nil, errors.New("shard two of datacenter north is gone")
	}

	rec := httptest.NewRecorder()
	send(rec, inbound(t, alice(), nil), opts, nil, nil)

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Nil(t, recorder.got, "the request must not reach the backend")
	assert.NotContains(t, rec.Body.String(), "datacenter", "the answer must not carry the error of the target")
}
