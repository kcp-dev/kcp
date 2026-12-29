/*
Copyright 2022 The kcp Authors.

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

package apiresourceschema

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/admission/helpers"
	"github.com/kcp-dev/kcp/pkg/reservedapis"
)

func createAttr(s *apisv1alpha1.APIResourceSchema) admission.Attributes {
	return admission.NewAttributesRecord(
		helpers.ToUnstructuredOrDie(s),
		nil,
		apisv1alpha1.Kind("APIResourceSchema").WithVersion("v1alpha1"),
		"",
		s.Name,
		apisv1alpha1.Resource("apiresourceschemas").WithVersion("v1alpha1"),
		"",
		admission.Create,
		&metav1.CreateOptions{},
		false,
		&user.DefaultInfo{},
	)
}

// newTestReservedAPIs returns the classifier the plugin is registered with.
func newTestReservedAPIs(t *testing.T) *reservedapis.Classifier {
	t.Helper()

	classifier, err := reservedapis.New()
	require.NoError(t, err)
	return classifier
}

func TestValidate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		attr           admission.Attributes
		cluster        logicalcluster.Name
		expectedErrors []string
	}{
		{
			name: "an APIResourceSchema can pass admission",
			attr: createAttr(unmarshalOrDie(`
apiVersion: apis.kcp.sh/v1alpha1
kind: APIResourceSchema
metadata:
  name: july.cowboys.wild.west
spec:
  group: wild.west
  names:
    plural: cowboys
    singular: cowboy
    kind: Cowboy
    listKind: CowboyList
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    subresources:
      status: {}
    schema:
      type: object
      properties:
        spec:
          type: object
            `)),
		},
		{
			name: "an APIResourceSchema cannot publish a built-in API",
			attr: createAttr(unmarshalOrDie(`
apiVersion: apis.kcp.sh/v1alpha1
kind: APIResourceSchema
metadata:
  name: v1.secrets.core
spec:
  group: ""
  names:
    plural: secrets
    singular: secret
    kind: Secret
    listKind: SecretList
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      type: object
            `)),
			expectedErrors: []string{
				"spec.names.plural: Forbidden: secrets is served by kcp itself and cannot be published by an APIResourceSchema",
			},
		},
		{
			name: "an APIResourceSchema cannot publish the CRD management API",
			attr: createAttr(unmarshalOrDie(`
apiVersion: apis.kcp.sh/v1alpha1
kind: APIResourceSchema
metadata:
  name: v1.customresourcedefinitions.apiextensions.k8s.io
  annotations:
    api-approved.kubernetes.io: unapproved, experimental-only
spec:
  group: "apiextensions.k8s.io"
  names:
    plural: customresourcedefinitions
    singular: customresourcedefinition
    kind: CustomResourceDefinition
    listKind: CustomResourceDefinitionList
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      type: object
            `)),
			expectedErrors: []string{
				"spec.names.plural: Forbidden: customresourcedefinitions.apiextensions.k8s.io is served by kcp itself and cannot be published by an APIResourceSchema",
			},
		},
		{
			name: "an APIResourceSchema cannot publish a system CRD",
			attr: createAttr(unmarshalOrDie(`
apiVersion: apis.kcp.sh/v1alpha1
kind: APIResourceSchema
metadata:
  name: v1.apiexports.apis.kcp.io
spec:
  group: "apis.kcp.io"
  names:
    plural: apiexports
    singular: apiexport
    kind: APIExport
    listKind: APIExportList
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      type: object
            `)),
			expectedErrors: []string{
				"spec.names.plural: Forbidden: apiexports.apis.kcp.io is served by kcp itself and cannot be published by an APIResourceSchema",
			},
		},
		{
			name: "an APIResourceSchema can fail admission",
			attr: createAttr(unmarshalOrDie(`
apiVersion: apis.kcp.sh/v1alpha1
kind: APIResourceSchema
metadata:
  name: may.2022.cowboys.wild.west
spec:
  group: wild.west
  scope: Clustered
  names:
	plural: cowboys
  versions:
  - name: v1-rc17
    served: true
    storage: false
  - name: v2
    served: true
    storage: true
	schema:
	  type: thing
            `)),
			expectedErrors: []string{
				"metadata.name: Invalid value: \"may.2022.cowboys.wild.west\": must match ^[a-z]([-a-z0-9]*[a-z0-9])?$ in front of .cowboys.wild.west",
				"spec.versions[0].schema: Required value",
				"spec.versions[1].schema.openAPIV3Schema.type: Unsupported value: \"thing\": supported values: \"array\", \"boolean\", \"integer\", \"number\", \"object\", \"string\"",
				"spec.versions[1].schema.openAPIV3Schema.type: Invalid value: \"thing\": must be object at the root",
				"spec.names.singular: Required value",
				"spec.names.kind: Required value",
				"spec.names.listKind: Required value",
			},
		},
		{
			name: "an APIResourceSchema can define a core group resource",
			attr: createAttr(unmarshalOrDie(`
apiVersion: apis.kcp.sh/v1alpha1
kind: APIResourceSchema
metadata:
  name: july.pods.core
spec:
  names:
    plural: pods
    singular: pod
    kind: Pod
    listKind: PodList
  scope: Namespaced
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      type: object
            `)),
		},
		{
			name: "core group is rejected, use empty string",
			attr: createAttr(unmarshalOrDie(`
apiVersion: apis.kcp.sh/v1alpha1
kind: APIResourceSchema
metadata:
  name: july.pods.core
spec:
  group: core
  names:
    plural: pods
    singular: pod
    kind: Pod
    listKind: PodList
  scope: Namespaced
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      type: object
            `)),
			expectedErrors: []string{
				"spec.group: Invalid value: \"core\": must be empty string for the core group",
			},
		},
		{
			name: "selectableFields are accepted",
			attr: createAttr(unmarshalOrDie(`
apiVersion: apis.kcp.sh/v1alpha1
kind: APIResourceSchema
metadata:
  name: july.cowboys.wild.west
spec:
  group: wild.west
  names:
    plural: cowboys
    singular: cowboy
    kind: Cowboy
    listKind: CowboyList
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      type: object
      properties:
        spec:
          type: object
          properties:
            color:
              type: string
    selectableFields:
    - jsonPath: .spec.color
            `)),
		},
		{
			name: "too many selectableFields are rejected",
			attr: createAttr(unmarshalOrDie(`
apiVersion: apis.kcp.sh/v1alpha1
kind: APIResourceSchema
metadata:
  name: july.cowboys.wild.west
spec:
  group: wild.west
  names:
    plural: cowboys
    singular: cowboy
    kind: Cowboy
    listKind: CowboyList
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      type: object
      properties:
        spec:
          type: object
          properties:
            c0: {type: string}
            c1: {type: string}
            c2: {type: string}
            c3: {type: string}
            c4: {type: string}
            c5: {type: string}
            c6: {type: string}
            c7: {type: string}
            c8: {type: string}
    selectableFields:
    - jsonPath: .spec.c0
    - jsonPath: .spec.c1
    - jsonPath: .spec.c2
    - jsonPath: .spec.c3
    - jsonPath: .spec.c4
    - jsonPath: .spec.c5
    - jsonPath: .spec.c6
    - jsonPath: .spec.c7
    - jsonPath: .spec.c8
            `)),
			expectedErrors: []string{
				"spec.versions[0].selectableFields: Too many: 9: must have at most 8 items",
			},
		},
		{
			name: "selectableFields without a schema are rejected",
			attr: createAttr(unmarshalOrDie(`
apiVersion: apis.kcp.sh/v1alpha1
kind: APIResourceSchema
metadata:
  name: july.cowboys.wild.west
spec:
  group: wild.west
  names:
    plural: cowboys
    singular: cowboy
    kind: Cowboy
    listKind: CowboyList
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    selectableFields:
    - jsonPath: .spec.color
            `)),
			expectedErrors: []string{
				"spec.versions[0].schema: Required value",
				"spec.versions[0].selectableFields: Invalid value: \"\": may only be set when `version.schema.openAPIV3Schema` is not included",
			},
		},
		{
			name: "cache.kcp.io is rejected outside root",
			attr: createAttr(unmarshalOrDie(`
apiVersion: apis.kcp.sh/v1alpha1
kind: APIResourceSchema
metadata:
  name: july.things.cache.kcp.io
spec:
  group: cache.kcp.io
  names:
    plural: things
    singular: thing
    kind: Thing
    listKind: ThingList
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      type: object
            `)),
			cluster: "root:org",
			expectedErrors: []string{
				"spec.group: Forbidden: cache.kcp.io is a reserved group",
			},
		},
		{
			name: "sub-groups of cache.kcp.io are rejected outside root",
			attr: createAttr(unmarshalOrDie(`
apiVersion: apis.kcp.sh/v1alpha1
kind: APIResourceSchema
metadata:
  name: july.things.my.cache.kcp.io
spec:
  group: my.cache.kcp.io
  names:
    plural: things
    singular: thing
    kind: Thing
    listKind: ThingList
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      type: object
            `)),
			cluster: "root:org",
			expectedErrors: []string{
				"spec.group: Forbidden: my.cache.kcp.io is a reserved group",
			},
		},
		{
			name: "cache.kcp.io is allowed in root",
			attr: createAttr(unmarshalOrDie(`
apiVersion: apis.kcp.sh/v1alpha1
kind: APIResourceSchema
metadata:
  name: july.things.cache.kcp.io
spec:
  group: cache.kcp.io
  names:
    plural: things
    singular: thing
    kind: Thing
    listKind: ThingList
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      type: object
            `)),
			cluster: "root",
		},
		{
			name: "a group merely ending in cache.kcp.io is allowed outside root",
			attr: createAttr(unmarshalOrDie(`
apiVersion: apis.kcp.sh/v1alpha1
kind: APIResourceSchema
metadata:
  name: july.things.mycache.kcp.io
spec:
  group: mycache.kcp.io
  names:
    plural: things
    singular: thing
    kind: Thing
    listKind: ThingList
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      type: object
            `)),
			cluster: "root:org",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o := &apiResourceSchemaValidation{
				Handler:      admission.NewHandler(admission.Create, admission.Update),
				reservedAPIs: newTestReservedAPIs(t),
			}
			cluster := tt.cluster
			if cluster.Empty() {
				cluster = "root:org"
			}
			ctx := request.WithCluster(context.Background(), request.Cluster{Name: cluster})
			err := o.Validate(ctx, tt.attr, nil)
			wantErr := len(tt.expectedErrors) > 0
			if (err != nil) != wantErr {
				t.Fatalf("Validate() error = %v, wantErr %v", err, wantErr)
			}
			if err != nil {
				t.Logf("Got admission errors: %v", err)
				for _, expected := range tt.expectedErrors {
					if !strings.Contains(err.Error(), expected) {
						t.Errorf("expected error %q", expected)
					}
				}
			}
		})
	}
}

// A reserved APIResourceSchema persisted by a version that accepted it rejected every
// update. It could not lose a finalizer or a permission claim label, so it could
// neither be deleted nor have a claim on it revoked.
func TestValidateReservedUpdate(t *testing.T) {
	t.Parallel()

	newSchema := func(plural string, labels map[string]string, finalizers ...string) *apisv1alpha1.APIResourceSchema {
		schema := unmarshalOrDie(`
apiVersion: apis.kcp.io/v1alpha1
kind: APIResourceSchema
metadata:
  name: v1.secrets.core
spec:
  group: ""
  names:
    singular: secret
    kind: Secret
    listKind: SecretList
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      type: object
`)
		schema.Spec.Names.Plural = plural
		schema.Labels = labels
		schema.Finalizers = finalizers
		return schema
	}

	cases := map[string]struct {
		old     *apisv1alpha1.APIResourceSchema
		obj     *apisv1alpha1.APIResourceSchema
		wantErr string
	}{
		"finalizer removed": {
			old: newSchema("secrets", nil, "example.io/protection"),
			obj: newSchema("secrets", nil),
		},
		"label removed": {
			old: newSchema("secrets", map[string]string{"claimed.internal.apis.kcp.io/abc": "def"}),
			obj: newSchema("secrets", nil),
		},
		"spec changed": {
			old:     newSchema("secrets", nil),
			obj:     newSchema("configmaps", nil),
			wantErr: "is immutable",
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			o := &apiResourceSchemaValidation{
				Handler:      admission.NewHandler(admission.Create, admission.Update),
				reservedAPIs: newTestReservedAPIs(t),
			}
			attr := admission.NewAttributesRecord(
				helpers.ToUnstructuredOrDie(cas.obj),
				helpers.ToUnstructuredOrDie(cas.old),
				apisv1alpha1.Kind("APIResourceSchema").WithVersion("v1alpha1"),
				"",
				cas.obj.Name,
				apisv1alpha1.Resource("apiresourceschemas").WithVersion("v1alpha1"),
				"",
				admission.Update,
				&metav1.UpdateOptions{},
				false,
				&user.DefaultInfo{},
			)

			err := o.Validate(request.WithCluster(t.Context(), request.Cluster{Name: "tenant"}), attr, nil)
			if cas.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), cas.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func unmarshalOrDie(yml string) *apisv1alpha1.APIResourceSchema {
	s := apisv1alpha1.APIResourceSchema{}
	if err := yaml.Unmarshal([]byte(strings.ReplaceAll(yml, "\t", "    ")), &s); err != nil {
		panic(err)
	}
	return &s
}
