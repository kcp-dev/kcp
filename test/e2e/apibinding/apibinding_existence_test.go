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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"

	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// A user must not be able to tell an APIExport they may not bind from one that does not exist.
// An APIBinding that does not pass the schema validation used to be answered
// with the validation errors if the APIExport exists, and with 403 if not.
func TestAPIBindingDoesNotTellWhetherAnAPIExportExists(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)
	consumerPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())
	_, provider := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())
	providerCluster := logicalcluster.Name(provider.Spec.Cluster)

	kcpClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	_, err = kcpClient.Cluster(providerCluster.Path()).ApisV1alpha2().APIExports().Create(t.Context(), &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "existing"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	const userName = "apiexport-prober"
	kubeClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)
	framework.AdmitWorkspaceAccess(t.Context(), t, kubeClient, consumerPath, []string{userName}, nil, true)
	userClient, err := kcpdynamic.NewForConfig(server.ClientCAUserConfig(t, cfg, userName))
	require.NoError(t, err)

	bindings := userClient.Cluster(consumerPath).Resource(apisv1alpha2.SchemeGroupVersion.WithResource("apibindings"))
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := bindings.List(t.Context(), metav1.ListOptions{})
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, wait.ForeverTestTimeout/100, "waiting for the user to have access to the consumer workspace")

	adminClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := adminClient.Cluster(consumerPath).Resource(apisv1alpha2.SchemeGroupVersion.WithResource("apibindings")).
			Create(t.Context(), newBinding(providerCluster, "existing"), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, wait.ForeverTestTimeout/100, "waiting for the admission to know the APIExport")

	claims := map[string][]interface{}{
		"valid APIBinding": nil,
		"APIBinding that fails the schema validation": {
			map[string]interface{}{"group": "", "resource": "configmaps", "state": "Invalid"},
		},
	}
	for title, permissionClaims := range claims {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			bind := func(exportName string) error {
				binding := newBinding(providerCluster, exportName)
				if permissionClaims != nil {
					require.NoError(t, unstructured.SetNestedSlice(binding.Object, permissionClaims, "spec", "permissionClaims"))
				}
				_, err := bindings.Create(t.Context(), binding, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
				return err
			}

			missing, existing := bind("missing"), bind("existing")
			require.True(t, apierrors.IsForbidden(missing), "expected forbidden, got: %v", missing)
			require.True(t, apierrors.IsForbidden(existing), "expected forbidden, got: %v", existing)
			require.Equal(t, strings.ReplaceAll(missing.Error(), "missing", "existing"), existing.Error())
		})
	}
}

func newBinding(exportCluster logicalcluster.Name, exportName string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": apisv1alpha2.SchemeGroupVersion.String(),
		"kind":       "APIBinding",
		"metadata":   map[string]interface{}{"name": "probe"},
		"spec": map[string]interface{}{
			"reference": map[string]interface{}{
				"export": map[string]interface{}{"path": exportCluster.String(), "name": exportName},
			},
		},
	}}
}
