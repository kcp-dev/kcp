/*
Copyright 2025 The kcp Authors.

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

	"github.com/stretchr/testify/require"

	"k8s.io/client-go/rest"

	"github.com/kcp-dev/sdk/apis/core"
	kcptesting "github.com/kcp-dev/sdk/testing"

	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// A request for a cluster must never be answered by a virtual workspace or the cache server.
// The front-proxy routed it as a request for that cluster, and whatever sits behind would take it for something else.
func TestServicesBelowAClusterAreNotServed(t *testing.T) {
	t.Parallel()
	framework.Suite(t, "control-plane")

	server := kcptesting.SharedKcpServer(t)
	_, workspace := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())
	name := workspace.Spec.Cluster

	// The admin may read the APIExport virtual workspace, so nothing but the routing is in the way.
	// Ask the shard, the front-proxy of the sharded test setup has no mapping for /services/.
	const workspaces = "/services/apiexport/root/tenancy.kcp.io/clusters/*/apis/tenancy.kcp.io/v1alpha1/workspaces"
	code, body := get(t, server.RootShardSystemMasterBaseConfig(t), workspaces, nil)
	require.Equal(t, http.StatusOK, code, "body: %s", body)
	require.Contains(t, body, "WorkspaceList")

	targets := map[string]*rest.Config{
		// The front-proxy of a sharded setup, else the shard.
		"server": server.BaseConfig(t),
	}
	for _, shard := range server.ShardNames() {
		targets["shard "+shard] = server.ShardSystemMasterBaseConfig(t, shard)
	}

	paths := map[string]string{
		"virtual workspace below a cluster":                "/clusters/" + name + workspaces,
		"virtual workspace below a cluster and an element": "/clusters/" + name + "/something" + workspaces,
		"virtual workspace below a cluster named twice":    "/clusters/" + name + "/clusters/" + name + workspaces,
		"virtual workspace below the cluster wildcard":     "/clusters/*" + workspaces,
		"cache server below a cluster":                     "/clusters/" + name + "/services/cache/shards/root/clusters/root/apis/core.kcp.io/v1alpha1/shards",
		"virtual workspace below a virtual workspace":      "/services/apiexport/clusters/" + name + workspaces,
	}

	for targetName, cfg := range targets {
		for title, path := range paths {
			t.Run(targetName+"/"+title, func(t *testing.T) {
				t.Parallel()

				code, body := get(t, cfg, path, nil)
				require.NotEqual(t, http.StatusOK, code, "body: %s", body)
				require.NotContains(t, body, "WorkspaceList", "the APIExport virtual workspace must not answer")
				require.NotContains(t, body, "ShardList", "the cache server must not answer")
			})
		}
	}
}
