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

package initializingworkspaces

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	jsonpatch "github.com/evanphx/json-patch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	"github.com/kcp-dev/sdk/apis/tenancy/initialization"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"

	"github.com/kcp-dev/kcp/pkg/virtual/initializingworkspaces"
	"github.com/kcp-dev/kcp/test/e2e/fixtures/apifixtures"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestInitializingWorkspacesPreGrant verifies how the pre-grant authorizer group,
// which authorizes initializers by the initializerPermissions of their
// WorkspaceType, interacts with the other authorization stages:
//
//   - a pre-grant Allow skips the grants and with them the required-groups
//     check of the workspace,
//   - a pre-grant Allow is still denied by the maximal permission policy gate
//     of a bound APIExport,
//   - requests the pre-grant has no opinion on, because they carry no
//     lifecycle group, are still subject to the required-groups check,
//   - requests of an initializer the permissions do not cover are denied
//     even if RBAC would allow them.
func TestInitializingWorkspacesPreGrant(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	const (
		// initializerUser holds the initialize verb and is not a member of
		// requiredGroup.
		initializerUser = "user-2"
		// memberUser is a member of requiredGroup.
		memberUser = "user-1"
		// requiredGroup is the group of memberUser in the e2e token file.
		requiredGroup = "team-1"

		nsName = "pregrant"
		cmName = "pregrant-target"
		// secretName is not covered by the initializer permissions.
		secretName = "pregrant-secret"
	)

	source := kcptesting.SharedKcpServer(t)
	ctx, cancelFunc := context.WithCancel(context.Background())
	t.Cleanup(cancelFunc)

	sourceConfig := source.BaseConfig(t)
	// required-groups is a privileged annotation, workspaces carrying it have
	// to be created by system:masters.
	masterConfig := source.RootShardSystemMasterBaseConfig(t)

	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(sourceConfig)
	require.NoError(t, err)
	masterKubeClusterClient, err := kcpkubernetesclientset.NewForConfig(masterConfig)
	require.NoError(t, err)
	masterKcpClusterClient, err := kcpclientset.NewForConfig(masterConfig)
	require.NoError(t, err)

	wsPath, _ := kcptesting.NewWorkspaceFixture(t, source, core.RootCluster.Path(), kcptesting.WithRootShard())
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, source, core.RootCluster.Path(), kcptesting.WithRootShard())

	framework.AdmitWorkspaceAccess(ctx, t, kubeClusterClient, wsPath, []string{initializerUser, memberUser}, nil, false)

	const characters = "abcdefghijklmnopqrstuvwxyz"
	b := make([]byte, 10)
	for i := range b {
		b[i] = characters[rand.Intn(len(characters))]
	}
	suffix := string(b)
	sheriffsGroup := fmt.Sprintf("pregrant%s.example.dev", suffix)
	sheriffsGVR := schema.GroupVersionResource{Group: sheriffsGroup, Version: "v1", Resource: "sheriffs"}

	t.Log("Create a WorkspaceType whose initializerPermissions cover configmaps and sheriffs")
	wst := &tenancyv1alpha1.WorkspaceType{
		ObjectMeta: metav1.ObjectMeta{Name: "pregrant" + suffix},
		Spec: tenancyv1alpha1.WorkspaceTypeSpec{
			Initializer: true,
			InitializerPermissions: []rbacv1.PolicyRule{
				{
					APIGroups: []string{""},
					Resources: []string{"configmaps"},
					Verbs:     []string{"get", "list"},
				},
				{
					APIGroups: []string{sheriffsGroup},
					Resources: []string{"sheriffs"},
					Verbs:     []string{"get", "list"},
				},
			},
		},
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := masterKcpClusterClient.TenancyV1alpha1().Cluster(wsPath).WorkspaceTypes().Create(ctx, wst, metav1.CreateOptions{})
		if !errors.IsAlreadyExists(err) {
			require.NoError(c, err)
		}
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		wst, err = masterKcpClusterClient.TenancyV1alpha1().Cluster(wsPath).WorkspaceTypes().Get(ctx, wst.Name, metav1.GetOptions{})
		require.NoError(c, err)
		require.NotEmpty(c, wst.Status.VirtualWorkspaces)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	initializer := initialization.InitializerForType(wst)

	t.Logf("Create a workspace of that type that requires the group %q, it stays in Initializing", requiredGroup)
	wsTemplate := workspaceForType(wst, map[string]string{"internal.kcp.io/e2e-test": "pregrant"})
	framework.WithRequiredGroups(requiredGroup)(wsTemplate)
	// Every write into the workspace below goes through the root shard's
	// system:masters client, so the workspace has to live on the root shard.
	kcptesting.WithRootShard()(wsTemplate)
	var ws *tenancyv1alpha1.Workspace
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		created, createErr := masterKcpClusterClient.TenancyV1alpha1().Cluster(wsPath).Workspaces().Create(ctx, wsTemplate, metav1.CreateOptions{})
		require.NoError(c, createErr)
		ws = created
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ws, err = masterKcpClusterClient.TenancyV1alpha1().Cluster(wsPath).Workspaces().Get(ctx, ws.Name, metav1.GetOptions{})
		require.NoError(c, err)
		require.Contains(c, ws.Annotations, "internal.tenancy.kcp.io/shard")
		require.Equal(c, corev1alpha1.LogicalClusterPhaseInitializing, ws.Status.Phase)
		require.Contains(c, ws.Status.Initializers, initializer)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	wsClusterName := logicalcluster.Name(ws.Spec.Cluster)

	t.Log("Seed a configmap in the initializing workspace")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := masterKubeClusterClient.Cluster(wsClusterName.Path()).CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: nsName},
		}, metav1.CreateOptions{})
		if !errors.IsAlreadyExists(err) {
			require.NoError(c, err)
		}
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := masterKubeClusterClient.Cluster(wsClusterName.Path()).CoreV1().ConfigMaps(nsName).Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cmName},
			Data:       map[string]string{"key": "value"},
		}, metav1.CreateOptions{})
		if !errors.IsAlreadyExists(err) {
			require.NoError(c, err)
		}
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	t.Log("Seed a secret, the initializer permissions do not cover secrets")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := masterKubeClusterClient.Cluster(wsClusterName.Path()).CoreV1().Secrets(nsName).Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secretName},
			Data:       map[string][]byte{"k": []byte("v")},
		}, metav1.CreateOptions{})
		if !errors.IsAlreadyExists(err) {
			require.NoError(c, err)
		}
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	t.Log("Let both users read configmaps and secrets in the workspace through RBAC, so only the required groups differ between them")
	_, err = masterKubeClusterClient.Cluster(wsClusterName.Path()).RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "pregrant-reader"},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{""},
			Resources: []string{"configmaps", "secrets"},
			Verbs:     []string{"get", "list"},
		}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = masterKubeClusterClient.Cluster(wsClusterName.Path()).RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "pregrant-reader"},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     "pregrant-reader",
		},
		Subjects: []rbacv1.Subject{
			{APIGroup: "rbac.authorization.k8s.io", Kind: "User", Name: initializerUser},
			{APIGroup: "rbac.authorization.k8s.io", Kind: "User", Name: memberUser},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Log("Export and bind sheriffs without a maximal permission policy")
	apifixtures.CreateSheriffsSchemaAndExport(ctx, t, providerPath, masterKcpClusterClient, sheriffsGroup, "pregrant sheriffs")
	apifixtures.BindToExport(ctx, t, providerPath, sheriffsGroup, wsClusterName.Path(), masterKcpClusterClient)

	t.Logf("Let %s and %s initialize the workspace type", initializerUser, memberUser)
	_, err = masterKubeClusterClient.Cluster(wsPath).RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: string(initializer) + "-initializer"},
		Rules: []rbacv1.PolicyRule{{
			Verbs:         []string{"initialize"},
			Resources:     []string{"workspacetypes"},
			ResourceNames: []string{wst.Name},
			APIGroups:     []string{"tenancy.kcp.io"},
		}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = masterKubeClusterClient.Cluster(wsPath).RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: string(initializer) + "-initializer"},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     string(initializer) + "-initializer",
		},
		Subjects: []rbacv1.Subject{
			{APIGroup: "rbac.authorization.k8s.io", Kind: "User", Name: initializerUser},
			{APIGroup: "rbac.authorization.k8s.io", Kind: "User", Name: memberUser},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	var vwURLs []string
	for _, vwURL := range wst.Status.VirtualWorkspaces {
		if strings.Contains(vwURL.URL, initializingworkspaces.VirtualWorkspaceName) {
			vwURLs = append(vwURLs, vwURL.URL)
		}
	}
	require.NotEmpty(t, vwURLs, "expected at least one initializing VW URL on the workspacetype")
	targetVwURL, found, err := framework.VirtualWorkspaceURL(ctx, sourceConfig, ws, vwURLs)
	require.NoError(t, err)
	require.True(t, found)

	vwConfig := rest.AddUserAgent(rest.CopyConfig(sourceConfig), t.Name()+"-virtual")
	vwConfig.Host = targetVwURL
	vwInitializerConfig := framework.StaticTokenUserConfig(initializerUser, vwConfig)
	initializerVWKube, err := kcpkubernetesclientset.NewForConfig(vwInitializerConfig)
	require.NoError(t, err)
	initializerVWDynamic, err := kcpdynamic.NewForConfig(vwInitializerConfig)
	require.NoError(t, err)

	memberVWKube, err := kcpkubernetesclientset.NewForConfig(framework.StaticTokenUserConfig(memberUser, vwConfig))
	require.NoError(t, err)

	directKube := func(user string) kcpkubernetesclientset.ClusterInterface {
		client, err := kcpkubernetesclientset.NewForConfig(framework.StaticTokenUserConfig(user, rest.AddUserAgent(rest.CopyConfig(sourceConfig), t.Name()+"-"+user)))
		require.NoError(t, err)
		return client
	}

	t.Log("Give both users content access to the workspace, so the only difference between them is the required group")
	framework.AdmitWorkspaceAccess(ctx, t, masterKubeClusterClient, wsClusterName.Path(), []string{initializerUser, memberUser}, nil, false)

	// Parallel subtests only run once their parent returns, the group keeps the workspace initializing until they finish.
	t.Run("group", func(t *testing.T) {
		t.Run("pre-grant Allow skips required groups", func(t *testing.T) {
			t.Parallel()
			t.Logf("%s is not a member of %q, but the initializer permissions allow the request through the VW", initializerUser, requiredGroup)
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				cm, err := initializerVWKube.Cluster(wsClusterName.Path()).CoreV1().ConfigMaps(nsName).Get(ctx, cmName, metav1.GetOptions{})
				require.NoError(c, err)
				require.Equal(c, "value", cm.Data["key"])
			}, wait.ForeverTestTimeout, 100*time.Millisecond)
		})

		t.Run("pre-grant Allow is denied by the maximal permission policy", func(t *testing.T) {
			t.Parallel()
			t.Log("Without a maximal permission policy the initializer permissions cover sheriffs")
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				_, err := initializerVWDynamic.Cluster(wsClusterName.Path()).Resource(sheriffsGVR).List(ctx, metav1.ListOptions{})
				require.NoError(c, err)
			}, wait.ForeverTestTimeout, 100*time.Millisecond)

			t.Log("Add a local maximal permission policy, that nobody satisfies, to the APIExport")
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				export, err := masterKcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(ctx, sheriffsGroup, metav1.GetOptions{})
				require.NoError(c, err)
				export.Spec.MaximalPermissionPolicy = &apisv1alpha2.MaximalPermissionPolicy{Local: &apisv1alpha2.LocalAPIExportPolicy{}}
				_, err = masterKcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Update(ctx, export, metav1.UpdateOptions{})
				require.NoError(c, err)
			}, wait.ForeverTestTimeout, 100*time.Millisecond)

			t.Log("The initializer permissions still allow the request, the policy gate must deny it")
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				_, err := initializerVWDynamic.Cluster(wsClusterName.Path()).Resource(sheriffsGVR).List(ctx, metav1.ListOptions{})
				require.Error(c, err)
				require.True(c, errors.IsForbidden(err), "expected forbidden, got: %v", err)
			}, wait.ForeverTestTimeout, 100*time.Millisecond)

			t.Log("Requests the maximal permission policy does not apply to are unaffected")
			_, err := initializerVWKube.Cluster(wsClusterName.Path()).CoreV1().ConfigMaps(nsName).Get(ctx, cmName, metav1.GetOptions{})
			require.NoError(t, err)
		})

		t.Run("no opinion still hits required groups", func(t *testing.T) {
			t.Parallel()
			t.Logf("Control: %s is a member of %q and RBAC grants access", memberUser, requiredGroup)
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				_, err := directKube(memberUser).Cluster(wsClusterName.Path()).CoreV1().ConfigMaps(nsName).Get(ctx, cmName, metav1.GetOptions{})
				require.NoError(c, err)
			}, wait.ForeverTestTimeout, 100*time.Millisecond)

			t.Logf("%s has the same RBAC grant, but is no member of %q and the request carries no lifecycle group", initializerUser, requiredGroup)
			_, err := directKube(initializerUser).Cluster(wsClusterName.Path()).CoreV1().ConfigMaps(nsName).Get(ctx, cmName, metav1.GetOptions{})
			require.Error(t, err)
			require.True(t, errors.IsForbidden(err), "expected the required-groups gate to forbid the request, got: %v", err)
		})

		t.Run("initializer requests the permissions do not cover are denied", func(t *testing.T) {
			t.Parallel()
			t.Logf("Control: %s is a member of %q and RBAC allows reading the secret directly", memberUser, requiredGroup)
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				_, err := directKube(memberUser).Cluster(wsClusterName.Path()).CoreV1().Secrets(nsName).Get(ctx, secretName, metav1.GetOptions{})
				require.NoError(c, err)
			}, wait.ForeverTestTimeout, 100*time.Millisecond)

			t.Logf("Control: the same user may read what the initializer permissions cover through the VW")
			_, err := memberVWKube.Cluster(wsClusterName.Path()).CoreV1().ConfigMaps(nsName).Get(ctx, cmName, metav1.GetOptions{})
			require.NoError(t, err)

			t.Log("Through the VW the request is made as initializer, RBAC and the required groups would allow it, but the initializer permissions do not")
			_, err = memberVWKube.Cluster(wsClusterName.Path()).CoreV1().Secrets(nsName).Get(ctx, secretName, metav1.GetOptions{})
			require.Error(t, err)
			require.True(t, errors.IsForbidden(err), "expected the pre-grant to deny the request, got: %v", err)
		})
	})

	t.Log("Remove our initializer through the VW so the workspace can finish initializing")
	initializerKcp, err := kcpclientset.NewForConfig(vwInitializerConfig)
	require.NoError(t, err)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		lc, err := initializerKcp.Cluster(wsClusterName.Path()).CoreV1alpha1().LogicalClusters().Get(ctx, corev1alpha1.LogicalClusterName, metav1.GetOptions{})
		require.NoError(c, err)
		mod := lc.DeepCopy()
		mod.Status.Initializers = initialization.EnsureInitializerAbsent(initializer, mod.Status.Initializers)
		oldData, err := json.Marshal(corev1alpha1.LogicalCluster{Status: lc.Status})
		require.NoError(c, err)
		newData, err := json.Marshal(corev1alpha1.LogicalCluster{Status: mod.Status})
		require.NoError(c, err)
		patch, err := jsonpatch.CreateMergePatch(oldData, newData)
		require.NoError(c, err)
		_, err = initializerKcp.Cluster(wsClusterName.Path()).CoreV1alpha1().LogicalClusters().Patch(ctx, corev1alpha1.LogicalClusterName, types.MergePatchType, patch, metav1.PatchOptions{}, "status")
		require.NoError(c, err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ws, err = masterKcpClusterClient.TenancyV1alpha1().Cluster(wsPath).Workspaces().Get(ctx, ws.Name, metav1.GetOptions{})
		require.NoError(c, err)
		require.Equal(c, corev1alpha1.LogicalClusterPhaseReady, ws.Status.Phase)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
}
