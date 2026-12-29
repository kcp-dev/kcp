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

package virtualresources

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/user"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/kcp/pkg/proxy/authheaders"
)

// forward runs a request through the proxy's rewrite and returns the headers
// the virtual workspace would see.
func forward(t *testing.T, req *http.Request) http.Header {
	t.Helper()

	handler, err := newVirtualResourceHandler(klog.Background(), &rest.Config{Host: "https://vw.example.com"},
		"https://vw.example.com/services/ephemeral/cluster/export", "cluster", 0)
	require.NoError(t, err)

	proxy, ok := handler.(*httputil.ReverseProxy)
	require.True(t, ok, "the handler is expected to be a reverse proxy")

	// The outbound request starts as a copy of the inbound one, as it does in
	// ReverseProxy.ServeHTTP, so anything the client sent is there to be stripped.
	outbound := req.Clone(req.Context())
	proxy.Rewrite(&httputil.ProxyRequest{In: req, Out: outbound})

	return outbound.Header
}

// The virtual workspace authorizes whoever these headers name, and asking a
// provider's webhook "who is this for" is the point of the feature. Without
// them the connection's own identity -- this shard -- is what arrives.
func TestForwardsTheCallersIdentity(t *testing.T) {
	t.Parallel()

	ctx := genericapirequest.WithUser(t.Context(), &user.DefaultInfo{
		Name:   "alice",
		Groups: []string{"team-a", "system:authenticated"},
		Extra:  map[string][]string{"authentication.kcp.io/scopes": {"cluster:root"}},
	})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "https://shard.example.com/apis/s3.dev/v1alpha1/bucketinfos", http.NoBody)

	header := forward(t, req)

	require.Equal(t, "alice", header.Get(authheaders.DefaultUserHeader))
	require.Equal(t, []string{"team-a", "system:authenticated"}, header.Values(authheaders.DefaultGroupHeader))
	require.Equal(t, []string{"cluster:root"},
		header.Values(authheaders.DefaultExtraHeaderPrefix+"authentication.kcp.io%2Fscopes"),
		"extras carry warrants and scopes, which the far end needs to authorize as this user")
}

// A client that sets the headers itself must not be believed: the far end
// trusts them because of the connection they arrive on, so anything a client
// sent has to be replaced, not merged.
func TestStripsClientSuppliedIdentity(t *testing.T) {
	t.Parallel()

	ctx := genericapirequest.WithUser(t.Context(), &user.DefaultInfo{Name: "alice"})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "https://shard.example.com/apis/s3.dev/v1alpha1/bucketinfos", http.NoBody)
	req.Header.Set(authheaders.DefaultUserHeader, "system:masters-please")
	req.Header.Add(authheaders.DefaultGroupHeader, "system:masters")
	req.Header.Set(authheaders.DefaultExtraHeaderPrefix+"smuggled", "yes")

	header := forward(t, req)

	require.Equal(t, "alice", header.Get(authheaders.DefaultUserHeader))
	require.Empty(t, header.Values(authheaders.DefaultGroupHeader),
		"a group the client asked for must not survive")
	require.Empty(t, header.Values(authheaders.DefaultExtraHeaderPrefix+"smuggled"))
}

// An unauthenticated request should not reach here, but if one does the headers
// must be cleared rather than passed through.
func TestStripsIdentityWhenThereIsNone(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://shard.example.com/apis/s3.dev/v1alpha1/bucketinfos", http.NoBody)
	req.Header.Set(authheaders.DefaultUserHeader, "nobody")

	header := forward(t, req)

	require.Empty(t, header.Values(authheaders.DefaultUserHeader))
}

// The caller's credential authenticated them to this shard. It is not passed
// on: the endpoint may be a provider's, and a token is good to whoever holds it.
func TestDoesNotForwardTheCallersCredential(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/clusters/cluster/apis/example.dev/v1/widgets", http.NoBody)
	req.Header.Set("Authorization", "Bearer the-callers-token")

	header := forward(t, req)

	require.Empty(t, header.Get("Authorization"))
}

// The endpoint is chosen by the owner of an APIExport. Whatever it is, the
// cluster the request is for has to end up in the path the endpoint is asked
// for: an endpoint ending in "?" used to turn it into a query.
func Test_newVirtualResourceHandler(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		endpointURL string
		// expectedURL is what the endpoint is asked for, nothing if the endpoint is refused.
		expectedURL string
	}{
		"https": {
			endpointURL: "https://backend.example.com/capture",
			expectedURL: "https://backend.example.com/capture/clusters/consumer/apis/s3.dev/v1alpha1/bucketinfos?watch=true",
		},
		"no path": {
			endpointURL: "https://backend.example.com",
			expectedURL: "https://backend.example.com/clusters/consumer/apis/s3.dev/v1alpha1/bucketinfos?watch=true",
		},
		"trailing slash": {
			endpointURL: "https://backend.example.com/capture/",
			expectedURL: "https://backend.example.com/capture/clusters/consumer/apis/s3.dev/v1alpha1/bucketinfos?watch=true",
		},
		"empty fragment": {
			endpointURL: "https://backend.example.com/capture#",
			expectedURL: "https://backend.example.com/capture/clusters/consumer/apis/s3.dev/v1alpha1/bucketinfos?watch=true",
		},
		"encoded query delimiter": {
			endpointURL: "https://backend.example.com/capture%3F",
			expectedURL: "https://backend.example.com/capture%3F/clusters/consumer/apis/s3.dev/v1alpha1/bucketinfos?watch=true",
		},
		"encoded fragment delimiter": {
			endpointURL: "https://backend.example.com/capture%23",
			expectedURL: "https://backend.example.com/capture%23/clusters/consumer/apis/s3.dev/v1alpha1/bucketinfos?watch=true",
		},
		"empty query":  {endpointURL: "https://backend.example.com/capture?"},
		"query":        {endpointURL: "https://backend.example.com/capture?x=1"},
		"fragment":     {endpointURL: "https://backend.example.com/capture#x"},
		"http":         {endpointURL: "http://backend.example.com/capture"},
		"user info":    {endpointURL: "https://shard.example.com@backend.example.com/capture"},
		"no host":      {endpointURL: "https:///capture"},
		"not absolute": {endpointURL: "https:backend.example.com/capture"},
		"empty":        {endpointURL: ""},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			handler, err := newVirtualResourceHandler(klog.Background(), &rest.Config{}, cas.endpointURL, "consumer", 0)
			if cas.expectedURL == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			proxy, ok := handler.(*httputil.ReverseProxy)
			require.True(t, ok, "the handler is expected to be a reverse proxy")

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://shard.example.com/apis/s3.dev/v1alpha1/bucketinfos?watch=true", http.NoBody)
			outbound := req.Clone(req.Context())
			proxy.Rewrite(&httputil.ProxyRequest{In: req, Out: outbound})

			require.Equal(t, cas.expectedURL, outbound.URL.String())
			require.True(t, strings.HasPrefix(outbound.URL.Path, "/"), "the request target must be an absolute path, got %q", outbound.URL.Path)
		})
	}
}
