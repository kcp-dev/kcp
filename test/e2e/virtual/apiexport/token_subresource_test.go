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

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/utils/ptr"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"

	"github.com/kcp-dev/kcp/config/helpers"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestTokenSubresourceWithSpecThroughVW mints ServiceAccount tokens through
// the APIExport virtual workspace with a fully populated TokenRequest (TypeMeta
// and spec), both with a typed and with a dynamic client, for an APIExport that
// also exports a resource of its own.
func TestTokenSubresourceWithSpecThroughVW(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)

	kcpClients, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct kcp cluster client for server")

	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct kube cluster client for server")

	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct dynamic cluster client for server")

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerClusterName := logicalcluster.Name(consumerWorkspace.Spec.Cluster)

	t.Log("Install cowboys APIResourceSchema into provider")
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(kcpClients.Cluster(providerPath).Discovery()))
	err = helpers.CreateResourceFromFS(t.Context(), dynamicClusterClient.Cluster(providerPath), mapper, nil, "apiresourceschema_cowboys.yaml", testFiles)
	require.NoError(t, err)

	saClaim := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{Resource: "serviceaccounts"},
		Verbs:         []string{"get", "list", "watch"},
	}
	tokenClaim := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{Resource: "serviceaccounts/token"},
		Verbs:         []string{"create"},
	}

	t.Log("Create APIExport in provider exporting cowboys and claiming serviceaccounts and serviceaccounts/token")
	apiExport := &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{
			Name: "token-cowboys",
		},
		Spec: apisv1alpha2.APIExportSpec{
			Resources: []apisv1alpha2.ResourceSchema{
				{
					Name:   "cowboys",
					Group:  "wildwest.dev",
					Schema: "today.cowboys.wildwest.dev",
					Storage: apisv1alpha2.ResourceSchemaStorage{
						CRD: &apisv1alpha2.ResourceSchemaStorageCRD{},
					},
				},
			},
			PermissionClaims: []apisv1alpha2.PermissionClaim{saClaim, tokenClaim},
		},
	}
	_, err = kcpClients.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), apiExport, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Log("Bind the APIExport in consumer, accepting both claims")
	apiBinding := &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: apiExport.Name,
		},
		Spec: apisv1alpha2.APIBindingSpec{
			Reference: apisv1alpha2.BindingReference{
				Export: &apisv1alpha2.ExportBindingReference{
					Path: providerPath.String(),
					Name: apiExport.Name,
				},
			},
			PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
				{
					State: apisv1alpha2.ClaimAccepted,
					ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
						PermissionClaim: saClaim,
						Selector:        apisv1alpha2.PermissionClaimSelector{MatchAll: true},
					},
				},
				{
					State: apisv1alpha2.ClaimAccepted,
					ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
						PermissionClaim: tokenClaim,
						Selector:        apisv1alpha2.PermissionClaimSelector{MatchAll: true},
					},
				},
			},
		},
	}
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kcpClients.Cluster(consumerPath).ApisV1alpha2().APIBindings().Create(t.Context(), apiBinding, metav1.CreateOptions{})
		return err == nil, fmt.Sprintf("error creating APIBinding: %v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100)

	t.Log("Create a ServiceAccount in the consumer")
	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "token-sa",
			Namespace: "default",
		},
	}
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kubeClusterClient.Cluster(consumerPath).CoreV1().ServiceAccounts("default").Create(t.Context(), sa, metav1.CreateOptions{})
		return err == nil || apierrors.IsAlreadyExists(err), fmt.Sprintf("error creating ServiceAccount: %v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100)

	t.Log("Wait for the VW URL in the APIExportEndpointSlice")
	vwCfg := rest.CopyConfig(cfg)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		apiExportEndpointSlice, err := kcpClients.Cluster(providerPath).ApisV1alpha1().APIExportEndpointSlices().Get(t.Context(), apiExport.Name, metav1.GetOptions{})
		if kcptestinghelpers.TolerateOrFail(t, err, apierrors.IsNotFound) {
			return false, fmt.Sprintf("waiting on APIExportEndpointSlice to be available %v", err.Error())
		}
		var found bool
		vwCfg.Host, found, err = framework.VirtualWorkspaceURL(t.Context(), cfg, consumerWorkspace, framework.ExportVirtualWorkspaceURLs(apiExportEndpointSlice))
		if err != nil {
			return false, fmt.Sprintf("error getting VW URL: %v", err)
		}
		return found, fmt.Sprintf("waiting for virtual workspace URLs to be available: %v", apiExportEndpointSlice.Status.APIExportEndpoints)
	}, wait.ForeverTestTimeout, time.Millisecond*100)

	vwKubeClient, err := kcpkubernetesclientset.NewForConfig(vwCfg)
	require.NoError(t, err)
	vwDynamicClient, err := kcpdynamic.NewForConfig(vwCfg)
	require.NoError(t, err)

	t.Log("Wait until the ServiceAccount is visible through the VW")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().ServiceAccounts("default").Get(t.Context(), sa.Name, metav1.GetOptions{})
		return err == nil, fmt.Sprintf("error getting ServiceAccount through VW: %v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100)

	expectedUser := fmt.Sprintf("system:serviceaccount:%s:%s", sa.Namespace, sa.Name)
	verifyToken := func(t *testing.T, token string) {
		t.Helper()
		require.NotEmpty(t, token, "expected a token")

		saClient, err := kcpkubernetesclientset.NewForConfig(framework.ConfigWithToken(token, server.BaseConfig(t)))
		require.NoError(t, err)
		review, err := saClient.Cluster(consumerPath).AuthenticationV1().SelfSubjectReviews().Create(t.Context(), &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
		require.NoError(t, err, "token should authenticate against the consumer workspace")
		require.Equal(t, expectedUser, review.Status.UserInfo.Username)
	}

	t.Run("typed client", func(t *testing.T) {
		t.Parallel()

		trResponse, err := vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().ServiceAccounts("default").CreateToken(t.Context(), sa.Name, &authenticationv1.TokenRequest{
			Spec: authenticationv1.TokenRequestSpec{
				ExpirationSeconds: ptr.To[int64](3600),
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err, "error minting token with typed client through VW")
		verifyToken(t, trResponse.Status.Token)
	})

	t.Run("typed client with protobuf content type", func(t *testing.T) {
		t.Parallel()

		// controller-runtime clients send built-in types as protobuf by default.
		protoCfg := rest.CopyConfig(vwCfg)
		protoCfg.ContentType = runtime.ContentTypeProtobuf
		protoCfg.AcceptContentTypes = runtime.ContentTypeProtobuf + "," + runtime.ContentTypeJSON
		protoClient, err := kcpkubernetesclientset.NewForConfig(protoCfg)
		require.NoError(t, err)
		trResponse, err := protoClient.Cluster(consumerClusterName.Path()).CoreV1().ServiceAccounts("default").CreateToken(t.Context(), sa.Name, &authenticationv1.TokenRequest{
			Spec: authenticationv1.TokenRequestSpec{
				ExpirationSeconds: ptr.To[int64](3600),
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err, "error minting token with protobuf typed client through VW")
		verifyToken(t, trResponse.Status.Token)
	})

	t.Run("dynamic client", func(t *testing.T) {
		t.Parallel()

		tokenRequest := &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion": "authentication.k8s.io/v1",
				"kind":       "TokenRequest",
				"metadata": map[string]interface{}{
					"name":      sa.Name,
					"namespace": sa.Namespace,
				},
				"spec": map[string]interface{}{
					"expirationSeconds": int64(3600),
				},
			},
		}
		saGVR := schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}
		result, err := vwDynamicClient.Cluster(consumerClusterName.Path()).Resource(saGVR).Namespace("default").Create(t.Context(), tokenRequest, metav1.CreateOptions{}, "token")
		require.NoError(t, err, "error minting token with dynamic client through VW")
		require.Equal(t, "TokenRequest", result.GetKind())
		var typedResult authenticationv1.TokenRequest
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(result.Object, &typedResult))
		verifyToken(t, typedResult.Status.Token)
	})
}
