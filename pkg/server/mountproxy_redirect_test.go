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

package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	userinfo "k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/rest"
)

// serveMount serves the mounted workspace root:mnt from the given backend.
// Returns the URL of the shard and the number of requests it received.
func serveMount(t *testing.T, backend http.HandlerFunc) (string, *atomic.Int32) {
	t.Helper()

	target := httptest.NewTLSServer(backend)
	t.Cleanup(target.Close)

	downstream := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("request for a mounted workspace must not reach the shard API handler")
	})
	alice := &userinfo.DefaultInfo{Name: "alice", Groups: []string{userinfo.AllAuthenticated}}
	h := withUser(alice, WithMountProxy(downstream, target.Client().Transport, allowAll))
	h, err := WithLocalProxy(h, "test-shard", "", newMountIndex(target.URL), true)
	require.NoError(t, err)

	requests := &atomic.Int32{}
	shard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(shard.Close)

	return shard.URL, requests
}

// A client-go caller follows a redirect and authenticates at its destination
// with its own bearer token, so no redirect of the backend may reach it.
func TestWithMountProxy_RejectsRedirects(t *testing.T) {
	t.Parallel()

	var collected atomic.Int32
	collector := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		collected.Add(1)
	}))
	t.Cleanup(collector.Close)

	locations := map[string]string{
		"absolute":        collector.URL + "/collect",
		"scheme-relative": strings.TrimPrefix(collector.URL, "http:") + "/collect",
		"relative":        "/collect",
	}
	codes := []int{
		http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect,
	}

	for kind, location := range locations {
		for _, code := range codes {
			t.Run(fmt.Sprintf("%s %d", kind, code), func(t *testing.T) {
				t.Parallel()

				frontend, requests := serveMount(t, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Location", location)
					w.WriteHeader(code)
				})
				client, err := rest.HTTPClientFor(&rest.Config{BearerToken: "synthetic-token"})
				require.NoError(t, err)

				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, frontend+"/clusters/root:mnt/api/v1/secrets", http.NoBody)
				require.NoError(t, err)
				resp, err := client.Do(req)
				require.NoError(t, err)
				t.Cleanup(func() { _ = resp.Body.Close() })
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)

				require.Zero(t, collected.Load(), "nothing may reach the redirect destination")
				require.Equal(t, http.StatusBadGateway, resp.StatusCode)
				require.Empty(t, resp.Header.Values("Location"))
				require.NotContains(t, string(body), "/collect")
				require.EqualValues(t, 1, requests.Load(), "the client must not be sent back to the shard either")
			})
		}
	}
}

func TestWithMountProxy_PreservesNotModified(t *testing.T) {
	t.Parallel()

	frontend, _ := serveMount(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"synthetic"`)
		w.WriteHeader(http.StatusNotModified)
	})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, frontend+"/clusters/root:mnt/api/v1/secrets", http.NoBody)
	require.NoError(t, err)
	req.Header.Set("If-None-Match", `"synthetic"`)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })

	require.Equal(t, http.StatusNotModified, resp.StatusCode)
	require.Equal(t, `"synthetic"`, resp.Header.Get("ETag"))
}

func TestWithMountProxy_PreservesUpgrades(t *testing.T) {
	t.Parallel()

	frontend, _ := serveMount(t, func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijacking the backend connection: %v", err)
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: synthetic\r\n\r\n")
		_, _ = io.CopyN(conn, buf, int64(len("ping")))
	})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, frontend+"/clusters/root:mnt/api/v1/secrets", http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "synthetic")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)

	stream, ok := resp.Body.(io.ReadWriter)
	require.True(t, ok, "an upgraded connection must be writable")
	_, err = io.WriteString(stream, "ping")
	require.NoError(t, err)
	echoed := make([]byte, len("ping"))
	_, err = io.ReadFull(stream, echoed)
	require.NoError(t, err)
	require.Equal(t, "ping", string(echoed))
}
