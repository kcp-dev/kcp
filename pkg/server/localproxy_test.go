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
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	userinfo "k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/index"
	"github.com/kcp-dev/kcp/pkg/server/proxy/types"
)

// TestWithLocalProxy_UnresolvablePathIsRejected is a regression test for an
// etcd-corruption bug where WithLocalProxy's fallback for an unresolvable
// multi-segment cluster path ("root:internal-cluster") used to stuff the raw
// path string into request.Cluster.Name and forward the request. The storage
// key builder (NoNamespaceKeyRootFunc) then concatenated the path verbatim
// into the etcd key, producing orphaned rows under e.g.
// /registry/<group>/<resource>/customresources/root:internal-cluster/...
// that are invisible to the normal read path but still consume etcd space.
//
// The fix rejects such requests with 404 before they ever reach the
// downstream handler chain.
func TestWithLocalProxy_UnresolvablePathIsRejected(t *testing.T) {
	t.Parallel()
	called := false
	downstream := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		called = true
		// If we ever get here, verify at least that the poisoned cluster.Name
		// did not make it onto the context.
		if cluster := request.ClusterFrom(req.Context()); cluster != nil {
			if got := cluster.Name.String(); got == "root:internal-cluster" {
				t.Errorf("downstream received poisoned cluster.Name=%q (the bug is back)", got)
			}
		}
		w.WriteHeader(http.StatusOK)
	})

	// An empty index: any path lookup returns found=false, which is exactly
	// the race condition (cold informer / wrong shard / deleted workspace)
	// that the original bug exploited.
	emptyIndex := index.New(nil)

	h, err := WithLocalProxy(downstream, "test-shard", "", emptyIndex, nil, nil)
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(),
		http.MethodGet,
		"/clusters/root:internal-cluster/apis/networking.dev/v1/namespaces/proj-x/ipallocations/foo",
		http.NoBody)
	rr := httptest.NewRecorder()

	h.ServeHTTP(rr, req)

	require.Equal(t, http.StatusNotFound, rr.Code,
		"expected 404 for unresolvable workspace path, got %d; body=%s", rr.Code, rr.Body.String())
	require.False(t, called,
		"downstream handler must NOT be invoked for an unresolvable workspace path; the request must be rejected before it can reach storage")
}

// TestWithLocalProxy_BareNameIsForwarded makes sure the happy path is
// unchanged: a single-segment cluster name (a hash) is forwarded through to
// the downstream handler with cluster.Name set to that name.
func TestWithLocalProxy_BareNameIsForwarded(t *testing.T) {
	t.Parallel()
	var gotName string
	downstream := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if cluster := request.ClusterFrom(req.Context()); cluster != nil {
			gotName = cluster.Name.String()
		}
		w.WriteHeader(http.StatusOK)
	})

	h, err := WithLocalProxy(downstream, "test-shard", "", index.New(nil), nil, nil)
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(),
		http.MethodGet,
		"/clusters/25t3xbr5iceb0155/apis/networking.dev/v1/namespaces/proj-x/ipallocations/foo",
		http.NoBody)
	rr := httptest.NewRecorder()

	h.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "bare cluster name must be forwarded, got %d", rr.Code)
	require.Equal(t, "25t3xbr5iceb0155", gotName, "downstream must see the bare cluster name on context")
}

// TestLocalMappingHandler_StripsForgedIdentityHeaders is the regression test for
// the local-proxy identity-header cleaning.
func TestLocalMappingHandler_StripsForgedIdentityHeaders(t *testing.T) {
	t.Parallel()
	const (
		userHeader  = "X-Remote-User"
		groupHeader = "X-Remote-Group"
		extraPrefix = "X-Remote-Extra-"

		warrantHeader = "X-Remote-Extra-Authorization.kcp.io%2fwarrant"
		scopesHeader  = "X-Remote-Extra-Authentication.kcp.io%2fscopes"
	)
	forgedWarrant := `{"user":"attacker","groups":["system:masters"]}`

	tests := []struct {
		name             string
		user             userinfo.Info
		clientHeaders    http.Header
		wantUser         []string
		wantGroups       []string
		forbiddenHeaders []string
	}{
		{
			name: "forged group dropped, real identity stamped",
			user: &userinfo.DefaultInfo{Name: "alice", Groups: []string{"system:authenticated"}},
			clientHeaders: http.Header{
				groupHeader: {"system:masters"},
			},
			wantUser:   []string{"alice"},
			wantGroups: []string{"system:authenticated"},
		},
		{
			name: "forged user overwritten, forged warrant/scopes dropped (no X-Remote-User sent)",
			user: &userinfo.DefaultInfo{Name: "alice", Groups: []string{"system:authenticated"}},
			clientHeaders: http.Header{
				groupHeader:   {"system:masters"},
				warrantHeader: {forgedWarrant},
				scopesHeader:  {"cluster:root"},
			},
			wantUser:         []string{"alice"},
			wantGroups:       []string{"system:authenticated"},
			forbiddenHeaders: []string{warrantHeader, scopesHeader},
		},
		{
			name: "real extras stamped, forged extras dropped",
			user: &userinfo.DefaultInfo{
				Name:   "alice",
				Groups: []string{"system:authenticated"},
				Extra:  map[string][]string{"authentication.kcp.io/cluster-name": {"root:org:ws"}},
			},
			clientHeaders: http.Header{
				warrantHeader: {forgedWarrant},
			},
			wantUser:         []string{"alice"},
			wantGroups:       []string{"system:authenticated"},
			forbiddenHeaders: []string{warrantHeader},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, forwarded := proxyThroughLocalMapping(t, tc.user, tc.clientHeaders)
			require.Equal(t, http.StatusOK, code)

			require.Equal(t, tc.wantUser, forwarded.Values(userHeader), "user header")
			require.Equal(t, tc.wantGroups, forwarded.Values(groupHeader), "group header")
			require.NotContains(t, forwarded.Values(groupHeader), "system:masters", "forged group must not leak to backend")
			for _, h := range tc.forbiddenHeaders {
				require.Empty(t, forwarded.Values(h), "forged header %q must not leak to backend", h)
			}
		})
	}
}

// TestWithLocalProxy_MountStripsForgedIdentityHeaders is testing
// header cleaning for the local-proxy's mounted-workspace branch.
func TestWithLocalProxy_MountStripsForgedIdentityHeaders(t *testing.T) {
	t.Parallel()
	const (
		userHeader    = "X-Remote-User"
		groupHeader   = "X-Remote-Group"
		warrantHeader = "X-Remote-Extra-Authorization.kcp.io%2fwarrant"
	)
	forgedHeaders := http.Header{
		userHeader:      {"admin"},
		groupHeader:     {"system:masters", "system:kcp:external-logical-cluster-admin"},
		warrantHeader:   {`{"user":"attacker","groups":["system:masters"]}`},
		"Authorization": {"Bearer some-token"},
	}

	authenticated := func(u userinfo.Info) authenticator.Request {
		return authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
			return &authenticator.Response{User: u}, true, nil
		})
	}

	tests := []struct {
		name       string
		authn      authenticator.Request
		wantUser   []string
		wantGroups []string
	}{
		{
			name:  "no authenticator",
			authn: nil,
		},
		{
			name: "unauthenticated",
			authn: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
				return nil, false, nil
			}),
		},
		{
			name: "authentication error",
			authn: authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
				return nil, false, errors.New("boom")
			}),
		},
		{
			name:  "anonymous",
			authn: authenticated(&userinfo.DefaultInfo{Name: userinfo.Anonymous, Groups: []string{userinfo.AllUnauthenticated}}),
		},
		{
			name:       "authenticated user replaces forged identity",
			authn:      authenticated(&userinfo.DefaultInfo{Name: "alice", Groups: []string{userinfo.AllAuthenticated}}),
			wantUser:   []string{"alice"},
			wantGroups: []string{userinfo.AllAuthenticated},
		},
		{
			// Like the bearer token authenticator, which deletes the Authorization
			// header on success. Without a trusted mount transport the target relies
			// on those credentials.
			name: "authenticator mutating the request does not strip credentials",
			authn: authenticator.RequestFunc(func(req *http.Request) (*authenticator.Response, bool, error) {
				req.Header.Del("Authorization")
				return &authenticator.Response{User: &userinfo.DefaultInfo{Name: "alice", Groups: []string{userinfo.AllAuthenticated}}}, true, nil
			}),
			wantUser:   []string{"alice"},
			wantGroups: []string{userinfo.AllAuthenticated},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			forwarded := make(chan http.Header, 1)
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				forwarded <- r.Header.Clone()
			}))
			t.Cleanup(backend.Close)

			idx := index.New(nil)
			idx.UpsertLogicalCluster("test-shard", &corev1alpha1.LogicalCluster{
				ObjectMeta: metav1.ObjectMeta{Name: corev1alpha1.LogicalClusterName, Annotations: map[string]string{logicalcluster.AnnotationKey: "root"}},
			})
			idx.UpsertWorkspace("test-shard", &tenancyv1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: "mnt", Annotations: map[string]string{logicalcluster.AnnotationKey: "root"}},
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:   backend.URL,
					Mount: &tenancyv1alpha1.Mount{Reference: tenancyv1alpha1.ObjectReference{Name: "ref"}},
				},
				Status: tenancyv1alpha1.WorkspaceStatus{Phase: corev1alpha1.LogicalClusterPhaseReady},
			})

			downstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Error("request for a mounted workspace must not reach the shard handler chain")
			})
			h, err := WithLocalProxy(downstream, "test-shard", "", idx, nil, tc.authn)
			require.NoError(t, err)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/clusters/root:mnt/api/v1/secrets", http.NoBody)
			for k, vs := range forgedHeaders {
				for _, v := range vs {
					req.Header.Add(k, v)
				}
			}
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			require.Equal(t, http.StatusOK, rr.Code, "body=%s", rr.Body.String())

			got := <-forwarded
			require.Equal(t, tc.wantUser, got.Values(userHeader), "user header")
			require.Equal(t, tc.wantGroups, got.Values(groupHeader), "group header")
			require.Empty(t, got.Values(warrantHeader), "forged warrant must not be forwarded")
			require.Equal(t, "Bearer some-token", got.Get("Authorization"), "credentials must still reach the mount target")
		})
	}
}

// proxyThroughLocalMapping sends a request with the given user and inbound
// client headers through the handler of an additional path mapping to a
// backend, and returns the response code and the headers the backend received
// (nil if the request did not reach it).
func proxyThroughLocalMapping(t *testing.T, user userinfo.Info, clientHeaders http.Header) (int, http.Header) {
	t.Helper()

	received := make(chan http.Header, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Clone()
	}))
	t.Cleanup(backend.Close)
	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)

	handler := newLocalMappingHandler(types.PathMapping{Path: "/services/", Backend: backend.URL}, backendURL, http.DefaultTransport)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://shard/services/foo/clusters/root:org:ws/api/v1/secrets", http.NoBody)
	for k, vs := range clientHeaders {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if user != nil {
		req = req.WithContext(request.WithUser(req.Context(), user))
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	select {
	case h := <-received:
		return rec.Code, h
	default:
		return rec.Code, nil
	}
}

// TestLocalMappingHandler_ConnectionHeaderCannotStripIdentity is the regression
// test for removing stamped identity headers via hop-by-hop processing: a
// client that names the identity headers in its Connection header is rejected,
// and must never make the backend see the user without its extras.
func TestLocalMappingHandler_ConnectionHeaderCannotStripIdentity(t *testing.T) {
	t.Parallel()

	sa := &userinfo.DefaultInfo{
		Name:   "system:serviceaccount:kube-system:generic-garbage-collector",
		Groups: []string{"system:serviceaccounts", "system:authenticated"},
		Extra: map[string][]string{
			"authentication.kcp.io/cluster-name": {"tenant-a"},
			"authentication.kcp.io/scopes":       {"cluster:tenant-a"},
		},
	}

	code, forwarded := proxyThroughLocalMapping(t, sa, http.Header{
		"Connection": {"X-Remote-Extra-authentication.kcp.io%2Fcluster-name, X-Remote-Extra-authentication.kcp.io%2Fscopes"},
	})
	require.Equal(t, http.StatusBadRequest, code)
	require.Nil(t, forwarded, "request must not reach the backend")

	code, forwarded = proxyThroughLocalMapping(t, sa, http.Header{"Connection": {"keep-alive"}})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, []string{"tenant-a"}, forwarded.Values("X-Remote-Extra-Authentication.kcp.io%2fcluster-name"))
	require.Equal(t, []string{"cluster:tenant-a"}, forwarded.Values("X-Remote-Extra-Authentication.kcp.io%2fscopes"))
}

// TestWithLocalProxy_MountConnectionHeaderCannotStripIdentity is the regression
// test for removing stamped identity headers via hop-by-hop processing in the
// mounted-workspace branch: a client that names the identity headers in its
// Connection header is rejected, and any other hop-by-hop header it names does
// not affect the identity the mount target sees.
func TestWithLocalProxy_MountConnectionHeaderCannotStripIdentity(t *testing.T) {
	t.Parallel()

	alice := &userinfo.DefaultInfo{
		Name:   "alice",
		Groups: []string{userinfo.AllAuthenticated},
		Extra:  map[string][]string{"authentication.kcp.io/scopes": {"cluster:tenant-a"}},
	}
	authn := authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
		return &authenticator.Response{User: alice}, true, nil
	})

	forwarded := make(chan http.Header, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded <- r.Header.Clone()
	}))
	t.Cleanup(backend.Close)

	idx := index.New(nil)
	idx.UpsertLogicalCluster("test-shard", &corev1alpha1.LogicalCluster{
		ObjectMeta: metav1.ObjectMeta{Name: corev1alpha1.LogicalClusterName, Annotations: map[string]string{logicalcluster.AnnotationKey: "root"}},
	})
	idx.UpsertWorkspace("test-shard", &tenancyv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "mnt", Annotations: map[string]string{logicalcluster.AnnotationKey: "root"}},
		Spec: tenancyv1alpha1.WorkspaceSpec{
			URL:   backend.URL,
			Mount: &tenancyv1alpha1.Mount{Reference: tenancyv1alpha1.ObjectReference{Name: "ref"}},
		},
		Status: tenancyv1alpha1.WorkspaceStatus{Phase: corev1alpha1.LogicalClusterPhaseReady},
	})

	downstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("request for a mounted workspace must not reach the shard handler chain")
	})
	h, err := WithLocalProxy(downstream, "test-shard", "", idx, nil, authn)
	require.NoError(t, err)

	serve := func(connection string) int {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/clusters/root:mnt/api/v1/secrets", http.NoBody)
		req.Header.Set("Connection", connection)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code
	}

	require.Equal(t, http.StatusBadRequest, serve("X-Remote-Group, X-Remote-Extra-authentication.kcp.io%2Fscopes"))
	select {
	case <-forwarded:
		t.Fatal("request must not reach the mount target")
	default:
	}

	require.Equal(t, http.StatusOK, serve("keep-alive"))
	got := <-forwarded
	require.Equal(t, []string{"alice"}, got.Values("X-Remote-User"))
	require.Equal(t, []string{userinfo.AllAuthenticated}, got.Values("X-Remote-Group"))
	require.Equal(t, []string{"cluster:tenant-a"}, got.Values("X-Remote-Extra-Authentication.kcp.io%2fscopes"))
}
