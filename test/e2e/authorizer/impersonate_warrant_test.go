/*
Copyright 2024 The kcp Authors.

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

package authorizer

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/client-go/rest"
	rbacregistryvalidation "k8s.io/kubernetes/pkg/registry/rbac/validation"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"
	kcptestingserver "github.com/kcp-dev/sdk/testing/server"

	"github.com/kcp-dev/kcp/pkg/authorization"
	"github.com/kcp-dev/kcp/pkg/authorization/bootstrap"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestImpersonationWarrantScoping is the regression test for warrant forgery
// through impersonation: a user who is admin of their own workspace, and hence
// allowed to impersonate there, must not be able to attach an unscoped
// authorization.kcp.io/warrant and have that warrant honored in other
// workspaces. The server scopes client-supplied warrants to the workspace the
// impersonation happens in.
//
// The cross-workspace check used here is the "bind" permission the APIBinding
// admission evaluates in the provider workspace.
func TestImpersonationWarrantScoping(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.SerialSuite)

	ctx, cancelFn := context.WithCancel(context.Background())
	t.Cleanup(cancelFn)

	server := kcptesting.PrivateKcpServer(t,
		kcptesting.WithDefaultTokenAuthFile(t),
		kcptestingserver.WithCustomArguments("--feature-gates=Warrants=true"),
	)
	cfg := server.BaseConfig(t)

	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)
	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)

	basePath, _ := kcptesting.NewWorkspaceFixture(t, server, logicalcluster.NewPath("root"), kcptesting.WithNamePrefix("warrant-forgery"))
	providerPath, providerWS := kcptesting.NewWorkspaceFixture(t, server, basePath, kcptesting.WithName("provider"))
	consumerPath, consumerWS := kcptesting.NewWorkspaceFixture(t, server, basePath, kcptesting.WithName("consumer"))

	t.Logf("Create an APIExport in provider workspace %q without granting anybody bind permissions", providerPath)
	export := &apisv1alpha2.APIExport{ObjectMeta: metav1.ObjectMeta{Name: "forgery-target"}}
	_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(ctx, export, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Logf("Make user-1 admin of consumer workspace %q only", consumerPath)
	framework.AdmitWorkspaceAccess(ctx, t, kubeClusterClient, consumerPath, []string{"user-1"}, nil, true)

	t.Log("Impersonate user-1 as itself, with a forged, unscoped warrant")
	forgedCfg := framework.StaticTokenUserConfig("user-1", cfg)
	forgedCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "user-1",
		Extra: map[string][]string{
			rbacregistryvalidation.WarrantExtraKey: {`{"user":"forged","groups":["forged-group"]}`},
		},
	}
	forgedKcpClient, err := kcpclientset.NewForConfig(forgedCfg)
	require.NoError(t, err)
	forgedKubeClient, err := kcpkubernetesclientset.NewForConfig(forgedCfg)
	require.NoError(t, err)

	t.Log("The impersonation itself works: user-1 is admin in consumer and can list APIBindings there")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := forgedKcpClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().List(ctx, metav1.ListOptions{})
		return err == nil, fmt.Sprintf("%v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100, "user-1 should be able to list APIBindings in consumer")

	t.Log("The forged warrant is scoped to consumer: it grants nothing in the provider workspace")
	_, err = forgedKcpClient.Cluster(providerPath).ApisV1alpha2().APIExports().List(ctx, metav1.ListOptions{})
	require.True(t, apierrors.IsForbidden(err), "expected forbidden listing APIExports in provider with forged warrant, got: %v", err)

	t.Log("The forged warrant does not satisfy the bind check in provider: binding the export from consumer is forbidden")
	binding := &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "forgery-target"},
		Spec: apisv1alpha2.APIBindingSpec{
			Reference: apisv1alpha2.BindingReference{
				Export: &apisv1alpha2.ExportBindingReference{
					Path: providerPath.String(),
					Name: export.Name,
				},
			},
		},
	}
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := forgedKcpClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Create(ctx, binding, metav1.CreateOptions{})
		if err == nil || apierrors.IsAlreadyExists(err) {
			return false, "binding with forged warrant unexpectedly succeeded: the warrant was not scoped to the consumer workspace"
		}
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "no permission to bind") {
			return false, fmt.Sprintf("expected bind permission denial, got: %v", err)
		}
		return true, ""
	}, wait.ForeverTestTimeout, time.Millisecond*100, "binding with forged warrant must be forbidden by the bind check")

	t.Log("Control: the same unscoped warrant is confined to consumer, so granting bind to system:cluster:<consumer> in provider makes it work")
	_, err = kubeClusterClient.Cluster(providerPath).RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "bind-forgery-target"},
		Rules: []rbacv1.PolicyRule{{
			Verbs:         []string{"bind"},
			APIGroups:     []string{apisv1alpha2.SchemeGroupVersion.Group},
			Resources:     []string{"apiexports"},
			ResourceNames: []string{export.Name},
		}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = kubeClusterClient.Cluster(providerPath).RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "bind-forgery-target"},
		Subjects:   []rbacv1.Subject{{Kind: "Group", Name: "system:cluster:" + consumerWS.Spec.Cluster}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.SchemeGroupVersion.Group, Kind: "ClusterRole", Name: "bind-forgery-target"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := forgedKcpClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Create(ctx, binding, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return true, ""
		}
		return err == nil, fmt.Sprintf("%v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100, "binding must succeed once system:cluster:<consumer> may bind")

	t.Log("The scoped warrant shows up in SelfSubjectReview with the consumer scope added")
	review, err := forgedKubeClient.Cluster(consumerPath).AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	require.NoError(t, err)
	warrants := review.Status.UserInfo.Extra[rbacregistryvalidation.WarrantExtraKey]
	require.Len(t, warrants, 1)
	require.Contains(t, warrants[0], `"authentication.kcp.io/scopes":["cluster:`+consumerWS.Spec.Cluster+`"]`, "warrant should have been scoped to the consumer cluster")

	t.Log("A warrant for a service account claiming to live in the provider cluster is rejected outright: scoping cannot neutralize the global service account identity")
	saWarrantCfg := framework.StaticTokenUserConfig("user-1", cfg)
	saWarrantCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "user-1",
		Extra: map[string][]string{
			rbacregistryvalidation.WarrantExtraKey: {`{"user":"system:serviceaccount:default:controller","extra":{"` + serviceaccount.ClusterNameKey + `":["` + providerWS.Spec.Cluster + `"]}}`},
		},
	}
	saWarrantClient, err := kcpkubernetesclientset.NewForConfig(saWarrantCfg)
	require.NoError(t, err)
	_, err = saWarrantClient.Cluster(consumerPath).AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	require.True(t, apierrors.IsForbidden(err), "expected forbidden, got: %v", err)
	require.Contains(t, err.Error(), serviceaccount.ClusterNameKey)

	t.Log("Impersonating a service account that claims to live in the provider cluster is rejected as well")
	saCfg := framework.StaticTokenUserConfig("user-1", cfg)
	saCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:default:controller",
		Extra:    map[string][]string{serviceaccount.ClusterNameKey: {providerWS.Spec.Cluster}},
	}
	saClient, err := kcpkubernetesclientset.NewForConfig(saCfg)
	require.NoError(t, err)
	_, err = saClient.Cluster(consumerPath).AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	require.True(t, apierrors.IsForbidden(err), "expected forbidden, got: %v", err)

	t.Log("Control: impersonating a service account of the consumer cluster itself is allowed")
	localSACfg := framework.StaticTokenUserConfig("user-1", cfg)
	localSACfg.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:default:controller",
		Extra:    map[string][]string{serviceaccount.ClusterNameKey: {consumerWS.Spec.Cluster}},
	}
	localSAClient, err := kcpkubernetesclientset.NewForConfig(localSACfg)
	require.NoError(t, err)
	_, err = localSAClient.Cluster(consumerPath).AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	require.NoError(t, err)
}

// TestImpersonationWarrantPrivilegedGroups is the regression test for minting
// privileged groups through a warrant: the authorizers treat the groups of a
// warrant like the groups of the user itself, so a user who is admin of their
// own workspace, and hence allowed to impersonate there, must not be able to
// attach a warrant carrying a group they could not impersonate directly.
//
// The consequence checked here is the APIExport status, which only kcp itself
// may write: a warrant for system:kcp:external-logical-cluster-admin and
// system:kcp:admin used to bypass that gate.
func TestImpersonationWarrantPrivilegedGroups(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.SerialSuite)

	ctx, cancelFn := context.WithCancel(context.Background())
	t.Cleanup(cancelFn)

	server := kcptesting.PrivateKcpServer(t,
		kcptesting.WithDefaultTokenAuthFile(t),
		kcptestingserver.WithCustomArguments("--feature-gates=Warrants=true"),
	)
	cfg := server.BaseConfig(t)

	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)

	wsPath, ws := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithNamePrefix("warrant-groups"))

	t.Logf("Make user-1 admin of workspace %q", wsPath)
	framework.AdmitWorkspaceAccess(ctx, t, kubeClusterClient, wsPath, []string{"user-1"}, nil, true)

	user1Cfg := framework.StaticTokenUserConfig("user-1", cfg)
	user1KcpClient, err := kcpclientset.NewForConfig(user1Cfg)
	require.NoError(t, err)

	t.Log("user-1 creates an APIExport")
	export := &apisv1alpha2.APIExport{ObjectMeta: metav1.ObjectMeta{Name: "status-target"}}
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := user1KcpClient.Cluster(wsPath).ApisV1alpha2().APIExports().Create(ctx, export, metav1.CreateOptions{})
		return err == nil || apierrors.IsAlreadyExists(err), fmt.Sprintf("%v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100, "user-1 should be able to create an APIExport")

	// impersonated returns the config of user-1 impersonating itself with the given warrants.
	impersonated := func(warrants ...string) *rest.Config {
		c := framework.StaticTokenUserConfig("user-1", cfg)
		c.Impersonate = rest.ImpersonationConfig{
			UserName: "user-1",
			Extra:    map[string][]string{rbacregistryvalidation.WarrantExtraKey: warrants},
		}
		return c
	}
	patchStatus := func(c *rest.Config) error {
		client, err := kcpclientset.NewForConfig(c)
		require.NoError(t, err)
		_, err = client.Cluster(wsPath).ApisV1alpha2().APIExports().Patch(ctx, export.Name, types.MergePatchType,
			[]byte(`{"status":{"identityHash":"forged"}}`), metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}}, "status")
		return err
	}
	selfReview := func(c *rest.Config, path logicalcluster.Path) (*authenticationv1.SelfSubjectReview, error) {
		client, err := kcpkubernetesclientset.NewForConfig(c)
		require.NoError(t, err)
		return client.Cluster(path).AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	}

	t.Log("Control: user-1 may not write the APIExport status")
	err = patchStatus(user1Cfg)
	require.True(t, apierrors.IsForbidden(err), "expected forbidden, got: %v", err)

	t.Log("Control: user-1 may impersonate with a warrant carrying an ordinary group, which does not open the status either")
	ordinaryCfg := impersonated(`{"user":"ordinary","groups":["ordinary-group"]}`)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := selfReview(ordinaryCfg, wsPath)
		return err == nil, fmt.Sprintf("%v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100, "impersonation with an ordinary warrant should be allowed")
	err = patchStatus(ordinaryCfg)
	require.True(t, apierrors.IsForbidden(err), "expected forbidden, got: %v", err)
	require.NotContains(t, err.Error(), "warrant", "an ordinary warrant must be denied by authorization, not by warrant validation")

	t.Log("Control: user-1 may not impersonate a privileged group directly")
	directCfg := framework.StaticTokenUserConfig("user-1", cfg)
	directCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "user-1",
		Groups:   []string{bootstrap.SystemExternalLogicalClusterAdmin, bootstrap.SystemKcpAdminGroup},
	}
	err = patchStatus(directCfg)
	require.True(t, apierrors.IsForbidden(err), "expected forbidden, got: %v", err)

	nested := func(warrant string) string {
		bs, err := json.Marshal(rbacregistryvalidation.Warrant{
			User:  "outer",
			Extra: map[string][]string{rbacregistryvalidation.WarrantExtraKey: {warrant}},
		})
		require.NoError(t, err)
		return string(bs)
	}
	managementWarrant := `{"user":"probe","groups":["` + bootstrap.SystemExternalLogicalClusterAdmin + `","` + bootstrap.SystemKcpAdminGroup + `"]}`

	t.Log("A warrant for the management and admin groups does not open the APIExport status")
	err = patchStatus(impersonated(managementWarrant))
	require.True(t, apierrors.IsForbidden(err), "the warrant bypassed the status gate, expected forbidden, got: %v", err)

	for name, warrant := range map[string]string{
		"management and admin groups":          managementWarrant,
		"nested management and admin groups":   nested(managementWarrant),
		"doubly nested management and admin":   nested(nested(managementWarrant)),
		"internal logical cluster admin":       `{"user":"probe","groups":["` + bootstrap.SystemLogicalClusterAdmin + `"]}`,
		"workspace bootstrapper":               `{"user":"probe","groups":["` + bootstrap.SystemKcpWorkspaceBootstrapper + `"]}`,
		"system:masters":                       `{"user":"probe","groups":["` + bootstrap.SystemMastersGroup + `"]}`,
		"initializer lifecycle group":          `{"user":"probe","groups":["` + authorization.InitializerGroup("root:universal") + `"]}`,
		"terminator lifecycle group":           `{"user":"probe","groups":["` + authorization.TerminatorGroup("root:universal") + `"]}`,
		"nested initializer lifecycle group":   nested(`{"user":"probe","groups":["` + authorization.InitializerGroup("root:universal") + `"]}`),
		"privileged group next to an ordinary": `{"user":"probe","groups":["ordinary-group","` + bootstrap.SystemKcpAdminGroup + `"]}`,
	} {
		t.Logf("user-1 may not impersonate with a warrant carrying %s", name)
		err = patchStatus(impersonated(warrant))
		require.True(t, apierrors.IsForbidden(err), "%s: expected forbidden, got: %v", name, err)
		require.Contains(t, err.Error(), "warrant: impersonating the groups", "%s: the warrant itself must be rejected", name)

		_, err = selfReview(impersonated(`{"user":"ordinary","groups":["ordinary-group"]}`, warrant), wsPath)
		require.True(t, apierrors.IsForbidden(err), "%s: expected forbidden next to an ordinary warrant, got: %v", name, err)
	}

	t.Log("user-1 may not turn a SubjectAccessReview into a deep one with a system:masters warrant")
	deepSARClient, err := kcpkubernetesclientset.NewForConfig(authorization.WithDeepSARConfig(impersonated(`{"user":"probe","groups":["` + bootstrap.SystemMastersGroup + `"]}`)))
	require.NoError(t, err)
	_, err = deepSARClient.Cluster(wsPath).AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User: "anybody",
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Verb:     "get",
				Group:    apisv1alpha2.SchemeGroupVersion.Group,
				Resource: "apiexports",
			},
		},
	}, metav1.CreateOptions{})
	require.True(t, apierrors.IsForbidden(err), "expected forbidden, got: %v", err)

	t.Log("Control: system:masters may impersonate with a warrant carrying a privileged group, as the virtual workspaces do")
	mastersCfg := server.RootShardSystemMasterBaseConfig(t)
	mastersCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "puppet",
		Extra:    map[string][]string{rbacregistryvalidation.WarrantExtraKey: {managementWarrant}},
	}
	// root is always served by the root shard, which is what the system:masters config talks to.
	review, err := selfReview(mastersCfg, core.RootCluster.Path())
	require.NoError(t, err)
	require.Equal(t, []string{managementWarrant}, []string(review.Status.UserInfo.Extra[rbacregistryvalidation.WarrantExtraKey]))

	t.Logf("Control: user-1 keeps ordinary access to workspace %q (cluster %s)", wsPath, ws.Spec.Cluster)
	_, err = user1KcpClient.Cluster(wsPath).ApisV1alpha2().APIExports().Get(ctx, export.Name, metav1.GetOptions{})
	require.NoError(t, err)
}

// TestWarrantsDisabled verifies that a server without the Warrants feature gate
// honors no warrant: every request and SubjectAccessReview of a user carrying
// one is denied, whoever attached it.
func TestWarrantsDisabled(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.SerialSuite)

	ctx := t.Context()

	server := kcptesting.PrivateKcpServer(t,
		kcptesting.WithDefaultTokenAuthFile(t),
		kcptestingserver.WithCustomArguments("--feature-gates=Warrants=false"),
	)
	cfg := server.BaseConfig(t)

	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)

	wsPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithNamePrefix("warrants-disabled"))

	t.Logf("Make user-1 admin of workspace %q", wsPath)
	framework.AdmitWorkspaceAccess(ctx, t, kubeClusterClient, wsPath, []string{"user-1"}, nil, true)

	listConfigMaps := func(c *rest.Config) error {
		client, err := kcpkubernetesclientset.NewForConfig(c)
		require.NoError(t, err)
		_, err = client.Cluster(wsPath).CoreV1().ConfigMaps("default").List(ctx, metav1.ListOptions{})
		return err
	}
	warrant := map[string][]string{rbacregistryvalidation.WarrantExtraKey: {`{"user":"ordinary","groups":["ordinary-group"]}`}}

	t.Log("Control: user-1 may list ConfigMaps, also when impersonating itself")
	user1Cfg := framework.StaticTokenUserConfig("user-1", cfg)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		err := listConfigMaps(user1Cfg)
		return err == nil, fmt.Sprintf("%v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100, "user-1 should be able to list ConfigMaps")
	selfCfg := framework.StaticTokenUserConfig("user-1", cfg)
	selfCfg.Impersonate = rest.ImpersonationConfig{UserName: "user-1"}
	require.NoError(t, listConfigMaps(selfCfg))

	t.Log("user-1 is denied when it carries a warrant, even one granting nothing")
	warrantCfg := framework.StaticTokenUserConfig("user-1", cfg)
	warrantCfg.Impersonate = rest.ImpersonationConfig{UserName: "user-1", Extra: warrant}
	err = listConfigMaps(warrantCfg)
	require.True(t, apierrors.IsForbidden(err), "expected forbidden, got: %v", err)

	t.Log("system:masters is denied when the user it impersonates carries a warrant: kcp components cannot use warrants either")
	mastersCfg := server.RootShardSystemMasterBaseConfig(t)
	mastersCfg.Impersonate = rest.ImpersonationConfig{UserName: "user-1", Extra: warrant}
	err = listConfigMaps(mastersCfg)
	require.True(t, apierrors.IsForbidden(err), "expected forbidden, got: %v", err)

	t.Log("Control: system:masters may impersonate user-1 without a warrant")
	mastersCfg.Impersonate = rest.ImpersonationConfig{UserName: "user-1"}
	require.NoError(t, listConfigMaps(mastersCfg))

	review := func(extra map[string]authorizationv1.ExtraValue) *authorizationv1.SubjectAccessReview {
		sar, err := kubeClusterClient.Cluster(wsPath).AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{
				User:  "user-1",
				Extra: extra,
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Namespace: "default",
					Verb:      "list",
					Resource:  "configmaps",
				},
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		return sar
	}

	t.Log("Control: a SubjectAccessReview for user-1 is allowed")
	require.True(t, review(nil).Status.Allowed)

	t.Log("A SubjectAccessReview for user-1 carrying a warrant is denied")
	sar := review(map[string]authorizationv1.ExtraValue{rbacregistryvalidation.WarrantExtraKey: warrant[rbacregistryvalidation.WarrantExtraKey]})
	require.False(t, sar.Status.Allowed)
	require.True(t, sar.Status.Denied)
}

// TestImpersonationReservedExtraRejected verifies that only system:masters may
// impersonate kcp-reserved extra keys that have no scoped semantics, while
// scopes keep being accepted from everybody.
func TestImpersonationReservedExtraRejected(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	ctx, cancelFn := context.WithCancel(context.Background())
	t.Cleanup(cancelFn)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)

	org, ws := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))

	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)

	t.Log("Make user-1 an admin of the org")
	framework.AdmitWorkspaceAccess(ctx, t, kubeClusterClient, org, []string{"user-1"}, []string{"cluster-admin"}, true)

	selfReview := func(c kcpkubernetesclientset.ClusterInterface, path logicalcluster.Path) error {
		_, err := c.AuthenticationV1().SelfSubjectReviews().Cluster(path).Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
		return err
	}

	t.Log("user-1 may impersonate with a scopes extra")
	scopedCfg := framework.StaticTokenUserConfig("user-1", cfg)
	scopedCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "user-1",
		Extra:    map[string][]string{rbacregistryvalidation.ScopeExtraKey: {"cluster:" + ws.Spec.Cluster}},
	}
	scopedClient, err := kcpkubernetesclientset.NewForConfig(scopedCfg)
	require.NoError(t, err)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		err := selfReview(scopedClient, org)
		return err == nil, fmt.Sprintf("%v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100, "impersonation with a scopes extra should be allowed")

	t.Log("user-1 may not impersonate a reserved kcp.io extra")
	reservedCfg := framework.StaticTokenUserConfig("user-1", cfg)
	reservedCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "user-1",
		Extra:    map[string][]string{"authentication.kcp.io/reserved": {"value"}},
	}
	reservedClient, err := kcpkubernetesclientset.NewForConfig(reservedCfg)
	require.NoError(t, err)
	err = selfReview(reservedClient, org)
	require.True(t, apierrors.IsForbidden(err), "expected forbidden, got: %v", err)
	require.Contains(t, err.Error(), "is not allowed for the requestor")

	t.Log("system:masters may impersonate a reserved kcp.io extra")
	framework.AdmitWorkspaceAccess(ctx, t, kubeClusterClient, core.RootCluster.Path(), []string{"puppet"}, nil, false)
	mastersCfg := server.RootShardSystemMasterBaseConfig(t)
	mastersCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "puppet",
		Extra:    map[string][]string{"authentication.kcp.io/reserved": {"value"}},
	}
	mastersClient, err := kcpkubernetesclientset.NewForConfig(mastersCfg)
	require.NoError(t, err)
	// root is always served by the root shard, which is what the system:masters config talks to.
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		err := selfReview(mastersClient, core.RootCluster.Path())
		return err == nil, fmt.Sprintf("%v", err)
	}, wait.ForeverTestTimeout, time.Millisecond*100, "system:masters should be allowed to impersonate a reserved extra")
}
