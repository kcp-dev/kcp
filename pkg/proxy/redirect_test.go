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

package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/kcp/pkg/server/proxy/types"
)

func redirecting(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusTemporaryRedirect,
		Header:     http.Header{"Location": {"https://provider.example.io/signed"}},
		Body:       http.NoBody,
		Request:    req,
	}, nil
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

// A redirect of a shard may be one of a provider, the other backends are chosen by the operator.
func TestForwarderRedirects(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		path     string
		code     int
		location string
	}{
		"shards":  {path: "/clusters/", code: http.StatusBadGateway},
		"mapping": {path: "/services/custom", code: http.StatusTemporaryRedirect, location: "https://provider.example.io/signed"},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			target := func(*http.Request) (*url.URL, error) { return url.Parse("https://backend.example.io/") }
			forwarder, err := newForwarder(klog.Background(), types.PathMapping{Path: cas.path}, target, roundTripperFunc(redirecting))
			require.NoError(t, err)

			rec := httptest.NewRecorder()
			forwarder.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, cas.path, http.NoBody))

			require.Equal(t, cas.code, rec.Code)
			require.Equal(t, cas.location, rec.Header().Get("Location"))
		})
	}
}

func TestNewPeersConfigRejectsRedirects(t *testing.T) {
	t.Parallel()

	config, peers, err := NewPeersConfig([]string{writeKubeconfig(t, t.TempDir(), "peers.kubeconfig", peersKubeconfig)})
	require.NoError(t, err)
	// A discovered peer is asked directly, a seed for its endpoint first.
	require.NoError(t, peers.UpsertShard("one", "https://virtual-workspaces.example.io"))
	config.TLSClientConfig = rest.TLSClientConfig{}
	config.Transport = roundTripperFunc(redirecting)

	client, err := rest.HTTPClientFor(config)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, config.Host, http.NoBody)
	require.NoError(t, err)
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	require.ErrorContains(t, err, "refusing to follow a redirect")
}
