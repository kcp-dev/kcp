/*
Copyright 2025 The kcp Authors.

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

package v1alpha2

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
)

func TestConvertV1Alpha2APIExports(t *testing.T) {
	t.Parallel()
	testcases := []APIExport{
		{
			Spec: APIExportSpec{},
		},
		{
			Spec: APIExportSpec{
				Resources: []ResourceSchema{{
					Group:  "bar",
					Name:   "foo",
					Schema: "v1.foo.bar",
					Storage: ResourceSchemaStorage{
						CRD: &ResourceSchemaStorageCRD{},
					},
				}},
			},
		},
		{
			Spec: APIExportSpec{
				Resources: []ResourceSchema{{
					Group:  "bar",
					Name:   "foo",
					Schema: "v1.foo.bar",
					Storage: ResourceSchemaStorage{
						CRD: &ResourceSchemaStorageCRD{},
					},
				}, {
					Group:  "bar",
					Name:   "baz",
					Schema: "v1.baz.bar",
					Storage: ResourceSchemaStorage{
						CRD: &ResourceSchemaStorageCRD{},
					},
				}},
			},
		},
		{
			Spec: APIExportSpec{
				Resources: []ResourceSchema{{
					Group:  "bar",
					Name:   "foo",
					Schema: "v1.foo.bar",
					Storage: ResourceSchemaStorage{
						CRD: &ResourceSchemaStorageCRD{},
					},
				}},
			},
		},
		{
			Spec: APIExportSpec{
				Resources: []ResourceSchema{{
					Group:  "bar",
					Name:   "foo",
					Schema: "v1.foo.bar",
					Storage: ResourceSchemaStorage{
						CRD: &ResourceSchemaStorageCRD{},
					},
				}},
				PermissionClaims: []PermissionClaim{{
					GroupResource: GroupResource{
						Resource: "configmaps",
					},
					Verbs: []string{"get"},
				}},
			},
		},
		{
			Spec: APIExportSpec{
				Resources: []ResourceSchema{{
					Group:  "bar",
					Name:   "foo",
					Schema: "v1.foo.bar",
					Storage: ResourceSchemaStorage{
						Virtual: &ResourceSchemaStorageVirtual{
							Reference: corev1.TypedLocalObjectReference{
								APIGroup: ptr.To("example.com"),
								Kind:     "MyEndpointSlice",
								Name:     "my-virtual-resource",
							},
						},
					},
				}},
				PermissionClaims: []PermissionClaim{{
					GroupResource: GroupResource{
						Resource: "configmaps",
					},
					Verbs: []string{"get"},
				}},
			},
		},
		// Test case with DefaultSelector on PermissionClaim
		{
			Spec: APIExportSpec{
				Resources: []ResourceSchema{{
					Group:  "bar",
					Name:   "foo",
					Schema: "v1.foo.bar",
					Storage: ResourceSchemaStorage{
						CRD: &ResourceSchemaStorageCRD{},
					},
				}},
				PermissionClaims: []PermissionClaim{{
					GroupResource: GroupResource{
						Resource: "configmaps",
					},
					Verbs: []string{"get", "list"},
					DefaultSelector: &PermissionClaimSelector{
						LabelSelector: metav1.LabelSelector{
							MatchLabels: map[string]string{
								"platform-mesh.io/enabled": "true",
							},
						},
					},
				}},
			},
		},
	}

	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := apisv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	for _, testcase := range testcases {
		t.Run("", func(t *testing.T) {
			t.Parallel()
			v1, err := scheme.ConvertToVersion(&testcase, apisv1alpha1.SchemeGroupVersion)
			if err != nil {
				t.Fatalf("Failed to convert v1alpha2 to v1alpha1: %v", err)
			}

			v2, err := scheme.ConvertToVersion(v1, SchemeGroupVersion)
			if err != nil {
				t.Fatalf("Failed to convert v1alpha1 back to v1alpha2: %v", err)
			}

			// Drop annotation we know this object will have from v1alpha1 -> v1alpha2 conversion.
			v2.GetObjectKind().SetGroupVersionKind(testcase.GroupVersionKind())
			v2obj := v2.(*APIExport)
			delete(v2obj.Annotations, PermissionClaimsV1Alpha1Annotation)
			if len(v2obj.Annotations) == 0 {
				v2obj.Annotations = nil
			}

			if changes := cmp.Diff(&testcase, v2obj); changes != "" {
				t.Fatalf("unexpected diff:\n%s", changes)
			}
		})
	}
}

func TestConvertV1Alpha1APIExports(t *testing.T) {
	t.Parallel()
	testcases := []apisv1alpha1.APIExport{
		{
			Spec: apisv1alpha1.APIExportSpec{},
		},
		{
			Spec: apisv1alpha1.APIExportSpec{
				LatestResourceSchemas: []string{
					"v1.foo.org",
					"v1.bar.org",
				},
			},
		},
		{
			Spec: apisv1alpha1.APIExportSpec{
				LatestResourceSchemas: []string{
					"v1.foo.org",
					"v1.bar.org",
				},
				PermissionClaims: []apisv1alpha1.PermissionClaim{{
					GroupResource: apisv1alpha1.GroupResource{
						Resource: "configmaps",
					},
					All: true,
				}},
			},
		},
	}

	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := apisv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	for _, testcase := range testcases {
		t.Run("", func(t *testing.T) {
			t.Parallel()
			v2, err := scheme.ConvertToVersion(&testcase, SchemeGroupVersion)
			if err != nil {
				t.Fatalf("Failed to convert v1alpha2 to v1alpha1: %v", err)
			}

			v1, err := scheme.ConvertToVersion(v2, apisv1alpha1.SchemeGroupVersion)
			if err != nil {
				t.Fatalf("Failed to convert v1alpha1 back to v1alpha2: %v", err)
			}

			v1.GetObjectKind().SetGroupVersionKind(testcase.GroupVersionKind())

			if changes := cmp.Diff(&testcase, v1); changes != "" {
				t.Fatalf("unexpected diff:\n%s", changes)
			}
		})
	}
}

// TestConvertV1Alpha2APIExportToValidV1Alpha1PermissionClaims makes sure that an APIExport created as v1alpha2, which
// has no annotation that retains All and ResourceSelector, converts to v1alpha1 claims that satisfy the v1alpha1
// validation rule ("exactly one of all and resourceSelector").
func TestConvertV1Alpha2APIExportToValidV1Alpha1PermissionClaims(t *testing.T) {
	t.Parallel()

	export := &APIExport{
		Spec: APIExportSpec{
			PermissionClaims: []PermissionClaim{
				{GroupResource: GroupResource{Resource: "configmaps"}, Verbs: []string{"get"}},
				{GroupResource: GroupResource{Group: "example.io", Resource: "things"}, IdentityHash: "abc", Verbs: []string{"*"}},
			},
		},
	}

	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := apisv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	converted, err := scheme.ConvertToVersion(export.DeepCopy(), apisv1alpha1.SchemeGroupVersion)
	if err != nil {
		t.Fatalf("Failed to convert v1alpha2 to v1alpha1: %v", err)
	}
	v1, ok := converted.(*apisv1alpha1.APIExport)
	if !ok {
		t.Fatalf("unexpected type %T", converted)
	}
	if len(v1.Spec.PermissionClaims) != 2 {
		t.Fatalf("expected 2 claims, got %d", len(v1.Spec.PermissionClaims))
	}
	for _, pc := range v1.Spec.PermissionClaims {
		if pc.All == (len(pc.ResourceSelector) > 0) {
			t.Errorf("claim on %s must have exactly one of all and resourceSelector: all=%v resourceSelector=%v", pc.Resource, pc.All, pc.ResourceSelector)
		}
	}
}

// A v1alpha2 APIExport written with the annotation that carries resources for v1alpha1
// kept it when read as v1alpha1, and gained its content as resources when written back.
func TestConvertV1Alpha2APIExportDropsStaleResourceSchemasAnnotation(t *testing.T) {
	t.Parallel()

	stale := `[{"group":"","name":"secrets","schema":"v1.secrets.core","storage":{"crd":{}}}]`
	crd := ResourceSchema{
		Group:  "bar",
		Name:   "foo",
		Schema: "v1.foo.bar",
		Storage: ResourceSchemaStorage{
			CRD: &ResourceSchemaStorageCRD{},
		},
	}
	virtual := ResourceSchema{
		Group:  "bar",
		Name:   "virtual",
		Schema: "v1.virtual.bar",
		Storage: ResourceSchemaStorage{
			Virtual: &ResourceSchemaStorageVirtual{},
		},
	}

	cases := map[string][]ResourceSchema{
		"no resources":             nil,
		"CRD resource":             {crd},
		"CRD and virtual resource": {crd, virtual},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, AddToScheme(scheme))
	require.NoError(t, apisv1alpha1.AddToScheme(scheme))

	for title, resources := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			export := &APIExport{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{ResourceSchemasAnnotation: stale},
				},
				Spec: APIExportSpec{Resources: resources},
			}

			v1, err := scheme.ConvertToVersion(export, apisv1alpha1.SchemeGroupVersion)
			require.NoError(t, err)
			v2, err := scheme.ConvertToVersion(v1, SchemeGroupVersion)
			require.NoError(t, err)

			require.Equal(t, resources, v2.(*APIExport).Spec.Resources, "the round trip must not add the resources of a stale annotation")
		})
	}
}
