/*
Copyright 2021 The kcp Authors.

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

package index

import (
	"context"
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/logicalcluster/v3"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	corev1alpha1informers "github.com/kcp-dev/sdk/client/informers/externalversions/core/v1alpha1"
	tenancyv1alpha1informers "github.com/kcp-dev/sdk/client/informers/externalversions/tenancy/v1alpha1"
	corev1alpha1listers "github.com/kcp-dev/sdk/client/listers/core/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/index"
	indexrewriters "github.com/kcp-dev/kcp/pkg/index/rewriters"
	"github.com/kcp-dev/kcp/pkg/logging"
)

const (
	controllerName = "kcp-workspace-index"

	resyncPeriod = 2 * time.Hour
)

type ClusterClientGetter func(shard *corev1alpha1.Shard) (kcpclientset.ClusterInterface, error)

func NewController(
	ctx context.Context,
	shardInformer corev1alpha1informers.ShardInformer,
	clientGetter ClusterClientGetter,
) *Controller {
	queue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{
			Name: "controllerName",
		},
	)

	c := &Controller{
		queue: queue,

		clientGetter: clientGetter,

		shardIndexer: shardInformer.Informer().GetIndexer(),
		shardLister:  shardInformer.Lister(),

		shardWorkspaceInformers:          map[string]cache.SharedIndexInformer{},
		shardLogicalClusterInformers:     map[string]cache.SharedIndexInformer{},
		shardWorkspaceStopCh:             map[string]chan struct{}{},
		shardResourceEventHandlersSynced: map[string][]cache.InformerSynced{},

		state: *index.New([]index.PathRewriter{
			indexrewriters.UserRewriter,
		}),
	}

	_, _ = shardInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			c.onShardAdd(ctx, obj.(*corev1alpha1.Shard))
		},
		UpdateFunc: func(old, obj interface{}) {
			c.onShardUpdate(ctx, old.(*corev1alpha1.Shard), obj.(*corev1alpha1.Shard))
		},
		DeleteFunc: func(obj interface{}) {
			if final, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = final.Obj
			}
			c.onShardDelete(obj.(*corev1alpha1.Shard))
		},
	})

	return c
}

func (c *Controller) onShardAdd(ctx context.Context, shard *corev1alpha1.Shard) {
	c.state.UpsertShard(shard.Name, shard.Spec.BaseURL)
	c.enqueueShard(ctx, shard)
}

func (c *Controller) onShardUpdate(ctx context.Context, oldShard, shard *corev1alpha1.Shard) {
	if oldShard.Spec.BaseURL == shard.Spec.BaseURL {
		return
	}
	// drop all state derived from the old base URL, then re-register the
	// shard under the new one. Without the upsert the shard's base URL stays
	// unknown until the front-proxy restarts, and every workspace on it 403s.
	c.stopShard(oldShard.Name)
	c.state.UpsertShard(shard.Name, shard.Spec.BaseURL)
	c.enqueueShard(ctx, shard)
}

func (c *Controller) onShardDelete(shard *corev1alpha1.Shard) {
	c.stopShard(shard.Name)
}

// Controller watches Shards on the root shard, and then starts informers
// for every Shard, watching the Workspaces on them. It then
// updates the workspace index, which maps logical clusters to shard URLs.
type Controller struct {
	queue workqueue.TypedRateLimitingInterface[string]

	clientGetter ClusterClientGetter

	shardIndexer cache.Indexer
	shardLister  corev1alpha1listers.ShardLister

	lock                             sync.RWMutex
	shardWorkspaceInformers          map[string]cache.SharedIndexInformer
	shardLogicalClusterInformers     map[string]cache.SharedIndexInformer
	shardWorkspaceStopCh             map[string]chan struct{}
	shardResourceEventHandlersSynced map[string][]cache.InformerSynced

	state index.State
}

// Start the controller. It does not really do anything, but to keep the shape of a normal
// controller, we keep it.
func (c *Controller) Start(ctx context.Context, numThreads int) {
	defer utilruntime.HandleCrash()
	defer func() {
		c.lock.Lock()
		defer c.lock.Unlock()
		for _, stopCh := range c.shardWorkspaceStopCh {
			close(stopCh)
		}
	}()

	logger := klog.FromContext(ctx).WithValues("controller", controllerName)
	logger.Info("Starting controller")
	defer logger.Info("Shutting down controller")

	for range numThreads {
		go wait.UntilWithContext(ctx, c.startWorker, time.Second)
	}

	<-ctx.Done()
}

func (c *Controller) enqueueShard(ctx context.Context, obj interface{}) {
	key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		utilruntime.HandleError(err)
		return
	}

	logger := klog.FromContext(ctx)
	logger.WithValues("key", key).Info("enqueueing Shard")

	c.queue.Add(key)
}

func (c *Controller) startWorker(ctx context.Context) {
	for c.processNextWorkItem(ctx) {
	}
}

func (c *Controller) processNextWorkItem(ctx context.Context) bool {
	// Wait until there is a new item in the working queue
	k, quit := c.queue.Get()
	if quit {
		return false
	}
	key := k

	logger := logging.WithQueueKey(klog.FromContext(ctx), key)
	ctx = klog.NewContext(ctx, logger)
	logger.V(4).Info("processing key")

	// No matter what, tell the queue we're done with this key, to unblock
	// other workers.
	defer c.queue.Done(key)

	if err := c.process(ctx, key); err != nil {
		utilruntime.HandleError(fmt.Errorf("%q controller failed to sync %q, err: %w", controllerName, key, err))
		c.queue.AddRateLimited(key)
		return true
	}
	c.queue.Forget(key)
	return true
}

func (c *Controller) process(ctx context.Context, key string) error {
	logger := klog.FromContext(ctx)

	_, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		utilruntime.HandleError(err)
		return nil
	}
	shard, err := c.shardLister.Get(name)
	if err != nil {
		if errors.IsNotFound(err) {
			logger.V(2).Info("Shard not found, stopping informers")
			c.stopShard(name)
			return nil
		}
		return err
	}

	c.lock.Lock()
	defer c.lock.Unlock()

	if _, found := c.shardWorkspaceInformers[shard.Name]; !found {
		logger.V(2).Info("Starting informers for Shard")

		client, err := c.clientGetter(shard)
		if err != nil {
			return err
		}

		wsInformer := tenancyv1alpha1informers.NewWorkspaceClusterInformer(client, resyncPeriod, nil)
		wsHandler, err := wsInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj interface{}) {
				ws := obj.(*tenancyv1alpha1.Workspace)
				c.state.UpsertWorkspace(shard.Name, ws)
			},
			UpdateFunc: func(old, obj interface{}) {
				ws := obj.(*tenancyv1alpha1.Workspace)
				c.state.UpsertWorkspace(shard.Name, ws)
			},
			DeleteFunc: func(obj interface{}) {
				if final, ok := obj.(cache.DeletedFinalStateUnknown); ok {
					obj = final.Obj
				}
				ws := obj.(*tenancyv1alpha1.Workspace)
				c.state.DeleteWorkspace(shard.Name, ws)
			},
		})
		if err != nil {
			return fmt.Errorf("failed to add Workspace event handler for shard %q: %w", shard.Name, err)
		}

		twInformer := corev1alpha1informers.NewLogicalClusterClusterInformer(client, resyncPeriod, nil)
		twHandler, err := twInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj interface{}) {
				logicalCluster := obj.(*corev1alpha1.LogicalCluster)
				c.state.UpsertLogicalCluster(shard.Name, logicalCluster)
			},
			UpdateFunc: func(old, obj interface{}) {
				logicalCluster := obj.(*corev1alpha1.LogicalCluster)
				c.state.UpsertLogicalCluster(shard.Name, logicalCluster)
			},
			DeleteFunc: func(obj interface{}) {
				if final, ok := obj.(cache.DeletedFinalStateUnknown); ok {
					obj = final.Obj
				}
				logicalCluster := obj.(*corev1alpha1.LogicalCluster)
				c.state.DeleteLogicalCluster(shard.Name, logicalCluster)
			},
		})
		if err != nil {
			return fmt.Errorf("failed to add LogicalCluster event handler for shard %q: %w", shard.Name, err)
		}

		stopCh := make(chan struct{})
		c.shardWorkspaceInformers[shard.Name] = wsInformer
		c.shardLogicalClusterInformers[shard.Name] = twInformer
		c.shardWorkspaceStopCh[shard.Name] = stopCh
		// track ResourceHandlers instead of informers, as an informer is
		// already synced once its own store holds the initial list
		c.shardResourceEventHandlersSynced[shard.Name] = []cache.InformerSynced{wsHandler.HasSynced, twHandler.HasSynced}

		go wsInformer.Run(stopCh)
		go twInformer.Run(stopCh)

		// no need to wait. We only care about events and they arrive when they arrive.
	}

	return nil
}

func (c *Controller) stopShard(shardName string) {
	c.lock.Lock()
	defer c.lock.Unlock()

	// delete shard after acquiring lock to make sure informer caches are consistent
	c.state.DeleteShard(shardName)

	if stopCh, found := c.shardWorkspaceStopCh[shardName]; found {
		close(stopCh)
	}
	delete(c.shardWorkspaceStopCh, shardName)
	delete(c.shardWorkspaceInformers, shardName)
	delete(c.shardLogicalClusterInformers, shardName)
	delete(c.shardResourceEventHandlersSynced, shardName)
}

// Ready reports whether the index knows the workspaces and logical clusters
// of every Shard: for each Shard the lister knows, the per-shard informers
// have been started and have completed their initial list. Until then a
// lookup of a cluster on a not yet indexed shard answers "not found", which
// the proxy turns into a 404 and the service account authenticator into a
// 401, so this is a readiness check rather than a liveness one. A Shard
// whose informers are not running yet, e.g. because its client cannot be
// built, keeps the index not ready.
//
// Cordoned Shards, those carrying the unschedulable annotation, are left
// out: cordoning is how a shard is put into maintenance, and a shard that
// is down for maintenance must not keep every proxy out of rotation, least
// of all on a proxy restart during the maintenance. Their workspaces are
// routable once their informers have synced.
func (c *Controller) Ready() error {
	shards, err := c.shardLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("listing shards: %w", err)
	}

	c.lock.RLock()
	defer c.lock.RUnlock()

	for _, shard := range shards {
		if _, cordoned := shard.Annotations[corev1alpha1.ShardUnschedulableAnnotationKey]; cordoned {
			continue
		}
		synced, found := c.shardResourceEventHandlersSynced[shard.Name]
		if !found {
			return fmt.Errorf("informers for shard %q are not started", shard.Name)
		}
		for _, hasSynced := range synced {
			if !hasSynced() {
				return fmt.Errorf("informers for shard %q have not synced", shard.Name)
			}
		}
	}
	return nil
}

// LogicalClusterCount returns the number of logical clusters hosted on the
// named shard and whether the count is complete.
//
// Completion refers to all informers having synched successfully.
func (c *Controller) LogicalClusterCount(shardName string) (count int, complete bool) {
	// controller lock is required since we access shardResourceEventHandlersSynced
	c.lock.RLock()
	defer c.lock.RUnlock()

	synced, found := c.shardResourceEventHandlersSynced[shardName]
	if !found {
		return 0, false
	}
	for _, hasSynced := range synced {
		if !hasSynced() {
			return 0, false
		}
	}

	return c.state.LogicalClusterCount(shardName), true
}

func (c *Controller) Lookup(path logicalcluster.Path) (index.Result, bool) {
	return c.state.Lookup(path)
}

func (c *Controller) BaseURL(shardName string) (string, bool) {
	return c.state.BaseURL(shardName)
}

func (c *Controller) RecentlyMigrated(cluster logicalcluster.Name) bool {
	return c.state.RecentlyMigrated(cluster)
}

func (c *Controller) ClusterContext(parent context.Context, cluster logicalcluster.Name) (context.Context, context.CancelFunc) {
	return c.state.ClusterContext(parent, cluster)
}
