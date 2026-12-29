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

package logicalclusterdeletion

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	kcpcache "github.com/kcp-dev/apimachinery/v2/pkg/cache"
	"github.com/kcp-dev/logicalcluster/v3"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	corev1alpha1listers "github.com/kcp-dev/sdk/client/listers/core/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/reconciler/core/logicalclusterdeletion/deletion"
)

type fakeDeleter struct {
	err error
}

func (f fakeDeleter) Delete(context.Context, *corev1alpha1.LogicalCluster) error {
	return f.err
}

type recordingQueue struct {
	workqueue.TypedRateLimitingInterface[string]
	addAfterDuration time.Duration
	addAfterCalled   bool
	addRateLimited   bool
}

func (q *recordingQueue) AddAfter(item string, duration time.Duration) {
	q.addAfterCalled = true
	q.addAfterDuration = duration
}

func (q *recordingQueue) AddRateLimited(item string) {
	q.addRateLimited = true
}

func TestProcessNextWorkItemResourcesRemainingRequeue(t *testing.T) {
	t.Parallel()

	now := metav1.Now()

	for _, tc := range []struct {
		name               string
		deleteErr          error
		commitErr          error
		wantAddAfter       bool
		wantAddAfterDur    time.Duration
		wantAddRateLimited bool
	}{
		{
			name:               "ResourcesRemainingError requeues with AddAfter",
			deleteErr:          &deletion.ResourcesRemainingError{Estimate: 5, Message: "namespaces remaining"},
			wantAddAfter:       true,
			wantAddAfterDur:    3 * time.Second,
			wantAddRateLimited: false,
		},
		{
			name:               "ResourcesRemainingError with commit error still requeues with AddAfter",
			deleteErr:          &deletion.ResourcesRemainingError{Estimate: 5, Message: "namespaces remaining"},
			commitErr:          errors.New("conflict"),
			wantAddAfter:       true,
			wantAddAfterDur:    3 * time.Second,
			wantAddRateLimited: false,
		},
		{
			name:               "other delete error requeues with AddRateLimited",
			deleteErr:          errors.New("unexpected failure"),
			wantAddAfter:       false,
			wantAddRateLimited: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			lc := &corev1alpha1.LogicalCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              corev1alpha1.LogicalClusterName,
					DeletionTimestamp: &now,
					Annotations: map[string]string{
						logicalcluster.AnnotationKey: "test-cluster",
					},
				},
			}

			indexer := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{
				kcpcache.ClusterIndexName: kcpcache.ClusterIndexFunc,
			})
			require.NoError(t, indexer.Add(lc))

			q := &recordingQueue{
				TypedRateLimitingInterface: workqueue.NewTypedRateLimitingQueue(
					workqueue.DefaultTypedControllerRateLimiter[string](),
				),
			}
			defer q.ShutDown()

			key, err := kcpcache.MetaClusterNamespaceKeyFunc(lc)
			require.NoError(t, err)
			q.Add(key)

			c := &Controller{
				queue:                q,
				logicalClusterLister: corev1alpha1listers.NewLogicalClusterClusterLister(indexer),
				deleter:              fakeDeleter{err: tc.deleteErr},
				commit: func(context.Context, *Resource, *Resource) error {
					return tc.commitErr
				},
			}

			err = c.process(context.Background(), key)
			require.ErrorIs(t, err, tc.deleteErr)
			if tc.commitErr != nil {
				require.ErrorIs(t, err, tc.commitErr)
			}

			require.True(t, c.processNextWorkItem(context.Background()))
			require.Equal(t, tc.wantAddAfter, q.addAfterCalled)
			if tc.wantAddAfter {
				require.Equal(t, tc.wantAddAfterDur, q.addAfterDuration)
			}
			require.Equal(t, tc.wantAddRateLimited, q.addRateLimited)
		})
	}
}
