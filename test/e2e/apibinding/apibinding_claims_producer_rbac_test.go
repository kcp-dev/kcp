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

package apibinding

import (
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/util/retry"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	kcpclusterclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"

	"github.com/kcp-dev/kcp/config/helpers"
	"github.com/kcp-dev/kcp/test/e2e/fixtures/apifixtures"
	wildwestv1alpha1 "github.com/kcp-dev/kcp/test/e2e/fixtures/wildwest/apis/wildwest/v1alpha1"
	wildwestclientset "github.com/kcp-dev/kcp/test/e2e/fixtures/wildwest/client/clientset/versioned/cluster"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

const (
	// claimerGroup is the API group the claiming APIExport itself exports.
	claimerGroup = "wild.wild.west"
	// claimedGroup is the API group the claiming APIExport claims. Claims carry
	// no identity: three independent producers export it below.
	claimedGroup = "wildwest.dev"

	claimingExportName = "sheriffs-claimer"
	cowboysExportName  = "today-cowboys"
	cowboysSchemaName  = "today.cowboys.wildwest.dev"
)

// TestAPIExportPermissionClaimsProducerRBAC exercises a permission claim on a
// resource exported by other APIExports, gated by the producers' RBAC.
//
// One claiming APIExport (exporting wild.wild.west sheriffs) claims
// wildwest.dev cowboys. Claims carry no identity; in each consumer workspace
// the claim resolves to the identity of the APIBinding that serves cowboys
// there. Three consumer workspaces accept the claim while binding three
// *different* cowboys producers:
//
//   - provider-a and provider-b grant the "claim" verb on cowboys to the
//     (prefixed) user of the claiming export's virtual workspace;
//   - provider-c grants nothing.
//
// Through the claiming export's virtual workspace a wildcard list must return
// the cowboys of consumer-a and consumer-b (two distinct identities) but not
// those of consumer-c, and a per-cluster request in consumer-c is forbidden.
func TestAPIExportPermissionClaimsProducerRBAC(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)

	ctx := t.Context()

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerAPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithName("provider-a"))
	providerBPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithName("provider-b"))
	providerCPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithName("provider-c"))
	claimerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithName("claimer"))
	// One APIExport virtual workspace URL serves one shard: keep all consumers
	// on the same shard so the wildcard assertions are meaningful.
	consumerAPath, consumerA := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithName("consumer-a"), kcptesting.WithRootShard())
	consumerBPath, consumerB := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithName("consumer-b"), kcptesting.WithRootShard())
	consumerCPath, consumerC := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithName("consumer-c"), kcptesting.WithRootShard())

	cfg := server.BaseConfig(t)

	kcpClusterClient, err := kcpclusterclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct kcp cluster client for server")
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct kube cluster client for server")
	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct dynamic cluster client for server")
	wildwestClusterClient, err := wildwestclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct wildwest cluster client for server")

	// 1. Three genuinely different producers of wildwest.dev cowboys.
	t.Logf("Create three independent cowboys providers")
	createCowboysProvider(t, dynamicClusterClient, kcpClusterClient, cfg, providerAPath)
	createCowboysProvider(t, dynamicClusterClient, kcpClusterClient, cfg, providerBPath)
	createCowboysProvider(t, dynamicClusterClient, kcpClusterClient, cfg, providerCPath)

	identityA := waitForExportIdentity(t, kcpClusterClient, providerAPath, cowboysExportName)
	identityB := waitForExportIdentity(t, kcpClusterClient, providerBPath, cowboysExportName)
	identityC := waitForExportIdentity(t, kcpClusterClient, providerCPath, cowboysExportName)
	require.NotEqual(t, identityA, identityB, "the cowboys providers must have different identities")
	require.NotEqual(t, identityA, identityC, "the cowboys providers must have different identities")
	require.NotEqual(t, identityB, identityC, "the cowboys providers must have different identities")
	t.Logf("provider-a identity %s, provider-b identity %s, provider-c identity %s", identityA, identityB, identityC)

	// 2. Producer consent: provider-a and provider-b open cowboys to claims made
	//    through the claiming export's virtual workspace. The e2e base config
	//    authenticates as kcp-admin, a member of system:kcp:admin, which the
	//    claim check sees as apis.kcp.io:binding:system:kcp:admin.
	//    provider-c deliberately grants nothing.
	t.Logf("provider-a and provider-b grant %q on cowboys; provider-c does not", framework.ClaimVerb)
	framework.GrantClaim(ctx, t, kubeClusterClient, providerAPath, claimedGroup, []string{"cowboys"}, framework.ClaimKcpAdminSubject())
	framework.GrantClaim(ctx, t, kubeClusterClient, providerBPath, claimedGroup, []string{"cowboys"}, framework.ClaimKcpAdminSubject())

	// 3. The claiming APIExport: exports wild.wild.west sheriffs, claims
	//    wildwest.dev cowboys.
	t.Logf("Create the sheriffs APIResourceSchema and the claiming APIExport in %s", claimerPath)
	apifixtures.CreateSheriffsSchemaAndExport(ctx, t, claimerPath, kcpClusterClient, claimerGroup, "producer rbac claimer")
	sheriffsSchemaName := fmt.Sprintf("today.sheriffs.%s", claimerGroup)

	claimingExport := &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: claimingExportName},
		Spec: apisv1alpha2.APIExportSpec{
			Resources: []apisv1alpha2.ResourceSchema{
				{
					Name:   "sheriffs",
					Group:  claimerGroup,
					Schema: sheriffsSchemaName,
					Storage: apisv1alpha2.ResourceSchemaStorage{
						CRD: &apisv1alpha2.ResourceSchemaStorageCRD{},
					},
				},
			},
			PermissionClaims: []apisv1alpha2.PermissionClaim{
				{
					GroupResource: apisv1alpha2.GroupResource{Group: claimedGroup, Resource: "cowboys"},
					Verbs:         []string{"*"},
				},
			},
		},
	}
	_, err = kcpClusterClient.Cluster(claimerPath).ApisV1alpha2().APIExports().Create(ctx, claimingExport, metav1.CreateOptions{})
	require.NoError(t, err, "error creating the claiming APIExport")

	// 4. Consumers, each binding a different cowboys provider plus the claiming export.
	consumers := []struct {
		name         string
		path         logicalcluster.Path
		providerPath logicalcluster.Path
		identity     string
		cowboy       string
	}{
		{"consumer-a", consumerAPath, providerAPath, identityA, "cowboy-a"},
		{"consumer-b", consumerBPath, providerBPath, identityB, "cowboy-b"},
		{"consumer-c", consumerCPath, providerCPath, identityC, "cowboy-c"},
	}
	for _, c := range consumers {
		t.Logf("Bind %s to the cowboys export of %s", c.name, c.providerPath)
		apifixtures.BindToExport(ctx, t, c.providerPath, cowboysExportName, c.path, kcpClusterClient)
		require.Equal(t, c.identity, waitForBoundCowboysIdentity(t, kcpClusterClient, c.path), "%s must bind its own provider's identity", c.name)
	}

	t.Logf("Bind every consumer to the claiming APIExport and accept the cowboys claim")
	for _, c := range consumers {
		apifixtures.BindToExport(ctx, t, claimerPath, claimingExportName, c.path, kcpClusterClient)
		acceptAllClaims(t, kcpClusterClient, c.path, claimingExportName)
	}

	t.Logf("Wait for the cowboys claim to be applied in every consumer")
	for _, c := range consumers {
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			binding, err := kcpClusterClient.Cluster(c.path).ApisV1alpha2().APIBindings().Get(ctx, claimingExportName, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			for _, claim := range binding.Status.AppliedPermissionClaims {
				if claim.Group == claimedGroup && claim.Resource == "cowboys" {
					return true, ""
				}
			}
			return false, fmt.Sprintf("cowboys claim not applied yet: %#v", binding.Status.AppliedPermissionClaims)
		}, wait.ForeverTestTimeout, 100*time.Millisecond, "cowboys claim was never applied in %s", c.path)
	}

	// 5. One cowboy per consumer.
	t.Logf("Create a cowboy in each consumer workspace")
	for _, c := range consumers {
		createCowboy(t, wildwestClusterClient, c.path, c.cowboy)
	}

	// 6. One claim, two granting producers, one wildcard list.
	t.Logf("Wait for the claiming APIExport's virtual workspace URL")
	vwCfg := rest.CopyConfig(cfg)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		slice, err := kcpClusterClient.Cluster(claimerPath).ApisV1alpha1().APIExportEndpointSlices().Get(ctx, claimingExportName, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Sprintf("error getting APIExportEndpointSlice: %v", err)
		}
		urls := framework.ExportVirtualWorkspaceURLs(slice)
		var found bool
		vwCfg.Host, found, err = framework.VirtualWorkspaceURL(ctx, cfg, consumerA, urls)
		if err != nil {
			return false, fmt.Sprintf("error getting virtual workspace URL: %v", err)
		}
		return found, fmt.Sprintf("waiting for virtual workspace URLs to be available: %v", urls)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	t.Logf("Got claiming APIExport virtual workspace URL %s", vwCfg.Host)

	requireSameShard(t, cfg, consumerA, consumerB)
	requireSameShard(t, cfg, consumerA, consumerC)

	wildwestVWClient, err := wildwestclientset.NewForConfig(vwCfg)
	require.NoError(t, err, "failed to construct wildwest client for the virtual workspace")

	t.Logf("Wildcard list cowboys through the claiming APIExport: the identities of provider-a and provider-b show up, provider-c's does not")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		list, err := wildwestVWClient.WildwestV1alpha1().Cowboys().List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, fmt.Sprintf("error wildcard listing cowboys: %v", err)
		}
		names := make([]string, 0, len(list.Items))
		for _, cowboy := range list.Items {
			names = append(names, cowboy.Name)
		}
		sort.Strings(names)
		if len(names) != 2 || names[0] != "cowboy-a" || names[1] != "cowboy-b" {
			return false, fmt.Sprintf("expected [cowboy-a cowboy-b], got %v", names)
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "the claim did not span exactly the two granting producers")

	// 7. Per-cluster access through the same virtual workspace.
	t.Logf("Get and update consumer-a's cowboy through the virtual workspace")
	consumerAClusterPath := logicalcluster.NewPath(consumerA.Spec.Cluster)
	vwCowboyClient := wildwestVWClient.Cluster(consumerAClusterPath).WildwestV1alpha1().Cowboys("default")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		cowboy, err := vwCowboyClient.Get(ctx, "cowboy-a", metav1.GetOptions{})
		if err != nil {
			return false, fmt.Sprintf("error getting cowboy-a: %v", err)
		}
		cowboy.Spec.Intent = "through the virtual workspace"
		if _, err := vwCowboyClient.Update(ctx, cowboy, metav1.UpdateOptions{}); err != nil {
			return false, fmt.Sprintf("error updating cowboy-a: %v", err)
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "unable to get and update a claimed cowboy per cluster")

	t.Logf("The update is visible in the consumer workspace itself")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		cowboy, err := wildwestClusterClient.Cluster(consumerAPath).WildwestV1alpha1().Cowboys("default").Get(ctx, "cowboy-a", metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		if cowboy.Spec.Intent != "through the virtual workspace" {
			return false, fmt.Sprintf("intent is %q", cowboy.Spec.Intent)
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	t.Logf("Get consumer-b's cowboy through the virtual workspace")
	consumerBClusterPath := logicalcluster.NewPath(consumerB.Spec.Cluster)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := wildwestVWClient.Cluster(consumerBClusterPath).WildwestV1alpha1().Cowboys("default").Get(ctx, "cowboy-b", metav1.GetOptions{})
		if err != nil {
			return false, fmt.Sprintf("error getting cowboy-b: %v", err)
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "unable to get a claimed cowboy of the second producer per cluster")

	t.Logf("consumer-b's cowboy is not reachable under consumer-a's cluster")
	_, err = wildwestVWClient.Cluster(consumerAClusterPath).WildwestV1alpha1().Cowboys("default").Get(ctx, "cowboy-b", metav1.GetOptions{})
	require.Error(t, err, "cowboy-b must not be visible in consumer-a's cluster")

	// 8. provider-c never granted "claim": consumer-c accepted the claim, but the
	//    producer did not consent, so its cowboys are not served.
	t.Logf("consumer-c's cowboy (producer without a claim grant) is forbidden per cluster")
	consumerCClusterPath := logicalcluster.NewPath(consumerC.Spec.Cluster)
	_, err = wildwestVWClient.Cluster(consumerCClusterPath).WildwestV1alpha1().Cowboys("default").Get(ctx, "cowboy-c", metav1.GetOptions{})
	require.Error(t, err, "cowboy-c must not be served: provider-c did not grant %q", framework.ClaimVerb)
	require.Truef(t, apierrors.IsForbidden(err), "expected Forbidden for cowboy-c, got: %v", err)

	t.Logf("consumer-c's cowboy is still absent from the wildcard list")
	list, err := wildwestVWClient.WildwestV1alpha1().Cowboys().List(ctx, metav1.ListOptions{})
	require.NoError(t, err, "error wildcard listing cowboys")
	for _, cowboy := range list.Items {
		require.NotEqual(t, "cowboy-c", cowboy.Name, "cowboy-c must not be listed: provider-c did not grant %q", framework.ClaimVerb)
	}

	// 9. Granting later opens provider-c's cowboys too.
	t.Logf("provider-c grants %q on cowboys: cowboy-c becomes reachable", framework.ClaimVerb)
	framework.GrantClaim(ctx, t, kubeClusterClient, providerCPath, claimedGroup, []string{"cowboys"}, framework.ClaimKcpAdminSubject())
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := wildwestVWClient.Cluster(consumerCClusterPath).WildwestV1alpha1().Cowboys("default").Get(ctx, "cowboy-c", metav1.GetOptions{})
		if err != nil {
			return false, fmt.Sprintf("error getting cowboy-c: %v", err)
		}
		return true, ""
		// the delegated claim check caches denials for 30s.
	}, 3*wait.ForeverTestTimeout, 100*time.Millisecond, "cowboy-c never became reachable after provider-c granted %q", framework.ClaimVerb)
}

// createCowboysProvider installs the cowboys schema and an APIExport for it,
// making the workspace an independent producer of wildwest.dev cowboys.
func createCowboysProvider(t *testing.T, dynamicClusterClient kcpdynamic.ClusterInterface, kcpClusterClient kcpclusterclientset.ClusterInterface, cfg *rest.Config, providerPath logicalcluster.Path) {
	t.Helper()

	t.Logf("Install the cowboys APIResourceSchema into %s", providerPath)
	discoveryClient, err := kcpclusterclientset.NewForConfig(cfg)
	require.NoError(t, err)
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(discoveryClient.Cluster(providerPath).Discovery()))
	require.NoError(t, helpers.CreateResourceFromFS(t.Context(), dynamicClusterClient.Cluster(providerPath), mapper, nil, "apiresourceschema_cowboys.yaml", testFiles))

	t.Logf("Create the cowboys APIExport in %s", providerPath)
	export := &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: cowboysExportName},
		Spec: apisv1alpha2.APIExportSpec{
			Resources: []apisv1alpha2.ResourceSchema{
				{
					Name:   "cowboys",
					Group:  claimedGroup,
					Schema: cowboysSchemaName,
					Storage: apisv1alpha2.ResourceSchemaStorage{
						CRD: &apisv1alpha2.ResourceSchemaStorageCRD{},
					},
				},
			},
		},
	}
	_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), export, metav1.CreateOptions{})
	require.NoError(t, err, "error creating the cowboys APIExport in %s", providerPath)
}

func waitForExportIdentity(t *testing.T, kcpClusterClient kcpclusterclientset.ClusterInterface, path logicalcluster.Path, name string) string {
	t.Helper()

	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(path).ApisV1alpha2().APIExports().Get(t.Context(), name, metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.APIExportIdentityValid), "APIExport %s|%s never got a valid identity", path, name)

	export, err := kcpClusterClient.Cluster(path).ApisV1alpha2().APIExports().Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, export.Status.IdentityHash)
	return export.Status.IdentityHash
}

// waitForBoundCowboysIdentity returns the identity hash the consumer's cowboys
// APIBinding actually bound, which is what a claim on cowboys resolves to.
func waitForBoundCowboysIdentity(t *testing.T, kcpClusterClient kcpclusterclientset.ClusterInterface, consumerPath logicalcluster.Path) string {
	t.Helper()

	var identity string
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		binding, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), cowboysExportName, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		for _, bound := range binding.Status.BoundResources {
			if bound.Group == claimedGroup && bound.Resource == "cowboys" && bound.Schema.IdentityHash != "" {
				identity = bound.Schema.IdentityHash
				return true, ""
			}
		}
		return false, fmt.Sprintf("cowboys not bound yet in %s: %#v", consumerPath, binding.Status.BoundResources)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "cowboys were never bound in %s", consumerPath)
	return identity
}

// acceptAllClaims accepts every claim the export offers, verbatim.
func acceptAllClaims(t *testing.T, kcpClusterClient kcpclusterclientset.ClusterInterface, consumerPath logicalcluster.Path, bindingName string) {
	t.Helper()

	kcptestinghelpers.Eventually(t, func() (bool, string) {
		binding, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), bindingName, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		if len(binding.Status.ExportPermissionClaims) == 0 {
			return false, "no export permission claims observed yet"
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "APIBinding %s|%s never observed the export's permission claims", consumerPath, bindingName)

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		binding, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), bindingName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		binding.Spec.PermissionClaims = nil
		for _, claim := range binding.Status.ExportPermissionClaims {
			binding.Spec.PermissionClaims = append(binding.Spec.PermissionClaims, apisv1alpha2.AcceptablePermissionClaim{
				ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
					PermissionClaim: claim,
					Selector:        apisv1alpha2.PermissionClaimSelector{MatchAll: true},
				},
				State: apisv1alpha2.ClaimAccepted,
			})
		}
		_, err = kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Update(t.Context(), binding, metav1.UpdateOptions{})
		return err
	})
	require.NoError(t, err, "error accepting permission claims on %s|%s", consumerPath, bindingName)
}

func createCowboy(t *testing.T, wildwestClusterClient wildwestclientset.ClusterInterface, consumerPath logicalcluster.Path, name string) {
	t.Helper()

	cowboy := &wildwestv1alpha1.Cowboy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Spec: wildwestv1alpha1.CowboySpec{Intent: "yeehaw"},
	}
	// the bound CRD is served asynchronously.
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := wildwestClusterClient.Cluster(consumerPath).WildwestV1alpha1().Cowboys("default").Create(t.Context(), cowboy, metav1.CreateOptions{})
		if err != nil {
			return false, fmt.Sprintf("error creating cowboy %s|%s: %v", consumerPath, name, err)
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "unable to create cowboy %s|%s", consumerPath, name)
}

// requireSameShard fails the test if the two workspaces are not on the same
// shard, because a single APIExport virtual workspace URL only serves one shard
// and the wildcard assertions would then be vacuous.
func requireSameShard(t *testing.T, cfg *rest.Config, a, b *tenancyv1alpha1.Workspace) {
	t.Helper()

	shardA, err := kcptesting.WorkspaceShard(t.Context(), cfg, a)
	require.NoError(t, err)
	shardB, err := kcptesting.WorkspaceShard(t.Context(), cfg, b)
	require.NoError(t, err)
	require.Equal(t, shardA.Name, shardB.Name, "consumers must be scheduled on the same shard for the wildcard assertion to be meaningful")
}
