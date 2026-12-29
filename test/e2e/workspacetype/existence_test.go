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

package workspace

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/sdk/apis/core"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"

	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// A user must not be able to tell a WorkspaceType they may not use from one that does not exist,
// nor learn the path of its workspace from the logical cluster name.
func TestWorkspaceDoesNotTellWhetherAWorkspaceTypeExists(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)
	consumerPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())
	providerPath, provider := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())
	providerCluster := logicalcluster.Name(provider.Spec.Cluster)

	adminClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	_, err = adminClient.Cluster(providerPath).TenancyV1alpha1().WorkspaceTypes().Create(t.Context(), &tenancyv1alpha1.WorkspaceType{
		ObjectMeta: metav1.ObjectMeta{Name: "existing"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	// The types a user can define to probe for the ones they extend.
	for _, name := range []string{"existing", "absent"} {
		// Refused until the shard of the consumer knows the workspace of the provider.
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := adminClient.Cluster(consumerPath).TenancyV1alpha1().WorkspaceTypes().Create(t.Context(), &tenancyv1alpha1.WorkspaceType{
				ObjectMeta: metav1.ObjectMeta{Name: "extends-" + name},
				Spec: tenancyv1alpha1.WorkspaceTypeSpec{
					Extend: tenancyv1alpha1.WorkspaceTypeExtension{
						With: []tenancyv1alpha1.WorkspaceTypeReference{{Path: providerCluster.String(), Name: tenancyv1alpha1.WorkspaceTypeName(name)}},
					},
				},
			}, metav1.CreateOptions{})
			if err != nil {
				return false, err.Error()
			}
			return true, ""
		}, wait.ForeverTestTimeout, wait.ForeverTestTimeout/100, "waiting for the type to be created")
	}

	const userName = "workspacetype-prober"
	kubeClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)
	framework.AdmitWorkspaceAccess(t.Context(), t, kubeClient, consumerPath, []string{userName}, nil, true)
	userClient, err := kcpclientset.NewForConfig(server.ClientCAUserConfig(t, cfg, userName))
	require.NoError(t, err)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := userClient.Cluster(consumerPath).TenancyV1alpha1().Workspaces().List(t.Context(), metav1.ListOptions{})
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, wait.ForeverTestTimeout/100, "waiting for the user to have access to the consumer workspace")

	create := func(client kcpclientset.ClusterInterface, typePath logicalcluster.Path, typeName string) error {
		_, err := client.Cluster(consumerPath).TenancyV1alpha1().Workspaces().Create(t.Context(), &tenancyv1alpha1.Workspace{
			ObjectMeta: metav1.ObjectMeta{Name: "probe"},
			Spec: tenancyv1alpha1.WorkspaceSpec{
				Type: &tenancyv1alpha1.WorkspaceTypeReference{Path: typePath.String(), Name: tenancyv1alpha1.WorkspaceTypeName(typeName)},
			},
		}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err
	}

	tests := map[string]struct {
		path   logicalcluster.Path
		prefix string
	}{
		"type in a workspace without access":         {path: providerCluster.Path()},
		"own type extending one in such a workspace": {path: consumerPath, prefix: "extends-"},
	}
	for title, tc := range tests {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			kcptestinghelpers.Eventually(t, func() (bool, string) {
				if err := create(adminClient, tc.path, tc.prefix+"existing"); err != nil {
					return false, err.Error()
				}
				return true, ""
			}, wait.ForeverTestTimeout, wait.ForeverTestTimeout/100, "waiting for the admission to know the type")

			absent, existing := create(userClient, tc.path, tc.prefix+"absent"), create(userClient, tc.path, tc.prefix+"existing")
			require.True(t, apierrors.IsForbidden(absent), "expected forbidden, got: %v", absent)
			require.True(t, apierrors.IsForbidden(existing), "expected forbidden, got: %v", existing)
			require.Equal(t, strings.ReplaceAll(absent.Error(), "absent", "existing"), existing.Error())
			require.NotContains(t, existing.Error(), providerPath.String(), "the path of the workspace must not be disclosed")
		})
	}

	// A type of the user that extends one they may not use would tell about it
	// in the errors for children of a workspace of that type.
	t.Run("defining a type that extends one in such a workspace", func(t *testing.T) {
		t.Parallel()

		define := func(extended string) error {
			_, err := userClient.Cluster(consumerPath).TenancyV1alpha1().WorkspaceTypes().Create(t.Context(), &tenancyv1alpha1.WorkspaceType{
				ObjectMeta: metav1.ObjectMeta{Name: "probe"},
				Spec: tenancyv1alpha1.WorkspaceTypeSpec{
					Extend: tenancyv1alpha1.WorkspaceTypeExtension{
						With: []tenancyv1alpha1.WorkspaceTypeReference{{Path: providerCluster.String(), Name: tenancyv1alpha1.WorkspaceTypeName(extended)}},
					},
				},
			}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
			return err
		}

		absent, existing := define("absent"), define("existing")
		require.True(t, apierrors.IsForbidden(absent), "expected forbidden, got: %v", absent)
		require.True(t, apierrors.IsForbidden(existing), "expected forbidden, got: %v", existing)
		require.Equal(t, strings.ReplaceAll(absent.Error(), "absent", "existing"), existing.Error())
	})
}
