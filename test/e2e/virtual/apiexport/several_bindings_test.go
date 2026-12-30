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
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"

	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestAPIBindingPermissionClaimsSeveralBindings validates that the permission claims of several APIBindings to one APIExport add up without combining the verbs of one with the selector of another.
func TestAPIBindingPermissionClaimsSeveralBindings(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)
	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)

	const exportName, userName = "claims-only", "several-bindings-provider"
	userCfg := server.ClientCAUserConfig(t, rest.CopyConfig(cfg), userName)
	userClient, err := kcpkubernetesclientset.NewForConfig(userCfg)
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	framework.AdmitWorkspaceAccess(t.Context(), t, kubeClusterClient, providerPath, []string{userName}, nil, false)
	admit(t, kubeClusterClient.Cluster(providerPath), "content", userName, "User", []string{"*"}, "apis.kcp.io", "apiexports/content", exportName)

	secretsClaim := apisv1alpha2.GroupResource{Resource: "secrets"}
	_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: exportName},
		Spec: apisv1alpha2.APIExportSpec{
			PermissionClaims: []apisv1alpha2.PermissionClaim{{GroupResource: secretsClaim, Verbs: []string{"*"}}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	selectedLabels := map[string]string{"readable": "yes"}
	createAll := apisv1alpha2.ScopedPermissionClaim{
		PermissionClaim: apisv1alpha2.PermissionClaim{GroupResource: secretsClaim, Verbs: []string{"create"}},
		Selector:        apisv1alpha2.PermissionClaimSelector{MatchAll: true},
	}
	readSelected := apisv1alpha2.ScopedPermissionClaim{
		PermissionClaim: apisv1alpha2.PermissionClaim{GroupResource: secretsClaim, Verbs: []string{"get", "list", "watch"}},
		Selector:        apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: selectedLabels}},
	}

	// bind creates an APIBinding per claim, named a, b and so on, and returns a client
	// of the provider for the virtual workspace of the APIExport.
	bind := func(t *testing.T, consumerPath logicalcluster.Path, consumerWorkspace *tenancyv1alpha1.Workspace, claims ...apisv1alpha2.ScopedPermissionClaim) kcpkubernetesclientset.ClusterInterface {
		t.Helper()

		bindings := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings()
		for i, claim := range claims {
			bindingName := string(rune('a' + i))
			kcptestinghelpers.Eventually(t, func() (bool, string) {
				_, err := bindings.Create(t.Context(), &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{Name: bindingName},
					Spec: apisv1alpha2.APIBindingSpec{
						Reference:        apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Path: providerPath.String(), Name: exportName}},
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{{ScopedPermissionClaim: claim, State: apisv1alpha2.ClaimAccepted}},
					},
				}, metav1.CreateOptions{})
				return err == nil, fmt.Sprintf("error creating APIBinding: %v", err)
			}, wait.ForeverTestTimeout, 100*time.Millisecond)
			kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
				return bindings.Get(t.Context(), bindingName, metav1.GetOptions{})
			}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsApplied))
		}

		vwCfg := rest.CopyConfig(userCfg)
		vwCfg.Host = vwURL(t, kcpClusterClient, cfg, providerPath, exportName, consumerWorkspace, consumerPath)
		vwClient, err := kcpkubernetesclientset.NewForConfig(vwCfg)
		require.NoError(t, err)
		return vwClient
	}

	for name, order := range map[string]struct {
		claims      []apisv1alpha2.ScopedPermissionClaim
		readBinding string
	}{
		"create first": {claims: []apisv1alpha2.ScopedPermissionClaim{createAll, readSelected}, readBinding: "b"},
		"read first":   {claims: []apisv1alpha2.ScopedPermissionClaim{readSelected, createAll}, readBinding: "a"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
			consumer := logicalcluster.Name(consumerWorkspace.Spec.Cluster)

			for _, secret := range []*corev1.Secret{
				{ObjectMeta: metav1.ObjectMeta{Name: "selected", Labels: selectedLabels}},
				{ObjectMeta: metav1.ObjectMeta{Name: "unselected"}},
			} {
				_, err := kubeClusterClient.Cluster(consumerPath).CoreV1().Secrets("default").Create(t.Context(), secret, metav1.CreateOptions{})
				require.NoError(t, err)
			}

			bindings := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings()
			vwClient := bind(t, consumerPath, consumerWorkspace, order.claims...)
			secrets := vwClient.Cluster(consumer.Path()).CoreV1().Secrets("default")

			_, err := userClient.Cluster(consumer.Path()).CoreV1().Secrets("default").Get(t.Context(), "unselected", metav1.GetOptions{})
			require.True(t, apierrors.IsForbidden(err), "provider must not have direct access to the consumer: %v", err)

			kcptestinghelpers.Eventually(t, func() (bool, string) {
				_, err := secrets.Get(t.Context(), "selected", metav1.GetOptions{})
				return err == nil, fmt.Sprintf("error: %v", err)
			}, wait.ForeverTestTimeout, 100*time.Millisecond, "selected secret must be readable")
			_, err = secrets.Get(t.Context(), "unselected", metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "unselected secret must not be readable: %v", err)

			_, err = secrets.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "created"}}, metav1.CreateOptions{})
			require.NoError(t, err, "accepted create must stay functional")
			created, err := kubeClusterClient.Cluster(consumerPath).CoreV1().Secrets("default").Get(t.Context(), "created", metav1.GetOptions{})
			require.NoError(t, err)
			require.NotContains(t, created.Labels, "readable", "creating a secret must not select it for the read claim")
			_, err = secrets.Get(t.Context(), "created", metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "created secret must not be readable: %v", err)
			err = secrets.Delete(t.Context(), "unselected", metav1.DeleteOptions{})
			require.True(t, apierrors.IsForbidden(err), "no claim grants delete: %v", err)

			wildcardSecrets := vwClient.CoreV1().Secrets()
			names := func(list *corev1.SecretList) []string {
				found := sets.New[string]()
				for _, secret := range list.Items {
					if logicalcluster.From(&secret) == consumer {
						found.Insert(secret.Name)
					}
				}
				return sets.List(found)
			}
			list, err := secrets.List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Equal(t, []string{"selected"}, names(list), "list in the workspace")
			list, err = wildcardSecrets.List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Equal(t, []string{"selected"}, names(list), "wildcard list")

			watcher, err := secrets.Watch(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			t.Cleanup(watcher.Stop)
			wildcardWatcher, err := wildcardSecrets.Watch(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			t.Cleanup(wildcardWatcher.Stop)
			for _, secret := range []*corev1.Secret{
				{ObjectMeta: metav1.ObjectMeta{Name: "unselected-fresh"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "selected-fresh", Labels: selectedLabels}},
			} {
				_, err := kubeClusterClient.Cluster(consumerPath).CoreV1().Secrets("default").Create(t.Context(), secret, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			for route, watcher := range map[string]watch.Interface{"workspace": watcher, "wildcard": wildcardWatcher} {
				seen := sets.New[string]()
				timeout := time.After(wait.ForeverTestTimeout)
				for !seen.Has("selected-fresh") {
					select {
					case event, ok := <-watcher.ResultChan():
						require.True(t, ok, "%s watch closed", route)
						secret, ok := event.Object.(*corev1.Secret)
						require.True(t, ok, "%s watch: unexpected event %v: %v", route, event.Type, event.Object)
						if logicalcluster.From(secret) == consumer {
							seen.Insert(secret.Name)
						}
					case <-timeout:
						require.Fail(t, "timed out waiting for watch event", "%s watch, seen %v", route, sets.List(seen))
					}
				}
				require.Equal(t, []string{"selected", "selected-fresh"}, sets.List(seen), "%s watch", route)
			}

			t.Logf("Deleting the APIBinding granting the read revokes only the read")
			require.NoError(t, bindings.Delete(t.Context(), order.readBinding, metav1.DeleteOptions{}))
			kcptestinghelpers.Eventually(t, func() (bool, string) {
				_, err := secrets.Get(t.Context(), "selected", metav1.GetOptions{})
				return apierrors.IsForbidden(err), fmt.Sprintf("error: %v", err)
			}, wait.ForeverTestTimeout, 100*time.Millisecond, "read must be revoked")
			_, err = secrets.List(t.Context(), metav1.ListOptions{})
			require.True(t, apierrors.IsForbidden(err), "list must be revoked: %v", err)
			_, err = secrets.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "created-later"}}, metav1.CreateOptions{})
			require.NoError(t, err, "accepted create must stay functional")
		})
	}

	t.Run("same verbs with different selectors", func(t *testing.T) {
		t.Parallel()

		consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
		consumer := logicalcluster.Name(consumerWorkspace.Spec.Cluster)
		consumerSecrets := kubeClusterClient.Cluster(consumerPath).CoreV1().Secrets("default")

		alsoLabels := map[string]string{"also-readable": "yes"}
		for name, labels := range map[string]map[string]string{
			"readable":      selectedLabels,
			"also-readable": alsoLabels,
			"both":          {"readable": "yes", "also-readable": "yes"},
			"moved":         selectedLabels,
			"neither":       nil,
		} {
			_, err := consumerSecrets.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}, metav1.CreateOptions{})
			require.NoError(t, err)
		}

		readAlso := *readSelected.DeepCopy()
		readAlso.Selector = apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: alsoLabels}}
		vwClient := bind(t, consumerPath, consumerWorkspace, readSelected, readAlso)
		secrets := vwClient.Cluster(consumer.Path()).CoreV1().Secrets("default")

		eventuallyListed := func(expected ...string) {
			t.Helper()
			kcptestinghelpers.Eventually(t, func() (bool, string) {
				list, err := secrets.List(t.Context(), metav1.ListOptions{})
				if err != nil {
					return false, err.Error()
				}
				wildcardList, err := vwClient.CoreV1().Secrets().List(t.Context(), metav1.ListOptions{})
				if err != nil {
					return false, err.Error()
				}
				listed, wildcardListed := []string{}, []string{}
				for _, secret := range list.Items {
					listed = append(listed, secret.Name)
				}
				for _, secret := range wildcardList.Items {
					if logicalcluster.From(&secret) == consumer {
						wildcardListed = append(wildcardListed, secret.Name)
					}
				}
				slices.Sort(listed)
				slices.Sort(wildcardListed)
				return slices.Equal(expected, listed) && slices.Equal(expected, wildcardListed), fmt.Sprintf("listed %v, wildcard %v", listed, wildcardListed)
			}, wait.ForeverTestTimeout, 100*time.Millisecond, "expected %v", expected)
		}
		eventuallyListed("also-readable", "both", "moved", "readable")
		for _, name := range []string{"also-readable", "both", "moved", "readable"} {
			_, err := secrets.Get(t.Context(), name, metav1.GetOptions{})
			require.NoError(t, err)
		}
		_, err := secrets.Get(t.Context(), "neither", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "secret selected by neither claim must not be readable: %v", err)

		t.Logf("A secret moving from one selector to the other stays watched")
		options := metav1.ListOptions{FieldSelector: "metadata.name=moved"}
		watcher, err := secrets.Watch(t.Context(), options)
		require.NoError(t, err)
		t.Cleanup(watcher.Stop)
		_, err = consumerSecrets.Patch(t.Context(), "moved", types.MergePatchType, []byte(`{"metadata":{"labels":{"readable":null,"also-readable":"yes"}}}`), metav1.PatchOptions{})
		require.NoError(t, err)
		timeout := time.After(wait.ForeverTestTimeout)
		for moved := false; !moved; {
			select {
			case event, ok := <-watcher.ResultChan():
				require.True(t, ok, "watch closed")
				require.Contains(t, []watch.EventType{watch.Added, watch.Modified}, event.Type, "secret must stay watched: %v", event.Object)
				moved = event.Object.(*corev1.Secret).Labels["also-readable"] == "yes"
			case <-timeout:
				require.Fail(t, "timed out waiting for the moved secret")
			}
		}

		t.Logf("Deleting one APIBinding keeps what the other one selects")
		require.NoError(t, kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Delete(t.Context(), "a", metav1.DeleteOptions{}))
		eventuallyListed("also-readable", "both", "moved")
		_, err = secrets.Get(t.Context(), "readable", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "secret only the deleted APIBinding selected must not be readable: %v", err)
	})
}
