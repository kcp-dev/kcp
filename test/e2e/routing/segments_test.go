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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/kcp-dev/sdk/apis/core"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestingserver "github.com/kcp-dev/sdk/testing/server"

	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// Every server that routes by cluster must answer a cluster segment it
// does not take the same way, regardless of why it does not accept the
// cluster segment.
func TestClusterSegmentsOnTheWire(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	_, workspace := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())
	_, otherWorkspace := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())
	name, other := workspace.Spec.Cluster, otherWorkspace.Spec.Cluster

	// A caller that is nobody in particular: it has no access to any workspace.
	const user = "routing-wire-user"

	type target struct {
		cfg *rest.Config
		// prefix is the path in front of the cluster segment.
		prefix string
		// reference is a request the server rejects for a cluster that does not exist.
		reference string
	}
	targets := map[string]target{
		// The front-proxy of a sharded setup, else the shard.
		"server": {
			cfg:       server.ClientCAUserConfig(t, server.BaseConfig(t), user),
			prefix:    "/clusters",
			reference: "/clusters/doesnotexist/api/v1/namespaces",
		},
		"virtual workspaces": {
			cfg:       framework.ShardVirtualWorkspaceConfig(t, server.RootShardSystemMasterBaseConfig(t)),
			prefix:    "/services/initializingworkspaces/someinitializer/clusters",
			reference: "/services/doesnotexist",
		},
	}
	targets["cache server"] = target{
		cfg:       cacheServerConfig(t, server),
		prefix:    "/services/cache/shards/someshard/clusters",
		reference: "/services/cache/doesnotexist",
	}
	for _, shard := range server.ShardNames() {
		targets["shard "+shard] = target{
			cfg:       server.ClientCAUserConfig(t, server.ShardSystemMasterBaseConfig(t, shard), user),
			prefix:    "/clusters",
			reference: "/clusters/doesnotexist/api/v1/namespaces",
		}
	}

	paths := map[string]string{
		"escaped slash in the segment":      "/root%2Forg/api/v1/namespaces",
		"parent of a cluster":               "/" + name + ":../api/v1/namespaces",
		"self of a cluster":                 "/" + name + ":./api/v1/namespaces",
		"empty element before the cluster":  "//" + name + "/api/v1/namespaces",
		"parent element to another cluster": "/" + name + "/../" + other + "/api/v1/namespaces",
		"escaped parent element":            "/" + name + "/%2e%2e/" + other + "/api/v1/namespaces",
		"malformed segment":                 "/Bad!/api/v1/namespaces",
		"no segment":                        "",
		"no segment, trailing slash":        "/",
	}

	for targetName, target := range targets {
		t.Run(targetName, func(t *testing.T) {
			t.Parallel()

			referenceCode, referenceBody := get(t, target.cfg, target.reference, nil)
			require.Equal(t, http.StatusForbidden, referenceCode, "body: %s", referenceBody)

			for title, path := range paths {
				t.Run(title, func(t *testing.T) {
					t.Parallel()

					code, body := get(t, target.cfg, target.prefix+path, nil)
					require.Equal(t, http.StatusForbidden, code, "body: %s", body)
					require.Equal(t, referenceBody, body, "every rejection must give the same answer")
				})
			}
		})
	}
}

// A second /clusters/ in the path is part of the request for the first
// cluster, not a way into another one.
func TestSecondClusterPrefixIsNotRoutedOn(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	_, workspace := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())
	_, otherWorkspace := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())

	// The admin may list namespaces in both workspaces.
	cfg := server.BaseConfig(t)
	code, _ := get(t, cfg, "/clusters/"+otherWorkspace.Spec.Cluster+"/api/v1/namespaces", nil)
	require.Equal(t, http.StatusOK, code)

	code, body := get(t, cfg, "/clusters/"+workspace.Spec.Cluster+"/clusters/"+otherWorkspace.Spec.Cluster+"/api/v1/namespaces", nil)
	require.NotEqual(t, http.StatusOK, code, "the namespaces of the other workspace must not be served, body: %s", body)
}

// cacheServerConfig returns the config of the cache server: a server of its
// own next to a sharded setup, else the shard, which serves it in-process.
func cacheServerConfig(t *testing.T, server kcptestingserver.RunningServer) *rest.Config {
	t.Helper()

	// The sharded test server writes it next to the directory of the admin kubeconfig.
	kubeconfig := filepath.Join(filepath.Dir(filepath.Dir(server.KubeconfigPath())), ".kcp-cache", "cache.kubeconfig")
	if _, err := os.Stat(kubeconfig); err != nil {
		return server.RootShardSystemMasterBaseConfig(t)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	require.NoError(t, err)
	return cfg
}
