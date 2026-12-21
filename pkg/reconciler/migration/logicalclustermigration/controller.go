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
	"fmt"
	"sync"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/storage/value"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	kcpcache "github.com/kcp-dev/apimachinery/v2/pkg/cache"
	kcpapiextensionsclientset "github.com/kcp-dev/client-go/apiextensions/client"
	kcpapiextensionsv1informers "github.com/kcp-dev/client-go/apiextensions/informers/apiextensions/v1"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	migrationv1alpha1 "github.com/kcp-dev/sdk/apis/migration/v1alpha1"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	migrationv1alpha1client "github.com/kcp-dev/sdk/client/clientset/versioned/typed/migration/v1alpha1"
	apisv1alpha1informers "github.com/kcp-dev/sdk/client/informers/externalversions/apis/v1alpha1"
	apisv1alpha2informers "github.com/kcp-dev/sdk/client/informers/externalversions/apis/v1alpha2"
	corev1alpha1informers "github.com/kcp-dev/sdk/client/informers/externalversions/core/v1alpha1"
	migrationv1alpha1informers "github.com/kcp-dev/sdk/client/informers/externalversions/migration/v1alpha1"
	apisv1alpha1listers "github.com/kcp-dev/sdk/client/listers/apis/v1alpha1"
	corev1alpha1listers "github.com/kcp-dev/sdk/client/listers/core/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/indexers"
	"github.com/kcp-dev/kcp/pkg/informer"
	"github.com/kcp-dev/kcp/pkg/logging"
	"github.com/kcp-dev/kcp/pkg/reconciler/committer"
)

// ClusterInformerSyncer purges and syncs a single logical cluster across shard informers.
type ClusterInformerSyncer interface {
	PurgeCluster(cluster logicalcluster.Name)
	SyncCluster(ctx context.Context, cluster logicalcluster.Name) error
}

const (
	ControllerName = "kcp-logicalcluster-migration"

	// MigratingAnnotationKey is the annotation set on the LogicalCluster object to
	// indicate it is currently being migrated. The value is the cluster path
	// of the LogicalClusterMigration object that triggered the migration.
	MigratingAnnotationKey = "internal.kcp.io/migrating"

	// MigrationFinalizer is set on the LogicalClusterMigration by the origin
	// shard to prevent its deletion while the migration is in progress. It
	// is removed once the migration reaches a terminal phase.
	MigrationFinalizer = "internal.kcp.io/logicalclustermigration"
)

func NewController(
	shardName string,
	kcpClusterClient kcpclientset.ClusterInterface,
	localKcpClusterClient kcpclientset.ClusterInterface,
	crdClusterClient kcpapiextensionsclientset.ClusterInterface,
	externalLogicalClusterAdminConfig *rest.Config,
	etcdClient *clientv3.Client,
	etcdStoragePrefix string,
	resourceTransformers value.ResourceTransformers,
	cachedLogicalClusterMigrationInformer migrationv1alpha1informers.LogicalClusterMigrationClusterInformer,
	localLogicalClusterInformer corev1alpha1informers.LogicalClusterClusterInformer,
	cachedShardInformer corev1alpha1informers.ShardClusterInformer,
	crdInformer kcpapiextensionsv1informers.CustomResourceDefinitionClusterInformer,
	apiExportInformer, globalAPIExportInformer apisv1alpha2informers.APIExportClusterInformer,
	apiResourceSchemaInformer, globalAPIResourceSchemaInformer apisv1alpha1informers.APIResourceSchemaClusterInformer,
	migratingLogicalClusters *MigratingLogicalClusters,
	cancelLogicalClusterConnections func(logicalcluster.Path, error),
	deleteLogicalClusterContext func(logicalcluster.Path, error),
	clusterInformers ClusterInformerSyncer,
	onOriginCleaned func(logicalcluster.Name),
) (*Controller, error) {
	indexers.AddIfNotPresentOrDie(cachedLogicalClusterMigrationInformer.Informer().GetIndexer(), cache.Indexers{
		indexers.ByLogicalClusterPathAndName: indexers.IndexByLogicalClusterPathAndName,
	})

	c := &Controller{
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{
				Name: ControllerName,
			},
		),
		shardName:                         shardName,
		kcpClusterClient:                  kcpClusterClient,
		localKcpClusterClient:             localKcpClusterClient,
		crdClusterClient:                  crdClusterClient,
		externalLogicalClusterAdminConfig: externalLogicalClusterAdminConfig,
		etcdClient:                        etcdClient,
		etcdStoragePrefix:                 etcdStoragePrefix,
		resourceTransformers:              resourceTransformers,
		logicalClusterLister:              localLogicalClusterInformer.Lister(),
		shardLister:                       cachedShardInformer.Lister(),
		migrationIndexer:                  cachedLogicalClusterMigrationInformer.Informer().GetIndexer(),
		migratingLogicalClusters:          migratingLogicalClusters,
		cancelLogicalClusterConnections:   cancelLogicalClusterConnections,
		deleteLogicalClusterContext:       deleteLogicalClusterContext,
		clusterInformers:                  clusterInformers,
		onOriginCleaned:                   onOriginCleaned,
		commit:                            committer.NewCommitter[*migrationv1alpha1.LogicalClusterMigration, migrationv1alpha1client.LogicalClusterMigrationInterface, *migrationv1alpha1.LogicalClusterMigrationSpec, *migrationv1alpha1.LogicalClusterMigrationStatus](kcpClusterClient.MigrationV1alpha1().LogicalClusterMigrations()),
		getAPIExportByPath: func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error) {
			return indexers.ByPathAndNameWithFallback[*apisv1alpha2.APIExport](apisv1alpha2.Resource("apiexports"), apiExportInformer.Informer().GetIndexer(), globalAPIExportInformer.Informer().GetIndexer(), path, name)
		},
		getAPIResourceSchema: informer.NewScopedGetterWithFallback[*apisv1alpha1.APIResourceSchema, apisv1alpha1listers.APIResourceSchemaLister](apiResourceSchemaInformer.Lister(), globalAPIResourceSchemaInformer.Lister()),
		getCRD: func(clusterName logicalcluster.Name, name string) (*apiextensionsv1.CustomResourceDefinition, error) {
			return crdInformer.Lister().Cluster(clusterName).Get(name)
		},
		originClients: make(map[string]*originClientEntry),
	}
	c.copyPageFromOrigin = c.copyPageFromOriginViaHTTP
	c.verifyPageFromOrigin = c.verifyPageFromOriginViaHTTP

	// Events are queued from the cache server as that is used to
	// coordinate the migration between the participating shards.
	// The updates are written through the front-proxy to the
	// LogicalClusterMigration, the owning shard then replicates these
	// changes to the cache server which then triggers the next phase in
	// the respective shard.
	_, _ = cachedLogicalClusterMigrationInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj interface{}) { c.enqueue(obj) },
		UpdateFunc: func(_, obj interface{}) { c.enqueue(obj) },
		DeleteFunc: func(obj interface{}) { c.enqueue(obj) },
	})

	// Watch local LogicalClusters for deletion during migration.
	// When a workspace is deleted, the LC gets a DeletionTimestamp;
	// we need to enqueue the corresponding migration to trigger abort.
	_, _ = localLogicalClusterInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: func(_, obj interface{}) { c.enqueueFromLogicalCluster(obj) },
		DeleteFunc: func(obj interface{}) { c.enqueueFromLogicalCluster(obj) },
	})

	return c, nil
}

type logicalClusterMigrationResource = committer.Resource[*migrationv1alpha1.LogicalClusterMigrationSpec, *migrationv1alpha1.LogicalClusterMigrationStatus]

type Controller struct {
	queue workqueue.TypedRateLimitingInterface[string]

	shardName string

	// kcpClusterClient goes through the front-proxy as the external
	// logical-cluster admin. Use it for objects that may live on any shard:
	// the LogicalClusterMigration itself, and the origin's LogicalCluster
	// while the origin still owns it.
	kcpClusterClient kcpclientset.ClusterInterface
	// localKcpClusterClient talks to this shard directly. Use it for objects
	// this shard owns, in particular the migrated LogicalCluster and its
	// APIBindings on the destination once the origin has been cleaned up:
	// at that point the front-proxy may not route the cluster at all. The
	// origin's copy is updated by its controllers right before it is
	// deleted, and the proxy's index (last writer wins across shards)
	// then drops the route until the destination writes the object again
	// - which is exactly what DestinationFinalize does, but only if that
	// write does not itself depend on the route.
	localKcpClusterClient             kcpclientset.ClusterInterface
	crdClusterClient                  kcpapiextensionsclientset.ClusterInterface
	externalLogicalClusterAdminConfig *rest.Config
	etcdClient                        *clientv3.Client
	etcdStoragePrefix                 string
	resourceTransformers              value.ResourceTransformers

	logicalClusterLister corev1alpha1listers.LogicalClusterClusterLister
	shardLister          corev1alpha1listers.ShardClusterLister
	migrationIndexer     cache.Indexer

	migratingLogicalClusters        *MigratingLogicalClusters
	cancelLogicalClusterConnections func(logicalcluster.Path, error)
	deleteLogicalClusterContext     func(logicalcluster.Path, error)
	clusterInformers                ClusterInformerSyncer
	onOriginCleaned                 func(logicalcluster.Name)

	commit func(ctx context.Context, old, new *logicalClusterMigrationResource) error

	getAPIExportByPath   func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error)
	getAPIResourceSchema func(clusterName logicalcluster.Name, name string) (*apisv1alpha1.APIResourceSchema, error)
	getCRD               func(clusterName logicalcluster.Name, name string) (*apiextensionsv1.CustomResourceDefinition, error)

	// copyPageFromOrigin fetches and writes a single page of a
	// LogicalClusterDump. Extracted as a field (defaulting to
	// copyPageFromOriginViaHTTP) so reconcileMigrating's pagination and
	// requeue logic can be unit-tested without a live origin shard.
	copyPageFromOrigin func(ctx context.Context, lcName logicalcluster.Name, originShardName, continueToken string) (int64, string, error)

	// verifyPageFromOrigin fetches a single page of a LogicalClusterDigest
	// from the origin shard and compares it against the local shard's etcd.
	// Extracted as a field (defaulting to verifyPageFromOriginViaHTTP) for
	// unit testing.
	verifyPageFromOrigin func(ctx context.Context, lcName logicalcluster.Name, originShardName, continueToken string) (string, error)

	// originClientsMu guards originClients.
	originClientsMu sync.Mutex
	// originClients caches one client per origin shard, shared by every
	// concurrent migration copying data from that shard, so they reuse
	// the same underlying HTTP transport and connection pool instead of
	// each building their own. Entries are refcounted (see
	// originClientEntry) and only torn down once no migration is using
	// them anymore.
	originClients map[string]*originClientEntry
}

// originClientEntry is a refcounted, shared client for one origin shard.
// refs tracks which logical clusters currently have a migration actively
// copying data from this shard; the entry is dropped once refs is empty.
type originClientEntry struct {
	client kcpclientset.ClusterInterface
	refs   map[logicalcluster.Name]struct{}
}

func (c *Controller) enqueue(obj interface{}) {
	key, err := kcpcache.DeletionHandlingMetaClusterNamespaceKeyFunc(obj)
	if err != nil {
		utilruntime.HandleError(err)
		return
	}
	logger := logging.WithQueueKey(logging.WithReconciler(klog.Background(), ControllerName), key)
	logger.V(4).Info("queueing LogicalClusterMigration")
	c.queue.Add(key)
}

// enqueueFromLogicalCluster handles events from the local LogicalCluster
// informer. If the LC is currently migrating, it enqueues the corresponding
// LogicalClusterMigration so the reconciler can detect deletion and abort.
func (c *Controller) enqueueFromLogicalCluster(obj interface{}) {
	metaObj, err := meta.Accessor(obj)
	if err != nil {
		utilruntime.HandleError(err)
		return
	}

	lcName := logicalcluster.From(metaObj)
	if !c.migratingLogicalClusters.IsMigrating(lcName) {
		return
	}

	// Find the migration that references this LC by scanning the cached informer store.
	for _, item := range c.migrationIndexer.List() {
		migration, ok := item.(*migrationv1alpha1.LogicalClusterMigration)
		if !ok {
			continue
		}
		if migration.Spec.LogicalCluster == string(lcName) {
			key, err := kcpcache.MetaClusterNamespaceKeyFunc(migration)
			if err != nil {
				utilruntime.HandleError(err)
				continue
			}
			logger := logging.WithQueueKey(logging.WithReconciler(klog.Background(), ControllerName), key)
			logger.V(4).Info("queueing LogicalClusterMigration from LogicalCluster event", "logicalCluster", lcName)
			c.queue.Add(key)
			return
		}
	}
}

func (c *Controller) Start(ctx context.Context, numThreads int) {
	defer utilruntime.HandleCrash()
	defer c.queue.ShutDown()

	logger := logging.WithReconciler(klog.FromContext(ctx), ControllerName)
	ctx = klog.NewContext(ctx, logger)
	logger.Info("Starting controller")
	defer logger.Info("Shutting down controller")

	for range numThreads {
		go wait.Until(func() { c.startWorker(ctx) }, time.Second, ctx.Done())
	}

	<-ctx.Done()
}

func (c *Controller) startWorker(ctx context.Context) {
	for c.processNextWorkItem(ctx) {
	}
}

func (c *Controller) processNextWorkItem(ctx context.Context) bool {
	k, quit := c.queue.Get()
	if quit {
		return false
	}
	key := k

	logger := logging.WithQueueKey(klog.FromContext(ctx), key)
	ctx = klog.NewContext(ctx, logger)
	logger.V(4).Info("processing key")

	defer c.queue.Done(key)

	if requeue, err := c.process(ctx, key); err != nil {
		utilruntime.HandleError(fmt.Errorf("%q controller failed to sync %q, err: %w", ControllerName, key, err))
		c.queue.AddRateLimited(key)
		return true
	} else if requeue {
		c.queue.Add(key)
		return true
	}
	c.queue.Forget(key)
	return true
}

func (c *Controller) process(ctx context.Context, key string) (bool, error) {
	logger := klog.FromContext(ctx)

	clusterName, _, name, err := kcpcache.SplitMetaClusterNamespaceKey(key)
	if err != nil {
		logger.Error(err, "unable to decode key")
		return false, nil
	}

	migration, err := c.kcpClusterClient.Cluster(clusterName.Path()).MigrationV1alpha1().LogicalClusterMigrations().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	old := migration
	migration = migration.DeepCopy()

	logger = logging.WithObject(logger, migration)
	ctx = klog.NewContext(ctx, logger)

	var errs []error
	requeue, err := c.reconcile(ctx, migration)
	if err != nil {
		errs = append(errs, err)
	}

	oldResource := &logicalClusterMigrationResource{ObjectMeta: old.ObjectMeta, Spec: &old.Spec, Status: &old.Status}
	newResource := &logicalClusterMigrationResource{ObjectMeta: migration.ObjectMeta, Spec: &migration.Spec, Status: &migration.Status}
	if err := c.commit(ctx, oldResource, newResource); err != nil {
		errs = append(errs, err)
	}

	// Replication stops forwarding updates during deletion. Poll before deletion
	// too, so idle participants cannot miss the cancellation request.
	if !requeue && len(errs) == 0 &&
		migration.Status.Phase != migrationv1alpha1.LogicalClusterMigrationPhaseCompleted &&
		migration.Status.Phase != migrationv1alpha1.LogicalClusterMigrationPhaseFailed &&
		migration.Status.Phase != migrationv1alpha1.LogicalClusterMigrationPhaseCancelled &&
		(c.isOrigin(migration) || c.isDestination(migration)) {
		c.queue.AddAfter(key, time.Second)
	}

	return requeue, utilerrors.NewAggregate(errs)
}

// isOrigin returns true if this shard is the origin of the migration.
// Once the origin shard has set status.originShard, we use that as the source of truth.
// On first reconcile (before status is set), we check whether the LC exists locally.
func (c *Controller) isOrigin(migration *migrationv1alpha1.LogicalClusterMigration) bool {
	if migration.Status.OriginShard != "" {
		return migration.Status.OriginShard == c.shardName
	}
	lcName := logicalcluster.Name(migration.Spec.LogicalCluster)
	if _, err := c.logicalClusterLister.Cluster(lcName).Get(corev1alpha1.LogicalClusterName); err == nil {
		return true
	}
	if ownerPath, ok := c.migratingLogicalClusters.Get(lcName); ok && c.migrationIndexer != nil {
		items, err := c.migrationIndexer.ByIndex(indexers.ByLogicalClusterPathAndName, ownerPath)
		if err == nil {
			for _, item := range items {
				other, ok := item.(*migrationv1alpha1.LogicalClusterMigration)
				if ok && other.Status.OriginShard == c.shardName {
					return true
				}
			}
		}
	}
	return false
}

// getLocalLogicalCluster falls back to the local API server while lcName is purged from informers.
func (c *Controller) getLocalLogicalCluster(ctx context.Context, lcName logicalcluster.Name) (*corev1alpha1.LogicalCluster, error) {
	if c.migratingLogicalClusters != nil && c.migratingLogicalClusters.IsMigrating(lcName) && c.localKcpClusterClient != nil {
		return c.localKcpClusterClient.CoreV1alpha1().LogicalClusters().Cluster(lcName.Path()).Get(ctx, corev1alpha1.LogicalClusterName, metav1.GetOptions{})
	}
	if c.logicalClusterLister != nil {
		return c.logicalClusterLister.Cluster(lcName).Get(corev1alpha1.LogicalClusterName)
	}
	if c.localKcpClusterClient != nil {
		return c.localKcpClusterClient.CoreV1alpha1().LogicalClusters().Cluster(lcName.Path()).Get(ctx, corev1alpha1.LogicalClusterName, metav1.GetOptions{})
	}
	return nil, apierrors.NewNotFound(corev1alpha1.Resource("logicalclusters"), corev1alpha1.LogicalClusterName)
}

func (c *Controller) notifyOriginCleaned(lcName logicalcluster.Name) {
	if c.onOriginCleaned != nil {
		c.onOriginCleaned(lcName)
	}
}

// isDestination returns true if this shard is the intended destination.
func (c *Controller) isDestination(migration *migrationv1alpha1.LogicalClusterMigration) bool {
	return migration.Spec.DestinationShard == c.shardName
}
