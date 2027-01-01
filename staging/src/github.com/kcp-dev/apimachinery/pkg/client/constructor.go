/*
Copyright 2022 The kcp Authors.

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

package client

import (
	"net/http"
	"sync"
	"weak"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"

	"github.com/kcp-dev/logicalcluster/v3"
)

// Constructor is a wrapper around a constructor method for the client of type R.
type Constructor[R any] struct {
	NewForConfigAndClient func(*rest.Config, *http.Client) (R, error)
}

// Cache is a client factory that caches previous results.
type Cache[R any] interface {
	ClusterOrDie(clusterPath logicalcluster.Path) R
	Cluster(clusterPath logicalcluster.Path) (R, error)
	// Evict drops the cached client for clusterPath, if any. Used to release
	// per-cluster client state (REST clients, codec factories, parsed
	// schemas) when a logical cluster is deleted. Safe to call concurrently
	// with Cluster / ClusterOrDie. No-op if the path is not cached.
	Evict(clusterPath logicalcluster.Path)
}

// evictorRef is the value the registry tracks via a weak pointer. Each
// clientCache holds its own ref as a struct field, so the ref stays alive
// exactly as long as the cache does. Once the cache becomes unreachable
// from outside the registry, ref dies with it and the weak entry can be
// pruned.
type evictorRef struct {
	evict func(clusterPath logicalcluster.Path)
}

var (
	evictorsMu sync.Mutex
	evictors   []weak.Pointer[evictorRef]

	// evicted records cluster paths that have been signalled as gone, once for
	// all caches: a shard has well over a thousand of them, because every typed
	// client of every clientset has its own. Once a path appears here, Cluster()
	// returns freshly-built clients to any in-flight caller but never re-caches
	// them — caching for a deleted cluster would reintroduce the leak this whole
	// mechanism exists to fix.
	//
	// Entries are never deleted, so the map grows with the lifetime set of
	// evicted paths. Per entry: ~16B string header + ~16-32B path bytes +
	// ~26B map-bucket overhead ≈ ~60B. 100k churned workspaces ≈ ~6MB,
	// which is bounded and not worth GCing.
	evictedMu sync.RWMutex
	evicted   = map[logicalcluster.Path]struct{}{}
)

func markEvicted(clusterPath logicalcluster.Path) {
	evictedMu.Lock()
	defer evictedMu.Unlock()
	evicted[clusterPath] = struct{}{}
}

func isEvicted(clusterPath logicalcluster.Path) bool {
	evictedMu.RLock()
	defer evictedMu.RUnlock()
	_, ok := evicted[clusterPath]
	return ok
}

// registerEvictor adds ref to the weak registry. The registry must not hold
// a strong reference to ref — that would re-introduce the leak this whole
// mechanism exists to avoid.
func registerEvictor(ref *evictorRef) {
	evictorsMu.Lock()
	defer evictorsMu.Unlock()
	evictors = append(evictors, weak.Make(ref))
}

// EvictCluster notifies every registered cache that clusterPath has been
// deleted and its cached client (and everything that client transitively
// pins — REST client, codec factory, JSON decoder state, OpenAPI schemas)
// can be released. Wire this to a LogicalCluster delete handler to bound
// retained memory per workspace lifetime. See
// https://github.com/kcp-dev/kcp/issues/4071.
//
// Dead entries (caches whose only remaining reference was the weak entry
// in this registry) are pruned in-place during the iteration.
func EvictCluster(clusterPath logicalcluster.Path) {
	evictorsMu.Lock()
	live := evictors[:0]
	alive := make([]*evictorRef, 0, len(evictors))
	for _, wp := range evictors {
		ref := wp.Value()
		if ref == nil {
			continue
		}
		live = append(live, wp)
		alive = append(alive, ref)
	}
	evictors = live
	evictorsMu.Unlock()
	for _, ref := range alive {
		ref.evict(clusterPath)
	}
}

// NewCache creates a new client factory cache using the given constructor.
// The cache is auto-registered with the package-level EvictCluster fan-out
// so per-cluster entries can be released when a LogicalCluster is deleted.
// The registry holds the cache weakly: if all references to the returned
// Cache are dropped, it becomes eligible for GC and is pruned from the
// registry lazily.
func NewCache[R any](cfg *rest.Config, client *http.Client, constructor *Constructor[R]) Cache[R] {
	c := &clientCache[R]{
		cfg:         cfg,
		client:      client,
		constructor: constructor,

		RWMutex:              &sync.RWMutex{},
		clientsByClusterPath: map[logicalcluster.Path]R{},
	}
	c.evictRef = &evictorRef{evict: c.Evict}
	registerEvictor(c.evictRef)
	return c
}

type clientCache[R any] struct {
	cfg         *rest.Config
	client      *http.Client
	constructor *Constructor[R]

	*sync.RWMutex
	clientsByClusterPath map[logicalcluster.Path]R

	// evictRef anchors the entry registered in the package-level evictor
	// registry. The registry holds it weakly, so this field is what keeps
	// the entry alive: when the cache is GC'd, evictRef dies with it and
	// the weak entry can be pruned lazily.
	evictRef *evictorRef

	groupVersionOnce sync.Once
	groupVersionVal  schema.GroupVersion
	groupVersionErr  error
}

func (c *clientCache[R]) groupVersion() (schema.GroupVersion, error) {
	c.groupVersionOnce.Do(func() {
		instance, err := c.constructor.NewForConfigAndClient(rest.CopyConfig(c.cfg), c.client)
		if err != nil {
			c.groupVersionErr = err
			return
		}
		if getter, ok := any(instance).(interface{ RESTClient() rest.Interface }); ok {
			c.groupVersionVal = getter.RESTClient().APIVersion()
		}
	})
	return c.groupVersionVal, c.groupVersionErr
}

// ClusterOrDie returns a new client scoped to the given logical cluster, or panics if there
// is any error.
func (c *clientCache[R]) ClusterOrDie(clusterPath logicalcluster.Path) R {
	client, err := c.Cluster(clusterPath)
	if err != nil {
		// we ensure that the config is valid in the constructor, and we assume that any changes
		// we make to it during scoping will not make it invalid, in order to hide the error from
		// downstream callers (as it should forever be nil); this is slightly risky
		panic(err)
	}
	return client
}

// Cluster returns a new client scoped to the given logical cluster.
func (c *clientCache[R]) Cluster(clusterPath logicalcluster.Path) (R, error) {
	c.RLock()
	cachedClient, exists := c.clientsByClusterPath[clusterPath]
	c.RUnlock()
	if exists {
		return cachedClient, nil
	}

	cfg := SetCluster(rest.CopyConfig(c.cfg), clusterPath)
	if limiter, ok := cfg.RateLimiter.(ClusterAwareRateLimiter); ok {
		cfg.RateLimiter = limiter.Cluster(clusterPath)
		if groupLimiter, ok := cfg.RateLimiter.(GroupAwareRateLimiter); ok {
			groupVersion, err := c.groupVersion()
			if err != nil {
				var result R
				return result, err
			}
			cfg.RateLimiter = groupLimiter.Group(groupVersion)
		}
	}
	instance, err := c.constructor.NewForConfigAndClient(cfg, c.client)
	if err != nil {
		var result R
		return result, err
	}
	if isEvicted(clusterPath) {
		// The cluster has been signalled as gone. Hand the freshly-built
		// client to the in-flight caller so its request can complete, but
		// don't resurrect cached state for a deleted cluster.
		return instance, nil
	}

	c.Lock()
	defer c.Unlock()
	cachedClient, exists = c.clientsByClusterPath[clusterPath]
	if exists {
		return cachedClient, nil
	}
	if isEvicted(clusterPath) {
		// An Evict raced with this build, or completed between our RUnlock
		// and Lock. Same handling as above — return without caching.
		return instance, nil
	}

	c.clientsByClusterPath[clusterPath] = instance

	return instance, nil
}

// Evict drops the cached client for clusterPath, if any, and records the
// path so future Cluster() calls of any cache do not re-cache for it.
func (c *clientCache[R]) Evict(clusterPath logicalcluster.Path) {
	// The path is marked first: a Cluster() call that has not seen the mark
	// caches its client before the delete below, and not after it.
	markEvicted(clusterPath)
	c.Lock()
	defer c.Unlock()
	delete(c.clientsByClusterPath, clusterPath)
}
