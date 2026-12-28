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

package quota

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/component-base/metrics/testutil"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/sdk/apis/core"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"
	kcptestingserver "github.com/kcp-dev/sdk/testing/server"

	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestLogicalClusterTotalObjectCountLimit exercises the poor man's quota: a
// hard limit on the total number of objects in a logical cluster, configured
// via the core.kcp.io/max-total-objects annotation on the LogicalCluster.
func TestLogicalClusterTotalObjectCountLimit(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.SerialSuite)

	// A private server is used because the object count scanner needs a fast
	// scan interval for the test to be quick. No shard-wide default limit is
	// set (it would also apply to the root workspace); enforcement is enabled
	// per logical cluster via the annotation.
	server := kcptesting.PrivateKcpServer(t,
		kcptestingserver.WithCustomArguments("--logical-cluster-object-count-scan-interval=1s"),
	)
	cfg := server.BaseConfig(t)

	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err, "error creating kcp cluster client")
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err, "error creating kube cluster client")

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	wsPath, ws := kcptesting.NewWorkspaceFixture(t, server, orgPath)

	const limit = 40

	t.Logf("Setting the max total objects annotation to %d on the LogicalCluster of %q", limit, wsPath)
	setMaxTotalObjectsAnnotation(t, kcpClusterClient, wsPath, fmt.Sprintf("%d", limit))

	t.Logf("Creating ConfigMaps in %q until the total object count limit is reached", wsPath)
	created := make([]string, 0, limit)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		name := fmt.Sprintf("quota-test-%d", len(created))
		_, err := kubeClusterClient.Cluster(wsPath).CoreV1().ConfigMaps("default").Create(t.Context(), &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name},
		}, metav1.CreateOptions{})
		switch {
		case err == nil:
			created = append(created, name)
			if len(created) > 2*limit {
				t.Fatalf("created %d ConfigMaps without hitting the limit of %d", len(created), limit)
			}
			return false, fmt.Sprintf("created %d ConfigMaps so far, limit not reached yet", len(created))
		case apierrors.IsForbidden(err):
			require.Contains(t, err.Error(), "total object count limit", "unexpected forbidden error")
			return true, ""
		default:
			return false, err.Error()
		}
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "expected creates to eventually be forbidden")
	require.NotEmpty(t, created, "expected at least one ConfigMap to be created before hitting the limit")

	// Creates admitted during a scan can overshoot the limit, in which case a single delete frees no slot.
	t.Logf("Setting the limit of %q to the object count of the scan", wsPath)
	setLimitToScannedObjectCount(t, kcpClusterClient, kubeClusterClient, wsPath, ws.Spec.Cluster)

	t.Logf("Deleting one ConfigMap to free up capacity")
	err = kubeClusterClient.Cluster(wsPath).CoreV1().ConfigMaps("default").Delete(t.Context(), created[0], metav1.DeleteOptions{})
	require.NoError(t, err, "deletes must always be allowed")

	t.Logf("Verifying that one create slot is free again")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kubeClusterClient.Cluster(wsPath).CoreV1().ConfigMaps("default").Create(t.Context(), &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "quota-test-refill"},
		}, metav1.CreateOptions{})
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "expected create to succeed after delete freed capacity")

	t.Logf("Verifying that creates are rejected again once the limit is reached")
	rejected := 0
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kubeClusterClient.Cluster(wsPath).CoreV1().ConfigMaps("default").Create(t.Context(), &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("quota-test-again-%d", rejected)},
		}, metav1.CreateOptions{})
		switch {
		case err == nil:
			rejected++
			return false, "create still succeeding"
		case apierrors.IsForbidden(err):
			return true, ""
		default:
			return false, err.Error()
		}
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "expected creates to eventually be forbidden again")

	t.Logf("Opting the logical cluster out via annotation value 0")
	setMaxTotalObjectsAnnotation(t, kcpClusterClient, wsPath, "0")

	t.Logf("Verifying that creates succeed again")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kubeClusterClient.Cluster(wsPath).CoreV1().ConfigMaps("default").Create(t.Context(), &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "quota-test-unlimited"},
		}, metav1.CreateOptions{})
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "expected creates to succeed after opting out")

	t.Logf("Verifying that other logical clusters are not affected")
	otherPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	_, err = kubeClusterClient.Cluster(otherPath).CoreV1().ConfigMaps("default").Create(t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "quota-test-other"},
	}, metav1.CreateOptions{})
	require.NoError(t, err, "expected create in another workspace to succeed")
}

// TestLogicalClusterTotalObjectCountLimitShardDefault exercises the shard-wide
// default limit set via the --logical-cluster-total-object-limit flag: a fresh
// workspace without any annotation must inherit the default, while the root
// logical cluster is exempted from the default by design (the shard writes
// bootstrap content there, and a default limit must never break that).
func TestLogicalClusterTotalObjectCountLimitShardDefault(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.SerialSuite)

	const limit = 60

	// The server starting up at all already proves the root exemption: root
	// contains far more bootstrap objects than the test limit.
	server := kcptesting.PrivateKcpServer(t,
		kcptestingserver.WithCustomArguments(
			fmt.Sprintf("--logical-cluster-total-object-limit=%d", limit),
			"--logical-cluster-object-count-scan-interval=1s",
		),
	)
	cfg := server.BaseConfig(t)

	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err, "error creating kcp cluster client")
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err, "error creating kube cluster client")

	wsPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())

	t.Logf("Creating ConfigMaps in %q (no annotation) until the shard-wide default limit is reached", wsPath)
	created := 0
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kubeClusterClient.Cluster(wsPath).CoreV1().ConfigMaps("default").Create(t.Context(), &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("quota-default-test-%d", created)},
		}, metav1.CreateOptions{})
		switch {
		case err == nil:
			created++
			if created > 2*limit {
				t.Fatalf("created %d ConfigMaps without hitting the shard-wide default limit of %d", created, limit)
			}
			return false, fmt.Sprintf("created %d ConfigMaps so far, limit not reached yet", created)
		case apierrors.IsForbidden(err):
			require.Contains(t, err.Error(), "total object count limit", "unexpected forbidden error")
			return true, ""
		default:
			return false, err.Error()
		}
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "expected creates to eventually be forbidden by the shard-wide default limit")
	require.NotZero(t, created, "expected at least one ConfigMap to be created before hitting the limit")

	t.Logf("Verifying that root is exempted: creates into root must still succeed")
	_, err = kubeClusterClient.Cluster(core.RootCluster.Path()).CoreV1().ConfigMaps("default").Create(t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "quota-default-test-root"},
	}, metav1.CreateOptions{})
	require.NoError(t, err, "expected create in exempted root workspace to succeed")

	t.Logf("Verifying that a per-workspace annotation overrides the shard-wide default")
	setMaxTotalObjectsAnnotation(t, kcpClusterClient, wsPath, fmt.Sprintf("%d", 2*limit))
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kubeClusterClient.Cluster(wsPath).CoreV1().ConfigMaps("default").Create(t.Context(), &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "quota-default-test-raised"},
		}, metav1.CreateOptions{})
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "expected create to succeed after raising the limit via annotation")
}

// TestLogicalClusterTotalObjectCountLimitCountsStoredObjects verifies that only objects removed from storage free up capacity.
// Dry-run requests and deletes that leave the object in storage must not and a removed object frees exactly one slot.
func TestLogicalClusterTotalObjectCountLimitCountsStoredObjects(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.SerialSuite)

	// The scan interval is long enough that a scan cannot repair a drifted
	// count between a request and the create probing for freed capacity.
	server := kcptesting.PrivateKcpServer(t,
		kcptestingserver.WithCustomArguments("--logical-cluster-object-count-scan-interval=5s"),
	)
	cfg := server.BaseConfig(t)

	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err, "error creating kcp cluster client")
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err, "error creating kube cluster client")

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	wsPath, ws := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	configMaps := kubeClusterClient.Cluster(wsPath).CoreV1().ConfigMaps("default")

	const (
		indexLabel = "quota-test-index"
		owner      = "quota-test-owner"
		held       = "quota-test-held"
		excess     = "quota-test-excess"
	)
	dryRun := []string{metav1.DryRunAll}

	create := func(name string, opts metav1.CreateOptions) error {
		_, err := configMaps.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}}, opts)
		return err
	}
	requireCreateForbidden := func(opts metav1.CreateOptions, msg string) {
		t.Helper()
		err := create(excess, opts)
		require.True(t, apierrors.IsForbidden(err), "%s, got: %v", msg, err)
		require.Contains(t, err.Error(), "total object count limit", "unexpected forbidden error")
		_, err = configMaps.Get(t.Context(), excess, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "rejected ConfigMap must not be stored, got: %v", err)
	}
	// The scan is the only thing lowering the count, so capacity shows up
	// with a delay of up to one scan interval.
	eventuallyCreate := func(name string, msg string) {
		t.Helper()
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			if err := create(name, metav1.CreateOptions{}); err != nil {
				return false, err.Error()
			}
			return true, ""
		}, wait.ForeverTestTimeout, 100*time.Millisecond, msg)
	}
	storedConfigMaps := func() int {
		t.Helper()
		list, err := configMaps.List(t.Context(), metav1.ListOptions{})
		require.NoError(t, err, "error listing ConfigMaps")
		return len(list.Items)
	}

	t.Logf("Creating fixtures in %q", wsPath)
	ownerConfigMap, err := configMaps.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: owner}}, metav1.CreateOptions{})
	require.NoError(t, err, "error creating owner ConfigMap")
	blockOwnerDeletion := true
	_, err = configMaps.Create(t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:       held,
			Finalizers: []string{"quota.test.kcp.io/hold"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         "v1",
				Kind:               "ConfigMap",
				Name:               owner,
				UID:                ownerConfigMap.UID,
				BlockOwnerDeletion: &blockOwnerDeletion,
			}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err, "error creating dependent ConfigMap with finalizer")
	for i := range 3 {
		_, err = configMaps.Create(t.Context(), &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("quota-test-%d", i), Labels: map[string]string{indexLabel: fmt.Sprintf("%d", i)}},
		}, metav1.CreateOptions{})
		require.NoError(t, err, "error creating ConfigMap")
	}

	t.Logf("Setting the limit of %q to the object count of the scan", wsPath)
	setLimitToScannedObjectCount(t, kcpClusterClient, kubeClusterClient, wsPath, ws.Spec.Cluster)
	stored := storedConfigMaps()
	requireCreateForbidden(metav1.CreateOptions{}, "create must be rejected at the limit")

	t.Logf("Verifying that a dry-run create is validated against the limit")
	requireCreateForbidden(metav1.CreateOptions{DryRun: dryRun}, "dry-run create must be rejected at the limit")

	t.Logf("Verifying that dry-run deletes do not free up capacity")
	for range 3 {
		err = configMaps.Delete(t.Context(), "quota-test-0", metav1.DeleteOptions{DryRun: dryRun})
		require.NoError(t, err, "dry-run deletes must always be allowed")
		_, err = configMaps.Get(t.Context(), "quota-test-0", metav1.GetOptions{})
		require.NoError(t, err, "dry-run delete must not remove the ConfigMap")
		requireCreateForbidden(metav1.CreateOptions{}, "create must stay rejected after a dry-run delete")
	}

	t.Logf("Verifying that a dry-run deletecollection does not free up capacity")
	err = configMaps.DeleteCollection(t.Context(), metav1.DeleteOptions{DryRun: dryRun}, metav1.ListOptions{})
	require.NoError(t, err, "dry-run deletecollection must be allowed")
	require.Equal(t, stored, storedConfigMaps(), "dry-run deletecollection must not remove ConfigMaps")
	requireCreateForbidden(metav1.CreateOptions{}, "create must stay rejected after a dry-run deletecollection")

	t.Logf("Verifying that a delete failing its precondition does not free up capacity")
	err = configMaps.Delete(t.Context(), "quota-test-0", *metav1.NewPreconditionDeleteOptions("wrong-uid"))
	require.True(t, apierrors.IsConflict(err), "delete with wrong UID precondition must conflict, got: %v", err)
	requireCreateForbidden(metav1.CreateOptions{}, "create must stay rejected after a delete failing its precondition")

	t.Logf("Verifying that a foreground delete waiting for a dependent does not free up capacity")
	foreground := metav1.DeletePropagationForeground
	err = configMaps.Delete(t.Context(), owner, metav1.DeleteOptions{PropagationPolicy: &foreground})
	require.NoError(t, err, "deletes must always be allowed")
	ownerConfigMap, err = configMaps.Get(t.Context(), owner, metav1.GetOptions{})
	require.NoError(t, err, "owner ConfigMap must stay stored")
	require.Contains(t, ownerConfigMap.Finalizers, metav1.FinalizerDeleteDependents, "owner ConfigMap must wait for its dependent")
	requireCreateForbidden(metav1.CreateOptions{}, "create must stay rejected after a foreground delete")

	t.Logf("Verifying that deleting a ConfigMap held by a finalizer does not free up capacity")
	for range 2 {
		err = configMaps.Delete(t.Context(), held, metav1.DeleteOptions{})
		require.NoError(t, err, "deletes must always be allowed")
		cm, err := configMaps.Get(t.Context(), held, metav1.GetOptions{})
		require.NoError(t, err, "ConfigMap with finalizer must stay stored")
		require.NotNil(t, cm.DeletionTimestamp, "ConfigMap with finalizer must be terminating")
		requireCreateForbidden(metav1.CreateOptions{}, "create must stay rejected while the deleted ConfigMap is held by a finalizer")
	}

	t.Logf("Verifying that a removed ConfigMap frees up exactly one slot, which dry-run creates do not consume")
	err = configMaps.Delete(t.Context(), "quota-test-0", metav1.DeleteOptions{})
	require.NoError(t, err, "deletes must always be allowed")
	err = configMaps.Delete(t.Context(), "quota-test-0", metav1.DeleteOptions{})
	require.True(t, apierrors.IsNotFound(err), "duplicate delete must not find the ConfigMap, got: %v", err)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		if err := create("quota-test-dry-run-create", metav1.CreateOptions{DryRun: dryRun}); err != nil {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "expected the scan to free up the slot of the removed ConfigMap")
	for range 3 {
		err = create("quota-test-dry-run-create", metav1.CreateOptions{DryRun: dryRun})
		require.NoError(t, err, "dry-run create must be allowed below the limit")
		_, err = configMaps.Get(t.Context(), "quota-test-dry-run-create", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "dry-run create must not store the ConfigMap, got: %v", err)
	}
	require.NoError(t, create("quota-test-refill-0", metav1.CreateOptions{}), "removed ConfigMap must free up one slot")
	requireCreateForbidden(metav1.CreateOptions{}, "removed ConfigMap must free up exactly one slot")

	t.Logf("Verifying that a deletecollection frees up one slot per removed ConfigMap")
	err = configMaps.DeleteCollection(t.Context(), metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: indexLabel + " in (1,2)"})
	require.NoError(t, err, "deletecollection must be allowed")
	eventuallyCreate("quota-test-refill-1", "expected the scan to free up the slots of the removed ConfigMaps")
	eventuallyCreate("quota-test-refill-2", "expected the scan to free up the slots of the removed ConfigMaps")
	requireCreateForbidden(metav1.CreateOptions{}, "deletecollection must free up exactly two slots")

	require.Equal(t, stored, storedConfigMaps(), "number of stored ConfigMaps must not exceed the count at the limit")

	t.Logf("Verifying that the scan frees up capacity once the finalizer is removed")
	_, err = configMaps.Patch(t.Context(), held, types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`), metav1.PatchOptions{})
	require.NoError(t, err, "error removing finalizer")
	eventuallyCreate("quota-test-refill-3", "expected create to succeed after the finalized ConfigMap was removed")
}

// setLimitToScannedObjectCount sets the limit of a logical cluster to its stored object count and waits for a scan to confirm it.
func setLimitToScannedObjectCount(t *testing.T, kcpClusterClient kcpclientset.ClusterInterface, kubeClusterClient *kcpkubernetesclientset.ClusterClientset, path logicalcluster.Path, cluster string) {
	t.Helper()
	// Wait for a marker limit to be published, the count of an earlier scan can miss the latest creates.
	setMaxTotalObjectsAnnotation(t, kcpClusterClient, path, "1")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, limit, err := scannedObjectCount(t.Context(), kubeClusterClient, cluster)
		if err != nil {
			return false, err.Error()
		}
		return limit == 1, fmt.Sprintf("last scan used limit %d", limit)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "expected a scan to use the marker limit")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		count, limit, err := scannedObjectCount(t.Context(), kubeClusterClient, cluster)
		if err != nil {
			return false, err.Error()
		}
		if count != limit {
			setMaxTotalObjectsAnnotation(t, kcpClusterClient, path, fmt.Sprintf("%d", count))
			return false, fmt.Sprintf("scan counted %d objects with limit %d", count, limit)
		}
		return true, ""
	}, wait.ForeverTestTimeout, time.Second, "expected the scan to count exactly as many objects as the limit")
}

// scannedObjectCount returns the object count and limit of a logical cluster as published by the last object count scan.
func scannedObjectCount(ctx context.Context, kubeClusterClient *kcpkubernetesclientset.ClusterClientset, cluster string) (int64, int64, error) {
	raw, err := kubeClusterClient.RESTClient().Get().AbsPath("/metrics").DoRaw(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("getting metrics: %w", err)
	}
	metrics := testutil.NewMetrics()
	if err := testutil.ParseMetrics(string(raw), &metrics); err != nil {
		return 0, 0, fmt.Errorf("parsing metrics: %w", err)
	}
	value := func(name string) (int64, error) {
		for _, sample := range metrics[name] {
			if string(sample.Metric["cluster"]) == cluster {
				return int64(sample.Value), nil
			}
		}
		return 0, fmt.Errorf("metric %s not published for logical cluster %s", name, cluster)
	}
	count, err := value("kcp_logicalcluster_object_count")
	if err != nil {
		return 0, 0, err
	}
	limit, err := value("kcp_logicalcluster_object_limit")
	if err != nil {
		return 0, 0, err
	}
	return count, limit, nil
}

func setMaxTotalObjectsAnnotation(t *testing.T, kcpClusterClient kcpclientset.ClusterInterface, path logicalcluster.Path, value string) {
	t.Helper()
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		lc, err := kcpClusterClient.Cluster(path).CoreV1alpha1().LogicalClusters().Get(t.Context(), corev1alpha1.LogicalClusterName, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		if lc.Annotations == nil {
			lc.Annotations = map[string]string{}
		}
		lc.Annotations[corev1alpha1.LogicalClusterMaxTotalObjectsAnnotationKey] = value
		if _, err := kcpClusterClient.Cluster(path).CoreV1alpha1().LogicalClusters().Update(t.Context(), lc, metav1.UpdateOptions{}); err != nil {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "failed to set %s=%s", corev1alpha1.LogicalClusterMaxTotalObjectsAnnotationKey, value)
}
