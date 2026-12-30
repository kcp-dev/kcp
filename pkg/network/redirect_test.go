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

package network

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/client-go/rest"
)

func TestRejectRedirects(t *testing.T) {
	t.Parallel()

	var elsewhereRequests atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		elsewhereRequests.Add(1)
	}))
	t.Cleanup(elsewhere.Close)

	for kind, location := range map[string]string{
		"another host":  elsewhere.URL + "/destination",
		"the same host": "/destination",
	} {
		for _, code := range []int{
			http.StatusMovedPermanently,
			http.StatusFound,
			http.StatusSeeOther,
			http.StatusTemporaryRedirect,
			http.StatusPermanentRedirect,
		} {
			t.Run(strconv.Itoa(code)+" to "+kind, func(t *testing.T) {
				t.Parallel()

				var requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					requests.Add(1)
					w.Header().Set("Location", location)
					w.WriteHeader(code)
				}))
				t.Cleanup(server.Close)

				cfg := &rest.Config{BearerToken: "synthetic-token"}
				cfg.Wrap(RejectRedirects)
				// The clients of kcp are built from copies.
				client, err := rest.HTTPClientFor(rest.CopyConfig(cfg))
				require.NoError(t, err)

				req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, server.URL, http.NoBody)
				require.NoError(t, err)
				resp, err := client.Do(req)
				if err == nil {
					_ = resp.Body.Close()
				}

				require.ErrorContains(t, err, "refusing to follow a redirect")
				require.NotContains(t, err.Error(), "destination")
				require.EqualValues(t, 1, requests.Load())
				require.Zero(t, elsewhereRequests.Load())
			})
		}
	}
}

func TestRejectRedirectsPreservesNotModified(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}))
	t.Cleanup(server.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
	require.NoError(t, err)
	resp, err := RejectRedirects(http.DefaultTransport).RoundTrip(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusNotModified, resp.StatusCode)
}
