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

package logicalclustermigration

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/sdk/apis/core"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	kcptesting "github.com/kcp-dev/sdk/testing"

	"github.com/kcp-dev/kcp/test/integration/framework"
)

// TestIgnoreCluster tests that adding a cluster to the migrating
// logical clusters causes all objects from that cluster to be ignored
// and inaccessible for kcp reconcilers.
func TestIgnoreCluster(t *testing.T) {
	t.Parallel()

	server, kcpClientSet, kubeClient := framework.StartTestServer(t)

	workspace := kcptesting.NewLowLevelWorkspaceFixture(t, kcpClientSet, kcpClientSet, core.RootCluster.Path(), kcptesting.WithNamePrefix("ignore-cluster"))
	lcName := logicalcluster.Name(workspace.Spec.Cluster)

	t.Logf("Creating ConfigMap in workspace %s", lcName)
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cm"},
		Data:       map[string]string{"key": "value"},
	}

	_, err := kubeClient.Cluster(lcName.Path()).CoreV1().ConfigMaps("default").Create(t.Context(), cm, metav1.CreateOptions{})
	require.NoError(t, err)

	wt := &tenancyv1alpha1.WorkspaceType{
		ObjectMeta: metav1.ObjectMeta{Name: "test-wt"},
	}
	_, err = kcpClientSet.Cluster(lcName.Path()).TenancyV1alpha1().WorkspaceTypes().Create(t.Context(), wt, metav1.CreateOptions{})
	require.NoError(t, err)

	ddsif := server.Server.PartialMetadataDDSIF
	configMapGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}

	t.Logf("Verifying ConfigMap is visible in DDSIF store")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		inf, err := ddsif.ForResource(configMapGVR)
		require.NoError(c, err)
		objs, err := inf.Lister().ByCluster(lcName).List(labels.Everything())
		require.NoError(c, err)
		require.NotEmpty(c, objs, "no configmaps found in DDSIF store")
		found := false
		for _, obj := range objs {
			accessor, err := meta.Accessor(obj)
			require.NoError(c, err)
			if accessor.GetName() == cm.Name {
				found = true
			}
		}
		require.True(c, found, "configmap %q not found in DDSIF store", cm.Name)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	t.Logf("Verifying LogicalCluster, WorkspaceType, and default Namespace are visible in typed shard informers")
	lcLister := server.Server.KcpSharedInformerFactory.Core().V1alpha1().LogicalClusters().Lister()
	wtLister := server.Server.KcpSharedInformerFactory.Tenancy().V1alpha1().WorkspaceTypes().Lister()
	nsLister := server.Server.KubeSharedInformerFactory.Core().V1().Namespaces().Lister()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := lcLister.Cluster(lcName).Get("cluster")
		require.NoError(c, err)
		_, err = wtLister.Cluster(lcName).Get(wt.Name)
		require.NoError(c, err)
		_, err = nsLister.Cluster(lcName).Get("default")
		require.NoError(c, err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	// Repeat purge/sync multiple times so any map-order dependency between
	// system informers (APIBindings/LogicalClusters) and bound-CRD informers
	// (WorkspaceTypes) is caught reliably.
	for i := range 10 {
		t.Logf("Iteration %d: marking logical cluster %s as migrating and purging from all shard informers", i, lcName)
		err = server.Server.MigratingLogicalClusters.Set(lcName, "test-migration")
		require.NoError(t, err)
		server.Server.ClusterInformers.PurgeCluster(lcName)

		inf, err := ddsif.ForResource(configMapGVR)
		require.NoError(t, err)

		objs, err := inf.Lister().ByCluster(lcName).List(labels.Everything())
		require.NoError(t, err)
		require.Empty(t, objs)

		_, err = lcLister.Cluster(lcName).Get("cluster")
		require.Error(t, err, "LogicalCluster should be purged from KcpSharedInformerFactory")
		_, err = wtLister.Cluster(lcName).Get(wt.Name)
		require.Error(t, err, "WorkspaceType should be purged from KcpSharedInformerFactory")
		_, err = nsLister.Cluster(lcName).Get("default")
		require.Error(t, err, "default Namespace should be purged from KubeSharedInformerFactory")

		server.Server.MigratingLogicalClusters.Remove(lcName)
		require.NoError(t, server.Server.ClusterInformers.SyncCluster(t.Context(), lcName))

		objs, err = inf.Lister().ByCluster(lcName).List(labels.Everything())
		require.NoError(t, err)
		require.NotEmpty(t, objs, "configmap not back in DDSIF store")
		found := false
		for _, obj := range objs {
			accessor, err := meta.Accessor(obj)
			require.NoError(t, err)
			if accessor.GetName() == cm.Name {
				found = true
			}
		}
		require.True(t, found, "configmap %q not found in DDSIF store", cm.Name)

		_, err = lcLister.Cluster(lcName).Get("cluster")
		require.NoError(t, err, "LogicalCluster should be synced back into KcpSharedInformerFactory")
		_, err = wtLister.Cluster(lcName).Get(wt.Name)
		require.NoError(t, err, "WorkspaceType (bound CRD) should be synced back into KcpSharedInformerFactory")
		_, err = nsLister.Cluster(lcName).Get("default")
		require.NoError(t, err, "default Namespace should be synced back into KubeSharedInformerFactory")
	}
}
