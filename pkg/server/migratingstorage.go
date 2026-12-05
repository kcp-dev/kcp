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
	"sync"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/generic"
	"k8s.io/apiserver/pkg/storage"
	"k8s.io/apiserver/pkg/storage/storagebackend"
	"k8s.io/apiserver/pkg/storage/storagebackend/factory"
	"k8s.io/client-go/tools/cache"

	"github.com/kcp-dev/logicalcluster/v3"

	"github.com/kcp-dev/kcp/pkg/reconciler/migration/logicalclustermigration"
)

// wrapRESTOptionsGetterForMigration filters migrating logical clusters out of
// wildcard Watch and GetList outside the storage cacher.
func wrapRESTOptionsGetterForMigration(delegate generic.RESTOptionsGetter, migrating *logicalclustermigration.MigratingLogicalClusters) generic.RESTOptionsGetter {
	if delegate == nil || migrating == nil {
		return delegate
	}
	return &migratingClusterRESTOptionsGetter{
		delegate:  delegate,
		migrating: migrating,
	}
}

type migratingClusterRESTOptionsGetter struct {
	delegate  generic.RESTOptionsGetter
	migrating *logicalclustermigration.MigratingLogicalClusters
}

func (g *migratingClusterRESTOptionsGetter) GetRESTOptions(resource schema.GroupResource, example runtime.Object) (generic.RESTOptions, error) {
	opts, err := g.delegate.GetRESTOptions(resource, example)
	if err != nil {
		return opts, err
	}

	baseDecorator := opts.Decorator
	if baseDecorator == nil {
		baseDecorator = generic.UndecoratedStorage
	}

	migrating := g.migrating
	opts.Decorator = func(
		storageConfig *storagebackend.ConfigForResource,
		resourcePrefix string,
		keyFunc func(ctx context.Context, obj runtime.Object) (string, error),
		newFunc func() runtime.Object,
		newListFunc func() runtime.Object,
		getAttrsFunc storage.AttrFunc,
		trigger storage.IndexerFuncs,
		indexers *cache.Indexers,
	) (storage.Interface, factory.DestroyFunc, error) {
		s, destroy, err := baseDecorator(storageConfig, resourcePrefix, keyFunc, newFunc, newListFunc, getAttrsFunc, trigger, indexers)
		if err != nil {
			return nil, destroy, err
		}
		return &migratingClusterFilterStorage{
			Interface: s,
			migrating: migrating,
		}, destroy, nil
	}

	return opts, nil
}

type migratingClusterFilterStorage struct {
	storage.Interface
	migrating *logicalclustermigration.MigratingLogicalClusters
}

func (s *migratingClusterFilterStorage) Watch(ctx context.Context, key string, opts storage.ListOptions) (watch.Interface, error) {
	w, err := s.Interface.Watch(ctx, key, opts)
	if err != nil {
		return nil, err
	}

	cluster := genericapirequest.ClusterFrom(ctx)
	if cluster == nil || !cluster.Wildcard {
		return w, nil
	}

	return newMigratingFilteredWatch(ctx, w, s.migrating), nil
}

type migratingFilteredWatch struct {
	incoming  watch.Interface
	result    chan watch.Event
	migrating *logicalclustermigration.MigratingLogicalClusters
	stopOnce  sync.Once
	stopCh    chan struct{}
}

func newMigratingFilteredWatch(ctx context.Context, incoming watch.Interface, migrating *logicalclustermigration.MigratingLogicalClusters) watch.Interface {
	fw := &migratingFilteredWatch{
		incoming:  incoming,
		result:    make(chan watch.Event),
		migrating: migrating,
		stopCh:    make(chan struct{}),
	}
	go fw.loop(ctx)
	return fw
}

func (fw *migratingFilteredWatch) ResultChan() <-chan watch.Event {
	return fw.result
}

func (fw *migratingFilteredWatch) Stop() {
	fw.stopOnce.Do(func() {
		close(fw.stopCh)
		fw.incoming.Stop()
	})
}

func (fw *migratingFilteredWatch) loop(ctx context.Context) {
	defer close(fw.result)
	inCh := fw.incoming.ResultChan()
	for {
		select {
		case <-fw.stopCh:
			return
		case <-ctx.Done():
			fw.Stop()
			return
		case e, ok := <-inCh:
			if !ok {
				return
			}
			if e.Type != watch.Bookmark && e.Type != watch.Error &&
				fw.migrating.HasActiveWatchFilter() && shouldSuppressWatchObject(e.Object, fw.migrating) {
				continue
			}
			select {
			case fw.result <- e:
			case <-fw.stopCh:
				return
			case <-ctx.Done():
				fw.Stop()
				return
			}
		}
	}
}

func (s *migratingClusterFilterStorage) GetList(ctx context.Context, key string, opts storage.ListOptions, listObj runtime.Object) error {
	if err := s.Interface.GetList(ctx, key, opts, listObj); err != nil {
		return err
	}

	cluster := genericapirequest.ClusterFrom(ctx)
	if cluster == nil || !cluster.Wildcard || !s.migrating.HasAny() {
		return nil
	}

	items, err := meta.ExtractList(listObj)
	if err != nil {
		return err
	}

	filtered := items[:0]
	changed := false
	for _, item := range items {
		if isObjectInMigratingCluster(item, s.migrating) {
			changed = true
			continue
		}
		filtered = append(filtered, item)
	}
	if !changed {
		return nil
	}
	return meta.SetList(listObj, filtered)
}

func shouldSuppressWatchObject(obj runtime.Object, migrating *logicalclustermigration.MigratingLogicalClusters) bool {
	if obj == nil {
		return false
	}
	m, err := meta.Accessor(obj)
	if err != nil {
		return false
	}
	clusterName := logicalcluster.From(m)
	return !clusterName.Empty() && migrating.ShouldSuppressWatchEvent(clusterName, m.GetResourceVersion())
}

func isObjectInMigratingCluster(obj runtime.Object, migrating *logicalclustermigration.MigratingLogicalClusters) bool {
	if obj == nil {
		return false
	}
	m, err := meta.Accessor(obj)
	if err != nil {
		return false
	}
	clusterName := logicalcluster.From(m)
	return !clusterName.Empty() && migrating.IsMigrating(clusterName)
}
