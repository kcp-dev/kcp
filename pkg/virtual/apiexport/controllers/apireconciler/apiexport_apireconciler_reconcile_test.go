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

package apireconciler

import (
	"cmp"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	kcpcache "github.com/kcp-dev/apimachinery/v2/pkg/cache"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	apisv1alpha1listers "github.com/kcp-dev/sdk/client/listers/apis/v1alpha1"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/apidefinition"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"

	rootphase0 "github.com/kcp-dev/kcp/config/root-phase0"
	"github.com/kcp-dev/kcp/pkg/indexers"
	"github.com/kcp-dev/kcp/pkg/reservedapis"
)

// tornDownDefinition records whether it was torn down.
type tornDownDefinition struct {
	apidefinition.APIDefinition
	tornDown *bool
}

func (d tornDownDefinition) TearDown() {
	*d.tornDown = true
}

func TestAPIReconciler_reconcile(t *testing.T) {
	t.Parallel()

	newSchema := func(cluster logicalcluster.Name, group, plural string) *apisv1alpha1.APIResourceSchema {
		name := "v1." + plural + "." + group
		if group == "" {
			name = "v1." + plural + ".core"
		}
		return &apisv1alpha1.APIResourceSchema{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				UID:         types.UID(name),
				Annotations: map[string]string{logicalcluster.AnnotationKey: cluster.String()},
			},
			Spec: apisv1alpha1.APIResourceSchemaSpec{
				Group: group,
				Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: plural},
				Versions: []apisv1alpha1.APIResourceVersion{
					{
						Name:    "v1",
						Served:  true,
						Storage: true,
					},
				},
			},
		}
	}

	secrets := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	crds := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	apiExports := schema.GroupVersionResource{Group: "apis.kcp.io", Version: "v1", Resource: "apiexports"}
	widgets := schema.GroupVersionResource{Group: "acme.io", Version: "v1", Resource: "widgets"}
	cached := schema.GroupVersionResource{Group: "cache.kcp.io", Version: "v1", Resource: "clustercachedresources"}

	exports, err := rootphase0.APIExports()
	require.NoError(t, err)
	var cacheExport, cacheSchema string
	for _, export := range exports {
		for _, resource := range export.Spec.Resources {
			if resource.Group == cached.Group && resource.Name == cached.Resource {
				cacheExport, cacheSchema = export.Name, resource.Schema
			}
		}
	}
	require.NotEmpty(t, cacheExport, "no bootstrap APIExport publishes %s", cached.GroupResource())

	cases := map[string]struct {
		cluster logicalcluster.Name
		// export defaults to "export".
		export   string
		exported []schema.GroupVersionResource
		// expected maps the served GVRs to the identity they are forwarded with.
		expected map[schema.GroupVersionResource]string
	}{
		"custom resource is served with the export identity": {
			cluster:  "tenant",
			exported: []schema.GroupVersionResource{widgets},
			expected: map[schema.GroupVersionResource]string{widgets: "hash"},
		},
		"persisted reserved APIs are not served": {
			cluster:  "tenant",
			exported: []schema.GroupVersionResource{secrets, crds, apiExports, cached, widgets},
			expected: map[schema.GroupVersionResource]string{widgets: "hash"},
		},
		"bootstrap export serves its system CRD without identity": {
			cluster:  "root",
			export:   cacheExport,
			exported: []schema.GroupVersionResource{cached, secrets},
			expected: map[schema.GroupVersionResource]string{cached: ""},
		},
		"bootstrap schema in another root export is not served": {
			cluster:  "root",
			export:   "review-owned-cache",
			exported: []schema.GroupVersionResource{cached, widgets},
			expected: map[schema.GroupVersionResource]string{widgets: "hash"},
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			apiExport := &apisv1alpha2.APIExport{
				ObjectMeta: metav1.ObjectMeta{
					Name:        cmp.Or(cas.export, "export"),
					Annotations: map[string]string{logicalcluster.AnnotationKey: cas.cluster.String()},
				},
				Status: apisv1alpha2.APIExportStatus{IdentityHash: "hash"},
			}
			schemas := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{kcpcache.ClusterIndexName: kcpcache.ClusterIndexFunc})
			for _, gvr := range cas.exported {
				sch := newSchema(cas.cluster, gvr.Group, gvr.Resource)
				if gvr == cached {
					sch.Name = cacheSchema
					sch.UID = types.UID(cacheSchema)
				}
				require.NoError(t, schemas.Add(sch))
				apiExport.Spec.Resources = append(apiExport.Spec.Resources, apisv1alpha2.ResourceSchema{
					Group:  gvr.Group,
					Name:   gvr.Resource,
					Schema: sch.Name,
				})
			}

			reservedAPIs, err := reservedapis.New()
			require.NoError(t, err)

			identities := map[schema.GroupVersionResource]string{}
			staleTornDown := false
			key := dynamiccontext.APIDomainKey(cas.cluster.String() + "/export")
			c := &APIReconciler{
				apiResourceSchemaLister: apisv1alpha1listers.NewAPIResourceSchemaClusterLister(schemas),
				reservedAPIs:            reservedAPIs,
				createAPIDefinition: func(sch *apisv1alpha1.APIResourceSchema, version string, identityHash string, _ labels.Requirements) (apidefinition.APIDefinition, error) {
					identities[schema.GroupVersionResource{Group: sch.Spec.Group, Version: version, Resource: sch.Spec.Names.Plural}] = identityHash
					return tornDownDefinition{tornDown: new(bool)}, nil
				},
				createAPIBindingAPIDefinition: func(context.Context, string, logicalcluster.Name, string) (apidefinition.APIDefinition, error) {
					return tornDownDefinition{tornDown: new(bool)}, nil
				},
				apiSets: map[dynamiccontext.APIDomainKey]apidefinition.APIDefinitionSet{
					key: {
						secrets: apiResourceSchemaApiDefinition{
							APIDefinition: tornDownDefinition{tornDown: &staleTornDown},
							UID:           "v1.secrets.core",
							IdentityHash:  "hash",
						},
					},
				},
			}

			conditions.MarkTrue(apiExport, apisv1alpha2.APIExportIdentityValid)
			require.NoError(t, c.reconcile(t.Context(), apiExport, key))

			for _, gvr := range cas.exported {
				_, expected := cas.expected[gvr]
				_, served := c.apiSets[key][gvr]
				assert.Equal(t, expected, served, "serving %s", gvr)
			}
			assert.Equal(t, cas.expected, identities, "identities the served resources are forwarded with")
			assert.True(t, staleTornDown, "the definition of a reserved API served before must be torn down")
		})
	}
}

// A claimed API comes from another APIExport, found by its identity.
// A reserved one is forwarded without identity and still carries the claim selector.
func TestAPIReconciler_reconcileClaimed(t *testing.T) {
	t.Parallel()

	cached := schema.GroupVersionResource{Group: "cache.kcp.io", Version: "v1", Resource: "clustercachedresources"}
	widgets := schema.GroupVersionResource{Group: "acme.io", Version: "v1", Resource: "widgets"}

	bootstrapExports, err := rootphase0.APIExports()
	require.NoError(t, err)
	var cacheExport, cacheSchema string
	for _, export := range bootstrapExports {
		for _, resource := range export.Spec.Resources {
			if resource.Group == cached.Group && resource.Name == cached.Resource {
				cacheExport, cacheSchema = export.Name, resource.Schema
			}
		}
	}
	require.NotEmpty(t, cacheExport, "no bootstrap APIExport publishes %s", cached.GroupResource())

	// claimed is the APIExport the claim's identity points at, with its APIResourceSchema.
	type claimed struct {
		cluster logicalcluster.Name
		export  string
		schema  string
		gvr     schema.GroupVersionResource
	}
	served := func(identity string) *string { return &identity }

	cases := map[string]struct {
		claimed claimed
		// expected is the identity the claimed API is forwarded with, nil when it is not served.
		expected *string
	}{
		"ordinary API keeps the identity of its export": {
			claimed: claimed{
				cluster: "provider",
				export:  "widgets",
				schema:  "v1.widgets.acme.io",
				gvr:     widgets,
			},
			expected: served("claimed-hash"),
		},
		"reserved API of the bootstrap export is forwarded without identity": {
			claimed: claimed{
				cluster: "root",
				export:  cacheExport,
				schema:  cacheSchema,
				gvr:     cached,
			},
			expected: served(""),
		},
		"reserved API of a tenant export is not served": {
			claimed: claimed{
				cluster: "tenant",
				export:  cacheExport,
				schema:  cacheSchema,
				gvr:     cached,
			},
		},
		"reserved API of another root export is not served": {
			claimed: claimed{
				cluster: "root",
				export:  "review-owned-cache",
				schema:  cacheSchema,
				gvr:     cached,
			},
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			schemas := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{kcpcache.ClusterIndexName: kcpcache.ClusterIndexFunc})
			require.NoError(t, schemas.Add(&apisv1alpha1.APIResourceSchema{
				ObjectMeta: metav1.ObjectMeta{
					Name:        cas.claimed.schema,
					UID:         types.UID(cas.claimed.schema),
					Annotations: map[string]string{logicalcluster.AnnotationKey: cas.claimed.cluster.String()},
				},
				Spec: apisv1alpha1.APIResourceSchemaSpec{
					Group: cas.claimed.gvr.Group,
					Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: cas.claimed.gvr.Resource},
					Versions: []apisv1alpha1.APIResourceVersion{
						{
							Name:    cas.claimed.gvr.Version,
							Served:  true,
							Storage: true,
						},
					},
				},
			}))
			exports := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{
				kcpcache.ClusterIndexName:    kcpcache.ClusterIndexFunc,
				indexers.APIExportByIdentity: indexers.IndexAPIExportByIdentity,
			})
			require.NoError(t, exports.Add(&apisv1alpha2.APIExport{
				ObjectMeta: metav1.ObjectMeta{
					Name:        cas.claimed.export,
					Annotations: map[string]string{logicalcluster.AnnotationKey: cas.claimed.cluster.String()},
				},
				Spec: apisv1alpha2.APIExportSpec{
					Resources: []apisv1alpha2.ResourceSchema{
						{
							Group:  cas.claimed.gvr.Group,
							Name:   cas.claimed.gvr.Resource,
							Schema: cas.claimed.schema,
						},
					},
				},
				Status: apisv1alpha2.APIExportStatus{IdentityHash: "claimed-hash"},
			}))

			claimer := &apisv1alpha2.APIExport{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "claimer",
					Annotations: map[string]string{logicalcluster.AnnotationKey: "claimer"},
				},
				Spec: apisv1alpha2.APIExportSpec{
					PermissionClaims: []apisv1alpha2.PermissionClaim{
						{
							GroupResource: apisv1alpha2.GroupResource{Group: cas.claimed.gvr.Group, Resource: cas.claimed.gvr.Resource},
							IdentityHash:  "claimed-hash",
							Verbs:         []string{"get", "list", "watch"},
						},
					},
				},
				Status: apisv1alpha2.APIExportStatus{IdentityHash: "claimer-hash"},
			}

			reservedAPIs, err := reservedapis.New()
			require.NoError(t, err)

			type definition struct {
				identity string
				selector labels.Requirements
			}
			definitions := map[schema.GroupVersionResource]definition{}
			key := dynamiccontext.APIDomainKey("claimer/claimer")
			c := &APIReconciler{
				apiResourceSchemaLister: apisv1alpha1listers.NewAPIResourceSchemaClusterLister(schemas),
				apiExportIndexer:        exports,
				reservedAPIs:            reservedAPIs,
				createAPIDefinition: func(sch *apisv1alpha1.APIResourceSchema, version string, identityHash string, selector labels.Requirements) (apidefinition.APIDefinition, error) {
					definitions[schema.GroupVersionResource{Group: sch.Spec.Group, Version: version, Resource: sch.Spec.Names.Plural}] = definition{
						identity: identityHash,
						selector: selector,
					}
					return tornDownDefinition{tornDown: new(bool)}, nil
				},
				createAPIBindingAPIDefinition: func(context.Context, string, logicalcluster.Name, string) (apidefinition.APIDefinition, error) {
					return tornDownDefinition{tornDown: new(bool)}, nil
				},
				apiSets: map[dynamiccontext.APIDomainKey]apidefinition.APIDefinitionSet{},
			}

			conditions.MarkTrue(claimer, apisv1alpha2.APIExportIdentityValid)
			require.NoError(t, c.reconcile(t.Context(), claimer, key))

			if cas.expected == nil {
				assert.NotContains(t, c.apiSets[key], cas.claimed.gvr)
				assert.Empty(t, definitions)
				return
			}
			require.Contains(t, c.apiSets[key], cas.claimed.gvr)
			assert.Equal(t, *cas.expected, definitions[cas.claimed.gvr].identity)
			assert.NotEmpty(t, definitions[cas.claimed.gvr].selector, "a claimed API must only serve the objects labelled for the claim")
		})
	}
}

// TestAPIReconciler_reconcileChangedClaim validates that a definition is only reused
// while it forwards to the identity and selects the objects of the current claim.
func TestAPIReconciler_reconcileChangedClaim(t *testing.T) {
	t.Parallel()

	widgets := schema.GroupVersionResource{Group: "acme.io", Version: "v1", Resource: "widgets"}
	schemas := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{kcpcache.ClusterIndexName: kcpcache.ClusterIndexFunc})
	require.NoError(t, schemas.Add(&apisv1alpha1.APIResourceSchema{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "v1.widgets.acme.io",
			UID:         "widgets",
			Annotations: map[string]string{logicalcluster.AnnotationKey: "provider"},
		},
		Spec: apisv1alpha1.APIResourceSchemaSpec{
			Group: widgets.Group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: widgets.Resource},
			Versions: []apisv1alpha1.APIResourceVersion{
				{
					Name:    widgets.Version,
					Served:  true,
					Storage: true,
				},
			},
		},
	}))
	exports := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{
		kcpcache.ClusterIndexName:    kcpcache.ClusterIndexFunc,
		indexers.APIExportByIdentity: indexers.IndexAPIExportByIdentity,
	})
	// both share the APIResourceSchema
	for _, identity := range []string{"a", "b"} {
		require.NoError(t, exports.Add(&apisv1alpha2.APIExport{
			ObjectMeta: metav1.ObjectMeta{
				Name:        identity,
				Annotations: map[string]string{logicalcluster.AnnotationKey: "provider"},
			},
			Spec: apisv1alpha2.APIExportSpec{
				Resources: []apisv1alpha2.ResourceSchema{
					{
						Group:  widgets.Group,
						Name:   widgets.Resource,
						Schema: "v1.widgets.acme.io",
					},
				},
			},
			Status: apisv1alpha2.APIExportStatus{IdentityHash: identity},
		}))
	}

	reservedAPIs, err := reservedapis.New()
	require.NoError(t, err)

	type created struct {
		identity string
		selector string
		tornDown *bool
	}
	var definitions []created
	key := dynamiccontext.APIDomainKey("claimer/claimer")
	c := &APIReconciler{
		apiResourceSchemaLister: apisv1alpha1listers.NewAPIResourceSchemaClusterLister(schemas),
		apiExportIndexer:        exports,
		reservedAPIs:            reservedAPIs,
		createAPIDefinition: func(_ *apisv1alpha1.APIResourceSchema, _ string, identityHash string, selector labels.Requirements) (apidefinition.APIDefinition, error) {
			definition := created{
				identity: identityHash,
				selector: labels.NewSelector().Add(selector...).String(),
				tornDown: new(bool),
			}
			definitions = append(definitions, definition)
			return tornDownDefinition{tornDown: definition.tornDown}, nil
		},
		createAPIBindingAPIDefinition: func(context.Context, string, logicalcluster.Name, string) (apidefinition.APIDefinition, error) {
			return tornDownDefinition{tornDown: new(bool)}, nil
		},
		apiSets: map[dynamiccontext.APIDomainKey]apidefinition.APIDefinitionSet{},
	}
	reconcile := func(identity string, verbs ...string) {
		t.Helper()
		claimer := &apisv1alpha2.APIExport{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "claimer",
				Annotations: map[string]string{logicalcluster.AnnotationKey: "claimer"},
			},
			Spec: apisv1alpha2.APIExportSpec{
				PermissionClaims: []apisv1alpha2.PermissionClaim{
					{
						GroupResource: apisv1alpha2.GroupResource{Group: widgets.Group, Resource: widgets.Resource},
						IdentityHash:  identity,
						Verbs:         verbs,
					},
				},
			},
			Status: apisv1alpha2.APIExportStatus{IdentityHash: "claimer-hash"},
		}
		conditions.MarkTrue(claimer, apisv1alpha2.APIExportIdentityValid)
		require.NoError(t, c.reconcile(t.Context(), claimer, key))
	}

	reconcile("a", "get")
	reconcile("a", "get", "create")
	require.Len(t, definitions, 1, "definition must be reused while identity and selector stay the same")
	require.Equal(t, "a", definitions[0].identity)

	reconcile("b", "create")
	require.Len(t, definitions, 2, "definition must be replaced when the claim changes its identity")
	require.Equal(t, "b", definitions[1].identity)
	require.NotEqual(t, definitions[0].selector, definitions[1].selector)
	require.True(t, *definitions[0].tornDown, "watches of the former identity must end")
	require.False(t, *definitions[1].tornDown)
}
