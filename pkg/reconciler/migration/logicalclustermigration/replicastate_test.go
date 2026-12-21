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
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	kcpcache "github.com/kcp-dev/apimachinery/v2/pkg/cache"
	"github.com/kcp-dev/logicalcluster/v3"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	migrationv1alpha1 "github.com/kcp-dev/sdk/apis/migration/v1alpha1"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	corev1alpha1listers "github.com/kcp-dev/sdk/client/listers/core/v1alpha1"
	migrationv1alpha1listers "github.com/kcp-dev/sdk/client/listers/migration/v1alpha1"
)

type replicaStateHarness struct {
	ctrl       *ReplicaStateController
	lcIndexer  cache.Indexer
	migIndexer cache.Indexer
	migrating  *MigratingLogicalClusters

	mu        sync.Mutex
	cancelled []logicalcluster.Path
	deleted   []logicalcluster.Path
	purged    []logicalcluster.Name
	relists   int
}

func newReplicaStateHarness(shardName string) *replicaStateHarness {
	lcIndexer := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{})
	migIndexer := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{})
	migrating := NewMigratingLogicalClusters()

	h := &replicaStateHarness{
		lcIndexer:  lcIndexer,
		migIndexer: migIndexer,
		migrating:  migrating,
	}

	h.ctrl = &ReplicaStateController{
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[logicalcluster.Name](),
			workqueue.TypedRateLimitingQueueConfig[logicalcluster.Name]{Name: ReplicaStateControllerName},
		),
		shardName:                shardName,
		logicalClusterLister:     corev1alpha1listers.NewLogicalClusterClusterLister(lcIndexer),
		migrationLister:          migrationv1alpha1listers.NewLogicalClusterMigrationClusterLister(migIndexer),
		migratingLogicalClusters: migrating,
		cancelLogicalClusterConnections: func(p logicalcluster.Path, _ error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.cancelled = append(h.cancelled, p)
		},
		deleteLogicalClusterContext: func(p logicalcluster.Path, _ error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.deleted = append(h.deleted, p)
		},
		purgeCluster: func(name logicalcluster.Name) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.purged = append(h.purged, name)
		},
		forceRelist: func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.relists++
		},
		active: make(map[logicalcluster.Name]string),
	}

	return h
}

func (h *replicaStateHarness) setLC(t *testing.T, lcName logicalcluster.Name, migratingAnnotation string) {
	t.Helper()
	ann := map[string]string{logicalcluster.AnnotationKey: lcName.String()}
	if migratingAnnotation != "" {
		ann[MigratingAnnotationKey] = migratingAnnotation
	}
	require.NoError(t, h.lcIndexer.Update(&corev1alpha1.LogicalCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:        corev1alpha1.LogicalClusterName,
			Annotations: ann,
		},
	}))
}

func (h *replicaStateHarness) deleteLC(t *testing.T, lcName logicalcluster.Name) {
	t.Helper()
	require.NoError(t, h.lcIndexer.Delete(&corev1alpha1.LogicalCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:        corev1alpha1.LogicalClusterName,
			Annotations: map[string]string{logicalcluster.AnnotationKey: lcName.String()},
		},
	}))
}

func (h *replicaStateHarness) setMigration(t *testing.T, m *migrationv1alpha1.LogicalClusterMigration) {
	t.Helper()
	require.NoError(t, h.migIndexer.Update(m.DeepCopy()))
}

func (h *replicaStateHarness) deleteMigration(t *testing.T, m *migrationv1alpha1.LogicalClusterMigration) {
	t.Helper()
	require.NoError(t, h.migIndexer.Delete(m.DeepCopy()))
}

func testMigration(name string, lcName logicalcluster.Name, phase migrationv1alpha1.LogicalClusterMigrationPhaseType) *migrationv1alpha1.LogicalClusterMigration {
	return &migrationv1alpha1.LogicalClusterMigration{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{logicalcluster.AnnotationKey: "org"},
		},
		Spec: migrationv1alpha1.LogicalClusterMigrationSpec{
			LogicalCluster:   lcName.String(),
			DestinationShard: "destination",
		},
		Status: migrationv1alpha1.LogicalClusterMigrationStatus{
			OriginShard: "origin",
			Phase:       phase,
		},
	}
}

func TestReplicaStateController_OriginForwardLifecycle(t *testing.T) {
	t.Parallel()

	lcName := logicalcluster.Name("consumer")
	h := newReplicaStateHarness("origin")

	// Preparing before LC is annotated: not yet migrating.
	h.setLC(t, lcName, "")
	m := testMigration("move", lcName, migrationv1alpha1.LogicalClusterMigrationPhasePreparing)
	h.setMigration(t, m)
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	require.False(t, h.migrating.IsMigrating(lcName))

	// Origin leader writes MigratingAnnotationKey to shared etcd before cache
	// replicates Phase=Migrating: follower blocks immediately.
	h.setLC(t, lcName, "org:move")
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	owner, ok := h.migrating.Get(lcName)
	require.True(t, ok)
	require.Equal(t, "org:move", owner)
	require.Equal(t, []logicalcluster.Path{lcName.Path()}, h.cancelled)
	require.Equal(t, []logicalcluster.Path{logicalcluster.Wildcard}, h.deleted)
	require.Equal(t, []logicalcluster.Name{lcName}, h.purged)

	// Migrating -> Verifying -> OriginCleanup (including after LC deletion):
	// stays registered without duplicate cancels or purges.
	for _, phase := range []migrationv1alpha1.LogicalClusterMigrationPhaseType{
		migrationv1alpha1.LogicalClusterMigrationPhaseMigrating,
		migrationv1alpha1.LogicalClusterMigrationPhaseVerifying,
		migrationv1alpha1.LogicalClusterMigrationPhaseOriginCleanup,
	} {
		m.Status.Phase = phase
		h.setMigration(t, m)
		require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
		require.True(t, h.migrating.IsMigrating(lcName))
	}

	h.deleteLC(t, lcName)
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	require.True(t, h.migrating.IsMigrating(lcName), "must remain blocked until OriginCleanup transitions to DestinationFinalize")
	require.Len(t, h.cancelled, 1)
	require.Len(t, h.purged, 1)

	// DestinationFinalize: origin unblocks, drops cancelled context, does NOT relist (LC is gone).
	m.Status.Phase = migrationv1alpha1.LogicalClusterMigrationPhaseDestinationFinalize
	h.setMigration(t, m)
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	require.False(t, h.migrating.IsMigrating(lcName))
	require.Equal(t, []logicalcluster.Path{logicalcluster.Wildcard, lcName.Path()}, h.deleted)
	require.Zero(t, h.relists)
}

func TestReplicaStateController_DestinationForwardLifecycle(t *testing.T) {
	t.Parallel()

	lcName := logicalcluster.Name("consumer")
	h := newReplicaStateHarness("destination")

	// Preparing: destination is not active yet.
	m := testMigration("move", lcName, migrationv1alpha1.LogicalClusterMigrationPhasePreparing)
	h.setMigration(t, m)
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	require.False(t, h.migrating.IsMigrating(lcName))

	// Migrating (before dump copies LC to destination etcd): blocks immediately.
	m.Status.Phase = migrationv1alpha1.LogicalClusterMigrationPhaseMigrating
	h.setMigration(t, m)
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	require.True(t, h.migrating.IsMigrating(lcName))
	require.Equal(t, []logicalcluster.Path{lcName.Path()}, h.cancelled)
	require.Equal(t, []logicalcluster.Path{logicalcluster.Wildcard}, h.deleted)
	require.Equal(t, []logicalcluster.Name{lcName}, h.purged)

	// Dump writes LC with annotation, then Verifying -> OriginCleanup -> DestinationFinalize
	// (including after leader drops annotation while bound CRDs are being recreated).
	h.setLC(t, lcName, "org:move")
	for _, phase := range []migrationv1alpha1.LogicalClusterMigrationPhaseType{
		migrationv1alpha1.LogicalClusterMigrationPhaseVerifying,
		migrationv1alpha1.LogicalClusterMigrationPhaseOriginCleanup,
		migrationv1alpha1.LogicalClusterMigrationPhaseDestinationFinalize,
	} {
		m.Status.Phase = phase
		h.setMigration(t, m)
		require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
		require.True(t, h.migrating.IsMigrating(lcName))
	}

	h.setLC(t, lcName, "")
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	require.True(t, h.migrating.IsMigrating(lcName), "must remain blocked through DestinationFinalize until Completed")
	require.Len(t, h.cancelled, 1)
	require.Len(t, h.purged, 1)

	// Completed: destination unblocks, deletes cluster context, and forces DDSIF relist.
	m.Status.Phase = migrationv1alpha1.LogicalClusterMigrationPhaseCompleted
	h.setMigration(t, m)
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	require.False(t, h.migrating.IsMigrating(lcName))
	require.Equal(t, []logicalcluster.Path{logicalcluster.Wildcard, lcName.Path()}, h.deleted)
	require.Equal(t, 1, h.relists)
}

func TestReplicaStateController_RestartRecovery(t *testing.T) {
	t.Parallel()

	lcName := logicalcluster.Name("consumer")

	t.Run("origin restarts during Migrating", func(t *testing.T) {
		t.Parallel()
		h := newReplicaStateHarness("origin")
		h.setLC(t, lcName, "org:move")
		h.setMigration(t, testMigration("move", lcName, migrationv1alpha1.LogicalClusterMigrationPhaseMigrating))

		h.ctrl.syncAll(t.Context())
		require.True(t, h.migrating.IsMigrating(lcName))
		require.Equal(t, []logicalcluster.Name{lcName}, h.purged)
	})

	t.Run("destination restarts during Restoring", func(t *testing.T) {
		t.Parallel()
		h := newReplicaStateHarness("destination")
		h.setLC(t, lcName, "org:move")
		h.setMigration(t, testMigration("move", lcName, migrationv1alpha1.LogicalClusterMigrationPhaseRestoring))

		h.ctrl.syncAll(t.Context())
		require.True(t, h.migrating.IsMigrating(lcName))
	})
}

func TestReplicaStateController_CancellationDuringDestinationFinalizeWithFrozenCache(t *testing.T) {
	t.Parallel()

	lcName := logicalcluster.Name("consumer")
	origin := newReplicaStateHarness("origin")
	dest := newReplicaStateHarness("destination")

	// Forward migration reached DestinationFinalize: origin unblocked, destination blocked.
	m := testMigration("move", lcName, migrationv1alpha1.LogicalClusterMigrationPhaseOriginCleanup)
	origin.setLC(t, lcName, "org:move")
	origin.setMigration(t, m)
	dest.setLC(t, lcName, "org:move")
	dest.setMigration(t, m)
	require.NoError(t, origin.ctrl.syncCluster(t.Context(), lcName))
	require.NoError(t, dest.ctrl.syncCluster(t.Context(), lcName))
	require.True(t, origin.migrating.IsMigrating(lcName))
	require.True(t, dest.migrating.IsMigrating(lcName))

	origin.deleteLC(t, lcName)
	m.Status.Phase = migrationv1alpha1.LogicalClusterMigrationPhaseDestinationFinalize
	origin.setMigration(t, m)
	dest.setMigration(t, m)
	require.NoError(t, origin.ctrl.syncCluster(t.Context(), lcName))
	require.NoError(t, dest.ctrl.syncCluster(t.Context(), lcName))
	require.False(t, origin.migrating.IsMigrating(lcName))
	require.True(t, dest.migrating.IsMigrating(lcName))

	// User deletes migration: cache replication freezes m at DestinationFinalize.
	// Destination keeps blocking so Restoring dumps succeed on all destination replicas.
	dest.setLC(t, lcName, "org:move")
	require.NoError(t, dest.ctrl.syncCluster(t.Context(), lcName))
	require.True(t, dest.migrating.IsMigrating(lcName))

	// Origin Restoring copies LC back with MigratingAnnotationKey: origin follower re-blocks.
	origin.setLC(t, lcName, "org:move")
	require.NoError(t, origin.ctrl.syncCluster(t.Context(), lcName))
	require.True(t, origin.migrating.IsMigrating(lcName))

	// Destination CancellationCleanup deletes LC; origin finalizeCancellation strips
	// annotation and releases finalizer, causing cache deletion of m.
	dest.deleteLC(t, lcName)
	origin.setLC(t, lcName, "")
	origin.deleteMigration(t, m)
	dest.deleteMigration(t, m)

	require.NoError(t, origin.ctrl.syncCluster(t.Context(), lcName))
	require.NoError(t, dest.ctrl.syncCluster(t.Context(), lcName))
	require.False(t, origin.migrating.IsMigrating(lcName))
	require.Equal(t, 1, origin.relists, "origin must relist restored LC")
	require.False(t, dest.migrating.IsMigrating(lcName))
	require.Zero(t, dest.relists, "destination must not relist deleted LC")
}

func TestReplicaStateController_VerificationMismatchCancellation(t *testing.T) {
	t.Parallel()

	lcName := logicalcluster.Name("consumer")
	origin := newReplicaStateHarness("origin")
	dest := newReplicaStateHarness("destination")

	m := testMigration("move", lcName, migrationv1alpha1.LogicalClusterMigrationPhaseCancellationCleanup)
	conditions.MarkTrue(m, migrationv1alpha1.LCMigrationOriginReady)
	origin.setLC(t, lcName, "org:move")
	origin.setMigration(t, m)
	dest.setLC(t, lcName, "org:move")
	dest.setMigration(t, m)
	require.NoError(t, origin.ctrl.syncCluster(t.Context(), lcName))
	require.NoError(t, dest.ctrl.syncCluster(t.Context(), lcName))
	require.True(t, origin.migrating.IsMigrating(lcName))
	require.True(t, dest.migrating.IsMigrating(lcName))

	// Destination deletes its copy and moves to CancellationFinalize.
	dest.deleteLC(t, lcName)
	m.Status.Phase = migrationv1alpha1.LogicalClusterMigrationPhaseCancellationFinalize
	origin.setMigration(t, m)
	dest.setMigration(t, m)
	require.NoError(t, origin.ctrl.syncCluster(t.Context(), lcName))
	require.NoError(t, dest.ctrl.syncCluster(t.Context(), lcName))
	require.True(t, origin.migrating.IsMigrating(lcName))
	require.False(t, dest.migrating.IsMigrating(lcName))
	require.Zero(t, dest.relists)

	// Origin strips annotation and transitions to Cancelled.
	origin.setLC(t, lcName, "")
	m.Status.Phase = migrationv1alpha1.LogicalClusterMigrationPhaseCancelled
	origin.setMigration(t, m)
	require.NoError(t, origin.ctrl.syncCluster(t.Context(), lcName))
	require.False(t, origin.migrating.IsMigrating(lcName))
	require.Equal(t, 1, origin.relists)
}

func TestReplicaStateController_Aborting(t *testing.T) {
	t.Parallel()

	lcName := logicalcluster.Name("consumer")
	origin := newReplicaStateHarness("origin")
	dest := newReplicaStateHarness("destination")

	m := testMigration("move", lcName, migrationv1alpha1.LogicalClusterMigrationPhaseAborting)
	conditions.MarkTrue(m, migrationv1alpha1.LCMigrationDataCopied)
	origin.setMigration(t, m)
	dest.setMigration(t, m)
	require.NoError(t, origin.ctrl.syncCluster(t.Context(), lcName))
	require.NoError(t, dest.ctrl.syncCluster(t.Context(), lcName))
	require.True(t, origin.migrating.IsMigrating(lcName))
	require.True(t, dest.migrating.IsMigrating(lcName))

	// Origin finishes cleaning its etcd data first.
	conditions.MarkTrue(m, migrationv1alpha1.LCMigrationOriginCleaned)
	origin.setMigration(t, m)
	dest.setMigration(t, m)
	require.NoError(t, origin.ctrl.syncCluster(t.Context(), lcName))
	require.NoError(t, dest.ctrl.syncCluster(t.Context(), lcName))
	require.False(t, origin.migrating.IsMigrating(lcName))
	require.Zero(t, origin.relists)
	require.True(t, dest.migrating.IsMigrating(lcName))

	// Destination finishes cleaning its etcd data.
	conditions.MarkTrue(m, migrationv1alpha1.LCMigrationDestinationCleaned)
	dest.setMigration(t, m)
	require.NoError(t, dest.ctrl.syncCluster(t.Context(), lcName))
	require.False(t, dest.migrating.IsMigrating(lcName))
	require.Zero(t, dest.relists)
}

func TestReplicaStateController_DuplicateMigrationDoesNotInterfere(t *testing.T) {
	t.Parallel()

	lcName := logicalcluster.Name("consumer")
	h := newReplicaStateHarness("origin")

	active := testMigration("move-1", lcName, migrationv1alpha1.LogicalClusterMigrationPhaseMigrating)
	duplicate := testMigration("move-2", lcName, migrationv1alpha1.LogicalClusterMigrationPhasePreparing)
	h.setLC(t, lcName, "org:move-1")
	h.setMigration(t, active)
	h.setMigration(t, duplicate)
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))

	owner, ok := h.migrating.Get(lcName)
	require.True(t, ok)
	require.Equal(t, "org:move-1", owner)

	// Duplicate fails or is cancelled in Preparing (without OriginReady): active owner stays intact.
	duplicate.Status.Phase = migrationv1alpha1.LogicalClusterMigrationPhaseCancellationFinalize
	h.setMigration(t, duplicate)
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	owner, ok = h.migrating.Get(lcName)
	require.True(t, ok)
	require.Equal(t, "org:move-1", owner)

	duplicate.Status.Phase = migrationv1alpha1.LogicalClusterMigrationPhaseFailed
	h.setMigration(t, duplicate)
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	owner, ok = h.migrating.Get(lcName)
	require.True(t, ok)
	require.Equal(t, "org:move-1", owner)
}

func TestReplicaStateController_LeaderCoexistenceAvoidsDoubleWork(t *testing.T) {
	t.Parallel()

	lcName := logicalcluster.Name("consumer")
	h := newReplicaStateHarness("destination")

	// Leader already registered lcName in MigratingLogicalClusters.
	require.NoError(t, h.migrating.Set(lcName, "org:move"))
	m := testMigration("move", lcName, migrationv1alpha1.LogicalClusterMigrationPhaseDestinationFinalize)
	h.setLC(t, lcName, "org:move")
	h.setMigration(t, m)

	// ReplicaStateController adopts active state without re-cancelling or re-purging.
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	require.Empty(t, h.cancelled)
	require.Empty(t, h.purged)

	// Leader removes annotation, removes lcName from MigratingLogicalClusters,
	// and is about to commit Phase=Completed. An LC update arriving before
	// Completed propagates to cache must NOT re-add lcName.
	h.setLC(t, lcName, "")
	h.migrating.Remove(lcName)
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	require.False(t, h.migrating.IsMigrating(lcName), "must not fight leader removal before Completed propagates")

	// Once Completed arrives, leader already relisted so ReplicaStateController does not relist again.
	m.Status.Phase = migrationv1alpha1.LogicalClusterMigrationPhaseCompleted
	h.setMigration(t, m)
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	require.False(t, h.migrating.IsMigrating(lcName))
	require.Zero(t, h.relists)
}

func TestReplicaStateController_LeaderRaceInPreparingAndFailoverCleanup(t *testing.T) {
	t.Parallel()

	lcName := logicalcluster.Name("consumer")
	h := newReplicaStateHarness("origin")

	// Leader just called Set() in reconcilePreparing before local LC watch event arrives:
	// ReplicaStateController must NOT remove the leader's brand-new entry.
	require.NoError(t, h.migrating.Set(lcName, "org:move"))
	h.setLC(t, lcName, "")
	m := testMigration("move", lcName, migrationv1alpha1.LogicalClusterMigrationPhasePreparing)
	h.setMigration(t, m)
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	require.True(t, h.migrating.IsMigrating(lcName))

	// If leadership fails over before ReplicaStateController ever observed active state
	// and the new leader finishes OriginCleanup -> DestinationFinalize, the old leader
	// still cleans up its stale entry.
	h.deleteLC(t, lcName)
	m.Status.Phase = migrationv1alpha1.LogicalClusterMigrationPhaseDestinationFinalize
	h.setMigration(t, m)
	require.NoError(t, h.ctrl.syncCluster(t.Context(), lcName))
	require.False(t, h.migrating.IsMigrating(lcName))
}

func TestReplicaStateController_StartAndShutdown(t *testing.T) {
	t.Parallel()

	lcName := logicalcluster.Name("consumer")
	h := newReplicaStateHarness("origin")
	h.setLC(t, lcName, "org:move")
	h.setMigration(t, testMigration("move", lcName, migrationv1alpha1.LogicalClusterMigrationPhaseMigrating))

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ctrl.Start(ctx)
	}()

	require.Eventually(t, func() bool {
		return h.migrating.IsMigrating(lcName)
	}, 2*time.Second, 10*time.Millisecond)

	// Simulate transition to DestinationFinalize via queue.
	h.deleteLC(t, lcName)
	m := testMigration("move", lcName, migrationv1alpha1.LogicalClusterMigrationPhaseDestinationFinalize)
	h.setMigration(t, m)
	h.ctrl.enqueueMigration(m)

	require.Eventually(t, func() bool {
		return !h.migrating.IsMigrating(lcName)
	}, 2*time.Second, 10*time.Millisecond)

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ReplicaStateController.Start did not exit promptly after context cancellation")
	}
}
