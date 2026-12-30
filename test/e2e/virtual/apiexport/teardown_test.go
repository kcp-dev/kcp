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
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"

	wildwestclientset "github.com/kcp-dev/kcp/test/e2e/fixtures/wildwest/client/clientset/versioned/cluster"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestAPIBindingPermissionClaimsTeardown verifies that a provider keeps the accepted permission claims of a deleting
// APIBinding until it finalized the instances of the bound resources, and loses them afterwards.
//
// This is a vital check for real-world use cases. When a consumer binds
// a providers' API they may consume resources via the provider (e.g.
// VMs, databases, ...).
// When the provider deletes the APIBinding (or the entire workspace)
// the provider must be able to gracefully teardown consumed resources.
//
// For that the claims of an APIBinding must be valid until the provider
// is done cleaning up and release the resource.
func TestAPIBindingPermissionClaimsTeardown(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)
	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)
	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err)
	wildwestClusterClient, err := wildwestclientset.NewForConfig(cfg)
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumer := logicalcluster.Name(consumerWorkspace.Spec.Cluster)

	claims := []apisv1alpha2.PermissionClaim{
		{GroupResource: apisv1alpha2.GroupResource{Resource: "secrets"}, Verbs: []string{"*"}},
		{GroupResource: apisv1alpha2.GroupResource{Resource: "configmaps"}, Verbs: []string{"*"}},
	}
	setUpServiceProvider(t, dynamicClusterClient, kcpClusterClient, false, providerPath, cfg, claims)
	bindConsumerToProvider(t, consumerPath, providerPath, kcpClusterClient, cfg, permissionClaimsToAcceptable(claims)...)
	bindings := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings()
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return bindings.Get(t.Context(), "cowboys", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsApplied))

	vwCfg := rest.CopyConfig(cfg)
	vwCfg.Host = vwURL(t, kcpClusterClient, cfg, providerPath, "today-cowboys", consumerWorkspace, consumerPath)
	vwKubeClient, err := kcpkubernetesclientset.NewForConfig(vwCfg)
	require.NoError(t, err)
	vwWildwestClient, err := wildwestclientset.NewForConfig(vwCfg)
	require.NoError(t, err)

	const finalizer = "e2e.kcp.io/provider"
	consumerSecrets := kubeClusterClient.Cluster(consumerPath).CoreV1().Secrets("default")
	providerSecrets := vwKubeClient.Cluster(consumer.Path()).CoreV1().Secrets("default")
	providerConfigMaps := vwKubeClient.Cluster(consumer.Path()).CoreV1().ConfigMaps("default")
	providerCowboys := vwWildwestClient.Cluster(consumer.Path()).WildwestV1alpha1().Cowboys("default")

	t.Logf("The consumer creates a cowboy the provider has to finalize")
	cowboy := newCowboy("default", "torn-down")
	cowboy.Finalizers = []string{finalizer}
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := wildwestClusterClient.Cluster(consumerPath).WildwestV1alpha1().Cowboys("default").Create(t.Context(), cowboy, metav1.CreateOptions{})
		return err == nil, fmt.Sprintf("error: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	t.Logf("The provider creates objects for it through its claims")
	for _, name := range []string{"cleaned-up", "left-behind"} {
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := providerSecrets.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
			return err == nil, fmt.Sprintf("error: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)
	}
	_, err = providerConfigMaps.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "claimed"}}, metav1.CreateOptions{})
	require.NoError(t, err)

	eventuallyListed := func(name string) {
		t.Helper()
		listed := func(secrets []corev1.Secret) bool {
			return slices.ContainsFunc(secrets, func(secret corev1.Secret) bool {
				return secret.Name == name && logicalcluster.From(&secret) == consumer
			})
		}
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			list, err := providerSecrets.List(t.Context(), metav1.ListOptions{})
			if err != nil {
				return false, err.Error()
			}
			wildcardList, err := vwKubeClient.CoreV1().Secrets().List(t.Context(), metav1.ListOptions{})
			if err != nil {
				return false, err.Error()
			}
			return listed(list.Items) && listed(wildcardList.Items), fmt.Sprintf("%d in the workspace, %d through the wildcard", len(list.Items), len(wildcardList.Items))
		}, wait.ForeverTestTimeout, 100*time.Millisecond, "secret %s must be listed", name)
	}
	eventuallyListed("cleaned-up")

	t.Logf("The consumer deletes the APIBinding, which waits for the cowboy")
	require.NoError(t, bindings.Delete(t.Context(), "cowboys", metav1.DeleteOptions{}))
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		binding, err := bindings.Get(t.Context(), "cowboys", metav1.GetOptions{})
		require.NoError(t, err)
		reason := conditions.GetReason(binding, apisv1alpha2.BindingResourceDeleteSuccess)
		return reason == "SomeFinalizersRemain", fmt.Sprintf("reason %q", reason)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	// Also shows that the controller labeling claimed objects processed the deleting APIBinding,
	// which used to withdraw all claims.
	t.Logf("The consumer can still revoke a claim")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		binding, err := bindings.Get(t.Context(), "cowboys", metav1.GetOptions{})
		require.NoError(t, err)
		for i := range binding.Spec.PermissionClaims {
			if binding.Spec.PermissionClaims[i].Resource == "configmaps" {
				binding.Spec.PermissionClaims[i].State = apisv1alpha2.ClaimRejected
			}
		}
		_, err = bindings.Update(t.Context(), binding, metav1.UpdateOptions{})
		return err == nil, fmt.Sprintf("error: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		configMap, err := kubeClusterClient.Cluster(consumerPath).CoreV1().ConfigMaps("default").Get(t.Context(), "claimed", metav1.GetOptions{})
		require.NoError(t, err)
		return !hasPermissionClaimLabel(configMap.Labels), fmt.Sprintf("labels: %v", configMap.Labels)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "rejected claim must be withdrawn")
	_, err = providerConfigMaps.Get(t.Context(), "claimed", metav1.GetOptions{})
	require.Error(t, err, "rejected claim must not grant anything")

	t.Logf("The provider keeps its access to the objects it has to clean up")
	eventuallyListed("cleaned-up")
	_, err = providerSecrets.Get(t.Context(), "cleaned-up", metav1.GetOptions{})
	require.NoError(t, err)
	_, err = providerSecrets.Patch(t.Context(), "cleaned-up", types.MergePatchType, []byte(`{"metadata":{"annotations":{"e2e.example/cleanup":"started"}}}`), metav1.PatchOptions{})
	require.NoError(t, err)
	_, err = consumerSecrets.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "created-during-teardown"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	eventuallyListed("created-during-teardown")

	t.Logf("The provider cleans up and finalizes the cowboy")
	require.NoError(t, providerSecrets.Delete(t.Context(), "cleaned-up", metav1.DeleteOptions{}))

	t.Logf("The provider removes its Secret claim while the cowboy still holds deletion open")
	exports := kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports()
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		export, err := exports.Get(t.Context(), "today-cowboys", metav1.GetOptions{})
		require.NoError(t, err)
		export.Spec.PermissionClaims = slices.DeleteFunc(export.Spec.PermissionClaims, func(claim apisv1alpha2.PermissionClaim) bool {
			return claim.Resource == "secrets"
		})
		_, err = exports.Update(t.Context(), export, metav1.UpdateOptions{})
		return err == nil, fmt.Sprintf("error: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	kcptestinghelpers.Eventually(t, func() (bool, string) {
		binding, err := bindings.Get(t.Context(), "cowboys", metav1.GetOptions{})
		require.NoError(t, err)
		return len(binding.Status.AppliedPermissionClaims) == 0, fmt.Sprintf("applied claims: %v", binding.Status.AppliedPermissionClaims)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "removed claims must be withdrawn before finalizing the cowboy")

	for _, name := range []string{"left-behind", "created-during-teardown"} {
		secret, err := consumerSecrets.Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err)
		require.False(t, hasPermissionClaimLabel(secret.Labels), "clearing applied claims must imply label removal: %v", secret.Labels)
	}

	_, err = providerCowboys.Patch(t.Context(), "torn-down", types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`), metav1.PatchOptions{})
	require.NoError(t, err)

	t.Logf("The APIBinding is gone and the claims with it")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		binding, err := bindings.Get(t.Context(), "cowboys", metav1.GetOptions{})
		if err != nil {
			return apierrors.IsNotFound(err), err.Error()
		}
		return false, fmt.Sprintf("conditions: %v", binding.Status.Conditions)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "APIBinding must be deleted once the cowboy is finalized")
	for _, name := range []string{"left-behind", "created-during-teardown"} {
		secret, err := consumerSecrets.Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err)
		require.False(t, hasPermissionClaimLabel(secret.Labels), "claim labels of secret %s must not outlive the APIBinding: %v", name, secret.Labels)
	}
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := providerSecrets.Get(t.Context(), "left-behind", metav1.GetOptions{})
		return apierrors.IsForbidden(err), fmt.Sprintf("error: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "provider must lose its access")

	t.Logf("Restoring the Secret claim must not expose Secrets from the deleted APIBinding")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		export, err := exports.Get(t.Context(), "today-cowboys", metav1.GetOptions{})
		require.NoError(t, err)
		export.Spec.PermissionClaims = claims
		_, err = exports.Update(t.Context(), export, metav1.UpdateOptions{})
		return err == nil, fmt.Sprintf("error: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	kcptestinghelpers.Eventually(t, func() (bool, string) {
		list, err := vwKubeClient.CoreV1().Secrets().List(t.Context(), metav1.ListOptions{})
		if err != nil {
			return false, err.Error()
		}
		for _, secret := range list.Items {
			require.NotEqual(t, consumer, logicalcluster.From(&secret), "restored claim exposed Secret %s through the wildcard endpoint", secret.Name)
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "the restored Secret API must serve an empty wildcard list")
}
