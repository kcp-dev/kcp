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

package apibinding

import (
	"testing"

	"github.com/stretchr/testify/require"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"

	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/cache"
	"github.com/kcp-dev/sdk/apis/core"
	conditionsv1alpha1 "github.com/kcp-dev/sdk/apis/third_party/conditions/apis/conditions/v1alpha1"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"

	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestCacheAPIBinding verifies that root's cache.kcp.io APIExport can be bound,
// and that no workspace but root can define APIs in the cache.kcp.io group.
//
// Every workspace already serves the cache.kcp.io resources as system CRDs, so
// tests that only use ClusterCachedResources never exercise the binding. Its
// bound CRDs live in system:bound-crds and must not be caught by the
// reservation on the group.
func TestCacheAPIBinding(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	ctx := t.Context()
	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)

	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err, "failed to construct kcp cluster client for server")

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	consumerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)

	t.Logf("Binding root's %s APIExport in %q", cache.GroupName, consumerPath)
	_, err = kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Create(ctx, &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{Name: cache.GroupName},
		Spec: apisv1alpha2.APIBindingSpec{
			Reference: apisv1alpha2.BindingReference{
				Export: &apisv1alpha2.ExportBindingReference{
					Path: core.RootCluster.String(),
					Name: cache.GroupName,
				},
			},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(ctx, cache.GroupName, metav1.GetOptions{})
	}, kcptestinghelpers.Is(conditionsv1alpha1.ReadyCondition), "%s APIBinding in %s should become ready", cache.GroupName, consumerPath)

	binding, err := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(ctx, cache.GroupName, metav1.GetOptions{})
	require.NoError(t, err)
	bound := sets.New[string]()
	for _, r := range binding.Status.BoundResources {
		require.Equal(t, cache.GroupName, r.Group)
		bound.Insert(r.Resource)
	}
	require.True(t, bound.HasAll("clustercachedresources", "clustercachedresourceendpointslices"),
		"expected the cached resource APIs to be bound, got %v", sets.List(bound))

	t.Logf("Root's own %s binding must be ready too", cache.GroupName)
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClusterClient.Cluster(core.RootCluster.Path()).ApisV1alpha2().APIBindings().Get(ctx, cache.GroupName, metav1.GetOptions{})
	}, kcptestinghelpers.Is(conditionsv1alpha1.ReadyCondition), "root's %s APIBinding should be ready", cache.GroupName)

	t.Logf("A workspace other than root must not define an APIResourceSchema in %s", cache.GroupName)
	_, err = kcpClusterClient.Cluster(consumerPath).ApisV1alpha1().APIResourceSchemas().Create(ctx, &apisv1alpha1.APIResourceSchema{
		ObjectMeta: metav1.ObjectMeta{Name: "today.fakes." + cache.GroupName},
		Spec: apisv1alpha1.APIResourceSchemaSpec{
			Group: cache.GroupName,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural:   "fakes",
				Singular: "fake",
				Kind:     "Fake",
				ListKind: "FakeList",
			},
			Scope: apiextensionsv1.ClusterScoped,
			Versions: []apisv1alpha1.APIResourceVersion{{
				Name:    "v1alpha1",
				Served:  true,
				Storage: true,
				Schema:  runtime.RawExtension{Raw: []byte(`{"type":"object","x-kubernetes-preserve-unknown-fields":true}`)},
			}},
		},
	}, metav1.CreateOptions{})
	require.True(t, apierrors.IsForbidden(err), "expected forbidden, got: %v", err)
	require.ErrorContains(t, err, cache.GroupName+" is a reserved group")

	t.Logf("A workspace other than root must not export resources in %s", cache.GroupName)
	_, err = kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIExports().Create(ctx, &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "fake-cache"},
		Spec: apisv1alpha2.APIExportSpec{
			Resources: []apisv1alpha2.ResourceSchema{{
				Name:    "fakes",
				Group:   cache.GroupName,
				Schema:  "today.fakes." + cache.GroupName,
				Storage: apisv1alpha2.ResourceSchemaStorage{CRD: &apisv1alpha2.ResourceSchemaStorageCRD{}},
			}},
		},
	}, metav1.CreateOptions{})
	require.True(t, apierrors.IsForbidden(err), "expected forbidden, got: %v", err)
	require.ErrorContains(t, err, cache.GroupName+" is a reserved group")
}
