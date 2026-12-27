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
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/client-go/rest"

	"github.com/kcp-dev/sdk/apis/core"
	kcptesting "github.com/kcp-dev/sdk/testing"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/hops"

	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// The count of the forwarders a request went through is a header, and a client can set it.
// What a server answers when the count is too high must not tell a workspace that exists from one that does not.
func TestHopCountDoesNotTellWhetherAWorkspaceExists(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	_, workspace := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())
	existing := "/clusters/" + workspace.Spec.Cluster + "/api/v1/namespaces"
	const missing = "/clusters/doesnotexist/api/v1/namespaces"

	// A caller that is nobody in particular: it has no access to any workspace.
	const user = "routing-wire-user"
	targets := map[string]*rest.Config{
		// The front-proxy of a sharded setup, else the shard.
		"server": server.ClientCAUserConfig(t, server.BaseConfig(t), user),
	}
	for _, shard := range server.ShardNames() {
		targets["shard "+shard] = server.ClientCAUserConfig(t, server.ShardSystemMasterBaseConfig(t, shard), user)
	}

	counts := map[string]string{
		"at the limit":        strconv.Itoa(hops.Max),
		"one below the limit": strconv.Itoa(hops.Max - 1),
		"far above the limit": "100",
		"not a number":        "lots",
		"empty":               "",
	}

	for targetName, cfg := range targets {
		for title, count := range counts {
			t.Run(targetName+"/"+title, func(t *testing.T) {
				t.Parallel()

				header := http.Header{hops.Header: {count}}
				missingCode, missingBody := get(t, cfg, missing, header)
				existingCode, existingBody := get(t, cfg, existing, header)

				require.Equal(t, missingCode, existingCode)
				require.Equal(t, missingBody, existingBody)
			})
		}
	}
}
