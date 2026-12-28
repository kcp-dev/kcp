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

package replication

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/kcp-dev/logicalcluster/v3"
	cachev1alpha1 "github.com/kcp-dev/sdk/apis/cache/v1alpha1"
)

func TestReconcileSelection(t *testing.T) {
	t.Parallel()

	notFound := apierrors.NewNotFound(schema.GroupResource{Resource: "sheriffs"}, "one")
	selector := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "app", Operator: metav1.LabelSelectorOpIn, Values: []string{"sheriff"}},
	}}

	for _, tc := range []struct {
		name        string
		local       *unstructured.Unstructured
		inCache     bool
		wantCreated bool
		wantDeleted bool
	}{
		{
			name:        "selected object is published",
			local:       ptr(obj("one", map[string]string{"app": "sheriff"})),
			wantCreated: true,
		},
		{
			name:  "object outside the selection is not published",
			local: ptr(obj("one", map[string]string{"app": "outlaw"})),
		},
		{
			name:        "object outside the selection is taken out of the cache",
			local:       ptr(obj("one", map[string]string{"app": "outlaw"})),
			inCache:     true,
			wantDeleted: true,
		},
		{
			name: "object outside the selection is taken out of the cache despite finalizers",
			local: func() *unstructured.Unstructured {
				u := obj("one", map[string]string{"app": "outlaw"})
				u.SetFinalizers([]string{"example.com/hold"})
				return &u
			}(),
			inCache:     true,
			wantDeleted: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			selection, err := SelectionFor(&cachev1alpha1.ClusterCachedResource{
				Spec: cachev1alpha1.ClusterCachedResourceSpec{LabelSelector: selector},
			})
			require.NoError(t, err)

			var created, updated, deleted bool
			r := &replicationReconciler{
				selection: selection,
				getLocalPartialObjectMetadata: func(logicalcluster.Name, string, string) (*unstructured.Unstructured, error) {
					if tc.local == nil {
						return nil, notFound
					}
					return tc.local.DeepCopy(), nil
				},
				getLocalCopy: func(context.Context, logicalcluster.Name, string, string) (*unstructured.Unstructured, error) {
					return tc.local.DeepCopy(), nil
				},
				getGlobalPartialObjectMetadata: func(logicalcluster.Name, string, string) (*unstructured.Unstructured, error) {
					if !tc.inCache {
						return nil, notFound
					}
					return ptr(obj("one", nil)), nil
				},
				createObjectInCache: func(_ context.Context, _ logicalcluster.Name, local *unstructured.Unstructured) (*unstructured.Unstructured, error) {
					created = true
					return local, nil
				},
				updateObjectInCache: func(_ context.Context, _ logicalcluster.Name, local *unstructured.Unstructured) (*unstructured.Unstructured, error) {
					updated = true
					return local, nil
				},
				deleteObjectInCache: func(context.Context, logicalcluster.Name, string, string) error {
					deleted = true
					return nil
				},
			}

			require.NoError(t, r.reconcile(context.Background(), "cluster|one"))
			require.Equal(t, tc.wantCreated, created, "created")
			require.Equal(t, tc.wantDeleted, deleted, "deleted")
			require.False(t, updated, "updated")
		})
	}
}

func ptr(u unstructured.Unstructured) *unstructured.Unstructured {
	return &u
}
