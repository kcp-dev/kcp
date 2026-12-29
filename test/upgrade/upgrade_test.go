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

// Package upgrade contains tests that verify a kcp server upgrade: a previous
// kcp version is started and seeded with data, then shut down and restarted
// from the same root directory using the current version. The test asserts
// that pre-upgrade data survives and that the upgraded server is fully
// functional.
//
// The binaries under test are provided via environment variables (see
// upgradeFromBinaryEnv and upgradeToBinaryEnv); without them the test skips.
// Use `make test-upgrade` to run the full flow.
package upgrade

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"
	kcptestingserver "github.com/kcp-dev/sdk/testing/server"

	"github.com/kcp-dev/kcp/test/e2e/fixtures/apifixtures"
)

const (
	// upgradeFromBinaryEnv points to the kcp binary of the version to upgrade
	// from, usually the latest release. See hack/download-kcp-release.sh.
	upgradeFromBinaryEnv = "KCP_UPGRADE_FROM_BINARY"
	// upgradeToBinaryEnv points to the kcp binary of the version to upgrade
	// to, usually bin/kcp built from the current tree.
	upgradeToBinaryEnv = "KCP_UPGRADE_TO_BINARY"
	// upgradeE2EPackagesEnv optionally lists go packages (space-separated)
	// of e2e tests to run against the upgraded server, e.g.
	// "./test/e2e/apibinding/...". The packages must be compatible with the
	// shared external server mode (--kcp-kubeconfig).
	upgradeE2EPackagesEnv = "KCP_UPGRADE_E2E_PACKAGES"
	// upgradeReservedExportsEnv optionally states how many APIExports of
	// built-in APIs the version to upgrade from must accept. Set it for a
	// version known to accept them, so that the fixture cannot skip silently.
	upgradeReservedExportsEnv = "KCP_UPGRADE_RESERVED_EXPORTS"

	// reservedFinalizer keeps the seeded APIExports and APIResourceSchemas of
	// APIs kcp serves itself from being deleted until it is removed.
	reservedFinalizer = "upgrade.test.kcp.io/protection"

	// forgedExportName names a v1alpha2 APIExport without resources, seeded with
	// the annotation that carries resources for v1alpha1.
	forgedExportName = "forged-annotation"
	// forgedResourceSchemas is that annotation, naming a built-in API.
	forgedResourceSchemas = `[{"group":"","name":"secrets","schema":"upgrade.secrets.core","storage":{"crd":{}}}]`

	seedTimeout = 3 * time.Minute
)

func TestUpgrade(t *testing.T) {
	t.Parallel()

	fromBinary := os.Getenv(upgradeFromBinaryEnv)
	if fromBinary == "" {
		t.Skipf("%s is not set, skipping upgrade test. Run `make test-upgrade` to run the full flow.", upgradeFromBinaryEnv)
	}
	toBinary := os.Getenv(upgradeToBinaryEnv)
	if toBinary == "" {
		t.Skipf("%s is not set, skipping upgrade test. Run `make test-upgrade` to run the full flow.", upgradeToBinaryEnv)
	}

	artifactDir, dataDir, err := kcptestingserver.ScratchDirs(t)
	require.NoError(t, err, "failed to create scratch dirs")

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	group := "upgrade.test.kcp.io"
	rootPath := core.RootCluster.Path()
	orgPath := rootPath.Join("upgrade-org")
	providerPath := orgPath.Join("provider")
	consumerPath := orgPath.Join("consumer")
	sheriffsGVR := schema.GroupVersionResource{Group: group, Version: "v1", Resource: "sheriffs"}

	var preUpgradeSheriffUID types.UID
	var preUpgradeShardCount int
	var reservedExports []reservedExport
	var providerCluster, claimerCluster logicalcluster.Name
	var claimedNames map[string]sets.Set[string]
	var forgedExport bool

	t.Logf("Phase 1: starting previous version %q and seeding data", fromBinary)
	oldServer := startKcp(ctx, t, fromBinary, "old", dataDir, artifactDir, "")
	{
		kcpClient, err := kcpclientset.NewForConfig(oldServer.baseConfig(ctx, t))
		require.NoError(t, err)
		kubeClient, err := kcpkubernetesclientset.NewForConfig(oldServer.baseConfig(ctx, t))
		require.NoError(t, err)
		dynamicClient, err := kcpdynamic.NewForConfig(oldServer.baseConfig(ctx, t))
		require.NoError(t, err)

		createWorkspace(ctx, t, kcpClient, rootPath, "upgrade-org")
		createWorkspace(ctx, t, kcpClient, orgPath, "provider")
		provider, err := kcpClient.Cluster(orgPath).TenancyV1alpha1().Workspaces().Get(ctx, "provider", metav1.GetOptions{})
		require.NoError(t, err)
		providerCluster = logicalcluster.Name(provider.Spec.Cluster)
		createWorkspace(ctx, t, kcpClient, orgPath, "consumer")

		apifixtures.CreateSheriffsSchemaAndExport(ctx, t, providerPath, kcpClient, group, "pre-upgrade export")
		apifixtures.BindToExport(ctx, t, providerPath, group, consumerPath, kcpClient)
		createSheriff(ctx, t, dynamicClient, consumerPath, sheriffsGVR, "pre-upgrade")

		sheriff, err := dynamicClient.Cluster(consumerPath).Resource(sheriffsGVR).Namespace("default").Get(ctx, "pre-upgrade", metav1.GetOptions{})
		require.NoError(t, err, "failed to get seeded sheriff")
		preUpgradeSheriffUID = sheriff.GetUID()

		_, err = kubeClient.Cluster(consumerPath).CoreV1().ConfigMaps("default").Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "upgrade-marker"},
			Data:       map[string]string{"seeded-by": "pre-upgrade"},
		}, metav1.CreateOptions{})
		require.NoError(t, err, "failed to create marker ConfigMap")

		shards, err := kcpClient.Cluster(rootPath).CoreV1alpha1().Shards().List(ctx, metav1.ListOptions{})
		require.NoError(t, err, "failed to list shards before upgrade")
		require.NotEmpty(t, shards.Items, "expected at least one shard before upgrade")
		preUpgradeShardCount = len(shards.Items)

		consumer, err := kcpClient.Cluster(orgPath).TenancyV1alpha1().Workspaces().Get(ctx, "consumer", metav1.GetOptions{})
		require.NoError(t, err)
		reservedExports = seedReservedExports(ctx, t, oldServer.baseConfig(ctx, t), providerPath, consumerPath, providerCluster, logicalcluster.Name(consumer.Spec.Cluster))

		// the APIExports and APIResourceSchemas of the provider, ordinary and reserved ones
		claimedNames = map[string]sets.Set[string]{
			"apiexports":         sets.New(group),
			"apiresourceschemas": sets.New("today.sheriffs." + group),
		}
		for _, export := range reservedExports {
			if export.cluster != providerCluster {
				continue
			}
			claimedNames["apiexports"].Insert(export.name)
			claimedNames["apiresourceschemas"].Insert(export.schema)
		}
		forgedExport = seedForgedExport(ctx, t, kcpClient, providerPath)
		claimerCluster = seedClaimer(ctx, t, kcpClient, orgPath, providerPath)
		for _, claimed := range claimedExports(claimerCluster) {
			kcptestinghelpers.Eventually(t, func() (bool, string) {
				names, err := claimed.namesIn(ctx, t, oldServer.baseConfig(ctx, t), providerCluster)
				if err != nil {
					return false, err.Error()
				}
				return names.IsSuperset(claimedNames[claimed.gvr.Resource]), fmt.Sprintf("claimed %s: %v", claimed.gvr.Resource, sets.List(names))
			}, seedTimeout, 500*time.Millisecond, "accepted claim never exposed the %s of %s before the upgrade", claimed.gvr.Resource, providerPath)
		}
	}
	t.Log("Phase 1: stopping previous version")
	oldServer.stop(t)

	t.Logf("Phase 2: starting current version %q on the same root directory", toBinary)
	newServer := startKcp(ctx, t, toBinary, "new", dataDir, artifactDir, oldServer.host)
	t.Cleanup(func() { newServer.stop(t) })

	t.Log("Phase 3: verifying pre-upgrade data and post-upgrade functionality")
	kcpClient, err := kcpclientset.NewForConfig(newServer.baseConfig(ctx, t))
	require.NoError(t, err)
	kubeClient, err := kcpkubernetesclientset.NewForConfig(newServer.baseConfig(ctx, t))
	require.NoError(t, err)
	dynamicClient, err := kcpdynamic.NewForConfig(newServer.baseConfig(ctx, t))
	require.NoError(t, err)

	t.Log("Verifying seeded workspaces are ready")
	for _, ws := range []struct {
		parent logicalcluster.Path
		name   string
	}{
		{rootPath, "upgrade-org"},
		{orgPath, "provider"},
		{orgPath, "consumer"},
	} {
		waitWorkspaceReady(ctx, t, kcpClient, ws.parent, ws.name)
	}

	t.Log("Verifying the APIBinding is still bound")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		binding, err := kcpClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(ctx, group, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		if !conditions.IsTrue(binding, apisv1alpha2.InitialBindingCompleted) {
			return false, fmt.Sprintf("InitialBindingCompleted: %v", conditions.Get(binding, apisv1alpha2.InitialBindingCompleted))
		}
		return true, ""
	}, seedTimeout, 500*time.Millisecond, "APIBinding %s|%s did not become bound after upgrade", consumerPath, group)

	t.Log("Verifying the seeded sheriff survived the upgrade")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		sheriff, err := dynamicClient.Cluster(consumerPath).Resource(sheriffsGVR).Namespace("default").Get(ctx, "pre-upgrade", metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		if sheriff.GetUID() != preUpgradeSheriffUID {
			return false, fmt.Sprintf("UID changed across the upgrade: had %q, got %q", preUpgradeSheriffUID, sheriff.GetUID())
		}
		return true, ""
	}, seedTimeout, 500*time.Millisecond, "seeded sheriff %s|default/pre-upgrade not served after upgrade", consumerPath)

	t.Log("Verifying the marker ConfigMap survived the upgrade")
	cm, err := kubeClient.Cluster(consumerPath).CoreV1().ConfigMaps("default").Get(ctx, "upgrade-marker", metav1.GetOptions{})
	require.NoError(t, err, "failed to get marker ConfigMap after upgrade")
	require.Equal(t, "pre-upgrade", cm.Data["seeded-by"], "marker ConfigMap data changed across the upgrade")

	t.Log("Verifying shards are registered and ready")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		shards, err := kcpClient.Cluster(rootPath).CoreV1alpha1().Shards().List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err.Error()
		}
		if len(shards.Items) != preUpgradeShardCount {
			return false, fmt.Sprintf("expected %d shards, got %d", preUpgradeShardCount, len(shards.Items))
		}
		for _, shard := range shards.Items {
			if shard.Spec.BaseURL == "" {
				return false, fmt.Sprintf("shard %s has no baseURL", shard.Name)
			}
		}
		return true, ""
	}, seedTimeout, 500*time.Millisecond, "shards did not settle after upgrade")

	t.Log("Verifying the seeded sheriff is served through the APIExport virtual workspace")
	sheriffsExport := reservedExport{name: group, cluster: providerCluster, gvr: sheriffsGVR}
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		list, err := sheriffsExport.wildcardClient(t, newServer.baseConfig(ctx, t)).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err.Error()
		}
		return len(list.Items) == 1, fmt.Sprintf("expected one sheriff, got %d", len(list.Items))
	}, seedTimeout, 500*time.Millisecond, "seeded sheriff not served through the virtual workspace after upgrade")

	t.Log("Verifying APIExports of APIs kcp serves itself, persisted by the previous version, are not served")
	shardDynamicClient, err := kcpdynamic.NewForConfig(newServer.shardAdminConfig(ctx, t))
	require.NoError(t, err)
	for _, export := range reservedExports {
		persisted, err := kcpClient.Cluster(export.cluster.Path()).ApisV1alpha2().APIExports().Get(ctx, export.name, metav1.GetOptions{})
		require.NoError(t, err, "seeded APIExport %s did not survive the upgrade", export.name)

		// the shard itself must not serve the API under the identity of the export either
		_, err = shardDynamicClient.Cluster(logicalcluster.Wildcard).Resource(export.gvr).List(ctx, metav1.ListOptions{})
		require.NoError(t, err, "wildcard list of %s without identity", export.gvr)
		identified := export.gvr
		identified.Resource += ":" + persisted.Status.IdentityHash
		_, err = shardDynamicClient.Cluster(logicalcluster.Wildcard).Resource(identified).List(ctx, metav1.ListOptions{})
		assert.True(t, apierrors.IsNotFound(err), "wildcard list of %s: expected NotFound, got: %v", identified, err)

		client := export.wildcardClient(t, newServer.baseConfig(ctx, t))
		// the sheriffs are served by now, a definition for this export would be as well
		for range 10 {
			_, err := client.List(ctx, metav1.ListOptions{})
			listed := assert.True(t, apierrors.IsNotFound(err), "wildcard list of %s through APIExport %s: expected NotFound, got: %v", export.gvr, export.name, err)
			_, err = client.Watch(ctx, metav1.ListOptions{})
			watched := assert.True(t, apierrors.IsNotFound(err), "wildcard watch of %s through APIExport %s: expected NotFound, got: %v", export.gvr, export.name, err)
			if !listed || !watched {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}

	// Read as v1alpha1 the annotation survived, and writing that back turned its content into resources.
	// Reserved ones were taken for resources the APIExport already had.
	if forgedExport {
		t.Log("Verifying the annotation carrying resources for v1alpha1, persisted on a v1alpha2 APIExport, does not become resources")
		v1Exports := kcpClient.Cluster(providerPath).ApisV1alpha1().APIExports()
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			export, err := v1Exports.Get(ctx, forgedExportName, metav1.GetOptions{})
			require.NoError(t, err)
			require.NotContains(t, export.Annotations, apisv1alpha2.ResourceSchemasAnnotation, "the annotation must not be read as v1alpha1")

			export.Annotations = map[string]string{apisv1alpha2.ResourceSchemasAnnotation: forgedResourceSchemas}
			_, err = v1Exports.Update(ctx, export, metav1.UpdateOptions{})
			if apierrors.IsConflict(err) {
				return false, err.Error()
			}
			require.True(t, isReservedRejection(err), "v1alpha1 update sending the annotation: expected to be refused, got: %v", err)
			return true, ""
		}, seedTimeout, 500*time.Millisecond, "failed to update the forged APIExport")
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			export, err := v1Exports.Get(ctx, forgedExportName, metav1.GetOptions{})
			require.NoError(t, err)
			export.Labels = map[string]string{"example.io/updated": "true"}
			_, err = v1Exports.Update(ctx, export, metav1.UpdateOptions{})
			return err == nil, fmt.Sprintf("error updating the forged APIExport as read: %v", err)
		}, seedTimeout, 500*time.Millisecond, "failed to update the forged APIExport as read")
		stored, err := kcpClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(ctx, forgedExportName, metav1.GetOptions{})
		require.NoError(t, err)
		require.Empty(t, stored.Spec.Resources, "the annotation must not become resources")
	}

	// Withdrawing a claim removes its label from the claimed objects, which is an update of them.
	t.Log("Verifying a revoked permission claim is withdrawn from the persisted APIExports and APIResourceSchemas")
	for _, claimed := range claimedExports(claimerCluster) {
		names, err := claimed.namesIn(ctx, t, newServer.baseConfig(ctx, t), providerCluster)
		require.NoError(t, err)
		require.Subset(t, sets.List(names), sets.List(claimedNames[claimed.gvr.Resource]), "accepted claim must expose the %s of %s after the upgrade", claimed.gvr.Resource, providerPath)
	}
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		binding, err := kcpClient.Cluster(providerPath).ApisV1alpha2().APIBindings().Get(ctx, "claimer", metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		for i := range binding.Spec.PermissionClaims {
			binding.Spec.PermissionClaims[i].State = apisv1alpha2.ClaimRejected
		}
		_, err = kcpClient.Cluster(providerPath).ApisV1alpha2().APIBindings().Update(ctx, binding, metav1.UpdateOptions{})
		return err == nil, fmt.Sprintf("error rejecting the claims: %v", err)
	}, seedTimeout, 500*time.Millisecond, "failed to reject the permission claims")
	for _, claimed := range claimedExports(claimerCluster) {
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			names, err := claimed.namesIn(ctx, t, newServer.baseConfig(ctx, t), providerCluster)
			if err != nil {
				return false, err.Error()
			}
			return names.Len() == 0, fmt.Sprintf("still claimed %s: %v", claimed.gvr.Resource, sets.List(names))
		}, seedTimeout, 500*time.Millisecond, "rejected claim still exposes %s of %s", claimed.gvr.Resource, providerPath)

		stored, err := dynamicClient.Cluster(providerPath).Resource(claimed.gvr).List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		for _, item := range stored.Items {
			for label := range item.GetLabels() {
				assert.False(t, strings.HasPrefix(label, apisv1alpha1.APIExportPermissionClaimLabelPrefix), "%s %s kept the claim label %s", claimed.gvr.Resource, item.GetName(), label)
			}
		}
	}

	t.Log("Verifying the APIBinding of the revoked claims can be deleted")
	require.NoError(t, kcpClient.Cluster(providerPath).ApisV1alpha2().APIBindings().Delete(ctx, "claimer", metav1.DeleteOptions{}))
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kcpClient.Cluster(providerPath).ApisV1alpha2().APIBindings().Get(ctx, "claimer", metav1.GetOptions{})
		return apierrors.IsNotFound(err), fmt.Sprintf("APIBinding still exists: %v", err)
	}, seedTimeout, 500*time.Millisecond, "APIBinding claimer was never deleted")

	// Removing a finalizer is an update, and updates of these objects were rejected like publishing them.
	t.Log("Verifying the persisted APIExports and APIResourceSchemas can be deleted, and not be published again")
	removeFinalizers := []byte(`{"metadata":{"finalizers":null}}`)
	for _, export := range reservedExports {
		exports := kcpClient.Cluster(export.cluster.Path()).ApisV1alpha2().APIExports()
		persisted, err := exports.Get(ctx, export.name, metav1.GetOptions{})
		require.NoError(t, err)

		require.NoError(t, exports.Delete(ctx, export.name, metav1.DeleteOptions{}))
		_, err = exports.Patch(ctx, export.name, types.MergePatchType, removeFinalizers, metav1.PatchOptions{})
		require.NoError(t, err, "failed to remove the finalizer of the terminating APIExport %s", export.name)
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := exports.Get(ctx, export.name, metav1.GetOptions{})
			return apierrors.IsNotFound(err), fmt.Sprintf("APIExport %s still exists: %v", export.name, err)
		}, seedTimeout, 500*time.Millisecond, "APIExport %s was never deleted", export.name)

		persisted.ObjectMeta = metav1.ObjectMeta{Name: persisted.Name}
		_, err = exports.Create(ctx, persisted, metav1.CreateOptions{})
		require.True(t, isReservedRejection(err), "creating APIExport %s again: expected to be refused, got: %v", export.name, err)

		if export.schema == "" {
			continue
		}
		schemas := kcpClient.Cluster(export.cluster.Path()).ApisV1alpha1().APIResourceSchemas()
		persistedSchema, err := schemas.Get(ctx, export.schema, metav1.GetOptions{})
		require.NoError(t, err)

		require.NoError(t, schemas.Delete(ctx, export.schema, metav1.DeleteOptions{}))
		_, err = schemas.Patch(ctx, export.schema, types.MergePatchType, removeFinalizers, metav1.PatchOptions{})
		require.NoError(t, err, "failed to remove the finalizer of the terminating APIResourceSchema %s", export.schema)
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := schemas.Get(ctx, export.schema, metav1.GetOptions{})
			return apierrors.IsNotFound(err), fmt.Sprintf("APIResourceSchema %s still exists: %v", export.schema, err)
		}, seedTimeout, 500*time.Millisecond, "APIResourceSchema %s was never deleted", export.schema)

		persistedSchema.ObjectMeta = metav1.ObjectMeta{Name: persistedSchema.Name, Annotations: persistedSchema.Annotations}
		_, err = schemas.Create(ctx, persistedSchema, metav1.CreateOptions{})
		require.True(t, isReservedRejection(err), "creating APIResourceSchema %s again: expected to be refused, got: %v", export.schema, err)
	}

	t.Log("Verifying new bound resources can be created after the upgrade")
	createSheriff(ctx, t, dynamicClient, consumerPath, sheriffsGVR, "post-upgrade")

	t.Log("Verifying new workspaces can be created after the upgrade")
	createWorkspace(ctx, t, kcpClient, orgPath, "post-upgrade")

	if pkgs := os.Getenv(upgradeE2EPackagesEnv); pkgs != "" {
		t.Logf("Phase 4: running e2e packages against the upgraded server: %s", pkgs)
		runE2E(ctx, t, strings.Fields(pkgs), newServer.kubeconfigPath)
	}
}

// reservedExport is an APIExport owning an API kcp serves itself.
type reservedExport struct {
	name    string
	cluster logicalcluster.Name
	gvr     schema.GroupVersionResource

	// token authenticates the publisher of the APIExport, the admin when empty.
	token string
	// schema names the APIResourceSchema seeded along with the APIExport, if any.
	schema string
}

// wildcardClient returns a client for the export's resource in all logical
// clusters, through the virtual workspace of the export and as its publisher.
func (e reservedExport) wildcardClient(t *testing.T, cfg *rest.Config) dynamic.NamespaceableResourceInterface {
	t.Helper()

	vwConfig := rest.CopyConfig(cfg)
	if e.token != "" {
		vwConfig = rest.AnonymousClientConfig(cfg)
		vwConfig.BearerToken = e.token
		vwConfig.QPS = -1
	}
	vwConfig.Host += "/services/apiexport/" + e.cluster.String() + "/" + e.name
	client, err := kcpdynamic.NewForConfig(vwConfig)
	require.NoError(t, err)
	return client.Cluster(logicalcluster.Wildcard).Resource(e.gvr)
}

// reservedFixture is a reservedExport to seed and a marker object of another logical cluster.
type reservedFixture struct {
	export reservedExport
	// kind of the published API, empty when schema already exists.
	kind string
	// schema is the name of the APIResourceSchema the export references.
	schema string
	// marker is created in the other logical cluster.
	marker *unstructured.Unstructured
}

// seedReservedExports lets tenants publish APIs kcp serves itself and waits until
// the virtual workspaces of their APIExports serve a marker object of otherPath.
//
// The publishers are a cluster admin of providerPath, who owns a built-in
// API, the CRD management API and a system CRD, and an account in root
// limited to creating APIExports, who takes the APIResourceSchema kcp
// bootstraps for a system CRD into an APIExport of its own.
//
// It returns the APIExports the server accepted and skips what the server
// refuses to publish: a version that refuses cannot have persisted such an
// APIExport, so there is no upgrade path left to verify from it.
func seedReservedExports(ctx context.Context, t *testing.T, cfg *rest.Config, providerPath, otherPath logicalcluster.Path, providerCluster, otherCluster logicalcluster.Name) []reservedExport {
	t.Helper()

	kcpClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	kubeClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)
	dynamicClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err)
	rootPath := core.RootCluster.Path()

	t.Logf("Creating a cluster admin of %s and a limited APIExport publisher in root", providerPath)
	tenantToken := mintServiceAccountToken(ctx, t, kubeClient, providerPath, "reserved-publisher")
	_, err = kubeClient.Cluster(providerPath).RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "reserved-publisher"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: "default", Name: "reserved-publisher"}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	rootExport := "upgrade-owned-cache"
	rootToken := mintServiceAccountToken(ctx, t, kubeClient, rootPath, "reserved-publisher")
	_, err = kubeClient.Cluster(rootPath).RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "reserved-publisher"},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{apisv1alpha2.SchemeGroupVersion.Group},
				Resources: []string{"apiexports"},
				Verbs:     []string{"create", "get"},
			},
			{
				APIGroups:     []string{apisv1alpha2.SchemeGroupVersion.Group},
				Resources:     []string{"apiexports/content"},
				ResourceNames: []string{rootExport},
				Verbs:         []string{"get", "list", "watch"},
			},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = kubeClient.Cluster(rootPath).RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "reserved-publisher"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: "default", Name: "reserved-publisher"}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "reserved-publisher"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	newMarker := func(apiVersion, kind, namespace string, content map[string]any) *unstructured.Unstructured {
		marker := &unstructured.Unstructured{Object: content}
		marker.SetAPIVersion(apiVersion)
		marker.SetKind(kind)
		marker.SetNamespace(namespace)
		if marker.GetName() == "" {
			marker.SetName("upgrade-reserved-marker")
		}
		return marker
	}

	fixtures := []reservedFixture{
		{
			export: reservedExport{
				name:    "reserved-secrets",
				cluster: providerCluster,
				gvr:     schema.GroupVersionResource{Version: "v1", Resource: "secrets"},
				token:   tenantToken,
			},
			kind:   "Secret",
			schema: "upgrade.secrets.core",
			marker: newMarker("v1", "Secret", "default", map[string]any{}),
		},
		{
			export: reservedExport{
				name:    "reserved-crds",
				cluster: providerCluster,
				gvr:     schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"},
				token:   tenantToken,
			},
			kind:   "CustomResourceDefinition",
			schema: "upgrade.customresourcedefinitions.apiextensions.k8s.io",
			marker: newMarker("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", map[string]any{
				"metadata": map[string]any{"name": "markers.reserved.upgrade.test.kcp.io"},
				"spec": map[string]any{
					"group": "reserved.upgrade.test.kcp.io",
					"scope": "Cluster",
					"names": map[string]any{"plural": "markers", "singular": "marker", "kind": "Marker", "listKind": "MarkerList"},
					"versions": []any{
						map[string]any{
							"name":    "v1",
							"served":  true,
							"storage": true,
							"schema":  map[string]any{"openAPIV3Schema": map[string]any{"type": "object"}},
						},
					},
				},
			}),
		},
		{
			export: reservedExport{
				name:    "reserved-apiexports",
				cluster: providerCluster,
				gvr:     apisv1alpha2.SchemeGroupVersion.WithResource("apiexports"),
				token:   tenantToken,
			},
			kind:   "APIExport",
			schema: "upgrade.apiexports.apis.kcp.io",
			marker: newMarker(apisv1alpha2.SchemeGroupVersion.String(), "APIExport", "", map[string]any{}),
		},
	}

	// the APIResourceSchema kcp bootstraps in root for a system CRD
	rootSchemas, err := kcpClient.Cluster(rootPath).ApisV1alpha1().APIResourceSchemas().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	for _, rootSchema := range rootSchemas.Items {
		if rootSchema.Spec.Group != "cache.kcp.io" || rootSchema.Spec.Names.Plural != "clustercachedresources" {
			continue
		}
		version := rootSchema.Spec.Versions[0].Name
		fixtures = append(fixtures, reservedFixture{
			export: reservedExport{
				name:    rootExport,
				cluster: core.RootCluster,
				gvr:     schema.GroupVersionResource{Group: "cache.kcp.io", Version: version, Resource: "clustercachedresources"},
				token:   rootToken,
			},
			schema: rootSchema.Name,
			marker: newMarker("cache.kcp.io/"+version, "ClusterCachedResource", "", map[string]any{
				"spec": map[string]any{"group": "rbac.authorization.k8s.io", "version": "v1", "resource": "clusterroles"},
			}),
		})
		break
	}

	var seeded []reservedExport
	for _, fixture := range fixtures {
		export := fixture.export
		publisherConfig := rest.AnonymousClientConfig(cfg)
		publisherConfig.BearerToken = export.token
		publisherKcpClient, err := kcpclientset.NewForConfig(publisherConfig)
		require.NoError(t, err)
		publisherDynamicClient, err := kcpdynamic.NewForConfig(publisherConfig)
		require.NoError(t, err)
		exportPath := export.cluster.Path()

		t.Logf("Creating a %s in %s as the marker for APIExport %s", fixture.marker.GetKind(), otherPath, export.name)
		marker := fixture.marker
		_, err = dynamicClient.Cluster(otherPath).Resource(export.gvr).Namespace(marker.GetNamespace()).Create(ctx, marker, metav1.CreateOptions{})
		require.NoError(t, err, "failed to create marker %s", marker.GetKind())
		_, err = publisherDynamicClient.Cluster(otherCluster.Path()).Resource(export.gvr).Namespace(marker.GetNamespace()).Get(ctx, marker.GetName(), metav1.GetOptions{})
		require.True(t, apierrors.IsForbidden(err), "direct read of the marker %s: expected Forbidden, got: %v", marker.GetKind(), err)

		if fixture.kind != "" {
			t.Logf("Creating APIResourceSchema %s|%s", exportPath, fixture.schema)
			_, err = publisherKcpClient.Cluster(exportPath).ApisV1alpha1().APIResourceSchemas().Create(ctx, &apisv1alpha1.APIResourceSchema{
				ObjectMeta: metav1.ObjectMeta{
					Name: fixture.schema,
					// *.k8s.io groups are otherwise rejected for the missing approval
					Annotations: map[string]string{apiextensionsv1.KubeAPIApprovedAnnotation: "unapproved, experimental-only"},
					Finalizers:  []string{reservedFinalizer},
				},
				Spec: apisv1alpha1.APIResourceSchemaSpec{
					Group: export.gvr.Group,
					Names: apiextensionsv1.CustomResourceDefinitionNames{
						Plural:   export.gvr.Resource,
						Singular: strings.ToLower(fixture.kind),
						Kind:     fixture.kind,
						ListKind: fixture.kind + "List",
					},
					Scope: apiextensionsv1.ClusterScoped,
					Versions: []apisv1alpha1.APIResourceVersion{
						{
							Name:    export.gvr.Version,
							Served:  true,
							Storage: true,
							Schema:  runtime.RawExtension{Raw: []byte(`{"type":"object","x-kubernetes-preserve-unknown-fields":true}`)},
						},
					},
				},
			}, metav1.CreateOptions{})
			if isReservedRejection(err) {
				t.Logf("The previous version does not publish %s, nothing to verify for it after the upgrade: %v", export.gvr, err)
				continue
			}
			require.NoError(t, err, "failed to create APIResourceSchema %s", fixture.schema)
			export.schema = fixture.schema
		}

		t.Logf("Creating APIExport %s|%s", exportPath, export.name)
		_, err = publisherKcpClient.Cluster(exportPath).ApisV1alpha2().APIExports().Create(ctx, &apisv1alpha2.APIExport{
			ObjectMeta: metav1.ObjectMeta{
				Name:       export.name,
				Finalizers: []string{reservedFinalizer},
			},
			Spec: apisv1alpha2.APIExportSpec{
				Resources: []apisv1alpha2.ResourceSchema{
					{
						Group:  export.gvr.Group,
						Name:   export.gvr.Resource,
						Schema: fixture.schema,
						Storage: apisv1alpha2.ResourceSchemaStorage{
							CRD: &apisv1alpha2.ResourceSchemaStorageCRD{},
						},
					},
				},
			},
		}, metav1.CreateOptions{})
		if isReservedRejection(err) {
			t.Logf("The previous version does not publish %s, nothing to verify for it after the upgrade: %v", export.gvr, err)
			continue
		}
		require.NoError(t, err, "failed to create APIExport %s", export.name)

		client := export.wildcardClient(t, cfg)
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			list, err := client.List(ctx, metav1.ListOptions{})
			if err != nil {
				return false, err.Error()
			}
			for _, item := range list.Items {
				if item.GetName() == marker.GetName() && logicalcluster.From(&item) == otherCluster {
					return true, ""
				}
			}
			return false, fmt.Sprintf("marker not among %d objects", len(list.Items))
		}, seedTimeout, 500*time.Millisecond, "APIExport %s never served the marker %s before the upgrade", export.name, marker.GetKind())

		seeded = append(seeded, export)
	}

	if expected := os.Getenv(upgradeReservedExportsEnv); expected != "" {
		count, err := strconv.Atoi(expected)
		require.NoError(t, err, "%s must be a number", upgradeReservedExportsEnv)
		require.Len(t, seeded, count, "the previous version must accept %d APIExports of APIs kcp serves itself", count)
	}

	return seeded
}

// seedForgedExport creates the v1alpha2 APIExport forgedExportName in path.
// It reports false when the server refuses the annotation on a v1alpha2 APIExport.
func seedForgedExport(ctx context.Context, t *testing.T, kcpClient kcpclientset.ClusterInterface, path logicalcluster.Path) bool {
	t.Helper()

	t.Logf("Creating APIExport %s|%s with the annotation carrying resources for v1alpha1", path, forgedExportName)
	_, err := kcpClient.Cluster(path).ApisV1alpha2().APIExports().Create(ctx, &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{
			Name:        forgedExportName,
			Annotations: map[string]string{apisv1alpha2.ResourceSchemasAnnotation: forgedResourceSchemas},
		},
	}, metav1.CreateOptions{})
	if apierrors.IsForbidden(err) && strings.Contains(err.Error(), apisv1alpha2.ResourceSchemasAnnotation) {
		t.Logf("The previous version does not accept the annotation, nothing to verify for it after the upgrade: %v", err)
		return false
	}
	require.NoError(t, err, "failed to create APIExport %s", forgedExportName)
	return true
}

// seedClaimer creates the workspace "claimer" in orgPath with an APIExport
// that claims the APIExports and APIResourceSchemas of its consumers, and
// binds claimedPath to it with both claims accepted.
// It returns the logical cluster of the claiming APIExport.
func seedClaimer(ctx context.Context, t *testing.T, kcpClient kcpclientset.ClusterInterface, orgPath, claimedPath logicalcluster.Path) logicalcluster.Name {
	t.Helper()

	createWorkspace(ctx, t, kcpClient, orgPath, "claimer")
	claimer, err := kcpClient.Cluster(orgPath).TenancyV1alpha1().Workspaces().Get(ctx, "claimer", metav1.GetOptions{})
	require.NoError(t, err)
	claimerPath := orgPath.Join("claimer")

	claims := []apisv1alpha2.PermissionClaim{
		{
			GroupResource: apisv1alpha2.GroupResource{Group: apisv1alpha2.SchemeGroupVersion.Group, Resource: "apiexports"},
			Verbs:         []string{"get", "list", "watch"},
		},
		{
			GroupResource: apisv1alpha2.GroupResource{Group: apisv1alpha2.SchemeGroupVersion.Group, Resource: "apiresourceschemas"},
			Verbs:         []string{"get", "list", "watch"},
		},
	}
	t.Logf("Creating APIExport %s|claimer claiming APIExports and APIResourceSchemas", claimerPath)
	_, err = kcpClient.Cluster(claimerPath).ApisV1alpha2().APIExports().Create(ctx, &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "claimer"},
		Spec:       apisv1alpha2.APIExportSpec{PermissionClaims: claims},
	}, metav1.CreateOptions{})
	require.NoError(t, err, "failed to create the claiming APIExport")

	binding := &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "claimer"},
		Spec: apisv1alpha2.APIBindingSpec{
			Reference: apisv1alpha2.BindingReference{
				Export: &apisv1alpha2.ExportBindingReference{
					Path: claimerPath.String(),
					Name: "claimer",
				},
			},
		},
	}
	for _, claim := range claims {
		binding.Spec.PermissionClaims = append(binding.Spec.PermissionClaims, apisv1alpha2.AcceptablePermissionClaim{
			ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
				PermissionClaim: claim,
				Selector:        apisv1alpha2.PermissionClaimSelector{MatchAll: true},
			},
			State: apisv1alpha2.ClaimAccepted,
		})
	}
	t.Logf("Creating APIBinding %s|claimer accepting the claims", claimedPath)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kcpClient.Cluster(claimedPath).ApisV1alpha2().APIBindings().Create(ctx, binding, metav1.CreateOptions{})
		return err == nil || apierrors.IsAlreadyExists(err), fmt.Sprintf("error creating APIBinding: %v", err)
	}, seedTimeout, 500*time.Millisecond, "failed to bind %s to the claiming APIExport", claimedPath)

	return logicalcluster.Name(claimer.Spec.Cluster)
}

// claimedExports returns the views of the claiming APIExport in
// claimerCluster on the APIs it claims.
func claimedExports(claimerCluster logicalcluster.Name) []reservedExport {
	return []reservedExport{
		{
			name:    "claimer",
			cluster: claimerCluster,
			gvr:     apisv1alpha2.SchemeGroupVersion.WithResource("apiexports"),
		},
		{
			name:    "claimer",
			cluster: claimerCluster,
			gvr:     apisv1alpha1.SchemeGroupVersion.WithResource("apiresourceschemas"),
		},
	}
}

// namesIn returns the names of the objects of cluster listed through the
// virtual workspace of the export.
func (e reservedExport) namesIn(ctx context.Context, t *testing.T, cfg *rest.Config, cluster logicalcluster.Name) (sets.Set[string], error) {
	t.Helper()

	list, err := e.wildcardClient(t, cfg).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	names := sets.New[string]()
	for _, item := range list.Items {
		if logicalcluster.From(&item) == cluster {
			names.Insert(item.GetName())
		}
	}
	return names, nil
}

// mintServiceAccountToken creates the ServiceAccount name in the default
// namespace of path and returns a token for it.
func mintServiceAccountToken(ctx context.Context, t *testing.T, kubeClient kcpkubernetesclientset.ClusterInterface, path logicalcluster.Path, name string) string {
	t.Helper()

	var token string
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kubeClient.Cluster(path).CoreV1().ServiceAccounts("default").Create(ctx, &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: name},
		}, metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return false, err.Error()
		}
		request, err := kubeClient.Cluster(path).CoreV1().ServiceAccounts("default").CreateToken(ctx, name, &authenticationv1.TokenRequest{}, metav1.CreateOptions{})
		if err != nil {
			return false, err.Error()
		}
		token = request.Status.Token
		return true, ""
	}, seedTimeout, 500*time.Millisecond, "failed to mint a token for ServiceAccount %s|default/%s", path, name)

	return token
}

// isReservedRejection reports whether err is the refusal to publish an API kcp serves itself.
// The refusal carries no cause of its own, only its message tells it from other Forbidden errors.
func isReservedRejection(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "is served by kcp itself")
}

// kcpProcess is a minimal external kcp server runner. Unlike the SDK test
// fixture it does not monitor the server's health endpoints for the lifetime
// of the test, which allows stopping the server mid-test without failing it.
type kcpProcess struct {
	phase          string
	kubeconfigPath string
	host           string
	cmd            *exec.Cmd
	done           chan struct{}
	stopOnce       sync.Once
}

// startKcp starts the given kcp binary against dataDir and waits for it to
// become ready.
//
// All phases share dataDir/admin.kubeconfig: kcp persists only the hash of
// the shard-admin token in the root directory and recovers the token itself
// from the existing kubeconfig on restart, so the file must survive across
// phases. kcp rewrites it with the current server address early during
// startup; previousHost guards against reading the previous phase's stale
// copy before that happens.
func startKcp(ctx context.Context, t *testing.T, binary, phase, dataDir, artifactDir, previousHost string) *kcpProcess {
	t.Helper()

	securePort, err := kcptestingserver.GetFreePort(t)
	require.NoError(t, err)
	etcdClientPort, err := kcptestingserver.GetFreePort(t)
	require.NoError(t, err)
	etcdPeerPort, err := kcptestingserver.GetFreePort(t)
	require.NoError(t, err)

	kubeconfigPath := filepath.Join(dataDir, "admin.kubeconfig")
	args := []string{
		"start",
		"--root-directory", dataDir,
		"--secure-port", securePort,
		"--embedded-etcd-client-port", etcdClientPort,
		"--embedded-etcd-peer-port", etcdPeerPort,
		"--kubeconfig-path", kubeconfigPath,
		"--bind-address", "127.0.0.1",
		"--v=2",
	}

	t.Logf("running: %s %s", binary, strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, binary, args...)
	// Run the server in its own process group so stopping it terminates any
	// children as well.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	logFile, err := os.Create(filepath.Join(artifactDir, "kcp-"+phase+".log"))
	require.NoError(t, err, "failed to create log file")
	t.Cleanup(func() { logFile.Close() })
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	require.NoError(t, cmd.Start(), "failed to start kcp (%s)", phase)

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	s := &kcpProcess{
		phase:          phase,
		kubeconfigPath: kubeconfigPath,
		cmd:            cmd,
		done:           done,
	}

	readyCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	// Wait until this server instance has (re)written the kubeconfig, i.e.
	// until it names a host different from the previous phase's server.
	var restConfig *rest.Config
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		clientConfig, err := kcptestingserver.LoadKubeConfig(kubeconfigPath, "shard-base")
		if err != nil {
			return false, err.Error()
		}
		cfg, err := clientConfig.ClientConfig()
		if err != nil {
			return false, err.Error()
		}
		if cfg.Host == previousHost {
			return false, fmt.Sprintf("kubeconfig still points at the previous server %s", previousHost)
		}
		restConfig = cfg
		return true, ""
	}, 5*time.Minute, 250*time.Millisecond, "kcp (%s) never wrote its kubeconfig, see %s", phase, logFile.Name())

	require.NoError(t, kcptestingserver.WaitForReady(readyCtx, restConfig), "kcp (%s) never became ready, see %s", phase, logFile.Name())
	t.Logf("kcp (%s) is ready at %s", phase, restConfig.Host)
	s.host = restConfig.Host

	return s
}

// baseConfig returns a rest.Config for the "base" context of the server's
// kubeconfig, with client-side throttling disabled.
func (k *kcpProcess) baseConfig(ctx context.Context, t *testing.T) *rest.Config {
	t.Helper()

	return k.contextConfig(ctx, t, "base")
}

// shardAdminConfig returns a rest.Config for the "shard-base" context of the
// server's kubeconfig, a member of system:masters that may address all
// logical clusters at once.
func (k *kcpProcess) shardAdminConfig(ctx context.Context, t *testing.T) *rest.Config {
	t.Helper()

	return k.contextConfig(ctx, t, "shard-base")
}

// contextConfig returns a rest.Config for the given context of the server's
// kubeconfig, with client-side throttling disabled.
func (k *kcpProcess) contextConfig(ctx context.Context, t *testing.T, kubeconfigContext string) *rest.Config {
	t.Helper()

	loadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	clientConfig, err := kcptestingserver.WaitLoadKubeConfig(loadCtx, k.kubeconfigPath, kubeconfigContext)
	require.NoError(t, err, "failed to load kubeconfig for kcp (%s)", k.phase)
	restConfig, err := clientConfig.ClientConfig()
	require.NoError(t, err)
	restConfig.QPS = -1
	return restConfig
}

// stop terminates the server with SIGTERM and waits for it to exit, so that
// the etcd data directory is released cleanly before a next phase reuses it.
func (k *kcpProcess) stop(t *testing.T) {
	t.Helper()

	k.stopOnce.Do(func() {
		if k.cmd.Process == nil {
			return
		}
		// Signal the whole process group, mirroring the SDK test fixture.
		if err := syscall.Kill(-k.cmd.Process.Pid, syscall.SIGTERM); err != nil {
			t.Logf("failed to send SIGTERM to kcp (%s): %v", k.phase, err)
		}
		select {
		case <-k.done:
			t.Logf("kcp (%s) shut down", k.phase)
		case <-time.After(2 * time.Minute):
			_ = syscall.Kill(-k.cmd.Process.Pid, syscall.SIGKILL)
			<-k.done
			t.Fatalf("kcp (%s) did not shut down within timeout, killed", k.phase)
		}
	})
}

func createWorkspace(ctx context.Context, t *testing.T, client kcpclientset.ClusterInterface, parent logicalcluster.Path, name string) {
	t.Helper()

	t.Logf("Creating workspace %s|%s", parent, name)
	_, err := client.Cluster(parent).TenancyV1alpha1().Workspaces().Create(ctx, &tenancyv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	}, metav1.CreateOptions{})
	require.NoError(t, err, "failed to create workspace %s|%s", parent, name)
	waitWorkspaceReady(ctx, t, client, parent, name)
}

// createSheriff creates a Sheriff instance in the default namespace of the
// given logical cluster. Bound CRDs are served asynchronously, so creation is
// retried until the resource is available.
func createSheriff(ctx context.Context, t *testing.T, client kcpdynamic.ClusterInterface, path logicalcluster.Path, gvr schema.GroupVersionResource, name string) {
	t.Helper()

	t.Logf("Creating %s %s|default/%s", gvr, path, name)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := client.Cluster(path).Resource(gvr).Namespace("default").Create(ctx, &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": gvr.Group + "/" + gvr.Version,
				"kind":       "Sheriff",
				"metadata":   map[string]any{"name": name},
			},
		}, metav1.CreateOptions{})
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	}, seedTimeout, 500*time.Millisecond, "failed to create sheriff %s|default/%s", path, name)
}

func waitWorkspaceReady(ctx context.Context, t *testing.T, client kcpclientset.ClusterInterface, parent logicalcluster.Path, name string) {
	t.Helper()

	kcptestinghelpers.Eventually(t, func() (bool, string) {
		ws, err := client.Cluster(parent).TenancyV1alpha1().Workspaces().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		return ws.Status.Phase == corev1alpha1.LogicalClusterPhaseReady, fmt.Sprintf("phase: %s", ws.Status.Phase)
	}, seedTimeout, 500*time.Millisecond, "workspace %s|%s never became ready", parent, name)
}

// runE2E runs the given e2e test packages against the upgraded server via the
// shared external server mode of the e2e framework.
func runE2E(ctx context.Context, t *testing.T, packages []string, kubeconfigPath string) {
	t.Helper()

	repoDir, err := kcptestinghelpers.RepositoryDir()
	require.NoError(t, err, "failed to determine repository dir")

	args := append([]string{"test"}, packages...)
	args = append(args, "-args", "--kcp-kubeconfig", kubeconfigPath)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = repoDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	t.Logf("running: go %s", strings.Join(args, " "))
	require.NoError(t, cmd.Run(), "e2e tests failed against the upgraded server")
}
