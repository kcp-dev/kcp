/*
Copyright 2023 The kcp Authors.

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
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpkubernetesinformers "github.com/kcp-dev/client-go/informers"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/apis/v1alpha2/permissionclaims"
	"github.com/kcp-dev/sdk/apis/core"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"

	"github.com/kcp-dev/kcp/test/e2e/fixtures/apifixtures"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

func TestBinding(t *testing.T) {
	t.Parallel()
	framework.Suite(t, "control-plane")

	server := kcptesting.SharedKcpServer(t)

	t.Logf("Creating two service workspaces and a consumer workspace")
	org, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	serviceWorkspacePath, _ := kcptesting.NewWorkspaceFixture(t, server, org, kcptesting.WithName("service"))
	restrictedWorkspacePath, _ := kcptesting.NewWorkspaceFixture(t, server, org, kcptesting.WithName("restricted-service"))
	consumerWorkspacePath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, org, kcptesting.WithName("consumer"))
	cfg := server.BaseConfig(t)

	kubeClient, err := kcpkubernetesclientset.NewForConfig(rest.CopyConfig(cfg))
	require.NoError(t, err)
	kcpClient, err := kcpclientset.NewForConfig(rest.CopyConfig(cfg))
	require.NoError(t, err)

	t.Logf("Giving service user admin access to service-provider and consumer workspace")
	serviceProviderUser := server.ClientCAUserConfig(t, rest.CopyConfig(cfg), "service-provider")
	framework.AdmitWorkspaceAccess(t.Context(), t, kubeClient, serviceWorkspacePath, []string{"service-provider"}, nil, true)
	framework.AdmitWorkspaceAccess(t.Context(), t, kubeClient, consumerWorkspacePath, []string{"service-provider"}, nil, true)

	t.Logf("Creating 'api-manager' APIExport in service-provider workspace with apibindings permission claim")
	require.NoError(t, apply(t, serviceWorkspacePath, cfg,
		&apisv1alpha2.APIExport{
			ObjectMeta: metav1.ObjectMeta{Name: "api-manager"},
			Spec: apisv1alpha2.APIExportSpec{
				PermissionClaims: []apisv1alpha2.PermissionClaim{
					{
						GroupResource: apisv1alpha2.GroupResource{
							Group:    "apis.kcp.io",
							Resource: "apibindings",
						},
						Verbs: []string{"*"},
					},
				},
			},
		},
	))
	t.Logf("Creating APIExport in restricted workspace without anybody allowed to bind")
	require.NoError(t, apply(t, restrictedWorkspacePath, cfg,
		&apisv1alpha2.APIExport{
			ObjectMeta: metav1.ObjectMeta{Name: "restricted-service"},
			Spec:       apisv1alpha2.APIExportSpec{},
		},
	))

	t.Logf("Binding to 'api-manager' APIExport succeeds because service-provider user is admin in 'service-provider' workspace")
	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		err = apply(t, consumerWorkspacePath, serviceProviderUser,
			&apisv1alpha2.APIBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "api-manager"},
				Spec: apisv1alpha2.APIBindingSpec{
					PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
						{
							ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
								PermissionClaim: apisv1alpha2.PermissionClaim{
									GroupResource: apisv1alpha2.GroupResource{
										Group:    "apis.kcp.io",
										Resource: "apibindings",
									},
									Verbs: []string{"*"},
								},
								Selector: apisv1alpha2.PermissionClaimSelector{
									MatchAll: true,
								},
							},
							State: apisv1alpha2.ClaimAccepted,
						},
					},
					Reference: apisv1alpha2.BindingReference{
						Export: &apisv1alpha2.ExportBindingReference{
							Name: "api-manager",
							Path: serviceWorkspacePath.String(),
						},
					},
				},
			},
		)
		if err != nil {
			return false, fmt.Sprintf("Waiting on binding 'api-manager' export: %v", err.Error())
		}
		return true, ""
	}, wait.ForeverTestTimeout, 1000*time.Millisecond, "waiting on binding 'api-manager' export")

	t.Logf("Binding directly to 'restricted-service' APIExport should be forbidden")
	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		err = apply(t, consumerWorkspacePath, serviceProviderUser,
			&apisv1alpha2.APIBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "should-fail"},
				Spec: apisv1alpha2.APIBindingSpec{
					Reference: apisv1alpha2.BindingReference{
						Export: &apisv1alpha2.ExportBindingReference{
							Name: "restricted-service",
							Path: restrictedWorkspacePath.String(),
						},
					},
				},
			},
		)
		require.Error(t, err)
		want := "unable to create APIBinding: no permission to bind to export"
		if got := err.Error(); !strings.Contains(got, want) {
			return false, fmt.Sprintf("Waiting on binding to 'restricted-service' to fail because of 'bind' permissions: want %q, got %q", want, got)
		}
		return true, ""
	}, wait.ForeverTestTimeout, 1000*time.Millisecond, "waiting on binding to 'restricted-service' to fail because of 'bind' permissions")

	t.Logf("Waiting for 'api-manager' APIExport virtual workspace URL")
	serviceProviderVirtualWorkspaceConfig := rest.CopyConfig(serviceProviderUser)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		apiExportEndpointSlice, err := kcpClient.Cluster(serviceWorkspacePath).ApisV1alpha1().APIExportEndpointSlices().Get(t.Context(), "api-manager", metav1.GetOptions{})
		if kcptestinghelpers.TolerateOrFail(t, err, kerrors.IsNotFound) {
			return false, fmt.Sprintf("waiting on APIExportEndpointSlice to be available %v", err.Error())
		}
		var found bool
		serviceProviderVirtualWorkspaceConfig.Host, found, err = framework.VirtualWorkspaceURL(t.Context(), kcpClient, consumerWorkspace, framework.ExportVirtualWorkspaceURLs(apiExportEndpointSlice))
		require.NoError(t, err)
		return found, fmt.Sprintf("waiting for virtual workspace URLs to be available: %v", apiExportEndpointSlice.Status.APIExportEndpoints)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "waiting on virtual workspace to be ready")

	t.Logf("Binding to 'restricted-service' APIExport through 'api-manager' APIExport virtual workspace is forbidden")
	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		err = apply(t, logicalcluster.Name(consumerWorkspace.Spec.Cluster).Path(), serviceProviderVirtualWorkspaceConfig,
			&apisv1alpha2.APIBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "should-fail"},
				Spec: apisv1alpha2.APIBindingSpec{
					Reference: apisv1alpha2.BindingReference{
						Export: &apisv1alpha2.ExportBindingReference{
							Name: "restricted-service",
							Path: restrictedWorkspacePath.String(),
						},
					},
				},
			},
		)
		require.Error(t, err)
		want := "unable to create APIBinding: no permission to bind to export"
		if got := err.Error(); !strings.Contains(got, want) {
			return false, fmt.Sprintf("Waiting on binding to 'restricted-service' APIExport fail because it is forbidden: want %q, got %q", want, got)
		}
		return true, ""
	}, wait.ForeverTestTimeout, 1000*time.Millisecond, "waiting on binding to 'restricted-service' APIExport to fail because it is forbidden")

	t.Logf("Giving service-provider 'bind' access to 'restricted-service' APIExport")
	require.NoError(t, apply(t, restrictedWorkspacePath, cfg,
		&rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "restricted-service:bind"},
			Rules: []rbacv1.PolicyRule{
				{
					APIGroups: []string{"apis.kcp.io"},
					Resources: []string{"apiexports"},
					Verbs:     []string{"bind"},
					ResourceNames: []string{
						"restricted-service",
					},
				},
			},
		},
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "service-provider:restricted-service:bind"},
			Subjects: []rbacv1.Subject{
				{
					Kind: "User",
					Name: "service-provider",
				},
			},
			RoleRef: rbacv1.RoleRef{
				APIGroup: "rbac.authorization.k8s.io",
				Kind:     "ClusterRole",
				Name:     "restricted-service:bind",
			},
		},
	))

	t.Logf("Binding to 'restricted-service' APIExport through 'api-manager' APIExport virtual workspace succeeds, proving that the service provider identity is used through the APIExport virtual workspace")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		err := apply(t, logicalcluster.Name(consumerWorkspace.Spec.Cluster).Path(), serviceProviderVirtualWorkspaceConfig,
			&apisv1alpha2.APIBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "should-not-fail"},
				Spec: apisv1alpha2.APIBindingSpec{
					Reference: apisv1alpha2.BindingReference{
						Export: &apisv1alpha2.ExportBindingReference{
							Name: "restricted-service",
							Path: restrictedWorkspacePath.String(),
						},
					},
				},
			},
		)
		if err != nil {
			return false, fmt.Sprintf("waiting on being able to bind: %v", err.Error())
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "waiting on being able to bind")
}

func TestAPIBindingPermissionClaimsVerbs(t *testing.T) {
	t.Parallel()
	framework.Suite(t, "control-plane")

	server := kcptesting.SharedKcpServer(t)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerClusterName := logicalcluster.Name(consumerWorkspace.Spec.Cluster)

	cfg := server.BaseConfig(t)

	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct kcp cluster client for server")

	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct dynamic cluster client for server")

	apifixtures.CreateSheriffsSchemaAndExport(t.Context(), t, providerPath, kcpClusterClient, "wild.wild.west", "board the wanderer")

	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), "wild.wild.west", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.APIExportIdentityValid), "could not wait for APIExport to be valid with identity hash")

	sheriffExport, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), "wild.wild.west", metav1.GetOptions{})
	require.NoError(t, err)
	identityHash := sheriffExport.Status.IdentityHash

	t.Logf("Found identity hash: %v", identityHash)
	apifixtures.BindToExport(t.Context(), t, providerPath, "wild.wild.west", consumerPath, kcpClusterClient)

	pcModifiers := []func([]apisv1alpha2.PermissionClaim){
		readonlyVerbsForResource("", "secrets", ""),
		readwriteVerbsForResource("", "configmaps", ""),
	}
	permissionClaims := defaultPermissionsClaims(identityHash, pcModifiers...)

	t.Logf("set up service provider with permission claims")
	setUpServiceProvider(t, dynamicClusterClient, kcpClusterClient, false, providerPath, cfg, permissionClaims)

	t.Logf("Set up binding")
	bindConsumerToProvider(t, consumerPath, providerPath, kcpClusterClient, cfg, permissionClaimsToAcceptable(permissionClaims)...)

	t.Logf("Validate that the permission claims are valid")
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsValid), "unable to see valid claims")
	binding, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
	require.NoError(t, err)
	if !reflect.DeepEqual(permissionClaims, binding.Status.ExportPermissionClaims) {
		require.Emptyf(t, cmp.Diff(permissionClaims, binding.Status.ExportPermissionClaims), "ExportPermissionClaims incorrect")
	}

	t.Logf("Validate that the permission claims were all applied")
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsApplied), "unable to see claims applied")

	t.Logf("Waiting for APIExport to have a virtual workspace URL for the bound workspace %q", consumerPath)
	apiExportVWCfg := rest.CopyConfig(cfg)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		apiExportEndpointSlice, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha1().APIExportEndpointSlices().Get(t.Context(), "today-cowboys", metav1.GetOptions{})
		if kcptestinghelpers.TolerateOrFail(t, err, kerrors.IsNotFound) {
			return false, fmt.Sprintf("waiting on APIExportEndpointSlice to be available %v", err.Error())
		}
		var found bool
		apiExportVWCfg.Host, found, err = framework.VirtualWorkspaceURL(t.Context(), kcpClusterClient, consumerWorkspace, framework.ExportVirtualWorkspaceURLs(apiExportEndpointSlice))
		require.NoError(t, err)
		return found, fmt.Sprintf("waiting for virtual workspace URLs to be available: %v", apiExportEndpointSlice.Status.APIExportEndpoints)
	}, wait.ForeverTestTimeout, time.Millisecond*100)

	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(apiExportVWCfg)
	require.NoError(t, err, "error building kube client for %q", consumerPath)

	t.Logf("Make sure configmaps list shows only one item") // there is default kubernetes configmap with the CA certificate
	// It takes some time for the permissions to be applied in the sharded setup, so we need to retry a couple of times
	var configmaps *corev1.ConfigMapList
	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		var cmErr error
		configmaps, cmErr = kubeClusterClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").List(t.Context(), metav1.ListOptions{})
		if cmErr != nil {
			return false, cmErr.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "error listing configmaps")
	require.Len(t, configmaps.Items, 1, "expected 1 configmaps inside %q", consumerPath)

	t.Logf("Create a configmap in consumer workspace %q", consumerPath)
	configMapName := fmt.Sprintf("configmap-%s", consumerPath.Base())
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      configMapName,
			Namespace: "default",
		},
	}
	_, err = kubeClusterClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Create(t.Context(), configMap, metav1.CreateOptions{})
	require.NoError(t, err, "error creating configmap")

	t.Logf("Make sure secrets list shows nothing to start")
	secrets, err := kubeClusterClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err, "error listing secrets inside %q", consumerPath)
	require.Empty(t, secrets.Items, "expected 0 secrets inside %q", consumerPath)

	t.Logf("Create a secret in consumer workspace %q before allowing create", consumerPath)
	secretName := fmt.Sprintf("secret-%s", consumerPath.Base())
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: "default",
		},
	}

	_, err = kubeClusterClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").Create(t.Context(), secret, metav1.CreateOptions{})
	require.Error(t, err, "error creating secret expected")

	// Allow read-write on Secrets, and change ConfigMaps to read-only
	pcModifiers = []func([]apisv1alpha2.PermissionClaim){
		readwriteVerbsForResource("", "secrets", ""),
		readonlyVerbsForResource("", "configmaps", ""),
	}
	permissionClaims = defaultPermissionsClaims(identityHash, pcModifiers...)

	t.Logf("update permission claims verbs in APIExport")
	// have to use eventually because controllers may be modifying the APIBinding
	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		export, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), "today-cowboys", metav1.GetOptions{})
		require.NoError(t, err)
		export.Spec.PermissionClaims = permissionClaims
		_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Update(t.Context(), export, metav1.UpdateOptions{})
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "error apiexport updating to new allowed verbs")

	t.Logf("update permission claims verbs in APIBinding")
	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		binding, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
		require.NoError(t, err)
		binding.Spec.PermissionClaims = permissionClaimsToAcceptable(permissionClaims)
		_, err = kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Update(t.Context(), binding, metav1.UpdateOptions{})
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "error apibinding updating to new allowed verbs")

	t.Logf("Create a secret in consumer workspace %q after allowing create", consumerPath)
	// have to use eventually because updating permission claims might take a while to get into the effect
	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		_, err = kubeClusterClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").Create(t.Context(), secret, metav1.CreateOptions{})
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "error creating a secret")

	secrets, err = kubeClusterClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err, "error listing secrets inside %q", consumerPath)
	require.Len(t, secrets.Items, 1, "expected 1 secrets inside %q", consumerPath)

	_, err = kubeClusterClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").Get(t.Context(), secretName, metav1.GetOptions{})
	require.NoError(t, err, "error getting secret")

	t.Logf("List configmaps after dropping write permissions")
	configmaps, err = kubeClusterClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err, "error listing configmaps inside %q", consumerPath)
	require.Len(t, configmaps.Items, 2, "expected 2 configmaps inside %q", consumerPath)

	t.Logf("Create a configmap in consumer workspace %q after dropping write permissions", consumerPath)
	configMapName = fmt.Sprintf("configmap-%s-2", consumerPath.Base())
	configMap = &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      configMapName,
			Namespace: "default",
		},
	}
	_, err = kubeClusterClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Create(t.Context(), configMap, metav1.CreateOptions{})
	require.Error(t, err, "error creating configmap expected")
}

// TestAPIBindingPermissionClaimsVerbsWildcard verifies that a wildcard list and watch only return
// claimed objects of logical clusters where the accepted and exported verbs allow it,
// and that an open watch follows when that changes.
func TestAPIBindingPermissionClaimsVerbsWildcard(t *testing.T) {
	t.Parallel()
	framework.Suite(t, "control-plane")

	server := kcptesting.SharedKcpServer(t)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, providerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	// both consumers share a shard so that one wildcard request covers both
	readerPath, readerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithRootShard())
	writerPath, writerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithRootShard())
	reader := logicalcluster.Name(readerWorkspace.Spec.Cluster)
	writer := logicalcluster.Name(writerWorkspace.Spec.Cluster)

	cfg := server.BaseConfig(t)

	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct kcp cluster client for server")
	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct dynamic cluster client for server")
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct kube cluster client for server")

	claim := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{Resource: "secrets"},
		Verbs:         []string{"*"},
	}
	bindingsClaim := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{Group: "apis.kcp.io", Resource: "apibindings"},
		Verbs:         []string{"*"},
	}
	readVerbs := []string{"get", "list", "watch"}
	writeVerbs := []string{"create"}
	// accept returns the secrets claim accepted with the given verbs
	// and the create-only APIBindings claim in the given state.
	accept := func(secretVerbs []string, bindingsState apisv1alpha2.AcceptablePermissionClaimState) []apisv1alpha2.AcceptablePermissionClaim {
		secrets, bindings := claim, bindingsClaim
		secrets.Verbs = secretVerbs
		bindings.Verbs = writeVerbs
		accepted := permissionClaimsToAcceptable([]apisv1alpha2.PermissionClaim{secrets, bindings})
		accepted[1].State = bindingsState
		return accepted
	}

	t.Logf("Set up service provider claiming all verbs on secrets and APIBindings")
	setUpServiceProvider(t, dynamicClusterClient, kcpClusterClient, false, providerPath, cfg, []apisv1alpha2.PermissionClaim{claim, bindingsClaim})

	t.Logf("Bind both consumers to an unrelated APIExport")
	apifixtures.CreateSheriffsSchemaAndExport(t.Context(), t, providerPath, kcpClusterClient, "wild.wild.west", "board the wanderer")
	apifixtures.BindToExport(t.Context(), t, providerPath, "wild.wild.west", readerPath, kcpClusterClient)
	apifixtures.BindToExport(t.Context(), t, providerPath, "wild.wild.west", writerPath, kcpClusterClient)

	t.Logf("Bind a consumer accepting only read verbs and a consumer accepting only create")
	bindConsumerToProvider(t, readerPath, providerPath, kcpClusterClient, cfg, accept(readVerbs, apisv1alpha2.ClaimAccepted)...)
	bindConsumerToProvider(t, writerPath, providerPath, kcpClusterClient, cfg, accept(writeVerbs, apisv1alpha2.ClaimRejected)...)
	for _, consumerPath := range []logicalcluster.Path{readerPath, writerPath} {
		kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
			return kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
		}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsApplied), "unable to see claims applied")
	}

	t.Logf("Waiting for APIExport to have a virtual workspace URL for the shard of the consumers")
	apiExportVWCfg := rest.CopyConfig(cfg)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		apiExportEndpointSlice, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha1().APIExportEndpointSlices().Get(t.Context(), "today-cowboys", metav1.GetOptions{})
		if kcptestinghelpers.TolerateOrFail(t, err, kerrors.IsNotFound) {
			return false, fmt.Sprintf("waiting on APIExportEndpointSlice to be available %v", err.Error())
		}
		var found bool
		apiExportVWCfg.Host, found, err = framework.VirtualWorkspaceURL(t.Context(), kcpClusterClient, readerWorkspace, framework.ExportVirtualWorkspaceURLs(apiExportEndpointSlice))
		require.NoError(t, err)
		return found, fmt.Sprintf("waiting for virtual workspace URLs to be available: %v", apiExportEndpointSlice.Status.APIExportEndpoints)
	}, wait.ForeverTestTimeout, time.Millisecond*100)
	vwClient, err := kcpkubernetesclientset.NewForConfig(apiExportVWCfg)
	require.NoError(t, err, "error building kube client for the virtual workspace")

	claimLabelKey, claimLabelValue, err := permissionclaims.ToLabelKeyAndValue(logicalcluster.Name(providerWorkspace.Spec.Cluster), "today-cowboys", claim)
	require.NoError(t, err)

	// createClaimedSecret returns once the secret carries the claim label,
	// so a secret missing from a wildcard response was not hidden by the label selector.
	createClaimedSecret := func(cluster logicalcluster.Name, name string) {
		t.Helper()
		secrets := kubeClusterClient.Cluster(cluster.Path()).CoreV1().Secrets("default")
		_, err := secrets.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
		require.NoError(t, err, "error creating secret %s|%s", cluster, name)
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			secret, err := secrets.Get(t.Context(), name, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			return secret.Labels[claimLabelKey] == claimLabelValue, fmt.Sprintf("labels: %v", secret.Labels)
		}, wait.ForeverTestTimeout, 100*time.Millisecond, "secret %s|%s never got the claim label", cluster, name)
	}

	wildcardList := func() (sets.Set[string], error) {
		secrets, err := vwClient.CoreV1().Secrets().List(t.Context(), metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		keys := sets.New[string]()
		for _, secret := range secrets.Items {
			keys.Insert(logicalcluster.From(&secret).String() + "|" + secret.Name)
		}
		return keys, nil
	}

	// eventuallyNamedGet waits for the named route to allow or forbid reading the secret.
	eventuallyNamedGet := func(cluster logicalcluster.Name, name string, allowed bool) {
		t.Helper()
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := vwClient.Cluster(cluster.Path()).CoreV1().Secrets("default").Get(t.Context(), name, metav1.GetOptions{})
			if allowed {
				return err == nil, fmt.Sprintf("error: %v", err)
			}
			return kerrors.IsForbidden(err), fmt.Sprintf("error: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond, "named get of %s|%s never reached allowed=%v", cluster, name, allowed)
	}

	acceptBindingVerbs := func(consumerPath logicalcluster.Path, resource string, verbs []string) {
		t.Helper()
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			binding, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
			require.NoError(t, err)
			for i := range binding.Spec.PermissionClaims {
				if binding.Spec.PermissionClaims[i].Resource == resource {
					binding.Spec.PermissionClaims[i].Verbs = verbs
				}
			}
			_, err = kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Update(t.Context(), binding, metav1.UpdateOptions{})
			return err == nil, fmt.Sprintf("error: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond, "error updating accepted verbs of the APIBinding")
	}

	// The claim label alone made a secret readable through the wildcard, whatever verbs the claim allowed.
	t.Logf("Wildcard list returns the secret of the reading consumer only")
	createClaimedSecret(reader, "initial")
	createClaimedSecret(writer, "initial")
	eventuallyNamedGet(reader, "initial", true)
	eventuallyNamedGet(writer, "initial", false)
	var listed sets.Set[string]
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		listed, err = wildcardList()
		if err != nil {
			return false, err.Error()
		}
		return listed.Has(reader.String() + "|initial"), fmt.Sprintf("listed: %v", sets.List(listed))
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "accepted read must be functional through the wildcard")
	require.NotContains(t, listed, writer.String()+"|initial", "create-only claim must not disclose secrets through the wildcard")

	t.Logf("A write to an APIBinding which changes no claim does not expire a watch continuing a list")
	beforeAnnotation, err := vwClient.CoreV1().Secrets().List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err, "error listing secrets through the wildcard")
	_, err = kcpClusterClient.Cluster(readerPath).ApisV1alpha2().APIBindings().Patch(t.Context(), "cowboys", types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"e2e.example/unrelated":"changed"}}}`), metav1.PatchOptions{})
	require.NoError(t, err, "error annotating the APIBinding")
	afterAnnotation, err := vwClient.CoreV1().Secrets().Watch(t.Context(), metav1.ListOptions{ResourceVersion: beforeAnnotation.ResourceVersion})
	require.NoError(t, err, "watch continuing a list must survive a write to an APIBinding which changes no claim")
	createClaimedSecret(reader, "after-annotation")
	annotationTimeout := time.After(wait.ForeverTestTimeout)
	for delivered := false; !delivered; {
		select {
		case event, ok := <-afterAnnotation.ResultChan():
			require.True(t, ok, "wildcard watch closed before delivering the secret")
			secret, ok := event.Object.(*corev1.Secret)
			require.True(t, ok, "watch continuing a list must survive a write to an APIBinding which changes no claim, got %v: %v", event.Type, event.Object)
			delivered = secret.Name == "after-annotation"
		case <-annotationTimeout:
			require.Fail(t, "timed out waiting for the secret created after the annotation")
		}
	}
	afterAnnotation.Stop()

	t.Logf("Paginated wildcard list returns all readable secrets and continue tokens naming none of the others")
	createClaimedSecret(reader, "second")
	createClaimedSecret(writer, "denied")
	paged := sets.New[string]()
	options := metav1.ListOptions{Limit: 1}
	for page := 0; ; page++ {
		require.Less(t, page, 20, "paginated wildcard list never ended")
		secrets, err := vwClient.CoreV1().Secrets().List(t.Context(), options)
		require.NoError(t, err, "error listing page %d of the secrets through the wildcard", page)
		require.Nil(t, secrets.RemainingItemCount, "remaining item count must not count denied secrets")
		require.LessOrEqual(t, len(secrets.Items), 1, "page must respect the limit")
		for _, secret := range secrets.Items {
			require.Equal(t, reader, logicalcluster.From(&secret), "create-only claim must not disclose secrets through a paginated wildcard list")
			paged.Insert(logicalcluster.From(&secret).String() + "|" + secret.Name)
		}
		if secrets.Continue == "" {
			break
		}
		// the continue token of the storage is base64 itself, so every layer of encoding is checked
		for layer, err := secrets.Continue, error(nil); err == nil; {
			require.NotContains(t, layer, "denied", "continue token must not name denied secrets")
			require.NotContains(t, layer, writer.String(), "continue token must not name the logical cluster of denied secrets")
			var decoded []byte
			decoded, err = base64.RawURLEncoding.DecodeString(layer)
			layer = string(decoded)
		}
		options.Continue = secrets.Continue
	}
	listed, err = wildcardList()
	require.NoError(t, err, "error listing secrets through the wildcard")
	require.Equal(t, sets.List(listed), sets.List(paged), "paginated wildcard list must be complete")
	require.Subset(t, sets.List(paged), []string{reader.String() + "|initial", reader.String() + "|second"}, "accepted read must stay functional through a paginated wildcard list")

	t.Logf("Wildcard list and watch each follow their own verb")
	eventuallyListed := func(key string, allowed bool) {
		t.Helper()
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			listed, err := wildcardList()
			if err != nil {
				return false, err.Error()
			}
			return listed.Has(key) == allowed, fmt.Sprintf("listed: %v", sets.List(listed))
		}, wait.ForeverTestTimeout, 100*time.Millisecond, "wildcard list of %s never reached allowed=%v", key, allowed)
	}
	// watched returns the keys of the secrets a new wildcard watch delivers up to the sentinel.
	watched := func(sentinel string) sets.Set[string] {
		t.Helper()
		watcher, err := vwClient.CoreV1().Secrets().Watch(t.Context(), metav1.ListOptions{})
		require.NoError(t, err)
		defer watcher.Stop()
		createClaimedSecret(reader, sentinel)
		seen := sets.New[string]()
		timeout := time.After(wait.ForeverTestTimeout)
		for !seen.Has(reader.String() + "|" + sentinel) {
			select {
			case event, ok := <-watcher.ResultChan():
				require.True(t, ok, "wildcard watch closed")
				secret, ok := event.Object.(*corev1.Secret)
				require.True(t, ok, "unexpected watch event %v: %T", event.Type, event.Object)
				seen.Insert(logicalcluster.From(secret).String() + "|" + secret.Name)
			case <-timeout:
				require.Fail(t, "timed out waiting for watch event")
			}
		}
		return seen
	}
	acceptBindingVerbs(writerPath, "secrets", []string{"get", "list"})
	eventuallyListed(writer.String()+"|initial", true)
	require.NotContains(t, watched("list-only"), writer.String()+"|initial", "claim without watch must not disclose secrets through a wildcard watch")
	acceptBindingVerbs(writerPath, "secrets", []string{"watch"})
	eventuallyListed(writer.String()+"|initial", false)
	require.Contains(t, watched("watch-only"), writer.String()+"|initial", "claim with watch must be watchable through the wildcard")
	acceptBindingVerbs(writerPath, "secrets", writeVerbs)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		secrets, err := kubeClusterClient.Cluster(writer.Path()).CoreV1().Secrets("default").List(t.Context(), metav1.ListOptions{
			LabelSelector: claimLabelKey + ",!" + permissionclaims.ToNoWatchLabelKey(claimLabelKey),
		})
		if err != nil {
			return false, err.Error()
		}
		return len(secrets.Items) == 0, fmt.Sprintf("%d secrets are still watchable", len(secrets.Items))
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "secrets never got unwatchable")

	// The read-only exception for APIBindings covered every APIBinding selected by the claim,
	// so a create-only claim disclosed APIBindings to unrelated APIExports through the wildcard.
	t.Logf("Wildcard list of APIBindings returns only the APIBinding to the APIExport unless the claim grants list")
	vwKcpClient, err := kcpclientset.NewForConfig(apiExportVWCfg)
	require.NoError(t, err, "error building kcp client for the virtual workspace")
	bindingsLabelKey, bindingsLabelValue, err := permissionclaims.ToLabelKeyAndValue(logicalcluster.Name(providerWorkspace.Spec.Cluster), "today-cowboys", bindingsClaim)
	require.NoError(t, err)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		binding, err := kcpClusterClient.Cluster(readerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "wild.wild.west", metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		return binding.Labels[bindingsLabelKey] == bindingsLabelValue, fmt.Sprintf("labels: %v", binding.Labels)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "unrelated APIBinding never got the claim label")

	wildcardBindings := func() (sets.Set[string], error) {
		bindings, err := vwKcpClient.ApisV1alpha2().APIBindings().List(t.Context(), metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		keys := sets.New[string]()
		for _, binding := range bindings.Items {
			keys.Insert(logicalcluster.From(&binding).String() + "|" + binding.Name)
		}
		return keys, nil
	}
	var listedBindings sets.Set[string]
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		listedBindings, err = wildcardBindings()
		if err != nil {
			return false, err.Error()
		}
		return listedBindings.HasAll(reader.String()+"|cowboys", writer.String()+"|cowboys"), fmt.Sprintf("listed: %v", sets.List(listedBindings))
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "APIBindings to the APIExport must stay readable through the wildcard")
	require.NotContains(t, listedBindings, reader.String()+"|wild.wild.west", "create-only claim must not disclose unrelated APIBindings through the wildcard")
	require.NotContains(t, listedBindings, writer.String()+"|wild.wild.west", "rejected claim must not disclose unrelated APIBindings through the wildcard")

	acceptBindingVerbs(readerPath, "apibindings", readVerbs)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		listedBindings, err = wildcardBindings()
		if err != nil {
			return false, err.Error()
		}
		// relabeling is not atomic, the paginated list below is compared with the complete set
		bindings, err := kcpClusterClient.Cluster(readerPath).ApisV1alpha2().APIBindings().List(t.Context(), metav1.ListOptions{})
		if err != nil {
			return false, err.Error()
		}
		expected := sets.New[string]()
		for _, binding := range bindings.Items {
			expected.Insert(reader.String() + "|" + binding.Name)
		}
		return listedBindings.IsSuperset(expected), fmt.Sprintf("listed: %v, expected: %v", sets.List(listedBindings), sets.List(expected))
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "accepted list claim must disclose all APIBindings through the wildcard")
	require.Contains(t, listedBindings, reader.String()+"|wild.wild.west", "accepted list claim must disclose unrelated APIBindings through the wildcard")
	require.NotContains(t, listedBindings, writer.String()+"|wild.wild.west", "rejected claim must not disclose unrelated APIBindings through the wildcard")

	// Lock in that pages of a cluster scoped resource get continue tokens too:
	// one is only handed out if it names the last object of its page.
	t.Logf("Paginated wildcard list of APIBindings is complete")
	pagedBindings := sets.New[string]()
	bindingOptions := metav1.ListOptions{Limit: 1}
	for page := 0; ; page++ {
		require.Less(t, page, 20, "paginated wildcard list never ended")
		bindings, err := vwKcpClient.ApisV1alpha2().APIBindings().List(t.Context(), bindingOptions)
		require.NoError(t, err, "error listing page %d of the APIBindings through the wildcard", page)
		require.LessOrEqual(t, len(bindings.Items), 1, "page must respect the limit")
		for _, binding := range bindings.Items {
			pagedBindings.Insert(logicalcluster.From(&binding).String() + "|" + binding.Name)
		}
		if bindings.Continue == "" {
			break
		}
		bindingOptions.Continue = bindings.Continue
	}
	require.Equal(t, sets.List(listedBindings), sets.List(pagedBindings), "paginated wildcard list of APIBindings must be complete")

	t.Logf("Wildcard watch delivers events of the reading consumer only")
	watcher, err := vwClient.CoreV1().Secrets().Watch(t.Context(), metav1.ListOptions{})
	require.NoError(t, err, "error watching secrets through the wildcard")
	t.Cleanup(watcher.Stop)

	// watchUntil returns the cluster|name keys of all events up to and including the one for the sentinel.
	watchUntil := func(sentinel string) sets.Set[string] {
		t.Helper()
		seen := sets.New[string]()
		timeout := time.After(wait.ForeverTestTimeout)
		for {
			select {
			case event, ok := <-watcher.ResultChan():
				require.True(t, ok, "wildcard watch closed before delivering %s", sentinel)
				secret, ok := event.Object.(*corev1.Secret)
				require.True(t, ok, "unexpected watch event %v: %T", event.Type, event.Object)
				seen.Insert(logicalcluster.From(secret).String() + "|" + secret.Name)
				if seen.Has(sentinel) {
					return seen
				}
			case <-timeout:
				require.Fail(t, "timed out waiting for watch event", "sentinel %s, seen %v", sentinel, sets.List(seen))
			}
		}
	}

	createClaimedSecret(writer, "watched")
	createClaimedSecret(reader, "watched")
	seen := watchUntil(reader.String() + "|watched")
	require.Contains(t, seen, reader.String()+"|initial", "accepted watch must stay functional through the wildcard")
	require.NotContains(t, seen, writer.String()+"|initial", "create-only claim must not disclose existing secrets through a wildcard watch")
	require.NotContains(t, seen, writer.String()+"|watched", "create-only claim must not disclose fresh secrets through a wildcard watch")

	t.Logf("Start an informer on the wildcard")
	informerFactory := kcpkubernetesinformers.NewSharedInformerFactory(vwClient, 0)
	secretInformer := informerFactory.Core().V1().Secrets().Informer()
	informerFactory.Start(t.Context().Done())
	require.True(t, cache.WaitForCacheSync(t.Context().Done(), secretInformer.HasSynced), "wildcard informer never synced")

	// eventuallyCached waits for the informer cache to equal a fresh wildcard list
	// holding all of the present and none of the absent cluster|name keys.
	eventuallyCached := func(present []string, absent []string, msg string) {
		t.Helper()
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			cached := sets.New[string]()
			for _, obj := range secretInformer.GetStore().List() {
				secret := obj.(*corev1.Secret)
				cached.Insert(logicalcluster.From(secret).String() + "|" + secret.Name)
			}
			listed, err := wildcardList()
			if err != nil {
				return false, err.Error()
			}
			return cached.Equal(listed) && cached.HasAll(present...) && !cached.HasAny(absent...), fmt.Sprintf("cached: %v, listed: %v", sets.List(cached), sets.List(listed))
		}, wait.ForeverTestTimeout, 100*time.Millisecond, msg)
	}
	secretKeys := func(cluster logicalcluster.Name, names ...string) []string {
		keys := make([]string, 0, len(names))
		for _, name := range names {
			keys = append(keys, cluster.String()+"|"+name)
		}
		return keys
	}
	eventuallyCached(secretKeys(reader, "initial", "second", "watched"), secretKeys(writer, "initial", "denied", "watched"), "informer cache must hold the secrets of the reading consumer only")

	t.Logf("An open wildcard watch follows swapped verbs of the consumers")
	acceptBindingVerbs(readerPath, "secrets", writeVerbs)
	acceptBindingVerbs(writerPath, "secrets", readVerbs)
	eventuallyNamedGet(reader, "watched", false)
	eventuallyNamedGet(writer, "initial", true)
	swapTimeout := time.After(wait.ForeverTestTimeout)
	for revoked, granted := false, false; !revoked || !granted; {
		select {
		case event, ok := <-watcher.ResultChan():
			require.True(t, ok, "wildcard watch closed")
			secret, ok := event.Object.(*corev1.Secret)
			require.True(t, ok, "wildcard watch must stay open, got %v: %v", event.Type, event.Object)
			key := logicalcluster.From(secret).String() + "|" + secret.Name
			revoked = revoked || event.Type == watch.Deleted && key == reader.String()+"|watched"
			granted = granted || event.Type == watch.Added && key == writer.String()+"|initial"
		case <-swapTimeout:
			require.Fail(t, "timed out waiting for the swap", "revoked %v, granted %v", revoked, granted)
		}
	}

	t.Logf("The informer cache converges after the swap")
	err = kubeClusterClient.Cluster(reader.Path()).CoreV1().Secrets("default").Delete(t.Context(), "initial", metav1.DeleteOptions{})
	require.NoError(t, err, "error deleting secret")
	createClaimedSecret(reader, "swapped")
	createClaimedSecret(writer, "swapped")
	eventuallyCached(secretKeys(writer, "initial", "denied", "watched", "swapped"), secretKeys(reader, "initial", "second", "watched", "swapped"), "informer cache must drop revoked and pick up granted secrets")

	t.Logf("Narrowing the verbs in the APIExport reaches the wildcard list and the informer cache")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		export, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), "today-cowboys", metav1.GetOptions{})
		require.NoError(t, err)
		export.Spec.PermissionClaims[0].Verbs = writeVerbs
		_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Update(t.Context(), export, metav1.UpdateOptions{})
		return err == nil, fmt.Sprintf("error: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "error narrowing the verbs of the APIExport")
	eventuallyNamedGet(writer, "initial", false)
	_, err = kubeClusterClient.Cluster(writer.Path()).CoreV1().Secrets("default").Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "narrowed"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	eventuallyCached(nil, append(secretKeys(writer, "initial", "denied", "watched", "swapped", "narrowed"), secretKeys(reader, "watched", "swapped")...), "export-side narrowing must revoke wildcard list and empty the informer cache")
}

// TestAPIBindingPermissionClaimsVerbsWildcardSelectors verifies that wildcard lists and watches need a single permission claim both granting the read and selecting the object.
// The verbs of one APIBinding used to be combined with the selector of another.
func TestAPIBindingPermissionClaimsVerbsWildcardSelectors(t *testing.T) {
	t.Parallel()
	framework.Suite(t, "control-plane")

	server := kcptesting.SharedKcpServer(t)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, providerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumer := logicalcluster.Name(consumerWorkspace.Spec.Cluster)

	cfg := server.BaseConfig(t)

	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct kcp cluster client for server")
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct kube cluster client for server")

	claim := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{Resource: "secrets"},
		Verbs:         []string{"*"},
	}

	t.Logf("Create an APIExport only claiming secrets")
	_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "claims-only"},
		Spec: apisv1alpha2.APIExportSpec{
			PermissionClaims: []apisv1alpha2.PermissionClaim{claim},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err, "error creating APIExport")

	t.Logf("Bind to create all secrets")
	selectedLabels := map[string]string{"readable": "yes"}
	accepted := map[string]apisv1alpha2.ScopedPermissionClaim{
		"create-all": {
			PermissionClaim: apisv1alpha2.PermissionClaim{GroupResource: claim.GroupResource, Verbs: []string{"create"}},
			Selector:        apisv1alpha2.PermissionClaimSelector{MatchAll: true},
		},
		"read-selected": {
			PermissionClaim: apisv1alpha2.PermissionClaim{GroupResource: claim.GroupResource, Verbs: []string{"get", "list", "watch"}},
			Selector:        apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: selectedLabels}},
		},
	}
	bind := func(name string) {
		t.Helper()
		binding := &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: apisv1alpha2.APIBindingSpec{
				Reference: apisv1alpha2.BindingReference{
					Export: &apisv1alpha2.ExportBindingReference{
						Path: providerPath.String(),
						Name: "claims-only",
					},
				},
				PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
					{
						ScopedPermissionClaim: accepted[name],
						State:                 apisv1alpha2.ClaimAccepted,
					},
				},
			},
		}
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Create(t.Context(), binding, metav1.CreateOptions{})
			return err == nil, fmt.Sprintf("error creating APIBinding: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)
		kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
			return kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), name, metav1.GetOptions{})
		}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsApplied), "unable to see claims applied")
	}
	bind("create-all")

	t.Logf("Waiting for APIExport to have a virtual workspace URL for the consumer")
	apiExportVWCfg := rest.CopyConfig(cfg)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		apiExportEndpointSlice, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha1().APIExportEndpointSlices().Get(t.Context(), "claims-only", metav1.GetOptions{})
		if kcptestinghelpers.TolerateOrFail(t, err, kerrors.IsNotFound) {
			return false, fmt.Sprintf("waiting on APIExportEndpointSlice to be available %v", err.Error())
		}
		var found bool
		apiExportVWCfg.Host, found, err = framework.VirtualWorkspaceURL(t.Context(), kcpClusterClient, consumerWorkspace, framework.ExportVirtualWorkspaceURLs(apiExportEndpointSlice))
		require.NoError(t, err)
		return found, fmt.Sprintf("waiting for virtual workspace URLs to be available: %v", apiExportEndpointSlice.Status.APIExportEndpoints)
	}, wait.ForeverTestTimeout, time.Millisecond*100)
	vwClient, err := kcpkubernetesclientset.NewForConfig(apiExportVWCfg)
	require.NoError(t, err, "error building kube client for the virtual workspace")

	claimLabelKey, claimLabelValue, err := permissionclaims.ToLabelKeyAndValue(logicalcluster.Name(providerWorkspace.Spec.Cluster), "claims-only", claim)
	require.NoError(t, err)

	// createClaimedSecret returns once the secret carries the claim label,
	// so a secret missing from a wildcard response was not hidden by the label selector.
	createClaimedSecret := func(name string, labels map[string]string) {
		t.Helper()
		secrets := kubeClusterClient.Cluster(consumer.Path()).CoreV1().Secrets("default")
		_, err := secrets.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}, metav1.CreateOptions{})
		require.NoError(t, err, "error creating secret %s", name)
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			secret, err := secrets.Get(t.Context(), name, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			return secret.Labels[claimLabelKey] == claimLabelValue, fmt.Sprintf("labels: %v", secret.Labels)
		}, wait.ForeverTestTimeout, 100*time.Millisecond, "secret %s never got the claim label", name)
	}
	createClaimedSecret("selected", selectedLabels)
	createClaimedSecret("unselected", nil)

	wildcardList := func() (sets.Set[string], error) {
		secrets, err := vwClient.CoreV1().Secrets().List(t.Context(), metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		names := sets.New[string]()
		for _, secret := range secrets.Items {
			names.Insert(secret.Name)
		}
		return names, nil
	}

	t.Logf("Start an informer on the wildcard")
	informerFactory := kcpkubernetesinformers.NewSharedInformerFactory(vwClient, 0)
	secretInformer := informerFactory.Core().V1().Secrets().Informer()
	informerFactory.Start(t.Context().Done())
	require.True(t, cache.WaitForCacheSync(t.Context().Done(), secretInformer.HasSynced), "wildcard informer never synced")

	// eventuallyCached waits for the informer cache to equal a fresh wildcard list
	// holding all of the present and none of the absent secrets.
	eventuallyCached := func(present []string, absent []string, msg string) {
		t.Helper()
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			cached := sets.New[string]()
			for _, obj := range secretInformer.GetStore().List() {
				cached.Insert(obj.(*corev1.Secret).Name)
			}
			listed, err := wildcardList()
			if err != nil {
				return false, err.Error()
			}
			return cached.Equal(listed) && cached.HasAll(present...) && !cached.HasAny(absent...), fmt.Sprintf("cached: %v, listed: %v", sets.List(cached), sets.List(listed))
		}, wait.ForeverTestTimeout, 100*time.Millisecond, msg)
	}
	eventuallyCached(nil, []string{"selected", "unselected"}, "informer cache must be empty without a read claim")

	t.Logf("Bind to read selected secrets")
	bind("read-selected")
	eventuallyCached([]string{"selected"}, []string{"unselected"}, "informer cache must pick up secrets a new APIBinding grants")

	t.Logf("Wildcard list returns the selected secret only")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		listed, err := wildcardList()
		if err != nil {
			return false, err.Error()
		}
		return listed.Has("selected"), fmt.Sprintf("listed: %v", sets.List(listed))
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "selected secret must be readable through the wildcard")
	// repeated as the order of the APIBindings is not stable
	for range 10 {
		listed, err := wildcardList()
		require.NoError(t, err, "error listing secrets through the wildcard")
		require.Contains(t, listed, "selected", "selected secret must be readable through the wildcard")
		require.NotContains(t, listed, "unselected", "read claim must not disclose secrets it does not select through the wildcard")
	}

	t.Logf("Wildcard watch delivers events of selected secrets only")
	watcher, err := vwClient.CoreV1().Secrets().Watch(t.Context(), metav1.ListOptions{})
	require.NoError(t, err, "error watching secrets through the wildcard")
	t.Cleanup(watcher.Stop)
	createClaimedSecret("unselected-fresh", nil)
	createClaimedSecret("selected-fresh", selectedLabels)
	seen := sets.New[string]()
	timeout := time.After(wait.ForeverTestTimeout)
	for !seen.Has("selected-fresh") {
		select {
		case event, ok := <-watcher.ResultChan():
			require.True(t, ok, "wildcard watch closed before delivering the selected secret")
			secret, ok := event.Object.(*corev1.Secret)
			require.True(t, ok, "unexpected watch event %v: %T", event.Type, event.Object)
			seen.Insert(secret.Name)
		case <-timeout:
			require.Fail(t, "timed out waiting for watch event", "seen %v", sets.List(seen))
		}
	}
	require.Contains(t, seen, "selected", "selected secret must be watchable through the wildcard")
	require.NotContains(t, seen, "unselected", "read claim must not disclose secrets it does not select through a wildcard watch")
	require.NotContains(t, seen, "unselected-fresh", "read claim must not disclose secrets it does not select through a wildcard watch")

	// Lock in that pages are complete and that continue tokens name no secret which is not selected,
	// wherever those sort between the selected ones.
	t.Logf("Paginated wildcard list returns the selected secrets only")
	createClaimedSecret("a-unselected", nil)
	for i := range 12 {
		createClaimedSecret(fmt.Sprintf("v-unselected-%02d", i), nil)
	}
	createClaimedSecret("z-selected", selectedLabels)
	for _, limit := range []int64{1, 2, 3} {
		var paged []string
		options := metav1.ListOptions{Limit: limit}
		for page := 0; ; page++ {
			require.Less(t, page, 20, "paginated wildcard list never ended")
			secrets, err := vwClient.CoreV1().Secrets().List(t.Context(), options)
			require.NoError(t, err, "error listing page %d of the secrets through the wildcard", page)
			require.Nil(t, secrets.RemainingItemCount, "remaining item count must not count secrets which are not selected")
			require.LessOrEqual(t, int64(len(secrets.Items)), limit, "page must respect the limit")
			for _, secret := range secrets.Items {
				paged = append(paged, secret.Name)
			}
			if secrets.Continue == "" {
				break
			}
			token, err := base64.RawURLEncoding.DecodeString(secrets.Continue)
			require.NoError(t, err)
			require.NotContains(t, string(token), "unselected", "continue token must not name secrets which are not selected")
			options.Continue = secrets.Continue
		}
		require.Equal(t, []string{"selected", "selected-fresh", "z-selected"}, paged, "paginated wildcard list with limit %d must hold every selected secret once", limit)
	}

	t.Logf("Open a watch continuing a wildcard list")
	eventuallyCached([]string{"selected", "selected-fresh"}, []string{"unselected", "unselected-fresh"}, "informer cache must hold the selected secrets only")

	listedSecrets, err := vwClient.CoreV1().Secrets().List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err, "error listing secrets through the wildcard")
	continued, err := vwClient.CoreV1().Secrets().Watch(t.Context(), metav1.ListOptions{ResourceVersion: listedSecrets.ResourceVersion})
	require.NoError(t, err, "error watching secrets through the wildcard")
	t.Cleanup(continued.Stop)

	setLabels := func(name string, labels map[string]string) {
		t.Helper()
		secrets := kubeClusterClient.Cluster(consumer.Path()).CoreV1().Secrets("default")
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			secret, err := secrets.Get(t.Context(), name, metav1.GetOptions{})
			require.NoError(t, err)
			delete(secret.Labels, "readable")
			for key, value := range labels {
				secret.Labels[key] = value
			}
			_, err = secrets.Update(t.Context(), secret, metav1.UpdateOptions{})
			return err == nil, fmt.Sprintf("error: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond, "error updating the labels of secret %s", name)
	}

	t.Logf("A secret losing the selected labels leaves the informer cache and a watch continuing a list")
	setLabels("selected", nil)
	eventuallyCached([]string{"selected-fresh"}, []string{"selected", "unselected", "unselected-fresh"}, "informer cache must drop a secret which is no longer selected")
	timeout = time.After(wait.ForeverTestTimeout)
	for deleted := false; !deleted; {
		select {
		case event, ok := <-continued.ResultChan():
			require.True(t, ok, "wildcard watch closed")
			secret, ok := event.Object.(*corev1.Secret)
			require.True(t, ok, "wildcard watch must stay open, got %v: %v", event.Type, event.Object)
			deleted = event.Type == watch.Deleted && secret.Name == "selected"
		case <-timeout:
			require.Fail(t, "timed out waiting for the deletion")
		}
	}

	t.Logf("A secret gaining the selected labels enters the informer cache")
	setLabels("unselected", selectedLabels)
	eventuallyCached([]string{"unselected", "selected-fresh"}, []string{"selected", "unselected-fresh"}, "informer cache must pick up a secret which became selected")

	t.Logf("Deleting a secret which is no longer selected keeps the informer cache converged")
	err = kubeClusterClient.Cluster(consumer.Path()).CoreV1().Secrets("default").Delete(t.Context(), "selected", metav1.DeleteOptions{})
	require.NoError(t, err, "error deleting secret")
	eventuallyCached([]string{"unselected", "selected-fresh"}, []string{"selected", "unselected-fresh"}, "informer cache must stay converged")

	// A deleting APIBinding kept granting its claims,
	// so secrets stayed readable until the deletion finished while another APIBinding kept them labeled.
	t.Logf("A deleting APIBinding no longer grants wildcard reads")
	holdFinalizer := "e2e.kcp.io/hold"
	bindings := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings()
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		binding, err := bindings.Get(t.Context(), "read-selected", metav1.GetOptions{})
		require.NoError(t, err)
		binding.Finalizers = append(binding.Finalizers, holdFinalizer)
		_, err = bindings.Update(t.Context(), binding, metav1.UpdateOptions{})
		return err == nil, fmt.Sprintf("error: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "error adding a finalizer to the APIBinding")
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		binding, err := bindings.Get(ctx, "read-selected", metav1.GetOptions{})
		if err != nil {
			return
		}
		binding.Finalizers = slices.DeleteFunc(binding.Finalizers, func(finalizer string) bool { return finalizer == holdFinalizer })
		_, _ = bindings.Update(ctx, binding, metav1.UpdateOptions{})
	})
	err = bindings.Delete(t.Context(), "read-selected", metav1.DeleteOptions{})
	require.NoError(t, err, "error deleting APIBinding")
	binding, err := bindings.Get(t.Context(), "read-selected", metav1.GetOptions{})
	require.NoError(t, err, "APIBinding must be held by the finalizer")
	require.NotNil(t, binding.DeletionTimestamp, "APIBinding must be deleting")
	eventuallyCached(nil, []string{"unselected", "selected-fresh", "z-selected"}, "deleting APIBinding must revoke wildcard list and empty the informer cache")
	createClaimedSecret("after-delete", selectedLabels)
	listed, err := wildcardList()
	require.NoError(t, err, "error listing secrets through the wildcard")
	require.Empty(t, sets.List(listed), "deleting APIBinding must not disclose fresh secrets through the wildcard")
	eventuallyCached(nil, []string{"after-delete"}, "deleting APIBinding must not disclose fresh secrets to the informer")
}

func TestAPIBindingPermissionClaimsSSA(t *testing.T) {
	t.Parallel()
	framework.Suite(t, "control-plane")

	server := kcptesting.SharedKcpServer(t)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerClusterName := logicalcluster.Name(consumerWorkspace.Spec.Cluster)

	cfg := server.BaseConfig(t)

	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct kcp cluster client for server")

	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct dynamic cluster client for server")

	apifixtures.CreateSheriffsSchemaAndExport(t.Context(), t, providerPath, kcpClusterClient, "wild.wild.west", "board the wanderer")

	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), "wild.wild.west", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.APIExportIdentityValid), "could not wait for APIExport to be valid with identity hash")

	sheriffExport, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), "wild.wild.west", metav1.GetOptions{})
	require.NoError(t, err)
	identityHash := sheriffExport.Status.IdentityHash

	t.Logf("Found identity hash: %v", identityHash)
	apifixtures.BindToExport(t.Context(), t, providerPath, "wild.wild.west", consumerPath, kcpClusterClient)

	pcModifiers := []func([]apisv1alpha2.PermissionClaim){
		verbsForResource("", "configmaps", "", []string{"get", "patch"}),
	}
	permissionClaims := defaultPermissionsClaims(identityHash, pcModifiers...)

	t.Logf("set up service provider with permission claims")
	setUpServiceProvider(t, dynamicClusterClient, kcpClusterClient, false, providerPath, cfg, permissionClaims)

	t.Logf("Set up binding")
	bindConsumerToProvider(t, consumerPath, providerPath, kcpClusterClient, cfg, permissionClaimsToAcceptable(permissionClaims)...)

	t.Logf("Validate that the permission claims are valid")
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsValid), "unable to see valid claims")
	binding, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
	require.NoError(t, err)
	if !reflect.DeepEqual(permissionClaims, binding.Status.ExportPermissionClaims) {
		require.Emptyf(t, cmp.Diff(permissionClaims, binding.Status.ExportPermissionClaims), "ExportPermissionClaims incorrect")
	}

	t.Logf("Validate that the permission claims were all applied")
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsApplied), "unable to see claims applied")

	t.Logf("Waiting for APIExport to have a virtual workspace URL for the bound workspace %q", consumerPath)
	apiExportVWCfg := rest.CopyConfig(cfg)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		apiExportEndpointSlice, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha1().APIExportEndpointSlices().Get(t.Context(), "today-cowboys", metav1.GetOptions{})
		if kcptestinghelpers.TolerateOrFail(t, err, kerrors.IsNotFound) {
			return false, fmt.Sprintf("waiting on APIExportEndpointSlice to be available %v", err.Error())
		}
		var found bool
		apiExportVWCfg.Host, found, err = framework.VirtualWorkspaceURL(t.Context(), kcpClusterClient, consumerWorkspace, framework.ExportVirtualWorkspaceURLs(apiExportEndpointSlice))
		require.NoError(t, err)
		return found, fmt.Sprintf("waiting for virtual workspace URLs to be available: %v", apiExportEndpointSlice.Status.APIExportEndpoints)
	}, wait.ForeverTestTimeout, time.Millisecond*100)

	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(apiExportVWCfg)
	require.NoError(t, err, "error building kube client for %q", consumerPath)

	// ConfigMap's name used through the test
	configMapName := fmt.Sprintf("configmap-%s", consumerPath.Base())

	t.Logf("Ensure the ConfigMap does not exist before server-side applying it")
	_, err = kubeClusterClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Get(t.Context(), configMapName, metav1.GetOptions{})
	require.True(t, kerrors.IsNotFound(err), "found configmap, but expected not found")

	t.Logf("Ensure sever-side applying the ConfigMap fails without the create permission")
	// We'll send the whole ConfigMap as a JSON with the PATCH request
	configMap := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "ConfigMap",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      configMapName,
			Namespace: "default",
		},
	}
	configMapJson, err := json.Marshal(configMap)
	require.NoError(t, err)

	_, err = kubeClusterClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Patch(t.Context(), configMapName, types.ApplyYAMLPatchType, configMapJson, metav1.PatchOptions{
		FieldManager: "test-manager",
		// FieldValidation depends on OpenAPI v2 which we do not support
		FieldValidation: "Ignore",
	})
	require.True(t, kerrors.IsForbidden(err), "expected forbidden configmap server-side apply")

	// Allow patch and create on ConfigMaps
	pcModifiers = []func([]apisv1alpha2.PermissionClaim){
		verbsForResource("", "configmaps", "", []string{"get", "patch", "create"}),
	}
	permissionClaims = defaultPermissionsClaims(identityHash, pcModifiers...)

	t.Logf("update permission claims verbs in APIExport")
	// have to use eventually because controllers may be modifying the APIBinding
	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		export, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), "today-cowboys", metav1.GetOptions{})
		require.NoError(t, err)
		export.Spec.PermissionClaims = permissionClaims
		_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Update(t.Context(), export, metav1.UpdateOptions{})
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "error apiexport updating to new allowed verbs")

	t.Logf("update permission claims verbs in APIBinding")
	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		binding, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
		require.NoError(t, err)
		binding.Spec.PermissionClaims = permissionClaimsToAcceptable(permissionClaims)
		_, err = kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Update(t.Context(), binding, metav1.UpdateOptions{})
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "error apibinding updating to new allowed verbs")

	t.Logf("Server-side apply a ConfigMap in consumer workspace %q after allowing create", consumerPath)
	// have to use eventually because updating permission claims might take a while to get into the effect
	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		configMap, err = kubeClusterClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Patch(t.Context(), configMapName, types.ApplyYAMLPatchType, configMapJson, metav1.PatchOptions{
			FieldManager:    "test-manager",
			FieldValidation: "Ignore",
		})
		if kcptestinghelpers.TolerateOrFail(t, err, kerrors.IsConflict, kerrors.IsForbidden) {
			return false, err.Error()
		}
		require.NotNil(t, configMap)
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "error server-side applying configmap")

	t.Logf("Ensure the ConfigMap exists after server-side applying it")
	configMap, err = kubeClusterClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Get(t.Context(), configMapName, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, configMap)
}

func TestAPIBindingPermissionClaimsSelectors(t *testing.T) {
	t.Parallel()
	framework.Suite(t, "control-plane")

	server := kcptesting.SharedKcpServer(t)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerClusterName := logicalcluster.Name(consumerWorkspace.Spec.Cluster)

	cfg := server.BaseConfig(t)

	kubeClient, err := kcpkubernetesclientset.NewForConfig(rest.CopyConfig(cfg))
	require.NoError(t, err, "failed to construct kube client for server")

	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct kcp cluster client for server")

	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct dynamic cluster client for server")

	apifixtures.CreateSheriffsSchemaAndExport(t.Context(), t, providerPath, kcpClusterClient, "wild.wild.west", "board the wanderer")

	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), "wild.wild.west", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.APIExportIdentityValid), "could not wait for APIExport to be valid with identity hash")

	sheriffExport, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), "wild.wild.west", metav1.GetOptions{})
	require.NoError(t, err)
	identityHash := sheriffExport.Status.IdentityHash

	t.Logf("Found identity hash: %v", identityHash)
	apifixtures.BindToExport(t.Context(), t, providerPath, "wild.wild.west", consumerPath, kcpClusterClient)
	permissionClaims := defaultPermissionsClaims(identityHash)

	t.Logf("set up service provider with permission claims")
	setUpServiceProvider(t, dynamicClusterClient, kcpClusterClient, false, providerPath, cfg, permissionClaims)

	apcModifiers := []func([]apisv1alpha2.AcceptablePermissionClaim){
		selectorForResource("", "configmaps", "", apisv1alpha2.PermissionClaimSelector{
			LabelSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"test": "test",
				},
			},
		}),
		selectorForResource("", "secrets", "", apisv1alpha2.PermissionClaimSelector{
			LabelSelector: metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      "test",
						Operator: metav1.LabelSelectorOpIn,
						Values:   []string{"test1", "test2"},
					},
				},
			},
		}),
	}

	t.Logf("Set up binding")
	bindConsumerToProvider(t, consumerPath, providerPath, kcpClusterClient, cfg, permissionClaimsToAcceptable(permissionClaims, apcModifiers...)...)

	t.Logf("Validate that the permission claims are valid")
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsValid), "unable to see valid claims")
	binding, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
	require.NoError(t, err)
	if !reflect.DeepEqual(permissionClaims, binding.Status.ExportPermissionClaims) {
		require.Emptyf(t, cmp.Diff(permissionClaims, binding.Status.ExportPermissionClaims), "ExportPermissionClaims incorrect")
	}

	t.Logf("Validate that the permission claims were all applied")
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsApplied), "unable to see claims applied")

	t.Logf("Waiting for APIExport to have a virtual workspace URL for the bound workspace %q", consumerPath)
	apiExportVWCfg := rest.CopyConfig(cfg)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		apiExportEndpointSlice, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha1().APIExportEndpointSlices().Get(t.Context(), "today-cowboys", metav1.GetOptions{})
		if kcptestinghelpers.TolerateOrFail(t, err, kerrors.IsNotFound) {
			return false, fmt.Sprintf("waiting on APIExportEndpointSlice to be available %v", err.Error())
		}
		var found bool
		apiExportVWCfg.Host, found, err = framework.VirtualWorkspaceURL(t.Context(), kcpClusterClient, consumerWorkspace, framework.ExportVirtualWorkspaceURLs(apiExportEndpointSlice))
		require.NoError(t, err)
		return found, fmt.Sprintf("waiting for virtual workspace URLs to be available: %v", apiExportEndpointSlice.Status.APIExportEndpoints)
	}, wait.ForeverTestTimeout, time.Millisecond*100)

	vwKubeClient, err := kcpkubernetesclientset.NewForConfig(apiExportVWCfg)
	require.NoError(t, err, "error building kube client for %q", consumerPath)

	t.Logf("Create test resources in the consumer workspace")
	configMap1 := testConfigMapWithLabels(1, map[string]string{"env": "random1"})
	_, err = kubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Create(t.Context(), configMap1, metav1.CreateOptions{})
	require.NoError(t, err, "error creating configmap 1")

	configMap2 := testConfigMapWithLabels(2, map[string]string{"test": "test", "env": "random2"})
	_, err = kubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Create(t.Context(), configMap2, metav1.CreateOptions{})
	require.NoError(t, err, "error creating configmap 2")

	secret1 := testSecretMapWithLabels(1, map[string]string{"test": "test", "env": "random1"})
	_, err = kubeClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").Create(t.Context(), secret1, metav1.CreateOptions{})
	require.NoError(t, err, "error creating secret 1")

	secret2 := testSecretMapWithLabels(2, map[string]string{"test": "test1", "env": "random2"})
	_, err = kubeClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").Create(t.Context(), secret2, metav1.CreateOptions{})
	require.NoError(t, err, "error creating secret 2")

	secret3 := testSecretMapWithLabels(3, map[string]string{"test": "test2", "env": "prod3"})
	_, err = kubeClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").Create(t.Context(), secret3, metav1.CreateOptions{})
	require.NoError(t, err, "error creating secret 3")

	t.Logf("Make sure configmaps list shows only one item") // test-configmap-2 is expected
	// It takes some time for the permissions to be applied in the sharded setup, so we need to retry a couple of times
	var configmaps *corev1.ConfigMapList
	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		var cmErr error
		configmaps, cmErr = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").List(t.Context(), metav1.ListOptions{})
		if cmErr != nil {
			return false, cmErr.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "error listing configmaps")
	require.Len(t, configmaps.Items, 1, "expected 1 configmaps") // test-configmap-2
	require.Equal(t, configMap2.Name, configmaps.Items[0].Name, "expected to get configmap test-configmap-2")

	secrets, err := vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err, "error listing secrets in the virtual workspace")
	require.Len(t, secrets.Items, 2, "expected 2 secrets") // test-secret-2 and test-secret-3
	for _, secret := range secrets.Items {                 // we do this because we don't know if secrets are sorted in the response
		if secret.Name != secret2.Name && secret.Name != secret3.Name {
			require.Fail(t, "unexpected secret found", secret.Name)
		}
	}

	t.Logf("Create a configmap without labels in consumer workspace %q", consumerPath)
	configMap3 := testConfigMapWithLabels(3, nil)
	_, err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Create(t.Context(), configMap3, metav1.CreateOptions{})
	require.NoError(t, err, "error creating configmap")

	configMap3, err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Get(t.Context(), configMap3.Name, metav1.GetOptions{})
	require.NoError(t, err, "error getting created configmap")
	require.GreaterOrEqual(t, len(configMap3.Labels), 2, "expected at least two labels on configmap") // claimed + test labels
	require.Equal(t, "test", configMap3.Labels["test"], "expected label test to equal test")

	t.Logf("Create a secret with no required labels in consumer workspace %q", consumerPath)
	secret4 := testSecretMapWithLabels(4, map[string]string{"env": "prod"})
	_, err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").Create(t.Context(), secret4, metav1.CreateOptions{})
	require.Error(t, err, "expected error creating secret without labels due to matchExpressions")

	t.Logf("Create a secret with labels in consumer workspace %q", consumerPath)
	secret4.Labels = map[string]string{"test": "test1"}
	secret4, err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").Create(t.Context(), secret4, metav1.CreateOptions{})
	require.NoError(t, err, "error creating test secret")

	t.Logf("Verifying the label is correctly persisted on a created secret %q", consumerPath)
	secret4, err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").Get(t.Context(), secret4.Name, metav1.GetOptions{})
	require.NoError(t, err, "error getting created secret")
	require.GreaterOrEqual(t, len(secret4.Labels), 2, "expected at least two labels on secret") // claimed + test
	require.Equal(t, "test1", secret4.Labels["test"], "expected label test to equal test1")

	t.Logf("Delete a configmap without label selector")
	err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Delete(t.Context(), configMap1.Name, metav1.DeleteOptions{})
	require.Error(t, err, "expected error deleting configmap without label")

	t.Logf("Delete a configmap with label selector")
	err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Delete(t.Context(), configMap2.Name, metav1.DeleteOptions{})
	require.NoError(t, err, "error deleting configmap with label")

	t.Logf("Delete a secret without label selector")
	err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").Delete(t.Context(), secret1.Name, metav1.DeleteOptions{})
	require.Error(t, err, "expected error deleting secret without label")

	t.Logf("Delete a secret with label selector")
	err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").Delete(t.Context(), secret2.Name, metav1.DeleteOptions{})
	require.NoError(t, err, "error deleting secret with label")

	t.Logf("Update configmap with a new label")
	configMap3.Labels["tier"] = "random1"
	configMap3, err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Update(t.Context(), configMap3, metav1.UpdateOptions{})
	require.NoError(t, err, "error updating configmap with new label")
	require.Equal(t, "random1", configMap3.Labels["tier"], "expected label tier to equal random1")
	require.Equal(t, "test", configMap3.Labels["test"], "expected label test to equal test")

	t.Logf("Update configmap to drop the selector label") // no-op because of mutation
	delete(configMap3.Labels, "test")
	configMap3, err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Update(t.Context(), configMap3, metav1.UpdateOptions{})
	require.NoError(t, err, "error updating configmap with new label")
	require.Equal(t, "test", configMap3.Labels["test"], "expected label test to equal test")

	t.Logf("Update configmap to modifty the selector label") // error because selector label is a protected label
	configMap3.Labels["test"] = "test1"
	_, err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Update(t.Context(), configMap3, metav1.UpdateOptions{})
	require.Error(t, err, "expected error updating configmap with new label")

	t.Logf("Update secret with a new label")
	secret4.Labels["tier"] = "random1"
	secret4, err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").Update(t.Context(), secret4, metav1.UpdateOptions{})
	require.NoError(t, err, "error updating secret with new label")
	require.Equal(t, "random1", secret4.Labels["tier"], "expected label tier to equal random1")
	require.Equal(t, "test1", secret4.Labels["test"], "expected label test to equal test1")

	t.Logf("Update secret to drop the selector label") // error because no mutation for matchExpressions
	delete(secret4.Labels, "test")
	_, err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").Update(t.Context(), secret4, metav1.UpdateOptions{})
	require.Error(t, err, "error updating secret with new label")

	t.Logf("Update secret to modifty the selector label") // error because selector label is a protected label
	secret4.Labels["test"] = "test3"
	_, err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").Update(t.Context(), secret4, metav1.UpdateOptions{})
	require.Error(t, err, "expected error updating secret with new label")

	t.Logf("List configmaps after operations via VW")
	configmaps, err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err, "error listing configmaps inside %q", consumerPath)
	require.Len(t, configmaps.Items, 1, "expected 1 configmaps inside %q", consumerPath) // 1 test configmap with label

	t.Logf("List configmaps after operations via workspace")
	configmaps, err = kubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err, "error listing configmaps inside %q", consumerPath)
	require.Len(t, configmaps.Items, 3, "expected 3 configmaps inside %q", consumerPath) // default kube + 1 test configmap without label + 1 test configmaps with label

	t.Logf("List secrets after secrets via VW")
	secrets, err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err, "error listing secrets inside %q", consumerPath)
	require.Len(t, secrets.Items, 2, "expected 2 secrets inside %q", consumerPath) // 2 test secrets with labels

	t.Logf("List secrets after secrets via workspace")
	secrets, err = kubeClient.Cluster(consumerClusterName.Path()).CoreV1().Secrets("default").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err, "error listing secrets inside %q", consumerPath)
	require.Len(t, secrets.Items, 3, "expected 3 secrets inside %q", consumerPath) // 3 test secrets (one without label)

	t.Logf("Delete all configmaps from the VW")
	err = vwKubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").DeleteCollection(t.Context(), metav1.DeleteOptions{}, metav1.ListOptions{})
	require.NoError(t, err, "error deleting all configmaps")

	t.Logf("List configmaps after delete all via workspace")
	configmaps, err = kubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err, "error listing configmaps inside %q", consumerPath)
	require.Len(t, configmaps.Items, 2, "expected 2 configmaps inside %q", consumerPath) // kube default + 1 test configmap without label
}

func TestAPIBindingPermissionClaimsSelectorUpdate(t *testing.T) {
	t.Parallel()
	framework.Suite(t, "control-plane")

	server := kcptesting.SharedKcpServer(t)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerClusterName := logicalcluster.Name(consumerWorkspace.Spec.Cluster)

	cfg := server.BaseConfig(t)

	kubeClient, err := kcpkubernetesclientset.NewForConfig(rest.CopyConfig(cfg))
	require.NoError(t, err, "failed to construct kube client for server")

	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct kcp cluster client for server")

	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct dynamic cluster client for server")

	apifixtures.CreateSheriffsSchemaAndExport(t.Context(), t, providerPath, kcpClusterClient, "wild.wild.west", "board the wanderer")

	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), "wild.wild.west", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.APIExportIdentityValid), "could not wait for APIExport to be valid with identity hash")

	sheriffExport, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), "wild.wild.west", metav1.GetOptions{})
	require.NoError(t, err)
	identityHash := sheriffExport.Status.IdentityHash

	t.Logf("Found identity hash: %v", identityHash)
	apifixtures.BindToExport(t.Context(), t, providerPath, "wild.wild.west", consumerPath, kcpClusterClient)
	permissionClaims := defaultPermissionsClaims(identityHash)

	t.Logf("set up service provider with permission claims")
	setUpServiceProvider(t, dynamicClusterClient, kcpClusterClient, false, providerPath, cfg, permissionClaims)

	t.Logf("Set up binding with MatchAll selector initially")
	bindConsumerToProvider(t, consumerPath, providerPath, kcpClusterClient, cfg, permissionClaimsToAcceptable(permissionClaims)...)

	t.Logf("Validate that the permission claims are valid")
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsValid), "unable to see valid claims")

	t.Logf("Validate that the permission claims were all applied")
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsApplied), "unable to see claims applied")

	t.Logf("Create test resources in the consumer workspace")
	configMapWithTestLabel := testConfigMapWithLabels(1, map[string]string{"foo": "bar", "env": "dev"})
	_, err = kubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Create(t.Context(), configMapWithTestLabel, metav1.CreateOptions{})
	require.NoError(t, err, "error creating configmap with foo label")

	configMapWithEnvLabel := testConfigMapWithLabels(2, map[string]string{"env": "prod"})
	_, err = kubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Create(t.Context(), configMapWithEnvLabel, metav1.CreateOptions{})
	require.NoError(t, err, "error creating configmap with env label")

	t.Logf("Wait for permission claim labels to be applied on resources with MatchAll selector")
	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		cm, err := kubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Get(t.Context(), configMapWithTestLabel.Name, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		for key := range cm.Labels {
			if strings.HasPrefix(key, apisv1alpha2.APIExportPermissionClaimLabelPrefix) {
				return true, ""
			}
		}
		return false, "permission claim label not found"
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "waiting for permission claim label on configmap with MatchAll")

	cmWithTest, err := kubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Get(t.Context(), configMapWithTestLabel.Name, metav1.GetOptions{})
	require.NoError(t, err)
	hasClaimLabel := false
	for key := range cmWithTest.Labels {
		if strings.HasPrefix(key, apisv1alpha2.APIExportPermissionClaimLabelPrefix) {
			hasClaimLabel = true
			break
		}
	}
	require.True(t, hasClaimLabel, "expected configmap to have permission claim label with MatchAll")

	cmWithEnv, err := kubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Get(t.Context(), configMapWithEnvLabel.Name, metav1.GetOptions{})
	require.NoError(t, err)
	hasClaimLabel = false
	for key := range cmWithEnv.Labels {
		if strings.HasPrefix(key, apisv1alpha2.APIExportPermissionClaimLabelPrefix) {
			hasClaimLabel = true
			break
		}
	}
	require.True(t, hasClaimLabel, "expected configmap to have permission claim label with MatchAll")

	t.Logf("Update permission claim selector from MatchAll to match foo: bar")
	newAPCModifiers := []func([]apisv1alpha2.AcceptablePermissionClaim){
		selectorForResource("", "configmaps", "", apisv1alpha2.PermissionClaimSelector{
			LabelSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"foo": "bar",
				},
			},
		}),
	}

	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		binding, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
		require.NoError(t, err)
		binding.Spec.PermissionClaims = permissionClaimsToAcceptable(permissionClaims, newAPCModifiers...)
		_, err = kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Update(t.Context(), binding, metav1.UpdateOptions{})
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "error updating APIBinding with new selector")

	t.Logf("Wait for permission claims to be reapplied after selector change")
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "cowboys", metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsApplied), "unable to see claims reapplied after selector change")

	t.Logf("Verify permission claim labels were updated after selector change from MatchAll to foo:bar")
	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		cmWithTest, err := kubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Get(t.Context(), configMapWithTestLabel.Name, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		for key := range cmWithTest.Labels {
			if strings.HasPrefix(key, apisv1alpha2.APIExportPermissionClaimLabelPrefix) {
				return true, ""
			}
		}
		return false, "permission claim label not found on configmap with foo:bar"
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "waiting for permission claim label on configmap with foo:bar")

	kcptestinghelpers.Eventually(t, func() (success bool, reason string) {
		cmWithEnv, err := kubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Get(t.Context(), configMapWithEnvLabel.Name, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		for key := range cmWithEnv.Labels {
			if strings.HasPrefix(key, apisv1alpha2.APIExportPermissionClaimLabelPrefix) {
				return false, "permission claim label still exists on configmap without foo:bar"
			}
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "waiting for permission claim label to be removed from configmap without foo:bar")

	cmWithTest, err = kubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Get(t.Context(), configMapWithTestLabel.Name, metav1.GetOptions{})
	require.NoError(t, err)
	hasClaimLabel = false
	for key := range cmWithTest.Labels {
		if strings.HasPrefix(key, apisv1alpha2.APIExportPermissionClaimLabelPrefix) {
			hasClaimLabel = true
			break
		}
	}
	require.True(t, hasClaimLabel, "expected configmap with foo:bar label to have permission claim label after selector change")

	cmWithEnv, err = kubeClient.Cluster(consumerClusterName.Path()).CoreV1().ConfigMaps("default").Get(t.Context(), configMapWithEnvLabel.Name, metav1.GetOptions{})
	require.NoError(t, err)
	hasClaimLabel = false
	for key := range cmWithEnv.Labels {
		if strings.HasPrefix(key, apisv1alpha2.APIExportPermissionClaimLabelPrefix) {
			hasClaimLabel = true
			break
		}
	}
	require.False(t, hasClaimLabel, "expected configmap without foo:bar label to not have permission claim label after selector change")
}

func readonlyVerbsForResource(group, resource, identityHash string) func([]apisv1alpha2.PermissionClaim) {
	return func(pcs []apisv1alpha2.PermissionClaim) {
		for i, pc := range pcs {
			if pc.GroupResource.Group == group && pc.GroupResource.Resource == resource && pc.IdentityHash == identityHash {
				pcs[i].Verbs = []string{"list", "get"}
			}
		}
	}
}

func readwriteVerbsForResource(group, resource, identityHash string) func([]apisv1alpha2.PermissionClaim) {
	return func(pcs []apisv1alpha2.PermissionClaim) {
		for i, pc := range pcs {
			if pc.GroupResource.Group == group && pc.GroupResource.Resource == resource && pc.IdentityHash == identityHash {
				pcs[i].Verbs = []string{"list", "get", "create", "update", "patch"}
			}
		}
	}
}

func verbsForResource(group, resource, identityHash string, verbs []string) func([]apisv1alpha2.PermissionClaim) {
	return func(pcs []apisv1alpha2.PermissionClaim) {
		for i, pc := range pcs {
			if pc.GroupResource.Group == group && pc.GroupResource.Resource == resource && pc.IdentityHash == identityHash {
				pcs[i].Verbs = verbs
			}
		}
	}
}

func selectorForResource(group, resource, identityHash string, selector apisv1alpha2.PermissionClaimSelector) func([]apisv1alpha2.AcceptablePermissionClaim) {
	return func(pcs []apisv1alpha2.AcceptablePermissionClaim) {
		for i, pc := range pcs {
			if pc.GroupResource.Group == group && pc.GroupResource.Resource == resource && pc.IdentityHash == identityHash {
				pcs[i].Selector = selector
			}
		}
	}
}

func testConfigMapWithLabels(num int, labels map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("test-configmap-%d", num),
			Namespace: "default",
			Labels:    labels,
		},
		Data: map[string]string{"test": "test"},
	}
}

func testSecretMapWithLabels(num int, labels map[string]string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("test-secret-%d", num),
			Namespace: "default",
			Labels:    labels,
		},
		Data: map[string][]byte{"test": []byte("test")},
	}
}

func permissionClaimsToAcceptable(permissionClaims []apisv1alpha2.PermissionClaim, modifiers ...func([]apisv1alpha2.AcceptablePermissionClaim)) []apisv1alpha2.AcceptablePermissionClaim {
	acceptablePermissionClaims := make([]apisv1alpha2.AcceptablePermissionClaim, 0, len(permissionClaims))
	for _, pc := range permissionClaims {
		acceptablePermissionClaims = append(acceptablePermissionClaims, apisv1alpha2.AcceptablePermissionClaim{
			ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
				PermissionClaim: pc,
				Selector: apisv1alpha2.PermissionClaimSelector{
					MatchAll: true,
				},
			},
			State: apisv1alpha2.ClaimAccepted,
		})
	}

	for _, modifier := range modifiers {
		modifier(acceptablePermissionClaims)
	}

	return acceptablePermissionClaims
}
