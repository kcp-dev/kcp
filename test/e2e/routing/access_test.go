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

// A caller must not be able to tell a workspace it may not use from one that does not exist.
func TestWorkspaceWithoutAccessAnswersLikeAMissingOne(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	_, workspace := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())
	existing := "/clusters/" + workspace.Spec.Cluster + "/api/v1/namespaces"
	const missing = "/clusters/doesnotexist/api/v1/namespaces"

	// The workspace is there: the admin can list its namespaces.
	code, body := get(t, server.BaseConfig(t), existing, nil)
	require.Equal(t, http.StatusOK, code, "body: %s", body)

	// A caller that is nobody in particular: it has no access to any workspace.
	const user = "routing-wire-user"
	targets := map[string]*rest.Config{
		// The front-proxy of a sharded setup, else the shard.
		"server": server.ClientCAUserConfig(t, server.BaseConfig(t), user),
	}
	for _, shard := range server.ShardNames() {
		targets["shard "+shard] = server.ClientCAUserConfig(t, server.ShardSystemMasterBaseConfig(t, shard), user)
	}

	for targetName, cfg := range targets {
		t.Run(targetName, func(t *testing.T) {
			t.Parallel()

			missingCode, missingBody := get(t, cfg, missing, nil)
			require.Equal(t, http.StatusForbidden, missingCode, "body: %s", missingBody)

			existingCode, existingBody := get(t, cfg, existing, nil)
			require.Equal(t, http.StatusForbidden, existingCode, "body: %s", existingBody)
			require.Equal(t, missingBody, existingBody)
		})
	}
}
