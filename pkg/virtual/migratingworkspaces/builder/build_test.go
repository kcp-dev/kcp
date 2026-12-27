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

package builder

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/user"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/rest"

	"github.com/kcp-dev/kcp/pkg/virtual/migratingworkspaces"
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

// The shard must see the caller of a dump, with its scopes, and nobody the
// client names: the virtual workspace reaches the shard with credentials that
// may impersonate anybody.
func TestMigratingHandler(t *testing.T) {
	t.Parallel()

	alice := &user.DefaultInfo{
		Name:   "alice",
		UID:    "uid-alice",
		Groups: []string{"system:kcp:external-logical-cluster-admin"},
		Extra:  map[string][]string{"authentication.kcp.io/scopes": {"cluster:abc"}},
	}

	tests := []struct {
		name string
		path string
		// user is the caller, nobody if nil.
		user       user.Info
		wantStatus int
		// wantTarget is the URL the request is forwarded to, none if empty.
		wantTarget string
	}{
		{
			name:       "dump",
			path:       migratingworkspaces.HandlerPath,
			user:       alice,
			wantStatus: http.StatusOK,
			wantTarget: "https://shard.example.io/clusters/abc" + migratingworkspaces.HandlerPath + "?limit=5",
		},
		{
			name:       "anything else",
			path:       "/api/v1/secrets",
			user:       alice,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "no caller",
			path:       migratingworkspaces.HandlerPath,
			wantStatus: http.StatusForbidden,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			transport := &recordingTransport{}
			handler, err := newMigratingHandler(&rest.Config{Host: "https://shard.example.io", Transport: transport})
			require.NoError(t, err)

			ctx := genericapirequest.WithCluster(t.Context(), genericapirequest.Cluster{Name: "abc"})
			if tc.user != nil {
				ctx = genericapirequest.WithUser(ctx, tc.user)
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "https://virtual-workspaces.example.io"+tc.path+"?limit=5", http.NoBody)
			// A client that tries to pass for bob.
			req.Header = http.Header{
				"Authorization":     {"Bearer token"},
				"Impersonate-User":  {"bob"},
				"Impersonate-Group": {"system:masters"},
				"X-Remote-User":     {"bob"},
			}

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			require.Equal(t, tc.wantStatus, rec.Code)
			if tc.wantTarget == "" {
				require.Nil(t, transport.got, "the request must not reach the shard")
				return
			}
			require.NotNil(t, transport.got, "the request must reach the shard")
			require.Equal(t, tc.wantTarget, transport.got.URL.String())

			// What every forwarder adds on its own.
			got := transport.got.Header.Clone()
			for _, name := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Kcp-Hops", "User-Agent"} {
				got.Del(name)
			}
			require.Equal(t, http.Header{
				"Impersonate-User":  {"alice"},
				"Impersonate-Uid":   {"uid-alice"},
				"Impersonate-Group": {"system:kcp:external-logical-cluster-admin"},
				"Impersonate-Extra-Authentication.kcp.io%2fscopes": {"cluster:abc"},
			}, got)
		})
	}
}
