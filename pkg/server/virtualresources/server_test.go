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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/user"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/kcp/pkg/proxy/authheaders"
)

// recordingTransport records the request it is given instead of sending it.
type recordingTransport struct {
	got *http.Request
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.got = req
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       http.NoBody,
		Request:    req,
	}, nil
}

// serveVirtualResource sends req through the handler for a virtual resource
// and returns the answer and the request the virtual workspace got, nil if it got none.
func serveVirtualResource(t *testing.T, req *http.Request) (*httptest.ResponseRecorder, *http.Request) {
	t.Helper()

	transport := &recordingTransport{}
	cfg := &rest.Config{Host: "https://vw.example.com", Transport: transport}
	handler, err := newVirtualResourceHandler(klog.Background(), cfg, "https://vw.example.com/services/ephemeral/cluster/export", "cluster")
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec, transport.got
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

	rec, got := serveVirtualResource(t, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, got, "the request must reach the virtual workspace")
	header := got.Header

	require.Equal(t, "https://vw.example.com/services/ephemeral/cluster/export/clusters/cluster/apis/s3.dev/v1alpha1/bucketinfos", got.URL.String())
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

	rec, got := serveVirtualResource(t, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, got, "the request must reach the virtual workspace")
	header := got.Header

	require.Equal(t, "alice", header.Get(authheaders.DefaultUserHeader))
	require.Empty(t, header.Values(authheaders.DefaultGroupHeader),
		"a group the client asked for must not survive")
	require.Empty(t, header.Values(authheaders.DefaultExtraHeaderPrefix+"smuggled"))
}

// An unauthenticated request should not reach here. If one does it must not
// be forwarded: the virtual workspace would take the shard for the caller.
func TestRejectsRequestWithoutCaller(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://shard.example.com/apis/s3.dev/v1alpha1/bucketinfos", http.NoBody)
	req.Header.Set(authheaders.DefaultUserHeader, "nobody")

	rec, got := serveVirtualResource(t, req)

	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Nil(t, got, "the request must not reach the virtual workspace")
}

// The caller's credential authenticated them to this shard. It is not passed
// on: the endpoint may be a provider's, and a token is good to whoever holds it.
func TestDoesNotForwardTheCallersCredential(t *testing.T) {
	t.Parallel()

	ctx := genericapirequest.WithUser(t.Context(), &user.DefaultInfo{Name: "alice"})
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/clusters/cluster/apis/example.dev/v1/widgets", http.NoBody)
	req.Header.Set("Authorization", "Bearer the-callers-token")

	rec, got := serveVirtualResource(t, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, got, "the request must reach the virtual workspace")
	require.Empty(t, got.Header.Get("Authorization"))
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

			transport := &recordingTransport{}
			handler, err := newVirtualResourceHandler(klog.Background(), &rest.Config{Transport: transport}, cas.endpointURL, "consumer")
			if cas.expectedURL == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			ctx := genericapirequest.WithUser(t.Context(), &user.DefaultInfo{Name: "alice"})
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "https://shard.example.com/apis/s3.dev/v1alpha1/bucketinfos?watch=true", http.NoBody)
			handler.ServeHTTP(httptest.NewRecorder(), req)

			require.NotNil(t, transport.got, "the request must reach the endpoint")
			require.Equal(t, cas.expectedURL, transport.got.URL.String())
			require.True(t, strings.HasPrefix(transport.got.URL.Path, "/"), "the request target must be an absolute path, got %q", transport.got.URL.Path)
		})
	}
}
