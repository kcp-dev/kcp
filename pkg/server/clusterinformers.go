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

package server

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/tools/cache"

	"github.com/kcp-dev/logicalcluster/v3"

	"github.com/kcp-dev/kcp/pkg/reconciler/migration/logicalclustermigration"
)

func isFromMigratingLogicalCluster(migrating *logicalclustermigration.MigratingLogicalClusters) func(any) bool {
	return func(obj any) bool {
		if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			obj = d.Obj
		}
		accessor, err := meta.Accessor(obj)
		if err != nil {
			return false
		}
		clusterName := logicalcluster.From(accessor)
		return migrating.IsMigrating(clusterName)
	}
}

type ClusterInformerTarget interface {
	PurgeCluster(cluster logicalcluster.Name)
	SyncCluster(ctx context.Context, cluster logicalcluster.Name) error
	SyncClusterStore(ctx context.Context, cluster logicalcluster.Name) (func(), error)
}

// ClusterInformerRegistry tracks shard-local informer factories for per-cluster
// purge and two-phase sync during logical cluster migration.
type ClusterInformerRegistry struct {
	mu      sync.RWMutex
	order   []string
	targets map[string]ClusterInformerTarget
}

func NewClusterInformerRegistry() *ClusterInformerRegistry {
	return &ClusterInformerRegistry{
		targets: make(map[string]ClusterInformerTarget),
	}
}

func (r *ClusterInformerRegistry) Register(name string, target ClusterInformerTarget) {
	if target == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.targets[name]; !exists {
		r.order = append(r.order, name)
	}
	r.targets[name] = target
}

func (r *ClusterInformerRegistry) PurgeCluster(cluster logicalcluster.Name) {
	r.mu.RLock()
	targets := make([]ClusterInformerTarget, 0, len(r.order))
	for _, name := range r.order {
		targets = append(targets, r.targets[name])
	}
	r.mu.RUnlock()

	for _, t := range targets {
		t.PurgeCluster(cluster)
	}
}

// SyncCluster populates all registered informer stores for cluster before
// dispatching any Add/Update notifications.
func (r *ClusterInformerRegistry) SyncCluster(ctx context.Context, cluster logicalcluster.Name) error {
	type entry struct {
		name   string
		target ClusterInformerTarget
	}
	r.mu.RLock()
	entries := make([]entry, 0, len(r.order))
	for _, name := range r.order {
		entries = append(entries, entry{name: name, target: r.targets[name]})
	}
	r.mu.RUnlock()

	var notifies []func()
	var errs []error
	for _, e := range entries {
		notify, err := e.target.SyncClusterStore(ctx, cluster)
		if notify != nil {
			notifies = append(notifies, notify)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("syncing cluster %s in %s: %w", cluster, e.name, err))
		}
	}
	for _, notify := range notifies {
		notify()
	}
	return errors.Join(errs...)
}
