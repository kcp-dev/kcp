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
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	cachev1alpha1 "github.com/kcp-dev/sdk/apis/cache/v1alpha1"
)

func TestResourceSchemaFor(t *testing.T) {
	t.Parallel()

	virtualResource := func(resource, referenceGroup, referenceKind, referenceName string) apisv1alpha2.ResourceSchema {
		return apisv1alpha2.ResourceSchema{
			Group: "group",
			Name:  resource,
			Storage: apisv1alpha2.ResourceSchemaStorage{
				Virtual: &apisv1alpha2.ResourceSchemaStorageVirtual{
					Reference: corev1.TypedLocalObjectReference{
						APIGroup: &referenceGroup,
						Kind:     referenceKind,
						Name:     referenceName,
					},
				},
			},
		}
	}
	cached := virtualResource("cached", "cache.kcp.io", "ClusterCachedResourceEndpointSlice", "slice")
	otherSlice := virtualResource("other-slice", "cache.kcp.io", "ClusterCachedResourceEndpointSlice", "other")
	otherKind := virtualResource("other-kind", "cache.kcp.io", "EndpointHolder", "slice")
	otherGroup := virtualResource("other-group", "example.dev", "ClusterCachedResourceEndpointSlice", "slice")
	crd := apisv1alpha2.ResourceSchema{
		Group: "group",
		Name:  "crd",
		Storage: apisv1alpha2.ResourceSchemaStorage{
			CRD: &apisv1alpha2.ResourceSchemaStorageCRD{},
		},
	}

	cases := map[string]struct {
		resources []apisv1alpha2.ResourceSchema
		// expected is the name of the selected resource, empty if none is.
		expected string
	}{
		"only resource":                     {[]apisv1alpha2.ResourceSchema{cached}, "cached"},
		"same name of another kind first":   {[]apisv1alpha2.ResourceSchema{otherKind, cached}, "cached"},
		"same name of another kind last":    {[]apisv1alpha2.ResourceSchema{cached, otherKind}, "cached"},
		"same name of another group first":  {[]apisv1alpha2.ResourceSchema{otherGroup, cached}, "cached"},
		"among other storages":              {[]apisv1alpha2.ResourceSchema{crd, otherSlice, cached}, "cached"},
		"no resources":                      {nil, ""},
		"no resource in the endpoint slice": {[]apisv1alpha2.ResourceSchema{crd, otherSlice}, ""},
		"only the same name of other kinds": {[]apisv1alpha2.ResourceSchema{otherKind, otherGroup}, ""},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			export := &apisv1alpha2.APIExport{
				Spec: apisv1alpha2.APIExportSpec{Resources: cas.resources},
			}
			slice := &cachev1alpha1.ClusterCachedResourceEndpointSlice{
				ObjectMeta: metav1.ObjectMeta{Name: "slice"},
			}

			res := ResourceSchemaFor(export, slice)
			if cas.expected == "" {
				require.Nil(t, res)
				return
			}
			require.NotNil(t, res)
			require.Equal(t, cas.expected, res.Name)
		})
	}
}
