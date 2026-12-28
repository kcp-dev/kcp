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
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/sdk/apis/core"
)

// What the shard serves below /services/ must only answer a request that is
// for nothing else: a request for a cluster was routed as one, whatever
// follows the cluster in its path.
func TestWithScopedBypass(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ctx  func(t *testing.T) context.Context
		// wantMux is whether the request may be answered by what is registered on the mux.
		wantMux bool
	}{
		{
			name: "no cluster",
			ctx: func(t *testing.T) context.Context {
				t.Helper()
				return request.WithCluster(t.Context(), request.Cluster{})
			},
			wantMux: true,
		},
		{
			name: "logical cluster",
			ctx: func(t *testing.T) context.Context {
				t.Helper()
				return request.WithCluster(t.Context(), request.Cluster{Name: "abc"})
			},
		},
		{
			name: "cluster wildcard",
			ctx: func(t *testing.T) context.Context {
				t.Helper()
				return request.WithCluster(t.Context(), request.Cluster{Wildcard: true})
			},
		},
		{
			name: "mounted workspace",
			ctx: func(t *testing.T) context.Context {
				t.Helper()
				target, err := url.Parse("https://mount.example.com")
				require.NoError(t, err)
				return WithMountTarget(t.Context(), &MountTarget{
					URL:           target,
					Workspace:     logicalcluster.NewPath("root:mnt"),
					ParentCluster: core.RootCluster,
				})
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var muxCalled, chainCalled bool
			mux := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { muxCalled = true })
			chain := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { chainCalled = true })

			// What is left of /clusters/<cluster>/services/foo.
			req := httptest.NewRequestWithContext(tc.ctx(t), http.MethodGet, "/services/foo", http.NoBody)
			WithScopedBypass(mux, chain).ServeHTTP(httptest.NewRecorder(), req)

			require.Equal(t, tc.wantMux, muxCalled)
			require.Equal(t, !tc.wantMux, chainCalled)
		})
	}
}
