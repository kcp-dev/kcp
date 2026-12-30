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
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/endpoints/request"
)

// The request a backend gets is built from nothing via [send].
// The tests in this file send it over a real connection using [NewRequestHeader].

// frontOf returns the address of a server forwarding to backend,
// which is served over TLS as a forwarder demands.
// Every request is alice's.
func frontOf(t *testing.T, backend http.Handler) string {
	t.Helper()

	backendServer := httptest.NewTLSServer(backend)
	t.Cleanup(backendServer.Close)

	fwd, err := NewRequestHeader(RequestHeaderOptions{
		Options: Options{
			Target: func(req *http.Request) (*url.URL, error) {
				return url.Parse(backendServer.URL + req.URL.Path)
			},
			Transport:      backendServer.Client().Transport,
			AllowedHeaders: UpgradeAllowedHeaders(),
		},
	})
	require.NoError(t, err)

	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fwd.ServeHTTP(w, req.WithContext(request.WithUser(req.Context(), alice())))
	}))
	t.Cleanup(front.Close)

	return front.URL
}

func TestBodyOfUnknownLengthIsForwarded(t *testing.T) {
	t.Parallel()

	var got string
	front := frontOf(t, http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return
		}
		got = string(body)
	}))

	// A reader that is not a known type makes the client send chunks.
	body := io.MultiReader(strings.NewReader("first "), strings.NewReader("second"))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, front+"/apis/v1", body)
	require.NoError(t, err)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "first second", got)
}

func TestProtocolUpgradeIsForwarded(t *testing.T) {
	t.Parallel()

	front := frontOf(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Upgrade") != "echo" {
			http.Error(w, "no upgrade asked for", http.StatusBadRequest)
			return
		}
		// Without the headers of the handshake a backend refuses to
		// upgrade: exec, attach and port-forward failed that way.
		if req.Header.Get("X-Stream-Protocol-Version") == "" || req.Header.Get("Sec-Websocket-Key") == "" {
			http.Error(w, "handshake incomplete", http.StatusBadRequest)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		if err := rw.Flush(); err != nil {
			return
		}
		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}
		fmt.Fprint(rw, "echo "+line)
		_ = rw.Flush()
	}))

	frontURL, err := url.Parse(front)
	require.NoError(t, err)
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", frontURL.Host)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	fmt.Fprintf(conn, "GET /exec HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: echo\r\nX-Stream-Protocol-Version: v4.channel.k8s.io\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", frontURL.Host)

	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)

	fmt.Fprint(conn, "ping\n")
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "echo ping\n", line, "client and backend must be connected both ways")
}

// A client may present its credentials wherever it is redirected to,
// so where that is must not be up to the backend.
func TestRedirectOfBackend(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		code           int
		allowRedirects bool
		expected       int
	}{
		"moved permanently": {
			code:     http.StatusMovedPermanently,
			expected: http.StatusBadGateway,
		},
		"found": {
			code:     http.StatusFound,
			expected: http.StatusBadGateway,
		},
		"see other": {
			code:     http.StatusSeeOther,
			expected: http.StatusBadGateway,
		},
		"temporary redirect": {
			code:     http.StatusTemporaryRedirect,
			expected: http.StatusBadGateway,
		},
		"permanent redirect": {
			code:     http.StatusPermanentRedirect,
			expected: http.StatusBadGateway,
		},
		"not modified": {
			code:     http.StatusNotModified,
			expected: http.StatusNotModified,
		},
		"redirect of a trusted one": {
			code:           http.StatusFound,
			allowRedirects: true,
			expected:       http.StatusFound,
		},
	}

	for title, cas := range cases {
		for kind, location := range map[string]string{
			"absolute":        "https://elsewhere.example.io/collect",
			"scheme-relative": "//elsewhere.example.io/collect",
			"relative":        "/collect",
		} {
			t.Run(title+" "+kind, func(t *testing.T) {
				t.Parallel()

				opts := options(&backend{})
				opts.AllowRedirects = cas.allowRedirects
				opts.Transport = roundTripper(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: cas.code,
						Header:     http.Header{"Location": {location}},
						Body:       http.NoBody,
						Request:    req,
					}, nil
				})

				rec := httptest.NewRecorder()
				send(rec, inbound(t, alice(), nil), opts, nil, nil)

				assert.Equal(t, cas.expected, rec.Code)
				if cas.expected == http.StatusBadGateway {
					assert.Empty(t, rec.Header().Values("Location"))
					assert.NotContains(t, rec.Body.String(), "collect")
				}
			})
		}
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (fn roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }
