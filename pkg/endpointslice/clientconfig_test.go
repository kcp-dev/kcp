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

package endpointslice

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/client-go/rest"
)

const loopbackToken = "loopback-token"

// loopbackConfigs is a shard without a client certificate: it reaches its own
// virtual workspaces over loopback, with the token that is system:masters.
func loopbackConfigs() ClientConfigs {
	return ClientConfigs{
		Own: &rest.Config{
			Host:            "https://127.0.0.1:6443",
			BearerToken:     loopbackToken,
			TLSClientConfig: rest.TLSClientConfig{ServerName: "apiserver-loopback-client", CAData: []byte("loopback-ca")},
		},
		Foreign: &rest.Config{},
		OwnURL:  func() string { return "https://kcp.example.com:6443" },
	}
}

func TestClientConfigsFor(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		configs    ClientConfigs
		sliceGroup string
		url        string
		wantOwn    bool
	}{
		"kcp's slice at this shard's virtual workspace URL": {
			configs: loopbackConfigs(), sliceGroup: "cache.kcp.io",
			url:     "https://kcp.example.com:6443/services/replication/root/widgets",
			wantOwn: true,
		},
		"kcp's slice at the loopback address": {
			configs: loopbackConfigs(), sliceGroup: "apis.kcp.io",
			url:     "https://127.0.0.1:6443/services/apiexport/root/widgets",
			wantOwn: true,
		},
		"a provider's slice": {
			configs: loopbackConfigs(), sliceGroup: "widgets.example.dev",
			url: "https://provider.example.dev/widgets",
		},
		// Whoever writes the slice writes the URL, so pointing it home earns
		// nothing: the kind is not kcp's.
		"a provider's slice pointing at this shard": {
			configs: loopbackConfigs(), sliceGroup: "widgets.example.dev",
			url: "https://kcp.example.com:6443/services/replication/root/widgets",
		},
		// The other half: a slice of kcp's kind whose URL is not this server
		// does not get the token either, whoever wrote it.
		"kcp's slice pointing elsewhere": {
			configs: loopbackConfigs(), sliceGroup: "cache.kcp.io",
			url: "https://provider.example.dev/widgets",
		},
		"kcp's slice pointing at this host in the clear": {
			configs: loopbackConfigs(), sliceGroup: "cache.kcp.io",
			url: "http://kcp.example.com:6443/services/replication/root/widgets",
		},
		"kcp's slice pointing at another port of this host": {
			configs: loopbackConfigs(), sliceGroup: "cache.kcp.io",
			url: "https://kcp.example.com:8443/widgets",
		},
		"the core group": {
			configs: loopbackConfigs(), sliceGroup: "",
			url: "https://kcp.example.com:6443/widgets",
		},
		// With a shard certificate nothing replayable is presented, and the
		// virtual workspace of another shard is as much kcp's as this one's.
		"kcp's slice at another shard, shard certificate": {
			configs: ClientConfigs{
				Own:     &rest.Config{Host: "https://127.0.0.1:6443", TLSClientConfig: rest.TLSClientConfig{CertFile: "shard.crt", KeyFile: "shard.key"}},
				Foreign: &rest.Config{},
				OwnURL:  func() string { return "https://shard-a.example.com" },
			},
			sliceGroup: "cache.kcp.io",
			url:        "https://shard-b.example.com/services/replication/root/widgets",
			wantOwn:    true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := tt.configs.For(tt.sliceGroup, tt.url)

			require.Empty(t, got.Host, "the caller sets the host")
			if tt.wantOwn {
				require.Equal(t, tt.configs.Own.TLSClientConfig, got.TLSClientConfig)
				require.Equal(t, tt.configs.Own.BearerToken, got.BearerToken)
				return
			}
			require.Empty(t, got.BearerToken, "the loopback token must not leave for an endpoint that is not kcp's")
			require.Empty(t, got.BearerTokenFile)
			require.Equal(t, tt.configs.Foreign.TLSClientConfig, got.TLSClientConfig)
		})
	}
}

// What matters in the end is what arrives: a provider's endpoint, dialed with
// the configuration chosen for it, sees no credential of the shard's.
func TestProviderEndpointIsSentNoToken(t *testing.T) {
	t.Parallel()
	var got http.Header
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
	}))
	t.Cleanup(provider.Close)

	cfg := loopbackConfigs().For("widgets.example.dev", provider.URL)
	transport, err := rest.TransportFor(cfg)
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, provider.URL+"/clusters/abc/apis/widgets.example.dev/v1/widgets/w/echo", http.NoBody)
	require.NoError(t, err)
	resp, err := (&http.Client{Transport: transport}).Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	require.Empty(t, got.Get("Authorization"))
}
