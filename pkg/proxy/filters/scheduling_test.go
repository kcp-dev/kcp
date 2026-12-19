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
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	corev1alpha1listers "github.com/kcp-dev/sdk/client/listers/core/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/proxy/scheduling"
	"github.com/kcp-dev/kcp/pkg/proxy/scheduling/algorithm"
	kcpproxy "github.com/kcp-dev/kcp/pkg/server/proxy"
)

// fakeCounts holds the complete counts. A shard without an entry is incomplete.
type fakeCounts map[string]int

func (c fakeCounts) LogicalClusterCount(shardName string) (int, bool) {
	count, complete := c[shardName]
	return count, complete
}

// schedulerFor returns a scheduler that can only pick one of the given shards.
func schedulerFor(t *testing.T, shards ...string) *scheduling.Scheduler {
	t.Helper()

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	counts := fakeCounts{}
	for _, name := range shards {
		require.NoError(t, indexer.Add(&corev1alpha1.Shard{ObjectMeta: metav1.ObjectMeta{Name: name}}))
		counts[name] = 0
	}
	return scheduling.NewScheduler(algorithm.NewP2C(), corev1alpha1listers.NewShardClusterLister(indexer), counts)
}

func TestWithShardScheduling(t *testing.T) {
	t.Parallel()

	const (
		workspaces = "/apis/tenancy.kcp.io/v1alpha1/workspaces"
		workspace  = `{"kind":"Workspace","metadata":{"name":"team-a"},"spec":{"type":{"name":"universal"}}}`
		onAlpha    = `{"kind":"Workspace","metadata":{"name":"team-a","annotations":{"core.kcp.io/shard":"alpha"}},"spec":{"type":{"name":"universal"}}}`
	)

	tests := map[string]struct {
		scheduler   *scheduling.Scheduler
		method      string
		path        string
		contentType string
		encoding    string
		body        string
		// noShardURL marks a request that is not for a shard
		noShardURL bool
		// wantBody is the body passed on, it defaults to the body sent
		wantBody string
	}{
		"new Workspace gets the picked shard": {
			scheduler: schedulerFor(t, "alpha"),
			body:      workspace,
			wantBody:  onAlpha,
		},
		"picked shard is added to existing annotations": {
			scheduler: schedulerFor(t, "alpha"),
			body:      `{"metadata":{"name":"team-a","annotations":{"other":"kept"}}}`,
			wantBody:  `{"metadata":{"name":"team-a","annotations":{"other":"kept","core.kcp.io/shard":"alpha"}}}`,
		},
		"numbers are passed on as they are written": {
			scheduler: schedulerFor(t, "alpha"),
			body:      `{"metadata":{"name":"team-a"},"big":12345678901234567890,"exact":1.10}`,
			wantBody:  `{"metadata":{"name":"team-a","annotations":{"core.kcp.io/shard":"alpha"}},"big":12345678901234567890,"exact":1.10}`,
		},
		"media type parameters are accepted": {
			scheduler:   schedulerFor(t, "alpha"),
			contentType: "application/json; charset=utf-8",
			body:        workspace,
			wantBody:    onAlpha,
		},
		"shard chosen by the user is kept": {
			scheduler: schedulerFor(t, "alpha"),
			body:      `{"metadata":{"name":"team-a","annotations":{"core.kcp.io/shard":"beta"}}}`,
		},
		"mounted Workspace gets no shard": {
			scheduler: schedulerFor(t, "alpha"),
			body:      `{"metadata":{"name":"team-a"},"spec":{"mount":{"ref":{"kind":"KubeCluster"}}}}`,
		},
		"Workspace selecting its location gets no shard": {
			scheduler: schedulerFor(t, "alpha"),
			body:      `{"metadata":{"name":"team-a"},"spec":{"location":{"selector":{"matchLabels":{"region":"eu"}}}}}`,
		},
		"Workspace gets no shard if none is available": {
			scheduler: schedulerFor(t),
			body:      workspace,
		},
		"Workspace gets no shard without a scheduler": {
			body: workspace,
		},
		"invalid Workspace is passed on unchanged": {
			scheduler: schedulerFor(t, "alpha"),
			body:      `{"metadata":`,
		},
		"Workspace with invalid metadata is passed on unchanged": {
			scheduler: schedulerFor(t, "alpha"),
			body:      `{"metadata":"team-a"}`,
		},
		"Workspace over the size limit is passed on unchanged": {
			scheduler: schedulerFor(t, "alpha"),
			body:      `{"metadata":{"name":"team-a","annotations":{"big":"` + strings.Repeat("a", maxWorkspaceBytes) + `"}}}`,
		},
		"Workspace that is not JSON is passed on unchanged": {
			scheduler:   schedulerFor(t, "alpha"),
			contentType: "application/yaml",
			body:        "metadata:\n  name: team-a\n",
		},
		"encoded Workspace is passed on unchanged": {
			scheduler: schedulerFor(t, "alpha"),
			encoding:  "gzip",
			body:      workspace,
		},
		"Workspace update gets no shard": {
			scheduler: schedulerFor(t, "alpha"),
			method:    http.MethodPut,
			path:      workspaces + "/team-a",
			body:      workspace,
		},
		"Workspace apply gets no shard": {
			scheduler:   schedulerFor(t, "alpha"),
			method:      http.MethodPatch,
			path:        workspaces + "/team-a",
			contentType: "application/apply-patch+yaml",
			body:        workspace,
		},
		"another resource gets no shard": {
			scheduler: schedulerFor(t, "alpha"),
			path:      "/api/v1/namespaces/default/configmaps",
			body:      `{"metadata":{"name":"team-a"}}`,
		},
		"Workspace that is not created on a shard gets no shard": {
			scheduler:  schedulerFor(t, "alpha"),
			body:       workspace,
			noShardURL: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if tt.method == "" {
				tt.method = http.MethodPost
			}
			if tt.path == "" {
				tt.path = workspaces
			}
			if tt.contentType == "" {
				tt.contentType = "application/json"
			}
			if tt.wantBody == "" {
				tt.wantBody = tt.body
			}

			var got []byte
			var gotErr error
			var gotLength int64
			handler := WithShardScheduling(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
				got, gotErr = io.ReadAll(req.Body)
				gotLength = req.ContentLength
			}), tt.scheduler)

			ctx := t.Context()
			if !tt.noShardURL {
				ctx = kcpproxy.WithShardURL(ctx, &url.URL{Scheme: "https", Host: "shard.example.com", Path: "/clusters/root" + tt.path})
			}
			req := httptest.NewRequestWithContext(ctx, tt.method, tt.path, strings.NewReader(tt.body))
			req.Header.Set("Content-Type", tt.contentType)
			if tt.encoding != "" {
				req.Header.Set("Content-Encoding", tt.encoding)
			}
			handler.ServeHTTP(httptest.NewRecorder(), req)
			require.NoError(t, gotErr)

			if tt.wantBody == tt.body {
				require.Equal(t, tt.body, string(got), "the body must be passed on byte for byte")
			} else {
				require.JSONEq(t, tt.wantBody, string(got))
				// JSONEq compares numbers as floats, which hides lost digits
				for _, number := range []string{"12345678901234567890", "1.10"} {
					require.Equal(t, strings.Contains(tt.body, number), strings.Contains(string(got), number), "number %s", number)
				}
			}
			require.Equal(t, int64(len(got)), gotLength, "the content length must match the body passed on")
		})
	}
}
