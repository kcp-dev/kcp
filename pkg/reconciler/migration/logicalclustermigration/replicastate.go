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
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/logicalcluster/v3"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	migrationv1alpha1 "github.com/kcp-dev/sdk/apis/migration/v1alpha1"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	corev1alpha1informers "github.com/kcp-dev/sdk/client/informers/externalversions/core/v1alpha1"
	migrationv1alpha1informers "github.com/kcp-dev/sdk/client/informers/externalversions/migration/v1alpha1"
	corev1alpha1listers "github.com/kcp-dev/sdk/client/listers/core/v1alpha1"
	migrationv1alpha1listers "github.com/kcp-dev/sdk/client/listers/migration/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/logging"
)

const ReplicaStateControllerName = "kcp-logicalcluster-migration-replica-state"

// ReplicaStateController is a read-only controller that runs on every shard
// replica, independent of leader election. It keeps each replica's local
// in-memory migration state (MigratingLogicalClusters, ClusterContextManager,
// and PartialMetadataDDSIF) in sync with local LogicalClusters and cached
// LogicalClusterMigrations so non-leader and restarted replicas block user
// traffic, serve dumps and digests, and update informers consistently.
type ReplicaStateController struct {
	queue workqueue.TypedRateLimitingInterface[logicalcluster.Name]

	shardName            string
	logicalClusterLister corev1alpha1listers.LogicalClusterClusterLister
	migrationLister      migrationv1alpha1listers.LogicalClusterMigrationClusterLister

	migratingLogicalClusters        *MigratingLogicalClusters
	cancelLogicalClusterConnections func(logicalcluster.Path, error)
	deleteLogicalClusterContext     func(logicalcluster.Path, error)
	purgeCluster                    func(logicalcluster.Name)
	forceRelist                     func()

	// active tracks the migration path last applied by this controller per
	// logical cluster. Owned exclusively by the single worker goroutine.
	active map[logicalcluster.Name]string
}

func NewReplicaStateController(
	shardName string,
	cachedLogicalClusterMigrationInformer migrationv1alpha1informers.LogicalClusterMigrationClusterInformer,
	localLogicalClusterInformer corev1alpha1informers.LogicalClusterClusterInformer,
	migratingLogicalClusters *MigratingLogicalClusters,
	cancelLogicalClusterConnections func(logicalcluster.Path, error),
	deleteLogicalClusterContext func(logicalcluster.Path, error),
	purgeCluster func(logicalcluster.Name),
	forceRelist func(),
) (*ReplicaStateController, error) {
	c := &ReplicaStateController{
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[logicalcluster.Name](),
			workqueue.TypedRateLimitingQueueConfig[logicalcluster.Name]{
				Name: ReplicaStateControllerName,
			},
		),
		shardName:                       shardName,
		logicalClusterLister:            localLogicalClusterInformer.Lister(),
		migrationLister:                 cachedLogicalClusterMigrationInformer.Lister(),
		migratingLogicalClusters:        migratingLogicalClusters,
		cancelLogicalClusterConnections: cancelLogicalClusterConnections,
		deleteLogicalClusterContext:     deleteLogicalClusterContext,
		purgeCluster:                    purgeCluster,
		forceRelist:                     forceRelist,
		active:                          make(map[logicalcluster.Name]string),
	}

	if _, err := localLogicalClusterInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			c.enqueueLogicalCluster(obj)
		},
		UpdateFunc: func(oldObj, newObj any) {
			c.enqueueLogicalClusterUpdate(oldObj, newObj)
		},
		DeleteFunc: func(obj any) {
			c.enqueueLogicalCluster(obj)
		},
	}); err != nil {
		return nil, err
	}

	if _, err := cachedLogicalClusterMigrationInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			c.enqueueMigration(obj)
		},
		UpdateFunc: func(_, newObj any) {
			c.enqueueMigration(newObj)
		},
		DeleteFunc: func(obj any) {
			c.enqueueMigration(obj)
		},
	}); err != nil {
		return nil, err
	}

	return c, nil
}

func (c *ReplicaStateController) Start(ctx context.Context) {
	defer utilruntime.HandleCrash()
	defer c.queue.ShutDown()

	logger := logging.WithReconciler(klog.FromContext(ctx), ReplicaStateControllerName)
	ctx = klog.NewContext(ctx, logger)
	logger.Info("Starting controller")
	defer logger.Info("Shutting down controller")

	c.syncAll(ctx)

	go func() {
		<-ctx.Done()
		c.queue.ShutDown()
	}()

	wait.UntilWithContext(ctx, c.startWorker, time.Second)
}

func (c *ReplicaStateController) startWorker(ctx context.Context) {
	for c.processNextWorkItem(ctx) {
	}
}

func (c *ReplicaStateController) processNextWorkItem(ctx context.Context) bool {
	lcName, quit := c.queue.Get()
	if quit {
		return false
	}
	defer c.queue.Done(lcName)

	if err := c.syncCluster(ctx, lcName); err != nil {
		utilruntime.HandleError(fmt.Errorf("%q controller failed to sync %q: %w", ReplicaStateControllerName, lcName, err))
		c.queue.AddRateLimited(lcName)
		return true
	}

	c.queue.Forget(lcName)
	return true
}

// syncAll populates this replica's in-memory state from already-synced listers
// on startup so restarted replicas recover active migrations immediately.
func (c *ReplicaStateController) syncAll(ctx context.Context) {
	clusters := make(map[logicalcluster.Name]struct{})

	lcs, err := c.logicalClusterLister.List(labels.Everything())
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("%q controller failed to list LogicalClusters on startup: %w", ReplicaStateControllerName, err))
	} else {
		for _, lc := range lcs {
			if lc.Annotations[MigratingAnnotationKey] != "" {
				clusters[logicalcluster.From(lc)] = struct{}{}
			}
		}
	}

	migrations, err := c.migrationLister.List(labels.Everything())
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("%q controller failed to list LogicalClusterMigrations on startup: %w", ReplicaStateControllerName, err))
	} else {
		for _, m := range migrations {
			if m.Spec.LogicalCluster != "" && (m.Status.OriginShard == c.shardName || m.Spec.DestinationShard == c.shardName) {
				clusters[logicalcluster.Name(m.Spec.LogicalCluster)] = struct{}{}
			}
		}
	}

	for lcName := range clusters {
		if err := c.syncCluster(ctx, lcName); err != nil {
			utilruntime.HandleError(fmt.Errorf("%q controller failed initial sync for %q: %w", ReplicaStateControllerName, lcName, err))
			c.queue.Add(lcName)
		}
	}
}

func (c *ReplicaStateController) enqueueLogicalCluster(obj any) {
	lc, ok := extractLogicalCluster(obj)
	if !ok {
		return
	}
	lcName := logicalcluster.From(lc)
	if lc.Annotations[MigratingAnnotationKey] != "" || c.migratingLogicalClusters.IsMigrating(lcName) {
		c.queue.Add(lcName)
	}
}

func (c *ReplicaStateController) enqueueLogicalClusterUpdate(oldObj, newObj any) {
	oldLC, okOld := extractLogicalCluster(oldObj)
	newLC, okNew := extractLogicalCluster(newObj)
	if !okNew {
		return
	}
	lcName := logicalcluster.From(newLC)
	if newLC.Annotations[MigratingAnnotationKey] != "" ||
		(okOld && oldLC.Annotations[MigratingAnnotationKey] != "") ||
		c.migratingLogicalClusters.IsMigrating(lcName) {
		c.queue.Add(lcName)
	}
}

func (c *ReplicaStateController) enqueueMigration(obj any) {
	m, ok := extractMigration(obj)
	if !ok || m.Spec.LogicalCluster == "" {
		return
	}
	lcName := logicalcluster.Name(m.Spec.LogicalCluster)
	if m.Status.OriginShard == c.shardName || m.Spec.DestinationShard == c.shardName || c.migratingLogicalClusters.IsMigrating(lcName) {
		c.queue.Add(lcName)
	}
}

func (c *ReplicaStateController) syncCluster(ctx context.Context, lcName logicalcluster.Name) error {
	migrations, err := c.migrationLister.List(labels.Everything())
	if err != nil {
		return err
	}

	lc, err := c.logicalClusterLister.Cluster(lcName).Get(corev1alpha1.LogicalClusterName)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	hasLocalLC := err == nil

	desiredPath := c.desiredMigrationPath(lcName, lc, migrations)
	if desiredPath != "" {
		c.ensureMigrating(ctx, lcName, desiredPath)
		return nil
	}

	c.ensureNotMigrating(ctx, lcName, hasLocalLC, migrations)
	return nil
}

func (c *ReplicaStateController) desiredMigrationPath(
	lcName logicalcluster.Name,
	lc *corev1alpha1.LogicalCluster,
	migrations []*migrationv1alpha1.LogicalClusterMigration,
) string {
	var lcAnnotation string
	if lc != nil {
		lcAnnotation = lc.Annotations[MigratingAnnotationKey]
	}

	var activeFromCache string
	lcAnnotationTerminal := false
	for _, m := range migrations {
		if m.Spec.LogicalCluster != string(lcName) {
			continue
		}
		path := migrationPath(m)
		if lcAnnotation != "" && path == lcAnnotation && isTerminalMigrationPhase(m.Status.Phase) {
			lcAnnotationTerminal = true
		}
		if isMigrationActiveOnShard(m, c.shardName) {
			if activeFromCache == "" || path < activeFromCache {
				activeFromCache = path
			}
		}
	}

	// Prefer the local LogicalCluster annotation when its migration is not
	// already terminal: it is written directly to this shard's etcd and avoids
	// cache-server replication lag (including during deletion-triggered
	// cancellation, when cache replication stops forwarding updates).
	if lcAnnotation != "" && !lcAnnotationTerminal {
		return lcAnnotation
	}

	return activeFromCache
}

func (c *ReplicaStateController) ensureMigrating(ctx context.Context, lcName logicalcluster.Name, path string) {
	if c.active[lcName] == path {
		return
	}

	logger := klog.FromContext(ctx).WithValues("logicalCluster", lcName, "migration", path)

	if owner, ok := c.migratingLogicalClusters.Get(lcName); ok {
		if owner == path {
			c.active[lcName] = path
			return
		}
		logger.Error(fmt.Errorf("cluster already registered by %q", owner), "skipping conflicting migration state")
		return
	}

	if err := c.migratingLogicalClusters.Set(lcName, path); err != nil {
		logger.Error(err, "failed to register migrating logical cluster")
		return
	}

	c.active[lcName] = path

	reason := errors.New("logical cluster is being migrated")
	c.cancelLogicalClusterConnections(lcName.Path(), reason)
	c.deleteLogicalClusterContext(logicalcluster.Wildcard, reason)
	c.purgeCluster(lcName)

	logger.V(2).Info("registered migrating logical cluster on replica")
}

func (c *ReplicaStateController) ensureNotMigrating(
	ctx context.Context,
	lcName logicalcluster.Name,
	hasLocalLC bool,
	migrations []*migrationv1alpha1.LogicalClusterMigration,
) {
	prevPath, wasActive := c.active[lcName]
	if wasActive {
		delete(c.active, lcName)
	}

	owner, ok := c.migratingLogicalClusters.Get(lcName)
	if !ok {
		return
	}

	if wasActive {
		if owner != prevPath {
			return
		}
	} else if !isOwnerFinishedOnShard(migrations, lcName, owner, c.shardName) {
		return
	}

	logger := klog.FromContext(ctx).WithValues("logicalCluster", lcName, "migration", owner)

	c.deleteLogicalClusterContext(lcName.Path(), errors.New("logical cluster migration finished"))
	c.migratingLogicalClusters.Remove(lcName)
	if hasLocalLC {
		c.forceRelist()
	}

	logger.V(2).Info("unregistered migrating logical cluster on replica", "relisted", hasLocalLC)
}

func isMigrationActiveOnShard(m *migrationv1alpha1.LogicalClusterMigration, shardName string) bool {
	isOrigin := m.Status.OriginShard == shardName
	isDestination := m.Spec.DestinationShard == shardName
	if !isOrigin && !isDestination {
		return false
	}

	switch m.Status.Phase {
	case migrationv1alpha1.LogicalClusterMigrationPhaseMigrating,
		migrationv1alpha1.LogicalClusterMigrationPhaseVerifying,
		migrationv1alpha1.LogicalClusterMigrationPhaseOriginCleanup,
		migrationv1alpha1.LogicalClusterMigrationPhaseCancellationPreparing,
		migrationv1alpha1.LogicalClusterMigrationPhaseRestoring,
		migrationv1alpha1.LogicalClusterMigrationPhaseCancellationCleanup:
		return true

	case migrationv1alpha1.LogicalClusterMigrationPhaseDestinationFinalize:
		return isDestination

	case migrationv1alpha1.LogicalClusterMigrationPhaseCancellationFinalize:
		// A migration cancelled in Preparing before acquiring the cluster
		// (e.g. a duplicate) has neither OriginReady nor DataCopied set; active
		// Preparing state is driven by the LogicalCluster annotation instead.
		return isOrigin && (conditions.IsTrue(m, migrationv1alpha1.LCMigrationOriginReady) || conditions.IsTrue(m, migrationv1alpha1.LCMigrationDataCopied))

	case migrationv1alpha1.LogicalClusterMigrationPhaseAborting:
		if isOrigin && !conditions.IsTrue(m, migrationv1alpha1.LCMigrationOriginCleaned) {
			return true
		}
		if isDestination && conditions.IsTrue(m, migrationv1alpha1.LCMigrationDataCopied) && !conditions.IsTrue(m, migrationv1alpha1.LCMigrationDestinationCleaned) {
			return true
		}
		return false

	default:
		return false
	}
}

func isTerminalMigrationPhase(phase migrationv1alpha1.LogicalClusterMigrationPhaseType) bool {
	switch phase {
	case migrationv1alpha1.LogicalClusterMigrationPhaseCompleted,
		migrationv1alpha1.LogicalClusterMigrationPhaseFailed,
		migrationv1alpha1.LogicalClusterMigrationPhaseCancelled:
		return true
	default:
		return false
	}
}

func isOwnerFinishedOnShard(migrations []*migrationv1alpha1.LogicalClusterMigration, lcName logicalcluster.Name, owner, shardName string) bool {
	for _, m := range migrations {
		if m.Spec.LogicalCluster != string(lcName) || migrationPath(m) != owner {
			continue
		}
		if isTerminalMigrationPhase(m.Status.Phase) {
			return true
		}
		if m.Status.Phase == migrationv1alpha1.LogicalClusterMigrationPhaseDestinationFinalize && m.Status.OriginShard == shardName {
			return true
		}
		if m.Status.Phase == migrationv1alpha1.LogicalClusterMigrationPhaseCancellationFinalize && m.Spec.DestinationShard == shardName {
			return true
		}
	}
	return false
}

func migrationPath(m *migrationv1alpha1.LogicalClusterMigration) string {
	return logicalcluster.From(m).Path().Join(m.Name).String()
}

func extractLogicalCluster(obj any) (*corev1alpha1.LogicalCluster, bool) {
	if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	lc, ok := obj.(*corev1alpha1.LogicalCluster)
	return lc, ok
}

func extractMigration(obj any) (*migrationv1alpha1.LogicalClusterMigration, bool) {
	if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	m, ok := obj.(*migrationv1alpha1.LogicalClusterMigration)
	return m, ok
}
