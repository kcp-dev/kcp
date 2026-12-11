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

package informers

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"

	kcpcache "github.com/kcp-dev/apimachinery/v2/pkg/cache"
	"github.com/kcp-dev/logicalcluster/v3"
)

func newTestConfigMap(cluster logicalcluster.Name, ns, name, rv string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       ns,
			ResourceVersion: rv,
			Annotations: map[string]string{
				logicalcluster.AnnotationKey: cluster.String(),
			},
		},
		Data: data,
	}
}

func TestPurgeAndSyncCluster(t *testing.T) {
	clusterA := logicalcluster.Name("cluster-a")
	clusterB := logicalcluster.Name("cluster-b")

	cmA := newTestConfigMap(clusterA, "default", "cm-a", "1", map[string]string{"v": "1"})
	cmB := newTestConfigMap(clusterB, "default", "cm-b", "2", map[string]string{"v": "1"})

	var listCount atomic.Int32
	var watchCount atomic.Int32
	fakeWatch := watch.NewRaceFreeFake()
	t.Cleanup(fakeWatch.Stop)

	lw := &cache.ListWatch{
		ListWithContextFunc: func(_ context.Context, _ metav1.ListOptions) (runtime.Object, error) {
			listCount.Add(1)
			return &corev1.ConfigMapList{
				ListMeta: metav1.ListMeta{ResourceVersion: "2"},
				Items:    []corev1.ConfigMap{*cmA.DeepCopy(), *cmB.DeepCopy()},
			}, nil
		},
		WatchFuncWithContext: func(_ context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			watchCount.Add(1)
			if opts.SendInitialEvents != nil && *opts.SendInitialEvents {
				fakeWatch.Add(cmA.DeepCopy())
				fakeWatch.Add(cmB.DeepCopy())
				bookmark := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						ResourceVersion: "2",
						Annotations:     map[string]string{metav1.InitialEventsAnnotationKey: "true"},
					},
				}
				fakeWatch.Action(watch.Bookmark, bookmark)
			}
			return fakeWatch, nil
		},
	}

	var ignoringA atomic.Bool
	inf := NewSharedIndexInformer(lw, &corev1.ConfigMap{}, 0, cache.Indexers{
		kcpcache.ClusterIndexName:             kcpcache.ClusterIndexFunc,
		kcpcache.ClusterAndNamespaceIndexName: kcpcache.ClusterAndNamespaceIndexFunc,
	})
	require.NoError(t, inf.SetIgnoreFunc(func(obj interface{}) bool {
		if !ignoringA.Load() {
			return false
		}
		cm, ok := obj.(*corev1.ConfigMap)
		return ok && logicalcluster.From(cm) == clusterA
	}))
	require.NoError(t, inf.SetTransform(func(obj interface{}) (interface{}, error) {
		if cm, ok := obj.(*corev1.ConfigMap); ok {
			cp := cm.DeepCopy()
			if cp.Labels == nil {
				cp.Labels = map[string]string{}
			}
			cp.Labels["transformed"] = "true"
			return cp, nil
		}
		return obj, nil
	}))

	var clusterListItems []*corev1.ConfigMap
	var clusterListErr error
	require.NoError(t, inf.SetClusterListFunc(func(_ context.Context, cluster logicalcluster.Name, _ metav1.ListOptions) (runtime.Object, error) {
		require.Equal(t, clusterA, cluster)
		if clusterListErr != nil {
			return nil, clusterListErr
		}
		list := &corev1.ConfigMapList{}
		for _, item := range clusterListItems {
			list.Items = append(list.Items, *item.DeepCopy())
		}
		return list, nil
	}))

	var mu sync.Mutex
	var added, updated, deleted []string
	_, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			mu.Lock()
			defer mu.Unlock()
			cm := obj.(*corev1.ConfigMap)
			added = append(added, logicalcluster.From(cm).String()+"/"+cm.Name+":"+cm.ResourceVersion)
		},
		UpdateFunc: func(_, obj interface{}) {
			mu.Lock()
			defer mu.Unlock()
			cm := obj.(*corev1.ConfigMap)
			updated = append(updated, logicalcluster.From(cm).String()+"/"+cm.Name+":"+cm.ResourceVersion)
		},
		DeleteFunc: func(obj interface{}) {
			mu.Lock()
			defer mu.Unlock()
			cm := obj.(*corev1.ConfigMap)
			deleted = append(deleted, logicalcluster.From(cm).String()+"/"+cm.Name)
		},
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go inf.RunWithContext(ctx)
	require.True(t, cache.WaitForCacheSync(ctx.Done(), inf.HasSynced))

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(added) == 2
	}, 5*time.Second, 10*time.Millisecond)

	ignoringA.Store(true)
	inf.PurgeCluster(clusterA)

	_, existsA, err := inf.GetIndexer().GetByKey(kcpcache.ToClusterAwareKey(clusterA.String(), "default", "cm-a"))
	require.NoError(t, err)
	require.False(t, existsA, "clusterA object should be purged")
	_, existsB, err := inf.GetIndexer().GetByKey(kcpcache.ToClusterAwareKey(clusterB.String(), "default", "cm-b"))
	require.NoError(t, err)
	require.True(t, existsB, "clusterB object must remain untouched")

	fakeWatch.Modify(newTestConfigMap(clusterA, "default", "cm-a", "3", map[string]string{"v": "ignored"}))
	fakeWatch.Modify(newTestConfigMap(clusterB, "default", "cm-b", "4", map[string]string{"v": "live"}))
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(updated) == 1 && updated[0] == "cluster-b/cm-b:4"
	}, 5*time.Second, 10*time.Millisecond)

	mu.Lock()
	require.Empty(t, deleted, "PurgeCluster must not invoke DeleteFunc")
	mu.Unlock()

	ignoringA.Store(false)
	clusterListItems = []*corev1.ConfigMap{
		newTestConfigMap(clusterA, "default", "cm-a", "10", map[string]string{"v": "synced"}),
	}
	require.NoError(t, inf.SyncCluster(ctx, clusterA))

	obj, existsA, err := inf.GetIndexer().GetByKey(kcpcache.ToClusterAwareKey(clusterA.String(), "default", "cm-a"))
	require.NoError(t, err)
	require.True(t, existsA)
	syncedCM := obj.(*corev1.ConfigMap)
	require.Equal(t, "synced", syncedCM.Data["v"])
	require.Equal(t, "true", syncedCM.Labels["transformed"], "SyncCluster must apply transform")

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(added) == 3 && added[2] == "cluster-a/cm-a:10"
	}, 5*time.Second, 10*time.Millisecond)

	clusterListItems = []*corev1.ConfigMap{
		newTestConfigMap(clusterA, "default", "cm-a", "9", map[string]string{"v": "stale"}),
	}
	require.NoError(t, inf.SyncCluster(ctx, clusterA))
	obj, _, err = inf.GetIndexer().GetByKey(kcpcache.ToClusterAwareKey(clusterA.String(), "default", "cm-a"))
	require.NoError(t, err)
	require.Equal(t, "10", obj.(*corev1.ConfigMap).ResourceVersion)

	clusterListItems = []*corev1.ConfigMap{
		newTestConfigMap(clusterA, "default", "cm-a", "12", map[string]string{"v": "newer"}),
	}
	require.NoError(t, inf.SyncCluster(ctx, clusterA))
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(updated) == 2 && updated[1] == "cluster-a/cm-a:12"
	}, 5*time.Second, 10*time.Millisecond)

	clusterListErr = apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, "")
	require.NoError(t, inf.SyncCluster(ctx, clusterA))

	require.Equal(t, int32(1), watchCount.Load())
	require.LessOrEqual(t, listCount.Load(), int32(1))
}
