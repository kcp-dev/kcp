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

package routing

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/endpoints/request"
)

func TestClusterSegment_WithIndex(t *testing.T) {
	t.Parallel()

	index := testIndex(t)
	org := index["root:org"]

	cases := map[string]struct {
		url      string
		expected routed
	}{
		"logical cluster name": {
			url: "/clusters/abc/apis/v1",
			expected: routed{
				called:  true,
				path:    "/clusters/abc/apis/v1",
				cluster: &request.Cluster{Name: "abc"},
				shard:   org.Shard,
				wsType:  org.Type,
			},
		},
		"workspace path becomes the logical cluster": {
			url: "/clusters/root:org/apis/v1",
			expected: routed{
				called:  true,
				path:    "/clusters/root:org/apis/v1",
				cluster: &request.Cluster{Name: "abc"},
				shard:   org.Shard,
				wsType:  org.Type,
			},
		},
		"nothing below the cluster": {
			url: "/clusters/root:org",
			expected: routed{
				called:  true,
				path:    "/clusters/root:org",
				cluster: &request.Cluster{Name: "abc"},
				shard:   org.Shard,
				wsType:  org.Type,
			},
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			rec, got := serve(t, MuxOptions{}, ClusterOptions{Index: index}, cas.url)
			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, cas.expected, got)
		})
	}
}

func TestClusterSegment_WithoutIndex(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		url     string
		code    int
		cluster *request.Cluster
	}{
		"logical cluster name": {
			url:     "/clusters/abc/apis/v1",
			code:    http.StatusOK,
			cluster: &request.Cluster{Name: "abc"},
		},
		"system cluster name": {
			url:     "/clusters/system:admin/apis/v1",
			code:    http.StatusOK,
			cluster: &request.Cluster{Name: "system:admin"},
		},
		"workspace path cannot be resolved": {
			url:  "/clusters/root:org/apis/v1",
			code: http.StatusForbidden,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			rec, got := serve(t, MuxOptions{}, ClusterOptions{}, cas.url)
			assert.Equal(t, cas.code, rec.Code)
			assert.Equal(t, cas.cluster, got.cluster)
		})
	}
}

func TestClusterSegment_AllowWildcard(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		opts    ClusterOptions
		code    int
		cluster *request.Cluster
	}{
		"rejected by default": {
			opts: ClusterOptions{},
			code: http.StatusForbidden,
		},
		"rejected by default with an index": {
			opts: ClusterOptions{Index: testIndex(t)},
			code: http.StatusForbidden,
		},
		"allowed": {
			opts:    ClusterOptions{AllowWildcard: true},
			code:    http.StatusOK,
			cluster: &request.Cluster{Wildcard: true},
		},
		"allowed with an index, which is not asked": {
			opts: ClusterOptions{
				Index:         testIndex(t),
				AllowWildcard: true,
			},
			code:    http.StatusOK,
			cluster: &request.Cluster{Wildcard: true},
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			rec, got := serve(t, MuxOptions{}, cas.opts, "/clusters/*/apis/v1")
			assert.Equal(t, cas.code, rec.Code)
			assert.Equal(t, cas.cluster, got.cluster)
		})
	}
}

func TestClusterSegment_AllowMounts(t *testing.T) {
	t.Parallel()

	index := testIndex(t)

	cases := map[string]struct {
		allow    bool
		code     int
		expected routed
	}{
		"rejected by default": {
			allow: false,
			code:  http.StatusForbidden,
		},
		"allowed: the handler gets a mount and no cluster": {
			allow: true,
			code:  http.StatusOK,
			expected: routed{
				called: true,
				path:   "/clusters/root:org:mounted/apis/v1",
				shard:  "one",
				mount:  index["root:org:mounted"].Mount,
			},
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			opts := ClusterOptions{
				Index:       index,
				AllowMounts: cas.allow,
			}
			rec, got := serve(t, MuxOptions{}, opts, "/clusters/root:org:mounted/apis/v1")
			assert.Equal(t, cas.code, rec.Code)
			assert.Equal(t, cas.expected, got)
		})
	}
}

func TestClusterNameSegment(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		// index is what the segment looks the name up in, nothing if nil.
		index   Index
		value   string
		wantErr bool
	}{
		"logical cluster name": {
			value: "abc",
		},
		"system cluster name": {
			value: "system:admin",
		},
		"cluster wildcard": {
			value:   "*",
			wantErr: true,
		},
		"workspace path": {
			value:   "root:org",
			wantErr: true,
		},
		"invalid characters": {
			value:   "Bad!",
			wantErr: true,
		},
		"parent": {
			value:   "..",
			wantErr: true,
		},
		"empty": {
			value:   "",
			wantErr: true,
		},
		"name the index knows": {
			index: testIndex(t),
			value: "abc",
		},
		"name the index does not know": {
			index:   testIndex(t),
			value:   "def",
			wantErr: true,
		},
		"workspace path the index knows": {
			index:   testIndex(t),
			value:   "root:org",
			wantErr: true,
		},
		"cluster wildcard with an index": {
			index:   testIndex(t),
			value:   "*",
			wantErr: true,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			ctx, err := ClusterNameSegment(cas.index)(t.Context(), cas.value)
			if cas.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, t.Context(), ctx, "the context must be left alone")
		})
	}
}
