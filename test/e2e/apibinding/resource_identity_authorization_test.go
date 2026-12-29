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
	"net/url"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"

	"github.com/kcp-dev/kcp/config/helpers"
	"github.com/kcp-dev/kcp/test/e2e/fixtures/wildwest/apis/wildwest"
	wildwestv1alpha1 "github.com/kcp-dev/kcp/test/e2e/fixtures/wildwest/apis/wildwest/v1alpha1"
	wildwestclientset "github.com/kcp-dev/kcp/test/e2e/fixtures/wildwest/client/clientset/versioned/cluster"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestResourceIdentityAuthorization verifies that a resource addressed with an APIExport identity (<resource>:<identity>) is authorized like the resource itself.
func TestResourceIdentityAuthorization(t *testing.T) {
	t.Parallel()
	framework.Suite(t, "control-plane")

	const (
		exportName          = "today-cowboys"
		unverifiedName      = "unverified"
		statusProtectedName = "status-protected"
		cowboyName          = "protected"
	)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)
	user1Cfg := framework.StaticTokenUserConfig("user-1", rest.CopyConfig(cfg))

	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)
	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err)
	user1DynamicClusterClient, err := kcpdynamic.NewForConfig(user1Cfg)
	require.NoError(t, err)
	// Only system:masters passes the maximal permission policy and the system CRD status protection.
	masterKcpClusterClient, err := kcpclientset.NewForConfig(server.RootShardSystemMasterBaseConfig(t))
	require.NoError(t, err)
	masterWildwestClusterClient, err := wildwestclientset.NewForConfig(server.RootShardSystemMasterBaseConfig(t))
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithRootShard(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithRootShard())
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithRootShard())
	consumerCluster := logicalcluster.Name(consumerWorkspace.Spec.Cluster)

	t.Logf("Export cowboys from %q with a maximal permission policy that only permits get and list", providerPath)
	for _, wsPath := range []logicalcluster.Path{providerPath, consumerPath} {
		mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(kcpClusterClient.Cluster(wsPath).Discovery()))
		err = helpers.CreateResourceFromFS(t.Context(), dynamicClusterClient.Cluster(wsPath), mapper, nil, "apiresourceschema_cowboys.yaml", testFiles)
		require.NoError(t, err)
	}
	cowboysExport := func(name string) *apisv1alpha2.APIExport {
		return &apisv1alpha2.APIExport{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: apisv1alpha2.APIExportSpec{
				Resources: []apisv1alpha2.ResourceSchema{
					{
						Name:   "cowboys",
						Group:  wildwest.GroupName,
						Schema: "today.cowboys.wildwest.dev",
						Storage: apisv1alpha2.ResourceSchemaStorage{
							CRD: &apisv1alpha2.ResourceSchemaStorageCRD{},
						},
					},
				},
			},
		}
	}
	clusterRole, clusterRoleBinding := createClusterRoleAndBindings("read-cowboys", "apis.kcp.io:binding:system:authenticated", "Group", wildwest.GroupName, "cowboys", "", []string{"get", "list"})
	_, err = kubeClusterClient.Cluster(providerPath).RbacV1().ClusterRoles().Create(t.Context(), clusterRole, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = kubeClusterClient.Cluster(providerPath).RbacV1().ClusterRoleBindings().Create(t.Context(), clusterRoleBinding, metav1.CreateOptions{})
	require.NoError(t, err)
	export := cowboysExport(exportName)
	export.Spec.MaximalPermissionPolicy = &apisv1alpha2.MaximalPermissionPolicy{Local: &apisv1alpha2.LocalAPIExportPolicy{}}
	_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), export, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Logf("Bind cowboys into %q and make user-1 its admin", consumerPath)
	framework.AdmitWorkspaceAccess(t.Context(), t, kubeClusterClient, orgPath, []string{"user-1"}, nil, false)
	framework.AdmitWorkspaceAccess(t.Context(), t, kubeClusterClient, consumerPath, []string{"user-1"}, nil, true)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Create(t.Context(), &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "cowboys"},
			Spec: apisv1alpha2.APIBindingSpec{
				Reference: apisv1alpha2.BindingReference{
					Export: &apisv1alpha2.ExportBindingReference{
						Path: providerPath.String(),
						Name: exportName,
					},
				},
			},
		}, metav1.CreateOptions{})
		return err == nil, fmt.Sprintf("error creating APIBinding: %v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100)
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.InitialBindingCompleted))
	binding, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, binding.Status.BoundResources, 1)
	identity := binding.Status.BoundResources[0].Schema.IdentityHash
	require.NotEmpty(t, identity)

	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := masterWildwestClusterClient.Cluster(consumerPath).WildwestV1alpha1().Cowboys("default").Create(t.Context(), &wildwestv1alpha1.Cowboy{
			ObjectMeta: metav1.ObjectMeta{Name: cowboyName},
		}, metav1.CreateOptions{})
		return err == nil || apierrors.IsAlreadyExists(err), fmt.Sprintf("error creating cowboy: %v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100)

	t.Logf("Create APIExports in %q whose identity cannot be verified", consumerPath)
	// One export per subtest: once an identity hash is set, admission forbids changing it,
	// which is indistinguishable from the status protection under test.
	for _, name := range []string{unverifiedName, statusProtectedName} {
		unverified := cowboysExport(name)
		unverified.Spec.Identity = &apisv1alpha2.Identity{
			SecretRef: &corev1.SecretReference{
				Namespace: "default",
				Name:      "missing",
			},
		}
		_, err = kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIExports().Create(t.Context(), unverified, metav1.CreateOptions{})
		require.NoError(t, err)
		kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
			return kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIExports().Get(t.Context(), name, metav1.GetOptions{})
		}, kcptestinghelpers.IsNot(apisv1alpha2.APIExportIdentityValid).WithReason(apisv1alpha2.IdentityVerificationFailedReason))
	}

	cowboysGVR := wildwestv1alpha1.SchemeGroupVersion.WithResource("cowboys")
	withSuffix := func(gvr schema.GroupVersionResource, suffix string) schema.GroupVersionResource {
		gvr.Resource += suffix
		return gvr
	}
	// writes are the write verbs and encodings of the resource and its status.
	writes := func(t *testing.T, gvr schema.GroupVersionResource, namespace, name string) map[string]func(ctx context.Context, client dynamic.ResourceInterface) error {
		t.Helper()
		obj, err := dynamicClusterClient.Cluster(consumerPath).Resource(gvr).Namespace(namespace).Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err)
		applied := fmt.Sprintf(`{"apiVersion":%q,"kind":%q,"metadata":{"name":%q},"status":{"identityHash":"4711"}}`, obj.GetAPIVersion(), obj.GetKind(), name)
		merge := `{"status":{"identityHash":"4711"}}`
		jsonPatch := `[{"op":"add","path":"/status/identityHash","value":"4711"}]`
		patch := func(patchType types.PatchType, data string, subresources ...string) func(ctx context.Context, client dynamic.ResourceInterface) error {
			return func(ctx context.Context, client dynamic.ResourceInterface) error {
				_, err := client.Patch(ctx, name, patchType, []byte(data), metav1.PatchOptions{FieldManager: "test"}, subresources...)
				return err
			}
		}
		return map[string]func(ctx context.Context, client dynamic.ResourceInterface) error{
			"update status": func(ctx context.Context, client dynamic.ResourceInterface) error {
				_, err := client.UpdateStatus(ctx, obj, metav1.UpdateOptions{})
				return err
			},
			"merge patch status":       patch(types.MergePatchType, merge, "status"),
			"json patch status":        patch(types.JSONPatchType, jsonPatch, "status"),
			"server-side apply status": patch(types.ApplyPatchType, applied, "status"),
			"update": func(ctx context.Context, client dynamic.ResourceInterface) error {
				_, err := client.Update(ctx, obj, metav1.UpdateOptions{})
				return err
			},
			"merge patch":       patch(types.MergePatchType, `{"metadata":{"labels":{"test":"test"}}}`),
			"json patch":        patch(types.JSONPatchType, `[{"op":"add","path":"/metadata/labels","value":{"test":"test"}}]`),
			"server-side apply": patch(types.ApplyPatchType, applied),
			"delete": func(ctx context.Context, client dynamic.ResourceInterface) error {
				return client.Delete(ctx, name, metav1.DeleteOptions{})
			},
			"delete collection": func(ctx context.Context, client dynamic.ResourceInterface) error {
				return client.DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{})
			},
			"create with the same content": func(ctx context.Context, client dynamic.ResourceInterface) error {
				_, err := client.Create(ctx, obj, metav1.CreateOptions{})
				return err
			},
		}
	}

	// Regression test: the maximal permission policy of the export was skipped
	// for a resource addressed with the identity, leaving only the consumer's RBAC.
	t.Run("Verify that the maximal permission policy applies to a resource addressed with its identity", func(t *testing.T) {
		t.Parallel()

		plain := user1DynamicClusterClient.Cluster(consumerPath).Resource(cowboysGVR).Namespace("default")
		t.Logf("Wait until user-1 may get but not write cowboys")
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			if _, err := plain.Get(t.Context(), cowboyName, metav1.GetOptions{}); err != nil {
				return false, fmt.Sprintf("error getting cowboy: %v", err)
			}
			err := plain.Delete(t.Context(), cowboyName, metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}})
			return apierrors.IsForbidden(err), fmt.Sprintf("expected deleting the cowboy to be forbidden: %v", err)
		}, wait.ForeverTestTimeout, time.Millisecond*100)

		for _, suffix := range []string{"", ":" + identity} {
			client := user1DynamicClusterClient.Cluster(consumerPath).Resource(withSuffix(cowboysGVR, suffix)).Namespace("default")

			cowboy, err := client.Get(t.Context(), cowboyName, metav1.GetOptions{})
			require.NoError(t, err, "expected get of cowboys%s to be permitted", suffix)
			require.Equal(t, cowboyName, cowboy.GetName())
			cowboys, err := client.List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err, "expected list of cowboys%s to be permitted", suffix)
			require.Len(t, cowboys.Items, 1)
			_, err = client.Watch(t.Context(), metav1.ListOptions{})
			require.Truef(t, apierrors.IsForbidden(err), "expected watch of cowboys%s to be forbidden: %v", suffix, err)

			for name, write := range writes(t, cowboysGVR, "default", cowboyName) {
				err := write(t.Context(), client)
				require.Truef(t, apierrors.IsForbidden(err), "expected %s of cowboys%s to be forbidden: %v", name, suffix, err)
			}
		}
	})

	// Regression test: the status of APIExports and APIBindings was writable
	// for a resource addressed with any identity, e.g. apiexports:unused/status.
	t.Run("Verify that the status of system CRDs is protected for a resource addressed with an identity", func(t *testing.T) {
		t.Parallel()

		for _, gvr := range []schema.GroupVersionResource{
			apisv1alpha1.SchemeGroupVersion.WithResource("apiexports"),
			apisv1alpha2.SchemeGroupVersion.WithResource("apiexports"),
			apisv1alpha1.SchemeGroupVersion.WithResource("apibindings"),
			apisv1alpha2.SchemeGroupVersion.WithResource("apibindings"),
		} {
			name := "cowboys"
			if gvr.Resource == "apiexports" {
				name = statusProtectedName
			}

			t.Logf("Wait until user-1 may read %s", gvr)
			kcptestinghelpers.Eventually(t, func() (bool, string) {
				_, err := user1DynamicClusterClient.Cluster(consumerPath).Resource(gvr).Get(t.Context(), name, metav1.GetOptions{})
				return err == nil, fmt.Sprintf("error getting %s: %v", gvr.Resource, err)
			}, wait.ForeverTestTimeout, time.Millisecond*100)

			for _, suffix := range []string{"", ":unused", ":" + identity} {
				client := user1DynamicClusterClient.Cluster(consumerPath).Resource(withSuffix(gvr, suffix))
				for operation, write := range writes(t, gvr, "", name) {
					if !strings.HasSuffix(operation, "status") {
						continue
					}
					err := write(t.Context(), client)
					require.Truef(t, apierrors.IsForbidden(err), "expected %s of %s%s to be forbidden: %v", operation, gvr, suffix, err)
				}
			}
		}
	})

	t.Run("Verify that an identity is rejected where it does not select a bound resource", func(t *testing.T) {
		t.Parallel()

		cowboys := user1DynamicClusterClient.Cluster(consumerPath).Resource(cowboysGVR).Namespace("default")
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := cowboys.Get(t.Context(), cowboyName, metav1.GetOptions{})
			return err == nil, fmt.Sprintf("error getting cowboy: %v", err)
		}, wait.ForeverTestTimeout, time.Millisecond*100)

		// Without the ConfigMap a not found error says nothing about the identity.
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := user1DynamicClusterClient.Cluster(consumerPath).Resource(corev1.SchemeGroupVersion.WithResource("configmaps")).Namespace("default").Get(t.Context(), "kube-root-ca.crt", metav1.GetOptions{})
			return err == nil, fmt.Sprintf("error getting configmap: %v", err)
		}, wait.ForeverTestTimeout, time.Millisecond*100)

		for name, test := range map[string]struct {
			gvr       schema.GroupVersionResource
			namespace string
			name      string
			rejected  func(error) bool
		}{
			"identity of another export":       {withSuffix(cowboysGVR, ":"+strings.Repeat("0", 64)), "default", cowboyName, apierrors.IsNotFound},
			"empty identity":                   {withSuffix(cowboysGVR, ":"), "default", cowboyName, apierrors.IsBadRequest},
			"more than one identity":           {withSuffix(cowboysGVR, ":"+identity+":"+identity), "default", cowboyName, apierrors.IsBadRequest},
			"system CRD":                       {withSuffix(apisv1alpha2.SchemeGroupVersion.WithResource("apiexports"), ":"+identity), "", unverifiedName, apierrors.IsNotFound},
			"built-in resource":                {withSuffix(corev1.SchemeGroupVersion.WithResource("namespaces"), ":"+identity), "", "default", apierrors.IsNotFound},
			"built-in resource of a namespace": {withSuffix(corev1.SchemeGroupVersion.WithResource("configmaps"), ":"+identity), "default", "kube-root-ca.crt", apierrors.IsNotFound},
		} {
			_, err := user1DynamicClusterClient.Cluster(consumerPath).Resource(test.gvr).Namespace(test.namespace).Get(t.Context(), test.name, metav1.GetOptions{})
			require.Truef(t, test.rejected(err), "expected get with %s to be rejected: %v", name, err)
		}
	})

	// Regression test: the virtual workspace of an export served the resources of
	// the identity in its status, although the export does not hold the identity secret.
	t.Run("Verify that the virtual workspace does not serve an export with an unverified identity", func(t *testing.T) {
		t.Parallel()

		t.Logf("Wait for the virtual workspace of the provider to serve the cowboy")
		var providerURL string
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			slice, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha1().APIExportEndpointSlices().Get(t.Context(), exportName, metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("error getting APIExportEndpointSlice: %v", err)
			}
			var found bool
			providerURL, found, err = framework.VirtualWorkspaceURL(t.Context(), kcpClusterClient, consumerWorkspace, framework.ExportVirtualWorkspaceURLs(slice))
			return found, fmt.Sprintf("waiting for the virtual workspace URL: %v", err)
		}, wait.ForeverTestTimeout, time.Millisecond*100)
		providerCfg := rest.CopyConfig(cfg)
		providerCfg.Host = providerURL
		providerClient, err := kcpdynamic.NewForConfig(providerCfg)
		require.NoError(t, err)
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			cowboys, err := providerClient.Cluster(logicalcluster.Wildcard).Resource(cowboysGVR).List(t.Context(), metav1.ListOptions{})
			if err != nil {
				return false, fmt.Sprintf("error listing cowboys: %v", err)
			}
			return len(cowboys.Items) == 1, fmt.Sprintf("expected 1 cowboy, got %d", len(cowboys.Items))
		}, wait.ForeverTestTimeout, time.Millisecond*100)

		unverifiedURL, err := url.Parse(providerURL)
		require.NoError(t, err)
		unverifiedURL.Path = path.Join("/services/apiexport", consumerCluster.String(), unverifiedName)
		unverifiedCfg := rest.CopyConfig(user1Cfg)
		unverifiedCfg.Host = unverifiedURL.String()
		unverifiedClient, err := kcpdynamic.NewForConfig(unverifiedCfg)
		require.NoError(t, err)

		// The virtual workspace answers with an error until it knows the export.
		t.Logf("Wait for the virtual workspace to know the export without identity secret")
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := unverifiedClient.Cluster(logicalcluster.Wildcard).Resource(cowboysGVR).List(t.Context(), metav1.ListOptions{})
			return apierrors.IsNotFound(err), fmt.Sprintf("expected not found, got: %v", err)
		}, wait.ForeverTestTimeout, time.Millisecond*100)

		t.Logf("Assign the identity of the provider to the export without identity secret")
		patch := fmt.Sprintf(`{"status":{"identityHash":%q}}`, identity)
		_, err = masterKcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIExports().Patch(t.Context(), unverifiedName, types.MergePatchType, []byte(patch), metav1.PatchOptions{}, "status")
		require.NoError(t, err)

		require.Never(t, func() bool {
			_, err := unverifiedClient.Cluster(logicalcluster.Wildcard).Resource(cowboysGVR).List(t.Context(), metav1.ListOptions{})
			return !apierrors.IsNotFound(err)
		}, 10*time.Second, 500*time.Millisecond, "expected the virtual workspace not to serve cowboys for an unverified identity")

		unverified, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIExports().Get(t.Context(), unverifiedName, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, identity, unverified.Status.IdentityHash, "expected the export to still carry the unverified identity")
	})
}

// TestAPIExportIdentityRevocationStopsWatches verifies that a watch through the
// virtual workspace of an APIExport ends when the identity of the export stops being verified.
// Regression test: only new requests were rejected, while established watches kept delivering consumer objects.
func TestAPIExportIdentityRevocationStopsWatches(t *testing.T) {
	t.Parallel()
	framework.Suite(t, "control-plane")

	const exportName = "today-cowboys"

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)

	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err)
	wildwestClusterClient, err := wildwestclientset.NewForConfig(cfg)
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)

	t.Logf("Export cowboys from %q and bind them into %q", providerPath, consumerPath)
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(kcpClusterClient.Cluster(providerPath).Discovery()))
	err = helpers.CreateResourceFromFS(t.Context(), dynamicClusterClient.Cluster(providerPath), mapper, nil, "apiresourceschema_cowboys.yaml", testFiles)
	require.NoError(t, err)
	_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: exportName},
		Spec: apisv1alpha2.APIExportSpec{
			Resources: []apisv1alpha2.ResourceSchema{
				{
					Name:   "cowboys",
					Group:  wildwest.GroupName,
					Schema: "today.cowboys.wildwest.dev",
					Storage: apisv1alpha2.ResourceSchemaStorage{
						CRD: &apisv1alpha2.ResourceSchemaStorageCRD{},
					},
				},
			},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Create(t.Context(), &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "cowboys"},
			Spec: apisv1alpha2.APIBindingSpec{
				Reference: apisv1alpha2.BindingReference{
					Export: &apisv1alpha2.ExportBindingReference{
						Path: providerPath.String(),
						Name: exportName,
					},
				},
			},
		}, metav1.CreateOptions{})
		return err == nil, fmt.Sprintf("error creating APIBinding: %v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100)

	cowboys := wildwestClusterClient.Cluster(consumerPath).WildwestV1alpha1().Cowboys("default")
	createCowboy := func(name string) {
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := cowboys.Create(t.Context(), &wildwestv1alpha1.Cowboy{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
			return err == nil, fmt.Sprintf("error creating cowboy: %v", err)
		}, wait.ForeverTestTimeout, time.Millisecond*100)
	}

	t.Logf("Watch cowboys through the virtual workspace of the export")
	vwCfg := rest.CopyConfig(cfg)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		slice, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha1().APIExportEndpointSlices().Get(t.Context(), exportName, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Sprintf("error getting APIExportEndpointSlice: %v", err)
		}
		var found bool
		vwCfg.Host, found, err = framework.VirtualWorkspaceURL(t.Context(), kcpClusterClient, consumerWorkspace, framework.ExportVirtualWorkspaceURLs(slice))
		return found, fmt.Sprintf("waiting for the virtual workspace URL: %v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100)
	vwClient, err := kcpdynamic.NewForConfig(vwCfg)
	require.NoError(t, err)
	vwCowboys := vwClient.Cluster(logicalcluster.Wildcard).Resource(wildwestv1alpha1.SchemeGroupVersion.WithResource("cowboys"))
	// The apibindings of the export are served without a claim and torn down separately from its resources.
	vwBindings := vwClient.Cluster(logicalcluster.Wildcard).Resource(apisv1alpha2.SchemeGroupVersion.WithResource("apibindings"))
	openWatch := func(client dynamic.ResourceInterface) watch.Interface {
		var watcher watch.Interface
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			var err error
			watcher, err = client.Watch(t.Context(), metav1.ListOptions{})
			return err == nil, fmt.Sprintf("error watching: %v", err)
		}, wait.ForeverTestTimeout, time.Millisecond*100)
		t.Cleanup(watcher.Stop)
		return watcher
	}
	cowboyWatcher, bindingWatcher := openWatch(vwCowboys), openWatch(vwBindings)

	// next returns the labels of the next watched object, or false when the watch ended.
	next := func(watcher watch.Interface) (map[string]string, bool) {
		select {
		case event, ok := <-watcher.ResultChan():
			// The server ends a torn down watch with an error event.
			if !ok || event.Type == watch.Error {
				return nil, false
			}
			obj, isObject := event.Object.(metav1.Object)
			require.Truef(t, isObject, "unexpected watch event: %#v", event)
			return obj.GetLabels(), true
		case <-time.After(wait.ForeverTestTimeout):
			require.Fail(t, "timed out waiting for the watch")
			return nil, false
		}
	}
	const markerLabel = "e2e.test/marker"
	mark := func(marker string) {
		patch := fmt.Sprintf(`{"metadata":{"labels":{%q:%q}}}`, markerLabel, marker)
		_, err := cowboys.Patch(t.Context(), "cowboy", types.MergePatchType, []byte(patch), metav1.PatchOptions{})
		require.NoError(t, err)
		_, err = kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Patch(t.Context(), "cowboys", types.MergePatchType, []byte(patch), metav1.PatchOptions{})
		require.NoError(t, err)
	}

	// expectMarker requires both watches to stay open until they deliver the marker.
	expectMarker := func(marker string) {
		for _, watcher := range []watch.Interface{cowboyWatcher, bindingWatcher} {
			for seen := ""; seen != marker; {
				labels, open := next(watcher)
				require.Truef(t, open, "expected the watch to deliver %q while the identity is valid", marker)
				seen = labels[markerLabel]
			}
		}
	}

	createCowboy("cowboy")
	mark("before")
	expectMarker("before")

	// Regression test: every reconcile of the export replaced the apibindings definition, ending its watches.
	t.Logf("Change the export without affecting its identity")
	for _, marker := range []string{"unrelated-1", "unrelated-2", "unrelated-3"} {
		patch := fmt.Sprintf(`{"metadata":{"annotations":{"e2e.test/unrelated":%q}}}`, marker)
		_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Patch(t.Context(), exportName, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
		require.NoError(t, err)
		mark(marker)
		expectMarker(marker)
	}

	t.Logf("Point the export to a missing identity secret")
	patch := `{"spec":{"identity":{"secretRef":{"namespace":"default","name":"missing"}}}}`
	_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Patch(t.Context(), exportName, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	require.NoError(t, err)
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), exportName, metav1.GetOptions{})
	}, kcptestinghelpers.IsNot(apisv1alpha2.APIExportIdentityValid).WithReason(apisv1alpha2.IdentityVerificationFailedReason))

	t.Logf("Wait for the virtual workspace to stop serving the export")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := vwCowboys.List(t.Context(), metav1.ListOptions{})
		return apierrors.IsNotFound(err), fmt.Sprintf("expected listing cowboys to be not found: %v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100)

	mark("after")
	for _, watcher := range []watch.Interface{cowboyWatcher, bindingWatcher} {
		for open := true; open; {
			var labels map[string]string
			labels, open = next(watcher)
			require.NotEqual(t, "after", labels[markerLabel], "expected no object to be delivered after the identity verification failed")
		}
	}
}
