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
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"

	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// A user must not be able to tell from the virtual workspace of an APIExport they may not use
// whether the APIExport or its logical cluster exist.
func TestAPIExportVirtualWorkspaceDoesNotTellWhetherAnAPIExportExists(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)
	providerPath, provider := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())
	consumerPath, consumer := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())
	providerCluster := logicalcluster.Name(provider.Spec.Cluster)

	kcpClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	_, err = kcpClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "existing"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	// The APIExportEndpointSlice lists the virtual workspace of a shard once the export is bound on it.
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kcpClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Create(t.Context(), &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "existing"},
			Spec: apisv1alpha2.APIBindingSpec{
				Reference: apisv1alpha2.BindingReference{
					Export: &apisv1alpha2.ExportBindingReference{Path: providerPath.String(), Name: "existing"},
				},
			},
		}, metav1.CreateOptions{})
		return err == nil, fmt.Sprintf("error creating APIBinding: %v", err)
	}, wait.ForeverTestTimeout, wait.ForeverTestTimeout/100)

	var virtualWorkspace *url.URL
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		slice, err := kcpClient.Cluster(providerPath).ApisV1alpha1().APIExportEndpointSlices().Get(t.Context(), "existing", metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		raw, found, err := framework.VirtualWorkspaceURL(t.Context(), cfg, consumer, framework.ExportVirtualWorkspaceURLs(slice))
		if err != nil || !found {
			return false, fmt.Sprintf("waiting for the virtual workspace URL: %v", err)
		}
		virtualWorkspace, err = url.Parse(raw)
		return err == nil, fmt.Sprintf("error parsing %q: %v", raw, err)
	}, wait.ForeverTestTimeout, wait.ForeverTestTimeout/100)

	// get returns the status and the body of the answer for the export and what follows it in the path.
	// The export is replaced in the body: an answer may repeat the path of the request.
	get := func(userCfg *rest.Config, exportCluster, exportName, suffix string) (int, string) {
		transport, err := rest.TransportFor(userCfg)
		require.NoError(t, err)
		target := *virtualWorkspace
		target.Path = path.Join("/services/apiexport", exportCluster, exportName) + suffix
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target.String(), http.NoBody)
		require.NoError(t, err)
		resp, err := (&http.Client{Transport: transport}).Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, strings.ReplaceAll(string(body), path.Join(exportCluster, exportName), "<export>")
	}

	const apiBindings = "/apis/apis.kcp.io/v1alpha2/apibindings"
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		code, body := get(cfg, providerCluster.String(), "existing", "/clusters/*"+apiBindings)
		return code == http.StatusOK, body
	}, wait.ForeverTestTimeout, wait.ForeverTestTimeout/100, "waiting for the virtual workspace to know the APIExport")

	// A user that is nobody in particular: it has no access to any workspace.
	userCfg := server.ClientCAUserConfig(t, rest.CopyConfig(cfg), "apiexport-vw-prober")

	requests := map[string]string{
		"all clusters":         "/clusters/*" + apiBindings,
		"a cluster":            "/clusters/" + consumer.Spec.Cluster + apiBindings,
		"built-in resource":    "/clusters/" + consumer.Spec.Cluster + "/api/v1/configmaps",
		"discovery":            "/clusters/*/apis",
		"no cluster":           "",
		"cluster not existing": "/clusters/doesnotexist" + apiBindings,
	}
	for title, request := range requests {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			code, body := get(userCfg, providerCluster.String(), "existing", request)
			require.Equal(t, http.StatusForbidden, code, "body: %s", body)

			absentCode, absentBody := get(userCfg, providerCluster.String(), "absent", request)
			require.Equal(t, code, absentCode, "APIExport that does not exist, body: %s", absentBody)
			require.Equal(t, body, absentBody, "APIExport that does not exist")

			absentCode, absentBody = get(userCfg, "doesnotexist", "existing", request)
			require.Equal(t, code, absentCode, "logical cluster that does not exist, body: %s", absentBody)
			require.Equal(t, body, absentBody, "logical cluster that does not exist")
		})
	}
}
