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
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	kcpclusterclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"
	kcptestingserver "github.com/kcp-dev/sdk/testing/server"

	"github.com/kcp-dev/kcp/config/helpers"
	"github.com/kcp-dev/kcp/test/e2e/fixtures/apifixtures"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestAPIExportPermissionClaimsLegacyIdentity runs a kcp server with the
// IdentityAgnosticPermissionClaims feature gate OFF (the default) and checks
// the legacy permission claim model end to end:
//
//   - a claim on another APIExport's resource names that export's identity
//     hash and is served through the claiming APIExport's virtual workspace
//     without any "claim" RBAC grant in the producer workspace;
//   - a claim on a non-built-in resource without an identity hash is rejected
//     by APIExport admission.
func TestAPIExportPermissionClaimsLegacyIdentity(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.SerialSuite)

	gates := strings.ReplaceAll(framework.TestFeatureGates, "IdentityAgnosticPermissionClaims=true", "IdentityAgnosticPermissionClaims=false")
	require.Contains(t, gates, "IdentityAgnosticPermissionClaims=false", "the e2e feature gates must list IdentityAgnosticPermissionClaims")

	server := kcptesting.PrivateKcpServer(t,
		kcptesting.WithDefaultTokenAuthFile(t),
		kcptestingserver.WithCustomArguments("--feature-gates="+gates),
	)
	ctx := t.Context()
	cfg := server.BaseConfig(t)

	kcpClusterClient, err := kcpclusterclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct kcp cluster client for server")
	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct dynamic cluster client for server")

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	producerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithName("producer"))
	claimerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithName("claimer"))
	consumerPath, consumer := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithName("consumer"))
	consumerClusterPath := logicalcluster.Name(consumer.Spec.Cluster).Path()

	t.Logf("Create the sheriffs producer in %s", producerPath)
	apifixtures.CreateSheriffsSchemaAndExport(ctx, t, producerPath, kcpClusterClient, "wild.wild.west", "legacy identity producer")
	sheriffsIdentity := waitForExportIdentity(t, kcpClusterClient, producerPath, "wild.wild.west")

	t.Logf("Install the cowboys APIResourceSchema into the claimer %s", claimerPath)
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(kcpClusterClient.Cluster(claimerPath).Discovery()))
	require.NoError(t, helpers.CreateResourceFromFS(ctx, dynamicClusterClient.Cluster(claimerPath), mapper, nil, "apiresourceschema_cowboys.yaml", testFiles))

	cowboysResources := []apisv1alpha2.ResourceSchema{
		{
			Name:   "cowboys",
			Group:  "wildwest.dev",
			Schema: "today.cowboys.wildwest.dev",
			Storage: apisv1alpha2.ResourceSchemaStorage{
				CRD: &apisv1alpha2.ResourceSchemaStorageCRD{},
			},
		},
	}

	t.Logf("A claim on a non-built-in resource without an identity hash is rejected by admission")
	_, err = kcpClusterClient.Cluster(claimerPath).ApisV1alpha2().APIExports().Create(ctx, &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "no-identity-claimer"},
		Spec: apisv1alpha2.APIExportSpec{
			Resources: cowboysResources,
			PermissionClaims: []apisv1alpha2.PermissionClaim{
				{
					GroupResource: apisv1alpha2.GroupResource{Group: "wild.wild.west", Resource: "sheriffs"},
					Verbs:         []string{"*"},
				},
			},
		},
	}, metav1.CreateOptions{})
	require.Error(t, err, "a non-built-in claim without identityHash must be rejected when the gate is off")
	require.Contains(t, err.Error(), "identityHash is required", "unexpected rejection reason: %v", err)

	t.Logf("Create the claiming cowboys APIExport, claiming sheriffs with the producer's identity hash")
	sheriffsClaim := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{Group: "wild.wild.west", Resource: "sheriffs"},
		IdentityHash:  sheriffsIdentity,
		Verbs:         []string{"*"},
	}
	_, err = kcpClusterClient.Cluster(claimerPath).ApisV1alpha2().APIExports().Create(ctx, &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: cowboysExportName},
		Spec: apisv1alpha2.APIExportSpec{
			Resources:        cowboysResources,
			PermissionClaims: []apisv1alpha2.PermissionClaim{sheriffsClaim},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err, "error creating the claiming APIExport")

	t.Logf("Bind the consumer %s to the sheriffs producer and create a sheriff", consumerPath)
	apifixtures.BindToExport(ctx, t, producerPath, "wild.wild.west", consumerPath, kcpClusterClient)
	createLegacySheriff(ctx, t, dynamicClusterClient, consumerPath, "wild.wild.west", "legacy-sheriff")

	t.Logf("Bind the consumer to the claiming APIExport and accept the sheriffs claim")
	apifixtures.BindToExport(ctx, t, claimerPath, cowboysExportName, consumerPath, kcpClusterClient)
	acceptAllClaims(t, kcpClusterClient, consumerPath, cowboysExportName)

	kcptestinghelpers.Eventually(t, func() (bool, string) {
		binding, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(ctx, cowboysExportName, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		for _, claim := range binding.Status.AppliedPermissionClaims {
			if claim.Group == "wild.wild.west" && claim.Resource == "sheriffs" && claim.IdentityHash == sheriffsIdentity {
				return true, ""
			}
		}
		return false, fmt.Sprintf("sheriffs claim not applied yet: %#v", binding.Status.AppliedPermissionClaims)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "the sheriffs claim was never applied")

	t.Logf("Wait for the claiming APIExport's virtual workspace URL")
	vwCfg := rest.CopyConfig(cfg)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		slice, err := kcpClusterClient.Cluster(claimerPath).ApisV1alpha1().APIExportEndpointSlices().Get(ctx, cowboysExportName, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Sprintf("error getting APIExportEndpointSlice: %v", err)
		}
		urls := framework.ExportVirtualWorkspaceURLs(slice)
		var found bool
		vwCfg.Host, found, err = framework.VirtualWorkspaceURL(ctx, cfg, consumer, urls)
		if err != nil {
			return false, fmt.Sprintf("error getting virtual workspace URL: %v", err)
		}
		return found, fmt.Sprintf("waiting for virtual workspace URLs to be available: %v", urls)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	vwClient, err := kcpdynamic.NewForConfig(vwCfg)
	require.NoError(t, err)
	sheriffsGVR := schema.GroupVersionResource{Group: "wild.wild.west", Version: "v1", Resource: "sheriffs"}

	t.Logf("The sheriff is listed through the claiming virtual workspace (wildcard), without any claim RBAC grant")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		list, err := vwClient.Resource(sheriffsGVR).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, fmt.Sprintf("error wildcard listing sheriffs: %v", err)
		}
		for _, item := range list.Items {
			if item.GetName() == "legacy-sheriff" {
				return true, ""
			}
		}
		return false, fmt.Sprintf("legacy-sheriff not in wildcard list of %d items", len(list.Items))
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "the claimed sheriff was never listed through the virtual workspace")

	t.Logf("The sheriff is listed and readable per cluster through the claiming virtual workspace")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		list, err := vwClient.Cluster(consumerClusterPath).Resource(sheriffsGVR).Namespace("default").List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, fmt.Sprintf("error listing sheriffs in %s: %v", consumerClusterPath, err)
		}
		if len(list.Items) != 1 || list.Items[0].GetName() != "legacy-sheriff" {
			return false, fmt.Sprintf("expected [legacy-sheriff], got %d items", len(list.Items))
		}
		if _, err := vwClient.Cluster(consumerClusterPath).Resource(sheriffsGVR).Namespace("default").Get(ctx, "legacy-sheriff", metav1.GetOptions{}); err != nil {
			return false, fmt.Sprintf("error getting legacy-sheriff: %v", err)
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "the claimed sheriff was never served per cluster through the virtual workspace")
}

// createLegacySheriff creates a sheriff in the given workspace, retrying until
// the bound CRD is served.
func createLegacySheriff(ctx context.Context, t *testing.T, dynamicClusterClient kcpdynamic.ClusterInterface, clusterPath logicalcluster.Path, group, name string) {
	t.Helper()

	sheriffsGVR := schema.GroupVersionResource{Group: group, Resource: "sheriffs", Version: "v1"}
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		if _, err := dynamicClusterClient.Cluster(clusterPath).Resource(sheriffsGVR).Namespace("default").Create(ctx, &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion": group + "/v1",
				"kind":       "Sheriff",
				"metadata": map[string]interface{}{
					"name": name,
				},
			},
		}, metav1.CreateOptions{}); err != nil {
			return false, fmt.Sprintf("failed to create Sheriff %s|%s: %v", clusterPath, name, err)
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "error creating Sheriff %s|%s", clusterPath, name)
}
