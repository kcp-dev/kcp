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

package apiexport

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/rest"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"
	kcptestingserver "github.com/kcp-dev/sdk/testing/server"

	"github.com/kcp-dev/kcp/pkg/authorization"
	wildwestclientset "github.com/kcp-dev/kcp/test/e2e/fixtures/wildwest/client/clientset/versioned/cluster"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestAPIExportGroupAuthorization verifies what a shard allows a request the
// apiexport virtual workspace forwards for the owner of an APIExport. The
// test takes the place of the virtual workspace: it impersonates a user with
// the synthetic group of the APIExport, using system:masters credentials.
//
// The shard must allow only what the APIBinding of the workspace provides to
// that APIExport, whatever the user may do on its own, so that the virtual
// workspace cannot be used to act beyond or for another APIExport.
func TestAPIExportGroupAuthorization(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	ctx := t.Context()

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)

	kcpClients, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err)
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)
	wildwestClusterClient, err := wildwestclientset.NewForConfig(cfg)
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, providerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	// the system:masters credentials below are those of the root shard
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithRootShard())
	providerCluster := logicalcluster.Name(providerWorkspace.Spec.Cluster)

	t.Log("The export provides cowboys and claims to read ConfigMaps, which the consumer accepts")
	claims := []apisv1alpha2.PermissionClaim{{
		GroupResource: apisv1alpha2.GroupResource{Resource: "configmaps"},
		Verbs:         []string{"get", "list"},
	}}
	setUpServiceProvider(t, dynamicClusterClient, kcpClients, false, providerPath, cfg, claims)
	bindConsumerToProvider(t, consumerPath, providerPath, kcpClients, cfg, permissionClaimsToAcceptable(claims)...)
	createCowboyInConsumer(t, consumerPath, wildwestClusterClient)

	t.Log("Another export of the provider claims Secrets, the consumer does not bind it")
	_, err = kcpClients.Cluster(providerPath).ApisV1alpha2().APIExports().Create(ctx, &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "unbound"},
		Spec: apisv1alpha2.APIExportSpec{
			PermissionClaims: []apisv1alpha2.PermissionClaim{{
				GroupResource: apisv1alpha2.GroupResource{Resource: "secrets"},
				Verbs:         []string{"*"},
			}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Logf("Make user-1 admin of consumer workspace %q: nothing below is denied for a lack of its own permissions", consumerPath)
	framework.AdmitWorkspaceAccess(ctx, t, kubeClusterClient, consumerPath, []string{"user-1"}, nil, true)

	// forwardedFor returns clients acting like the virtual workspace forwarding a request of user-1 with the given groups.
	forwardedFor := func(groups ...string) (kcpkubernetesclientset.ClusterInterface, wildwestclientset.ClusterInterface) {
		forwarded := server.RootShardSystemMasterBaseConfig(t)
		forwarded.Impersonate = rest.ImpersonationConfig{
			UserName: "user-1",
			Groups:   append([]string{user.AllAuthenticated}, groups...),
		}
		kube, err := kcpkubernetesclientset.NewForConfig(forwarded)
		require.NoError(t, err)
		wildwest, err := wildwestclientset.NewForConfig(forwarded)
		require.NoError(t, err)
		return kube, wildwest
	}
	configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{GenerateName: "forwarded-"}}

	t.Log("Control: user-1 on its own may list Secrets and create ConfigMaps in the consumer workspace")
	ownKube, _ := forwardedFor()
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := ownKube.Cluster(consumerPath).CoreV1().Secrets("default").List(ctx, metav1.ListOptions{})
		return err == nil, fmt.Sprintf("%v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100, "user-1 should be able to list Secrets")
	_, err = ownKube.Cluster(consumerPath).CoreV1().ConfigMaps("default").Create(ctx, configMap, metav1.CreateOptions{})
	require.NoError(t, err)

	boundKube, boundWildwest := forwardedFor(authorization.APIExportGroup(providerCluster, "today-cowboys"))

	t.Log("Forwarded for the bound export, the bound resource is allowed")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		cowboys, err := boundWildwest.Cluster(consumerPath).WildwestV1alpha1().Cowboys("default").List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err.Error()
		}
		return len(cowboys.Items) == 1, fmt.Sprintf("expected one cowboy, got %d", len(cowboys.Items))
	}, wait.ForeverTestTimeout, time.Millisecond*100, "the bound resource should be allowed")

	t.Log("Forwarded for the bound export, the claimed resource is allowed with a claimed verb")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := boundKube.Cluster(consumerPath).CoreV1().ConfigMaps("default").List(ctx, metav1.ListOptions{})
		return err == nil, fmt.Sprintf("%v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100, "the accepted claim should be allowed")

	t.Log("Forwarded for the bound export, a verb the claim does not carry is denied although user-1 may use it on its own")
	_, err = boundKube.Cluster(consumerPath).CoreV1().ConfigMaps("default").Create(ctx, configMap, metav1.CreateOptions{})
	require.True(t, apierrors.IsForbidden(err), "expected forbidden, got: %v", err)

	t.Log("Forwarded for the bound export, a resource it does not claim is denied although user-1 may read it on its own")
	_, err = boundKube.Cluster(consumerPath).CoreV1().Secrets("default").List(ctx, metav1.ListOptions{})
	require.True(t, apierrors.IsForbidden(err), "expected forbidden, got: %v", err)

	for name, group := range map[string]string{
		"an export the consumer did not bind":        authorization.APIExportGroup(providerCluster, "unbound"),
		"an export that does not exist":              authorization.APIExportGroup(providerCluster, "missing"),
		"an export of the same name in the consumer": authorization.APIExportGroup(logicalcluster.Name(consumerWorkspace.Spec.Cluster), "today-cowboys"),
	} {
		otherKube, otherWildwest := forwardedFor(group)

		t.Logf("Forwarded for %s, neither its claims nor the resources of the bound export are allowed", name)
		_, err = otherKube.Cluster(consumerPath).CoreV1().Secrets("default").List(ctx, metav1.ListOptions{})
		require.True(t, apierrors.IsForbidden(err), "%s: expected forbidden, got: %v", name, err)
		_, err = otherWildwest.Cluster(consumerPath).WildwestV1alpha1().Cowboys("default").List(ctx, metav1.ListOptions{})
		require.True(t, apierrors.IsForbidden(err), "%s: expected forbidden, got: %v", name, err)
	}

	t.Log("user-1 cannot assert the group of the export itself")
	selfCfg := framework.StaticTokenUserConfig("user-1", cfg)
	selfCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "user-1",
		Groups:   []string{authorization.APIExportGroup(providerCluster, "today-cowboys")},
	}
	selfKube, err := kcpkubernetesclientset.NewForConfig(selfCfg)
	require.NoError(t, err)
	_, err = selfKube.Cluster(consumerPath).CoreV1().ConfigMaps("default").List(ctx, metav1.ListOptions{})
	require.True(t, apierrors.IsForbidden(err), "expected forbidden, got: %v", err)
}

// TestAPIExportVirtualWorkspaceWarrantsDisabled verifies that the apiexport
// virtual workspace forwards no warrant: a shard without the Warrants feature
// gate denies every request carrying one, so the requests below only succeed
// without.
func TestAPIExportVirtualWorkspaceWarrantsDisabled(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.SerialSuite)

	ctx := t.Context()

	server := kcptesting.PrivateKcpServer(t,
		kcptesting.WithDefaultTokenAuthFile(t),
		kcptestingserver.WithCustomArguments("--feature-gates=Warrants=false"),
	)
	cfg := server.BaseConfig(t)

	kcpClients, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err)
	wildwestClusterClient, err := wildwestclientset.NewForConfig(cfg)
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerCluster := logicalcluster.Name(consumerWorkspace.Spec.Cluster)

	setUpServiceProvider(t, dynamicClusterClient, kcpClients, false, providerPath, cfg, nil)
	bindConsumerToProvider(t, consumerPath, providerPath, kcpClients, cfg)
	createCowboyInConsumer(t, consumerPath, wildwestClusterClient)

	t.Logf("Waiting for APIExport to have a virtual workspace URL for the bound workspace %q", consumerWorkspace.Name)
	vwCfg := rest.CopyConfig(cfg)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		slice, err := kcpClients.Cluster(providerPath).ApisV1alpha1().APIExportEndpointSlices().Get(ctx, "today-cowboys", metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		var found bool
		vwCfg.Host, found, err = framework.VirtualWorkspaceURL(ctx, cfg, consumerWorkspace, framework.ExportVirtualWorkspaceURLs(slice))
		require.NoError(t, err)
		return found, fmt.Sprintf("waiting for virtual workspace URLs to be available: %v", slice.Status.APIExportEndpoints)
	}, wait.ForeverTestTimeout, time.Millisecond*100)
	vwWildwest, err := wildwestclientset.NewForConfig(vwCfg)
	require.NoError(t, err)

	// A request for a single logical cluster is forwarded impersonated, a wildcard request is not.
	t.Log("Listing cowboys of the consumer through the virtual workspace succeeds")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		cowboys, err := vwWildwest.Cluster(consumerCluster.Path()).WildwestV1alpha1().Cowboys("default").List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err.Error()
		}
		return len(cowboys.Items) == 1, fmt.Sprintf("expected one cowboy, got %d", len(cowboys.Items))
	}, wait.ForeverTestTimeout, time.Millisecond*100, "listing through the virtual workspace should succeed")

	t.Log("Creating a cowboy in the consumer through the virtual workspace succeeds")
	_, err = vwWildwest.Cluster(consumerCluster.Path()).WildwestV1alpha1().Cowboys("default").Create(ctx, newCowboy("default", "through-vw"), metav1.CreateOptions{})
	require.NoError(t, err)
}
