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

package crdcleanup

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	kcpcache "github.com/kcp-dev/apimachinery/v2/pkg/cache"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"

	"github.com/kcp-dev/kcp/pkg/indexers"
)

// TestAPIBindingsClaimingCRD covers the lookup used with the
// IdentityAgnosticPermissionClaims feature gate.
func TestAPIBindingsClaimingCRD(t *testing.T) {
	t.Parallel()

	const (
		producerCluster = "producer"
		schemaName      = "v1.cowboys.wildwest.dev"
		identity        = "cowboy-identity"
	)

	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name: "schema-uid",
			Annotations: map[string]string{
				logicalcluster.AnnotationKey:            "system:bound-crds",
				apisv1alpha1.AnnotationSchemaClusterKey: producerCluster,
				apisv1alpha1.AnnotationSchemaNameKey:    schemaName,
			},
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "wildwest.dev",
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "cowboys"},
		},
	}

	export := func(identityHash string) *apisv1alpha2.APIExport {
		return &apisv1alpha2.APIExport{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "wildwest",
				Annotations: map[string]string{logicalcluster.AnnotationKey: producerCluster},
			},
			Spec: apisv1alpha2.APIExportSpec{
				Resources: []apisv1alpha2.ResourceSchema{{Name: "cowboys", Group: "wildwest.dev", Schema: schemaName}},
			},
			Status: apisv1alpha2.APIExportStatus{IdentityHash: identityHash},
		}
	}
	claimer := func(cluster, name string, state apisv1alpha2.AcceptablePermissionClaimState) *apisv1alpha2.APIBinding {
		return &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Annotations: map[string]string{logicalcluster.AnnotationKey: cluster},
			},
			Spec: apisv1alpha2.APIBindingSpec{
				PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{{
					ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
						PermissionClaim: apisv1alpha2.PermissionClaim{
							GroupResource: apisv1alpha2.GroupResource{Group: "wildwest.dev", Resource: "cowboys"},
							Verbs:         []string{"*"},
						},
						Selector: apisv1alpha2.PermissionClaimSelector{MatchAll: true},
					},
					State: state,
				}},
			},
		}
	}
	server := func(cluster, name, identityHash string) *apisv1alpha2.APIBinding {
		return &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Annotations: map[string]string{logicalcluster.AnnotationKey: cluster},
			},
			Status: apisv1alpha2.APIBindingStatus{
				BoundResources: []apisv1alpha2.BoundAPIResource{{
					Group:    "wildwest.dev",
					Resource: "cowboys",
					Schema:   apisv1alpha2.BoundAPIResourceSchema{Name: schemaName, UID: "schema-uid", IdentityHash: identityHash},
				}},
			},
		}
	}

	tests := map[string]struct {
		exports  []*apisv1alpha2.APIExport
		bindings []*apisv1alpha2.APIBinding
		want     []string
	}{
		"no claimers": {
			exports:  []*apisv1alpha2.APIExport{export(identity)},
			bindings: []*apisv1alpha2.APIBinding{server("ws1", "wildwest", identity)},
		},
		"claimer in a workspace serving the export's identity": {
			exports: []*apisv1alpha2.APIExport{export(identity)},
			bindings: []*apisv1alpha2.APIBinding{
				server("ws1", "wildwest", identity),
				claimer("ws1", "claimer", apisv1alpha2.ClaimAccepted),
			},
			want: []string{"ws1|claimer"},
		},
		"claim not accepted": {
			exports: []*apisv1alpha2.APIExport{export(identity)},
			bindings: []*apisv1alpha2.APIBinding{
				server("ws1", "wildwest", identity),
				claimer("ws1", "claimer", apisv1alpha2.ClaimRejected),
			},
		},
		"claimer in a workspace not serving the resource": {
			exports: []*apisv1alpha2.APIExport{export(identity)},
			bindings: []*apisv1alpha2.APIBinding{
				server("ws1", "wildwest", identity),
				claimer("ws2", "claimer", apisv1alpha2.ClaimAccepted),
			},
		},
		"claimer in a workspace serving another identity": {
			exports: []*apisv1alpha2.APIExport{export(identity)},
			bindings: []*apisv1alpha2.APIBinding{
				server("ws1", "other", "other-identity"),
				claimer("ws1", "claimer", apisv1alpha2.ClaimAccepted),
			},
		},
		"owning export has no identity yet": {
			exports: []*apisv1alpha2.APIExport{export("")},
			bindings: []*apisv1alpha2.APIBinding{
				server("ws1", "wildwest", identity),
				claimer("ws1", "claimer", apisv1alpha2.ClaimAccepted),
			},
		},
		"only the claimers in serving workspaces": {
			exports: []*apisv1alpha2.APIExport{export(identity)},
			bindings: []*apisv1alpha2.APIBinding{
				server("ws1", "wildwest", identity),
				server("ws3", "wildwest", identity),
				claimer("ws1", "claimer", apisv1alpha2.ClaimAccepted),
				claimer("ws2", "claimer", apisv1alpha2.ClaimAccepted),
				claimer("ws3", "claimer", apisv1alpha2.ClaimAccepted),
			},
			want: []string{"ws1|claimer", "ws3|claimer"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			bindingIndexer := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{
				indexers.APIBindingByAcceptedClaimedGroupResource: indexers.IndexAPIBindingByAcceptedClaimedGroupResource,
				indexers.APIBindingByIdentityAndGroupResource:     indexers.IndexAPIBindingByIdentityGroupResource,
			})
			for _, b := range tc.bindings {
				require.NoError(t, bindingIndexer.Add(b))
			}
			exportIndexer := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{
				indexers.APIExportByAPIResourceSchema: indexers.IndexAPIExportByAPIResourceSchema,
			})
			for _, e := range tc.exports {
				require.NoError(t, exportIndexer.Add(e))
			}
			globalExportIndexer := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{
				indexers.APIExportByAPIResourceSchema: indexers.IndexAPIExportByAPIResourceSchema,
			})

			refs, err := apiBindingsClaimingCRD(crd, bindingIndexer, exportIndexer, globalExportIndexer)
			require.NoError(t, err)

			got := make([]string, 0, len(refs))
			for _, b := range refs {
				got = append(got, logicalcluster.From(b).String()+"|"+b.Name)
			}
			sort.Strings(got)
			if tc.want == nil {
				tc.want = []string{}
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestAPIBindingsClaimingCRDByIdentity(t *testing.T) {
	t.Parallel()

	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name: "schema-uid",
			Annotations: map[string]string{
				logicalcluster.AnnotationKey:            "system:bound-crds",
				apisv1alpha1.AnnotationSchemaClusterKey: "producer",
				apisv1alpha1.AnnotationSchemaNameKey:    "v1.cowboys.wildwest.dev",
			},
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "wildwest.dev",
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "cowboys"},
		},
	}
	export := &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "wildwest",
			Annotations: map[string]string{logicalcluster.AnnotationKey: "producer"},
		},
		Spec: apisv1alpha2.APIExportSpec{
			Resources: []apisv1alpha2.ResourceSchema{{Name: "cowboys", Group: "wildwest.dev", Schema: "v1.cowboys.wildwest.dev"}},
		},
		Status: apisv1alpha2.APIExportStatus{IdentityHash: "cowboy-identity"},
	}
	claimer := func(cluster, identityHash string) *apisv1alpha2.APIBinding {
		return &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "claimer",
				Annotations: map[string]string{logicalcluster.AnnotationKey: cluster},
			},
			Spec: apisv1alpha2.APIBindingSpec{
				PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{{
					ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
						PermissionClaim: apisv1alpha2.PermissionClaim{
							GroupResource: apisv1alpha2.GroupResource{Group: "wildwest.dev", Resource: "cowboys"},
							IdentityHash:  identityHash,
						},
					},
					State: apisv1alpha2.ClaimAccepted,
				}},
			},
		}
	}

	bindingIndexer := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{
		indexers.APIBindingByAcceptedClaimIdentityAndGR: indexers.IndexAPIBindingByAcceptedClaimIdentityAndGR,
	})
	// The claim with the export's identity references the CRD even though
	// nothing in ws1 binds the export; the others do not.
	require.NoError(t, bindingIndexer.Add(claimer("ws1", "cowboy-identity")))
	require.NoError(t, bindingIndexer.Add(claimer("ws2", "other-identity")))
	require.NoError(t, bindingIndexer.Add(claimer("ws3", "")))
	exportIndexer := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{
		indexers.APIExportByAPIResourceSchema: indexers.IndexAPIExportByAPIResourceSchema,
	})
	require.NoError(t, exportIndexer.Add(export))
	globalExportIndexer := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{
		indexers.APIExportByAPIResourceSchema: indexers.IndexAPIExportByAPIResourceSchema,
	})

	refs, err := apiBindingsClaimingCRDByIdentity(crd, bindingIndexer, exportIndexer, globalExportIndexer)
	require.NoError(t, err)
	require.Len(t, refs, 1)
	require.Equal(t, logicalcluster.Name("ws1"), logicalcluster.From(refs[0]))
}
