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

package apiexport

import (
	"cmp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/sdk/apis/apis"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	apisv1alpha1listers "github.com/kcp-dev/sdk/client/listers/apis/v1alpha1"

	rootphase0 "github.com/kcp-dev/kcp/config/root-phase0"
	"github.com/kcp-dev/kcp/pkg/admission/helpers"
	"github.com/kcp-dev/kcp/pkg/reservedapis"
)

// newTestReservedAPIs returns the classifier the plugin is registered with.
func newTestReservedAPIs(t *testing.T) *reservedapis.Classifier {
	t.Helper()

	classifier, err := reservedapis.New()
	require.NoError(t, err)
	return classifier
}

func TestAPIExportAdmission_validateNotReserved(t *testing.T) {
	t.Parallel()

	newSchema := func(cluster logicalcluster.Name, name, group, plural string) *apisv1alpha1.APIResourceSchema {
		return &apisv1alpha1.APIResourceSchema{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Annotations: map[string]string{logicalcluster.AnnotationKey: cluster.String()},
			},
			Spec: apisv1alpha1.APIResourceSchemaSpec{
				Group: group,
				Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: plural},
			},
		}
	}

	exports, err := rootphase0.APIExports()
	require.NoError(t, err)
	var cacheExport string
	var cacheResource apisv1alpha2.ResourceSchema
	for _, export := range exports {
		for _, resource := range export.Spec.Resources {
			if resource.Group == "cache.kcp.io" && resource.Name == "clustercachedresources" {
				cacheExport, cacheResource = export.Name, resource
			}
		}
	}
	require.NotEmpty(t, cacheExport, "no bootstrap APIExport publishes clustercachedresources.cache.kcp.io")

	cases := map[string]struct {
		cluster logicalcluster.Name
		// export defaults to "export".
		export string
		// privileged makes the writer a member of system:masters.
		privileged bool
		resource   apisv1alpha2.ResourceSchema
		schema     *apisv1alpha1.APIResourceSchema
		wantErr    bool
	}{
		"custom resource": {
			cluster:  "tenant",
			resource: apisv1alpha2.ResourceSchema{Group: "acme.io", Name: "widgets", Schema: "v1.widgets.acme.io"},
			schema:   newSchema("tenant", "v1.widgets.acme.io", "acme.io", "widgets"),
		},
		"custom resource without a known schema": {
			cluster:  "tenant",
			resource: apisv1alpha2.ResourceSchema{Group: "acme.io", Name: "widgets", Schema: "v1.widgets.acme.io"},
		},
		"declared built-in": {
			cluster:  "tenant",
			resource: apisv1alpha2.ResourceSchema{Name: "secrets", Schema: "v1.secrets.core"},
			wantErr:  true,
		},
		"declared CRD management API": {
			cluster:  "tenant",
			resource: apisv1alpha2.ResourceSchema{Group: "apiextensions.k8s.io", Name: "customresourcedefinitions", Schema: "v1.customresourcedefinitions.apiextensions.k8s.io"},
			wantErr:  true,
		},
		"declared system CRD": {
			cluster:  "tenant",
			resource: apisv1alpha2.ResourceSchema{Group: "apis.kcp.io", Name: "apiexports", Schema: "v1.apiexports.apis.kcp.io"},
			wantErr:  true,
		},
		"built-in with virtual storage": {
			cluster: "tenant",
			resource: apisv1alpha2.ResourceSchema{
				Name:   "secrets",
				Schema: "v1.secrets.core",
				Storage: apisv1alpha2.ResourceSchemaStorage{
					Virtual: &apisv1alpha2.ResourceSchemaStorageVirtual{},
				},
			},
			wantErr: true,
		},
		"schema resolves to a built-in": {
			cluster:  "tenant",
			resource: apisv1alpha2.ResourceSchema{Group: "acme.io", Name: "widgets", Schema: "v1.widgets.acme.io"},
			schema:   newSchema("tenant", "v1.widgets.acme.io", "", "secrets"),
			wantErr:  true,
		},
		"schema of another cluster is not resolved": {
			cluster:  "tenant",
			resource: apisv1alpha2.ResourceSchema{Group: "acme.io", Name: "widgets", Schema: "v1.widgets.acme.io"},
			schema:   newSchema("other", "v1.widgets.acme.io", "", "secrets"),
		},
		"bootstrap export written by kcp": {
			cluster:    "root",
			export:     cacheExport,
			privileged: true,
			resource:   cacheResource,
			schema:     newSchema("root", cacheResource.Schema, "cache.kcp.io", "clustercachedresources"),
		},
		"bootstrap schema in another root export": {
			cluster:    "root",
			export:     "review-owned-cache",
			privileged: true,
			resource:   cacheResource,
			schema:     newSchema("root", cacheResource.Schema, "cache.kcp.io", "clustercachedresources"),
			wantErr:    true,
		},
		"bootstrap export written by a root publisher": {
			cluster:  "root",
			export:   cacheExport,
			resource: cacheResource,
			schema:   newSchema("root", cacheResource.Schema, "cache.kcp.io", "clustercachedresources"),
			wantErr:  true,
		},
		"bootstrap export names in a tenant": {
			cluster:    "tenant",
			export:     cacheExport,
			privileged: true,
			resource:   cacheResource,
			wantErr:    true,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			var schemas []interface{}
			if cas.schema != nil {
				schemas = append(schemas, cas.schema)
			}
			e := NewAPIExportAdmission(func(apis.GroupResource) bool { return false })
			e.apiResourceSchemaLister = apisv1alpha1listers.NewAPIResourceSchemaClusterLister(newTestIndexer(t, schemas...))

			e.reservedAPIs = newTestReservedAPIs(t)

			writer := &user.DefaultInfo{}
			if cas.privileged {
				writer.Groups = []string{user.SystemPrivilegedGroup}
			}
			export := cmp.Or(cas.export, "export")
			attr := admission.NewAttributesRecord(nil, nil, apisv1alpha2.Kind("APIExport").WithVersion("v1alpha2"), "", export,
				apisv1alpha2.Resource("apiexports").WithVersion("v1alpha2"), "", admission.Create, &metav1.CreateOptions{}, false, writer)

			err := e.validateNotReserved(attr, cas.cluster, export, cas.resource, field.NewPath("spec", "resources").Index(0))
			if cas.wantErr {
				assert.NotNil(t, err, "a reserved API must not be publishable")
				return
			}
			assert.Nil(t, err)
		})
	}
}

// A reserved APIExport persisted by a version that accepted it rejected every
// update. It could not lose a finalizer or a permission claim label, so it could
// neither be deleted nor have a claim on it revoked.
func TestValidateReservedUpdate(t *testing.T) {
	t.Parallel()

	newExport := func(labels map[string]string, resources ...apisv1alpha2.ResourceSchema) *apisv1alpha2.APIExport {
		return &apisv1alpha2.APIExport{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "reserved",
				Labels: labels,
			},
			Spec: apisv1alpha2.APIExportSpec{Resources: resources},
		}
	}
	secrets := apisv1alpha2.ResourceSchema{Name: "secrets", Schema: "v1.secrets.core"}
	sheriffs := apisv1alpha2.ResourceSchema{Name: "sheriffs", Schema: "v1.sheriffs.core"}

	cases := map[string]struct {
		old     *apisv1alpha2.APIExport
		obj     *apisv1alpha2.APIExport
		wantErr bool
	}{
		"label removed": {
			old: newExport(map[string]string{"claimed.internal.apis.kcp.io/abc": "def"}, secrets),
			obj: newExport(nil, secrets),
		},
		"custom resource added next to a persisted reserved API": {
			old: newExport(nil, secrets),
			obj: newExport(nil, secrets, sheriffs),
		},
		"reserved API added": {
			old:     newExport(nil, sheriffs),
			obj:     newExport(nil, sheriffs, secrets),
			wantErr: true,
		},
		"persisted reserved API moved to another schema": {
			old:     newExport(nil, secrets),
			obj:     newExport(nil, apisv1alpha2.ResourceSchema{Name: "secrets", Schema: "v2.secrets.core"}),
			wantErr: true,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			e := NewAPIExportAdmission(func(apis.GroupResource) bool { return false })
			e.reservedAPIs = newTestReservedAPIs(t)

			attr := updateAttrWithOld(cas.obj.Name, cas.obj, cas.old, "APIExport", "apiexports")
			err := e.Validate(request.WithCluster(t.Context(), request.Cluster{Name: "tenant"}), attr, nil)
			if cas.wantErr {
				require.Error(t, err)
				require.Contains(t, err.Error(), "is served by kcp itself")
				return
			}
			require.NoError(t, err)
		})
	}
}

// A v1alpha2 APIExport created with the annotation that carries resources for v1alpha1
// passed as having no resources. Updated through v1alpha1, the annotation counted as
// resources the APIExport already had, so a reserved API in it was not checked.
func TestValidateResourceSchemasAnnotation(t *testing.T) {
	t.Parallel()

	forged := `[{"group":"","name":"secrets","schema":"v1.secrets.core","storage":{"crd":{}}}]`
	secrets := apisv1alpha2.ResourceSchema{
		Name:   "secrets",
		Schema: "v1.secrets.core",
		Storage: apisv1alpha2.ResourceSchemaStorage{
			CRD: &apisv1alpha2.ResourceSchemaStorageCRD{},
		},
	}
	virtualSecrets := apisv1alpha2.ResourceSchema{
		Name:   "secrets",
		Schema: "v1.secrets.core",
		Storage: apisv1alpha2.ResourceSchemaStorage{
			Virtual: &apisv1alpha2.ResourceSchemaStorageVirtual{
				Reference: corev1.TypedLocalObjectReference{Kind: "Any", Name: "any"},
			},
		},
	}
	newExport := func(annotation string, labels map[string]string, resources ...apisv1alpha2.ResourceSchema) *apisv1alpha2.APIExport {
		export := &apisv1alpha2.APIExport{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "export",
				Labels: labels,
			},
			Spec: apisv1alpha2.APIExportSpec{Resources: resources},
		}
		if annotation != "" {
			export.Annotations = map[string]string{apisv1alpha2.ResourceSchemasAnnotation: annotation}
		}
		return export
	}
	// asV1alpha1 returns the stored v1alpha2 export as a v1alpha1 client reads it.
	asV1alpha1 := func(stored *apisv1alpha2.APIExport) *apisv1alpha1.APIExport {
		export := &apisv1alpha1.APIExport{}
		require.NoError(t, apisv1alpha2.Convert_v1alpha2_APIExport_To_v1alpha1_APIExport(stored, export, nil))
		return export
	}
	v1alpha1Attr := func(obj, old *apisv1alpha1.APIExport) admission.Attributes {
		return admission.NewAttributesRecord(helpers.ToUnstructuredOrDie(obj), helpers.ToUnstructuredOrDie(old),
			apisv1alpha1.Kind("APIExport").WithVersion("v1alpha1"), "", obj.Name,
			apisv1alpha1.Resource("apiexports").WithVersion("v1alpha1"), "", admission.Update, &metav1.UpdateOptions{}, false, &user.DefaultInfo{})
	}

	forgedStored := newExport(forged, nil)
	withAnnotation := asV1alpha1(forgedStored)
	withAnnotation.Annotations = map[string]string{apisv1alpha2.ResourceSchemasAnnotation: forged}
	relabeled := func(export *apisv1alpha1.APIExport) *apisv1alpha1.APIExport {
		export = export.DeepCopy()
		export.Labels = map[string]string{"k": "v"}
		return export
	}

	cases := map[string]struct {
		attr    admission.Attributes
		wantErr string
	}{
		"v1alpha2 create with the annotation": {
			attr:    createAttr("export", forgedStored, "APIExport", "apiexports"),
			wantErr: apisv1alpha2.ResourceSchemasAnnotation,
		},
		"v1alpha2 update adding the annotation": {
			attr:    updateAttrWithOld("export", forgedStored, newExport("", nil), "APIExport", "apiexports"),
			wantErr: apisv1alpha2.ResourceSchemasAnnotation,
		},
		"v1alpha2 update of an export persisted with the annotation": {
			attr: updateAttrWithOld("export", newExport(forged, map[string]string{"k": "v"}), forgedStored, "APIExport", "apiexports"),
		},
		"v1alpha1 update of an export persisted with the annotation, as read": {
			attr: v1alpha1Attr(relabeled(asV1alpha1(forgedStored)), asV1alpha1(forgedStored)),
		},
		"v1alpha1 update of an export persisted with the annotation, sending the annotation": {
			attr:    v1alpha1Attr(withAnnotation, asV1alpha1(forgedStored)),
			wantErr: "is served by kcp itself",
		},
		"v1alpha1 update of a persisted reserved API": {
			attr: v1alpha1Attr(relabeled(asV1alpha1(newExport("", nil, secrets))), asV1alpha1(newExport("", nil, secrets))),
		},
		"v1alpha1 update of a persisted reserved API with virtual storage": {
			attr: v1alpha1Attr(relabeled(asV1alpha1(newExport("", nil, virtualSecrets))), asV1alpha1(newExport("", nil, virtualSecrets))),
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			e := NewAPIExportAdmission(func(apis.GroupResource) bool { return false })
			e.reservedAPIs = newTestReservedAPIs(t)

			err := e.Validate(request.WithCluster(t.Context(), request.Cluster{Name: "tenant"}), cas.attr, nil)
			if cas.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), cas.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}
