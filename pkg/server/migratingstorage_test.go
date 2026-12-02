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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/storage"

	"github.com/kcp-dev/logicalcluster/v3"

	"github.com/kcp-dev/kcp/pkg/reconciler/migration/logicalclustermigration"
)

type fakeStorage struct {
	storage.Interface
	watchFn   func(ctx context.Context, key string, opts storage.ListOptions) (watch.Interface, error)
	getListFn func(ctx context.Context, key string, opts storage.ListOptions, listObj runtime.Object) error
}

func (f *fakeStorage) Watch(ctx context.Context, key string, opts storage.ListOptions) (watch.Interface, error) {
	return f.watchFn(ctx, key, opts)
}

func (f *fakeStorage) GetList(ctx context.Context, key string, opts storage.ListOptions, listObj runtime.Object) error {
	return f.getListFn(ctx, key, opts, listObj)
}

func newCMForCluster(cluster logicalcluster.Name, name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Annotations: map[string]string{
				logicalcluster.AnnotationKey: cluster.String(),
			},
		},
	}
}

func TestMigratingClusterFilterStorageWatch(t *testing.T) {
	t.Parallel()
	migrating := logicalclustermigration.NewMigratingLogicalClusters()
	migCluster := logicalcluster.Name("mig-cluster")
	otherCluster := logicalcluster.Name("other-cluster")
	require.NoError(t, migrating.Set(migCluster, "root:org:m1"))

	fakeWatch := watch.NewFake()
	t.Cleanup(fakeWatch.Stop)

	s := &migratingClusterFilterStorage{
		Interface: &fakeStorage{
			watchFn: func(_ context.Context, _ string, _ storage.ListOptions) (watch.Interface, error) {
				return fakeWatch, nil
			},
		},
		migrating: migrating,
	}

	wildcardCtx := genericapirequest.WithCluster(t.Context(), genericapirequest.Cluster{Wildcard: true})
	w, err := s.Watch(wildcardCtx, "/configmaps", storage.ListOptions{})
	require.NoError(t, err)
	t.Cleanup(w.Stop)

	go func() {
		fakeWatch.Add(newCMForCluster(migCluster, "hidden-add"))
		fakeWatch.Delete(newCMForCluster(migCluster, "hidden-del"))
		fakeWatch.Add(newCMForCluster(otherCluster, "visible-add"))
		fakeWatch.Action(watch.Bookmark, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "99"}})
	}()

	select {
	case ev := <-w.ResultChan():
		require.Equal(t, watch.Added, ev.Type)
		require.Equal(t, "visible-add", ev.Object.(*corev1.ConfigMap).Name)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for visible event")
	}

	select {
	case ev := <-w.ResultChan():
		require.Equal(t, watch.Bookmark, ev.Type)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for bookmark event")
	}

	migrating.Finish(migCluster, 100)
	go func() {
		lateDel := newCMForCluster(migCluster, "late-cleanup-del")
		lateDel.ResourceVersion = "100"
		fakeWatch.Delete(lateDel)

		postMod := newCMForCluster(migCluster, "post-migration-mod")
		postMod.ResourceVersion = "101"
		fakeWatch.Modify(postMod)
	}()

	select {
	case ev := <-w.ResultChan():
		require.Equal(t, watch.Modified, ev.Type)
		require.Equal(t, "post-migration-mod", ev.Object.(*corev1.ConfigMap).Name)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-migration event")
	}
}

func TestMigratingClusterFilterStorageGetList(t *testing.T) {
	t.Parallel()
	migrating := logicalclustermigration.NewMigratingLogicalClusters()
	migCluster := logicalcluster.Name("mig-cluster")
	otherCluster := logicalcluster.Name("other-cluster")
	require.NoError(t, migrating.Set(migCluster, "root:org:m1"))

	t.Run("typed list", func(t *testing.T) {
		t.Parallel()
		s := &migratingClusterFilterStorage{
			Interface: &fakeStorage{
				getListFn: func(_ context.Context, _ string, _ storage.ListOptions, listObj runtime.Object) error {
					l := listObj.(*corev1.ConfigMapList)
					l.Items = []corev1.ConfigMap{
						*newCMForCluster(migCluster, "hidden"),
						*newCMForCluster(otherCluster, "visible"),
					}
					return nil
				},
			},
			migrating: migrating,
		}

		wildcardCtx := genericapirequest.WithCluster(t.Context(), genericapirequest.Cluster{Wildcard: true})
		out := &corev1.ConfigMapList{}
		require.NoError(t, s.GetList(wildcardCtx, "/configmaps", storage.ListOptions{}, out))
		require.Len(t, out.Items, 1)
		require.Equal(t, "visible", out.Items[0].Name)

		scopedCtx := genericapirequest.WithCluster(t.Context(), genericapirequest.Cluster{Name: migCluster})
		scopedOut := &corev1.ConfigMapList{}
		require.NoError(t, s.GetList(scopedCtx, "/configmaps", storage.ListOptions{}, scopedOut))
		require.Len(t, scopedOut.Items, 2)
	})

	t.Run("unstructured list", func(t *testing.T) {
		t.Parallel()
		u1 := unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{
				"name":        "hidden",
				"annotations": map[string]interface{}{logicalcluster.AnnotationKey: migCluster.String()},
			},
		}}
		u2 := unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{
				"name":        "visible",
				"annotations": map[string]interface{}{logicalcluster.AnnotationKey: otherCluster.String()},
			},
		}}
		s := &migratingClusterFilterStorage{
			Interface: &fakeStorage{
				getListFn: func(_ context.Context, _ string, _ storage.ListOptions, listObj runtime.Object) error {
					l := listObj.(*unstructured.UnstructuredList)
					l.Items = []unstructured.Unstructured{u1, u2}
					return nil
				},
			},
			migrating: migrating,
		}

		wildcardCtx := genericapirequest.WithCluster(t.Context(), genericapirequest.Cluster{Wildcard: true})
		out := &unstructured.UnstructuredList{}
		require.NoError(t, s.GetList(wildcardCtx, "/custom", storage.ListOptions{}, out))
		require.Len(t, out.Items, 1)
		require.Equal(t, "visible", out.Items[0].GetName())
	})

	t.Run("partial object metadata list", func(t *testing.T) {
		t.Parallel()
		s := &migratingClusterFilterStorage{
			Interface: &fakeStorage{
				getListFn: func(_ context.Context, _ string, _ storage.ListOptions, listObj runtime.Object) error {
					l := listObj.(*metav1.PartialObjectMetadataList)
					l.Items = []metav1.PartialObjectMetadata{
						{ObjectMeta: metav1.ObjectMeta{Name: "hidden", Annotations: map[string]string{logicalcluster.AnnotationKey: migCluster.String()}}},
						{ObjectMeta: metav1.ObjectMeta{Name: "visible", Annotations: map[string]string{logicalcluster.AnnotationKey: otherCluster.String()}}},
					}
					return nil
				},
			},
			migrating: migrating,
		}

		wildcardCtx := genericapirequest.WithCluster(t.Context(), genericapirequest.Cluster{Wildcard: true})
		out := &metav1.PartialObjectMetadataList{}
		require.NoError(t, s.GetList(wildcardCtx, "/meta", storage.ListOptions{}, out))
		require.Len(t, out.Items, 1)
		require.Equal(t, "visible", out.Items[0].Name)
	})
}

func TestMigratingFilteredWatchStopDoesNotBlockOnUnreadEvent(t *testing.T) {
	t.Parallel()

	migrating := logicalclustermigration.NewMigratingLogicalClusters()
	upstream := watch.NewFakeWithChanSize(1, false)
	w := newMigratingFilteredWatch(t.Context(), upstream, migrating)

	// Push an event and do not read from w.ResultChan(); loop blocks trying to send.
	upstream.Add(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "unread",
			Annotations: map[string]string{logicalcluster.AnnotationKey: "cluster-a"},
		},
	})

	// Give the forwarding goroutine a moment to pick up the event and block on send.
	time.Sleep(20 * time.Millisecond)

	// Stop must unblock the forwarding goroutine and close ResultChan without draining.
	w.Stop()

	select {
	case _, ok := <-w.ResultChan():
		require.False(t, ok, "expected ResultChan to be closed after Stop")
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for filtered watch loop to exit after Stop")
	}
}
