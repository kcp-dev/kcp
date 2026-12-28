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

package terminatingworkspaces

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	authenticationv1 "k8s.io/api/authentication/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/rest"
	rbacregistryvalidation "k8s.io/kubernetes/pkg/registry/rbac/validation"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/sdk/apis/core"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	"github.com/kcp-dev/sdk/apis/tenancy/termination"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestingserver "github.com/kcp-dev/sdk/testing/server"

	"github.com/kcp-dev/kcp/pkg/authorization/bootstrap"
	"github.com/kcp-dev/kcp/pkg/virtual/terminatingworkspaces"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestTerminatingWorkspacesOwnerWarrantNotForwarded verifies that the
// terminating virtual workspace forwards no warrant when it impersonates the
// owner of a workspace. Owners recorded before warrants got disabled may
// carry one, e.g. the warrant the apiexport virtual workspace used to attach.
// A shard without the Warrants feature gate denies every request carrying a
// warrant, so the terminator below only gets through without.
func TestTerminatingWorkspacesOwnerWarrantNotForwarded(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.SerialSuite)

	ctx := t.Context()

	server := kcptesting.PrivateKcpServer(t,
		kcptesting.WithDefaultTokenAuthFile(t),
		kcptestingserver.WithCustomArguments("--feature-gates=Warrants=false"),
	)
	cfg := server.BaseConfig(t)

	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)
	mastersKcpClusterClient, err := kcpclientset.NewForConfig(server.RootShardSystemMasterBaseConfig(t))
	require.NoError(t, err)

	wsPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())

	const username = "user-1"
	framework.AdmitWorkspaceAccess(ctx, t, kubeClusterClient, wsPath, []string{username}, nil, false)

	t.Log("Create a WorkspaceType without terminatorPermissions, so its terminator impersonates the owner")
	wst := &tenancyv1alpha1.WorkspaceType{
		ObjectMeta: metav1.ObjectMeta{Name: "ownerwarrant"},
		Spec:       tenancyv1alpha1.WorkspaceTypeSpec{Terminator: true},
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := kcpClusterClient.TenancyV1alpha1().Cluster(wsPath).WorkspaceTypes().Create(ctx, wst, metav1.CreateOptions{})
		require.NoError(c, err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		wst, err = kcpClusterClient.TenancyV1alpha1().Cluster(wsPath).WorkspaceTypes().Get(ctx, wst.Name, metav1.GetOptions{})
		require.NoError(c, err)
		require.NotEmpty(c, wst.Status.VirtualWorkspaces)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	terminator := termination.TerminatorForType(wst)

	t.Log("Grant user-1 the terminate verb on the workspacetype")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := kubeClusterClient.Cluster(wsPath).RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "ownerwarrant-terminator"},
			Rules: []rbacv1.PolicyRule{{
				Verbs:         []string{"terminate"},
				Resources:     []string{"workspacetypes"},
				ResourceNames: []string{wst.Name},
				APIGroups:     []string{"tenancy.kcp.io"},
			}},
		}, metav1.CreateOptions{})
		require.NoError(c, err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := kubeClusterClient.Cluster(wsPath).RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "ownerwarrant-terminator"},
			RoleRef: rbacv1.RoleRef{
				Kind:     "ClusterRole",
				APIGroup: rbacv1.GroupName,
				Name:     "ownerwarrant-terminator",
			},
			Subjects: []rbacv1.Subject{{
				APIGroup: rbacv1.GroupName,
				Kind:     "User",
				Name:     username,
			}},
		}, metav1.CreateOptions{})
		require.NoError(c, err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	// The shard lowercases the key of an impersonated extra, so a warrant
	// recorded under any spelling of the key reaches it as a warrant.
	for _, key := range []string{rbacregistryvalidation.WarrantExtraKey, "Authorization.KCP.IO/Warrant"} {
		// system:masters is not recorded as owner and may set the annotation,
		// which is how an owner recorded by an older kcp looks to this one.
		t.Logf("Create a workspace whose recorded owner carries a warrant under the key %q", key)
		owner, err := json.Marshal(authenticationv1.UserInfo{
			Username: "legacy-owner",
			Groups:   []string{bootstrap.SystemKcpAdminGroup, user.AllAuthenticated},
			Extra: map[string]authenticationv1.ExtraValue{
				key: {`{"user":"system:serviceaccount:default:rest","groups":["system:kcp:admin"]}`},
			},
		})
		require.NoError(t, err)
		wsTemplate := &tenancyv1alpha1.Workspace{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "e2e-workspace-",
				Annotations:  map[string]string{tenancyv1alpha1.ExperimentalWorkspaceOwnerAnnotationKey: string(owner)},
			},
			Spec: tenancyv1alpha1.WorkspaceSpec{
				Type: &tenancyv1alpha1.WorkspaceTypeReference{
					Name: tenancyv1alpha1.WorkspaceTypeName(wst.Name),
					Path: logicalcluster.From(wst).String(),
				},
			},
		}
		var ws *tenancyv1alpha1.Workspace
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			created, err := mastersKcpClusterClient.TenancyV1alpha1().Cluster(wsPath).Workspaces().Create(ctx, wsTemplate, metav1.CreateOptions{})
			require.NoError(c, err)
			ws = created
		}, wait.ForeverTestTimeout, 100*time.Millisecond)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			ws, err = kcpClusterClient.TenancyV1alpha1().Cluster(wsPath).Workspaces().Get(ctx, ws.Name, metav1.GetOptions{})
			require.NoError(c, err)
			require.Equal(c, corev1alpha1.LogicalClusterPhaseReady, ws.Status.Phase)
			require.Contains(c, ws.Status.Terminators, terminator)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)
		wsClusterName := logicalcluster.Name(ws.Spec.Cluster)

		t.Log("The LogicalCluster records the owner with its warrant")
		logicalCluster, err := mastersKcpClusterClient.Cluster(wsClusterName.Path()).CoreV1alpha1().LogicalClusters().Get(ctx, corev1alpha1.LogicalClusterName, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, logicalCluster.Spec.CreatedBy)
		require.Equal(t, "legacy-owner", logicalCluster.Spec.CreatedBy.Username)
		require.Contains(t, logicalCluster.Spec.CreatedBy.Extra, key, "the test needs an owner recorded with a warrant")

		t.Log("Trigger termination of the workspace")
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			err := kcpClusterClient.TenancyV1alpha1().Cluster(wsPath).Workspaces().Delete(ctx, ws.Name, metav1.DeleteOptions{})
			require.NoError(c, err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			ws, err = kcpClusterClient.TenancyV1alpha1().Cluster(wsPath).Workspaces().Get(ctx, ws.Name, metav1.GetOptions{})
			require.NoError(c, err)
			require.Equal(c, corev1alpha1.LogicalClusterPhaseTerminating, ws.Status.Phase)
			require.Contains(c, ws.Status.Terminators, terminator)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)

		t.Log("Resolve the terminating VW URL on the workspace's shard")
		vwURLs := []string{}
		for _, vwURL := range wst.Status.VirtualWorkspaces {
			if strings.Contains(vwURL.URL, terminatingworkspaces.VirtualWorkspaceName) {
				vwURLs = append(vwURLs, vwURL.URL)
			}
		}
		require.NotEmpty(t, vwURLs, "expected at least one terminating VW URL on the workspacetype")
		targetVwURL, found, err := framework.VirtualWorkspaceURL(ctx, cfg, ws, vwURLs)
		require.NoError(t, err)
		require.True(t, found)

		vwConfig := rest.CopyConfig(cfg)
		vwConfig.Host = targetVwURL
		user1Kube, err := kcpkubernetesclientset.NewForConfig(framework.StaticTokenUserConfig(username, vwConfig))
		require.NoError(t, err)

		t.Log("The terminator reads the content of the workspace as its owner")
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			_, err := user1Kube.Cluster(wsClusterName.Path()).CoreV1().ConfigMaps("default").List(ctx, metav1.ListOptions{})
			require.NoError(c, err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)
	}
}
