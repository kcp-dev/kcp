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

package filters

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
)

// A logical cluster name the index does not know must only be served to kcp itself:
// to everyone else it is a cluster that does not exist.
func TestWithRejectUnknownCluster(t *testing.T) {
	t.Parallel()

	alice := &user.DefaultInfo{Name: "alice", Groups: []string{"system:authenticated"}}

	// The contexts the routing of the shard leaves a request with.
	unscoped := func(t *testing.T) context.Context {
		t.Helper()
		return request.WithCluster(t.Context(), request.Cluster{})
	}
	wildcard := func(t *testing.T) context.Context {
		t.Helper()
		return request.WithCluster(t.Context(), request.Cluster{Wildcard: true})
	}
	known := func(t *testing.T) context.Context {
		t.Helper()
		return withResolved(t, "abc")
	}
	// A cluster without a shard from the routing.
	unknown := func(t *testing.T) context.Context {
		t.Helper()
		return request.WithCluster(t.Context(), request.Cluster{Name: "abc"})
	}

	tests := []struct {
		name string
		ctx  func(t *testing.T) context.Context
		path string
		// user is the caller, nobody if nil.
		user       user.Info
		wantStatus int
	}{
		{
			name:       "no cluster",
			ctx:        unscoped,
			path:       "/healthz",
			user:       alice,
			wantStatus: http.StatusOK,
		},
		{
			name:       "cluster wildcard",
			ctx:        wildcard,
			path:       "/apis/v1",
			user:       alice,
			wantStatus: http.StatusOK,
		},
		{
			name:       "mounted workspace",
			ctx:        withMount,
			path:       "/apis/v1",
			user:       alice,
			wantStatus: http.StatusOK,
		},
		{
			name:       "cluster the index knows",
			ctx:        known,
			path:       "/apis/v1",
			user:       alice,
			wantStatus: http.StatusOK,
		},
		{
			name:       "cluster the index does not know",
			ctx:        unknown,
			path:       "/apis/v1",
			user:       alice,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "cluster the index does not know, no caller",
			ctx:        unknown,
			path:       "/apis/v1",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "cluster the index does not know, virtual workspace server",
			ctx:        unknown,
			path:       "/apis/v1",
			user:       &user.DefaultInfo{Name: "kcp-admin", Groups: []string{"system:kcp:admin"}},
			wantStatus: http.StatusOK,
		},
		{
			name:       "cluster the index does not know, loopback client",
			ctx:        unknown,
			path:       "/apis/v1",
			user:       &user.DefaultInfo{Name: "system:apiserver", Groups: []string{"system:masters"}},
			wantStatus: http.StatusOK,
		},
		{
			name:       "cluster the index does not know, workspace scheduler",
			ctx:        unknown,
			path:       "/apis/v1",
			user:       &user.DefaultInfo{Name: "scheduler", Groups: []string{"system:kcp:logical-cluster-admin"}},
			wantStatus: http.StatusOK,
		},
		{
			name:       "cluster the index does not know, workspace controller of another shard",
			ctx:        unknown,
			path:       "/apis/v1",
			user:       &user.DefaultInfo{Name: "controller", Groups: []string{"system:kcp:external-logical-cluster-admin"}},
			wantStatus: http.StatusOK,
		},
		{
			// WithShardLevelPaths scopes it to the root cluster without asking the index.
			name:       "shard-level path",
			ctx:        unknown,
			path:       "/metrics",
			user:       alice,
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := tc.ctx(t)
			if tc.user != nil {
				ctx = request.WithUser(ctx, tc.user)
			}
			called := false
			handler := WithRejectUnknownCluster(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				called = true
			}))

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, tc.path, http.NoBody))

			require.Equal(t, tc.wantStatus, rec.Code)
			require.Equal(t, tc.wantStatus == http.StatusOK, called, "only a request that is not rejected may be served")
		})
	}
}
