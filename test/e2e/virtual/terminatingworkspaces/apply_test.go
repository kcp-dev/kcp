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

package terminatingworkspaces

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/sdk/apis/core"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	"github.com/kcp-dev/sdk/apis/tenancy/termination"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"

	"github.com/kcp-dev/kcp/pkg/virtual/terminatingworkspaces"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestTerminatingWorkspacesVirtualWorkspaceServerSideApply verifies that a
// server-side apply of the LogicalCluster status keeps apply semantics, and that
// the result is subject to the validation of the virtual workspace.
func TestTerminatingWorkspacesVirtualWorkspaceServerSideApply(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)
	client, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	wsPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())

	var wst *tenancyv1alpha1.WorkspaceType
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var err error
		wst, err = client.TenancyV1alpha1().Cluster(wsPath).WorkspaceTypes().Create(t.Context(), &tenancyv1alpha1.WorkspaceType{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "apply-"},
			Spec: tenancyv1alpha1.WorkspaceTypeSpec{
				Terminator: true,
				TerminatorPermissions: []rbacv1.PolicyRule{{
					APIGroups: []string{""},
					Resources: []string{"configmaps"},
					Verbs:     []string{"get"},
				}},
			},
		}, metav1.CreateOptions{})
		require.NoError(c, err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	var vwURLs []string
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var err error
		wst, err = client.TenancyV1alpha1().Cluster(wsPath).WorkspaceTypes().Get(t.Context(), wst.Name, metav1.GetOptions{})
		require.NoError(c, err)
		vwURLs = nil
		for _, vw := range wst.Status.VirtualWorkspaces {
			if strings.Contains(vw.URL, terminatingworkspaces.VirtualWorkspaceName) {
				vwURLs = append(vwURLs, vw.URL)
			}
		}
		require.NotEmpty(c, vwURLs)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	own := termination.TerminatorForType(wst)

	var ws *tenancyv1alpha1.Workspace
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var err error
		ws, err = client.TenancyV1alpha1().Cluster(wsPath).Workspaces().Create(t.Context(), workspaceForType(wst, nil), metav1.CreateOptions{})
		require.NoError(c, err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var err error
		ws, err = client.TenancyV1alpha1().Cluster(wsPath).Workspaces().Get(t.Context(), ws.Name, metav1.GetOptions{})
		require.NoError(c, err)
		require.Contains(c, ws.Annotations, "internal.tenancy.kcp.io/shard")
		require.Equal(c, corev1alpha1.LogicalClusterPhaseReady, ws.Status.Phase)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	cluster := logicalcluster.Name(ws.Spec.Cluster).Path()
	require.NoError(t, client.TenancyV1alpha1().Cluster(wsPath).Workspaces().Delete(t.Context(), ws.Name, metav1.DeleteOptions{}))

	vwCfg := rest.CopyConfig(cfg)
	var found bool
	vwCfg.Host, found, err = framework.VirtualWorkspaceURL(t.Context(), cfg, ws, vwURLs)
	require.NoError(t, err)
	require.True(t, found)
	vwClient, err := kcpclientset.NewForConfig(vwCfg)
	require.NoError(t, err)
	logicalClusters := vwClient.Cluster(cluster).CoreV1alpha1().LogicalClusters()

	t.Log("Wait until only our own terminators entry is left")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		lc, err := logicalClusters.Get(t.Context(), corev1alpha1.LogicalClusterName, metav1.GetOptions{})
		require.NoError(c, err)
		require.Equal(c, []corev1alpha1.LogicalClusterTerminator{own}, lc.Status.Terminators)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	const manager = "applier"
	apply := func(ctx context.Context, status map[string]interface{}, dryRun ...string) (*corev1alpha1.LogicalCluster, error) {
		config := map[string]interface{}{
			"apiVersion": corev1alpha1.SchemeGroupVersion.String(),
			"kind":       "LogicalCluster",
			"metadata":   map[string]interface{}{"name": corev1alpha1.LogicalClusterName},
		}
		if status != nil {
			config["status"] = status
		}
		body, err := json.Marshal(config)
		if err != nil {
			return nil, err
		}
		return logicalClusters.Patch(ctx, corev1alpha1.LogicalClusterName, types.ApplyPatchType, body,
			metav1.PatchOptions{FieldManager: manager, Force: ptr.To(true), DryRun: dryRun}, "status")
	}

	t.Log("Applying the entry makes the applier own it")
	lc, err := apply(t.Context(), map[string]interface{}{"terminators": []string{string(own)}})
	require.NoError(t, err)
	owned := false
	for _, mf := range lc.ManagedFields {
		if mf.Manager == manager {
			require.Equal(t, metav1.ManagedFieldsOperationApply, mf.Operation)
			owned = strings.Contains(mf.FieldsV1.GetRawString(), "f:terminators")
		}
	}
	require.True(t, owned, "the applier does not own the terminators: %v", lc.ManagedFields)

	t.Log("An empty apply configuration is rejected")
	_, err = logicalClusters.Patch(t.Context(), corev1alpha1.LogicalClusterName, types.ApplyPatchType, []byte("null"),
		metav1.PatchOptions{FieldManager: manager, Force: ptr.To(true)}, "status")
	require.True(t, errors.IsBadRequest(err), "got: %v", err)

	t.Log("Adding entries is rejected and not persisted")
	_, err = apply(t.Context(), map[string]interface{}{"terminators": []string{string(own), "root:other"}})
	require.True(t, errors.IsInvalid(err), "got: %v", err)
	lc, err = logicalClusters.Get(t.Context(), corev1alpha1.LogicalClusterName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, []corev1alpha1.LogicalClusterTerminator{own}, lc.Status.Terminators)

	t.Log("A dry run does not persist anything")
	lc, err = apply(t.Context(), nil, metav1.DryRunAll)
	require.NoError(t, err)
	require.Empty(t, lc.Status.Terminators)
	lc, err = logicalClusters.Get(t.Context(), corev1alpha1.LogicalClusterName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, []corev1alpha1.LogicalClusterTerminator{own}, lc.Status.Terminators)

	t.Log("Omitting the entry removes it")
	lc, err = apply(t.Context(), nil)
	require.NoError(t, err)
	require.Empty(t, lc.Status.Terminators)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := client.TenancyV1alpha1().Cluster(wsPath).Workspaces().Get(t.Context(), ws.Name, metav1.GetOptions{})
		require.True(c, errors.IsNotFound(err), "got: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
}
