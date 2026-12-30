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

package clustercachedresource

import (
	"testing"

	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"

	kcpapiextensionsclientset "github.com/kcp-dev/client-go/apiextensions/client"
	cachev1alpha1 "github.com/kcp-dev/sdk/apis/cache/v1alpha1"
	"github.com/kcp-dev/sdk/apis/core"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"

	"github.com/kcp-dev/kcp/test/e2e/fixtures/wildwest"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestClusterCachedResourceGroupVersionResourceIsImmutable verifies that the
// resource a ClusterCachedResource publishes cannot be changed once it exists,
// while the rest of its spec stays editable.
func TestClusterCachedResourceGroupVersionResourceIsImmutable(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	ctx := t.Context()
	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)

	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	kcpApiExtensionClusterClient, err := kcpapiextensionsclientset.NewForConfig(cfg)
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithName("provider"))

	sheriffsGR := metav1.GroupResource{Group: "wildwest.dev", Resource: "sheriffs"}
	wildwest.Create(t, providerPath, kcpApiExtensionClusterClient.ApiextensionsV1().CustomResourceDefinitions(), sheriffsGR)

	client := kcpClusterClient.CacheV1alpha1().ClusterCachedResources().Cluster(providerPath)
	created, err := client.Create(ctx, &cachev1alpha1.ClusterCachedResource{
		ObjectMeta: metav1.ObjectMeta{Name: sheriffsGR.String()},
		Spec: cachev1alpha1.ClusterCachedResourceSpec{
			GroupVersionResource: cachev1alpha1.GroupVersionResource{Group: "wildwest.dev", Version: "v1alpha1", Resource: "sheriffs"},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	// The controller writes to the object as well, so every update retries on conflict.
	update := func(mutate func(spec *cachev1alpha1.ClusterCachedResourceSpec)) error {
		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current, err := client.Get(ctx, created.Name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			mutate(&current.Spec)
			_, err = client.Update(ctx, current, metav1.UpdateOptions{})
			return err
		})
	}

	for name, tc := range map[string]struct {
		mutate  func(spec *cachev1alpha1.ClusterCachedResourceSpec)
		message string
	}{
		"group":           {func(spec *cachev1alpha1.ClusterCachedResourceSpec) { spec.Group = "other.dev" }, "group is immutable"},
		"group removed":   {func(spec *cachev1alpha1.ClusterCachedResourceSpec) { spec.Group = "" }, "group is immutable"},
		"version":         {func(spec *cachev1alpha1.ClusterCachedResourceSpec) { spec.Version = "v1" }, "version is immutable"},
		"version removed": {func(spec *cachev1alpha1.ClusterCachedResourceSpec) { spec.Version = "" }, "version is immutable"},
		"resource":        {func(spec *cachev1alpha1.ClusterCachedResourceSpec) { spec.Resource = "cowboys" }, "resource is immutable"},
	} {
		t.Logf("Changing %s must be refused", name)
		err := update(tc.mutate)
		require.True(t, apierrors.IsInvalid(err), "%s: expected invalid, got: %v", name, err)
		require.ErrorContains(t, err, tc.message, name)
	}

	t.Logf("The rest of the spec stays editable")
	err = update(func(spec *cachev1alpha1.ClusterCachedResourceSpec) {
		spec.LabelSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"publish": "true"}}
		spec.Names = []string{"one"}
	})
	require.NoError(t, err)

	current, err := client.Get(ctx, created.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, created.Spec.GroupVersionResource, current.Spec.GroupVersionResource)
}
