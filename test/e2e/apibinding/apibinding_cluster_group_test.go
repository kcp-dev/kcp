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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"

	apibindingadmission "github.com/kcp-dev/kcp/pkg/admission/apibinding"
	"github.com/kcp-dev/kcp/test/e2e/fixtures/authfixtures"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestAPIBindingClusterGroup tests that a provider can allow binding an
// APIExport from one consumer workspace through the
// system:kcp:apibinding:cluster:<consumer-cluster> group, and only from there:
//
//   - a globally authenticated user (no workspace authentication, so no
//     system:cluster:<...> group) can bind in the consumer workspace,
//   - a service account from the consumer workspace can bind in the consumer
//     workspace,
//   - neither of them can bind the APIExport from another workspace
//     ("leecher") that lets them create APIBindings. The service account
//     still carries system:cluster:<consumer-cluster> as its origin there,
//     which must not be confused with the place the APIBinding lives in.
func TestAPIBindingClusterGroup(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	baseWsPath, _ := kcptesting.NewWorkspaceFixture(t, server, logicalcluster.NewPath("root"), kcptesting.WithNamePrefix("apibinding-cluster-group"))

	kcpConfig := server.BaseConfig(t)
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(kcpConfig)
	require.NoError(t, err)
	kcpClusterClient, err := kcpclientset.NewForConfig(kcpConfig)
	require.NoError(t, err)

	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, baseWsPath, kcptesting.WithName("provider"))
	consumerPath, consumerWS := kcptesting.NewWorkspaceFixture(t, server, baseWsPath, kcptesting.WithName("consumer"))
	leecherPath, _ := kcptesting.NewWorkspaceFixture(t, server, baseWsPath, kcptesting.WithName("leecher"))

	t.Log("Create APIExport in provider")
	export := &apisv1alpha2.APIExport{ObjectMeta: metav1.ObjectMeta{Name: "widgets"}}
	_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), export, metav1.CreateOptions{})
	require.NoError(t, err)

	bindingClusterGroup := apibindingadmission.BindingClusterGroupPrefix + consumerWS.Spec.Cluster
	t.Logf("Allow binding the APIExport from consumer through group %s", bindingClusterGroup)
	createClusterRoleAndBinding(t, kubeClusterClient, providerPath, "bind-widgets",
		[]rbacv1.PolicyRule{{
			Verbs:         []string{"bind"},
			APIGroups:     []string{"apis.kcp.io"},
			Resources:     []string{"apiexports"},
			ResourceNames: []string{export.Name},
		}},
		rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: bindingClusterGroup},
	)

	t.Log("Allow every authenticated user, including foreign service accounts, to manage APIBindings in consumer and leecher")
	manageAPIBindings := []rbacv1.PolicyRule{
		{Verbs: []string{"*"}, APIGroups: []string{"apis.kcp.io"}, Resources: []string{"apibindings"}},
		{Verbs: []string{"access"}, NonResourceURLs: []string{"/"}},
	}
	authenticated := rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:authenticated"}
	for _, path := range []logicalcluster.Path{consumerPath, leecherPath} {
		createClusterRoleAndBinding(t, kubeClusterClient, path, "manage-apibindings", manageAPIBindings, authenticated)
	}
	framework.AdmitWorkspaceAccess(t.Context(), t, kubeClusterClient, baseWsPath, []string{"user-1"}, nil, false)

	t.Log("Create a service account in consumer")
	_, tokenSecret := authfixtures.CreateServiceAccount(t, kubeClusterClient, consumerPath, "default", "binder-")

	userClient, err := kcpclientset.NewForConfig(framework.StaticTokenUserConfig("user-1", kcpConfig))
	require.NoError(t, err)
	saClient, err := kcpclientset.NewForConfig(framework.ConfigWithToken(string(tokenSecret.Data["token"]), kcpConfig))
	require.NoError(t, err)

	newBinding := func(name string) *apisv1alpha2.APIBinding {
		return &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: apisv1alpha2.APIBindingSpec{
				Reference: apisv1alpha2.BindingReference{
					Export: &apisv1alpha2.ExportBindingReference{Path: providerPath.String(), Name: export.Name},
				},
			},
		}
	}

	// The bind check runs after RBAC has allowed creating the APIBinding, so
	// "no permission to bind" proves that the request reached it.
	const bindDenied = "no permission to bind to export"

	for _, tc := range []struct {
		name   string
		client kcpclientset.ClusterInterface
	}{
		{name: "user", client: userClient},
		{name: "serviceaccount", client: saClient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			t.Logf("%s binds the APIExport in consumer", tc.name)
			kcptestinghelpers.Eventually(t, func() (bool, string) {
				_, err := tc.client.Cluster(consumerPath).ApisV1alpha2().APIBindings().Create(t.Context(), newBinding("by-"+tc.name), metav1.CreateOptions{})
				return err == nil, fmt.Sprintf("error creating APIBinding in consumer: %v", err)
			}, wait.ForeverTestTimeout, 100*time.Millisecond)

			t.Logf("%s cannot bind the APIExport in leecher", tc.name)
			kcptestinghelpers.Eventually(t, func() (bool, string) {
				_, err := tc.client.Cluster(leecherPath).ApisV1alpha2().APIBindings().Create(t.Context(), newBinding("by-"+tc.name), metav1.CreateOptions{})
				if err == nil {
					return false, "unexpectedly created APIBinding in leecher"
				}
				return apierrors.IsForbidden(err) && strings.Contains(err.Error(), bindDenied), fmt.Sprintf("waiting for the bind check to deny, got: %v", err)
			}, wait.ForeverTestTimeout, 100*time.Millisecond)

			_, err := kcpClusterClient.Cluster(leecherPath).ApisV1alpha2().APIBindings().Get(t.Context(), "by-"+tc.name, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "APIBinding must not exist in leecher, got: %v", err)
		})
	}
}

func createClusterRoleAndBinding(t *testing.T, client kcpkubernetesclientset.ClusterInterface, path logicalcluster.Path, name string, rules []rbacv1.PolicyRule, subject rbacv1.Subject) {
	t.Helper()

	_, err := client.Cluster(path).RbacV1().ClusterRoles().Create(t.Context(), &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Rules:      rules,
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = client.Cluster(path).RbacV1().ClusterRoleBindings().Create(t.Context(), &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Subjects:   []rbacv1.Subject{subject},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
}
