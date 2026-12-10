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
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"

	kcpfeatures "github.com/kcp-dev/kcp/pkg/features"
)

//nolint:paralleltest // flips the process-global IdentityAgnosticPermissionClaims feature gate
func TestPermissionClaimMaterialiser(t *testing.T) {
	producer := logicalcluster.Name("producer")
	schema := &apisv1alpha1.APIResourceSchema{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "v1.cowboys.wildwest.dev",
			UID:         "schema-uid",
			Annotations: map[string]string{logicalcluster.AnnotationKey: producer.String()},
		},
		Spec: apisv1alpha1.APIResourceSchemaSpec{
			Group: "wildwest.dev",
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "cowboys", Singular: "cowboy", Kind: "Cowboy", ListKind: "CowboyList"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apisv1alpha1.APIResourceVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: runtime.RawExtension{Raw: []byte(`{"type":"object"}`)},
			}},
		},
	}
	export := &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "wildwest",
			Annotations: map[string]string{logicalcluster.AnnotationKey: producer.String()},
		},
		Spec: apisv1alpha2.APIExportSpec{
			Resources: []apisv1alpha2.ResourceSchema{{Name: "cowboys", Group: "wildwest.dev", Schema: schema.Name}},
		},
		Status: apisv1alpha2.APIExportStatus{IdentityHash: "cowboy-identity"},
	}
	binding := &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "claimer",
			Annotations: map[string]string{logicalcluster.AnnotationKey: "consumer"},
		},
		Spec: apisv1alpha2.APIBindingSpec{
			PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{{
				ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
					PermissionClaim: apisv1alpha2.PermissionClaim{
						GroupResource: apisv1alpha2.GroupResource{Group: "wildwest.dev", Resource: "cowboys"},
						Verbs:         []string{"*"},
						IdentityHash:  "cowboy-identity",
					},
					Selector: apisv1alpha2.PermissionClaimSelector{MatchAll: true},
				},
				State: apisv1alpha2.ClaimAccepted,
			}},
		},
	}

	//nolint:paralleltest // flips the process-global IdentityAgnosticPermissionClaims feature gate
	for _, gate := range []bool{false, true} {
		t.Run(fmt.Sprintf("gate=%v", gate), func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultMutableFeatureGate, kcpfeatures.IdentityAgnosticPermissionClaims, gate)

			var created []string
			c := &controller{
				getAPIExportsByIdentity: func(identityHash string) ([]*apisv1alpha2.APIExport, error) {
					if identityHash == export.Status.IdentityHash {
						return []*apisv1alpha2.APIExport{export}, nil
					}
					return nil, nil
				},
				getAPIResourceSchema: func(clusterName logicalcluster.Name, name string) (*apisv1alpha1.APIResourceSchema, error) {
					if clusterName == producer && name == schema.Name {
						return schema, nil
					}
					return nil, apierrors.NewNotFound(apisv1alpha1.Resource("apiresourceschemas"), name)
				},
				getCRD: func(clusterName logicalcluster.Name, name string) (*apiextensionsv1.CustomResourceDefinition, error) {
					return nil, apierrors.NewNotFound(apiextensionsv1.Resource("customresourcedefinitions"), name)
				},
				createCRD: func(ctx context.Context, clusterName logicalcluster.Path, crd *apiextensionsv1.CustomResourceDefinition) (*apiextensionsv1.CustomResourceDefinition, error) {
					created = append(created, crd.Name)
					return crd, nil
				},
				deletedCRDTracker: newLockedStringSet(),
			}

			status, err := (&permissionClaimMaterialiserReconciler{controller: c}).reconcile(context.Background(), binding)
			require.NoError(t, err)
			require.Equal(t, reconcileStatusContinue, status)
			if gate {
				require.Empty(t, created, "identity-agnostic claims need no materialised CRD")
			} else {
				require.Equal(t, []string{"schema-uid"}, created)
			}
		})
	}
}
