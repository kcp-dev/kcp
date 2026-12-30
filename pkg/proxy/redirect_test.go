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
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/client-go/rest"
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
