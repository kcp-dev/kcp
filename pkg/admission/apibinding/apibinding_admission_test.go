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

package apibinding

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/request"
	rbacregistryvalidation "k8s.io/kubernetes/pkg/registry/rbac/validation"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/admission/helpers"
	"github.com/kcp-dev/kcp/pkg/authorization/delegated"
)

func createAttrV1Alpha2(apiBinding *apisv1alpha2.APIBinding) admission.Attributes {
	return admission.NewAttributesRecord(
		helpers.ToUnstructuredOrDie(apiBinding),
		nil,
		apisv1alpha2.Kind("APIBinding").WithVersion("v1alpha2"),
		"",
		apiBinding.Name,
		apisv1alpha2.Resource("apibindings").WithVersion("v1alpha2"),
		"",
		admission.Create,
		&metav1.CreateOptions{},
		false,
		&user.DefaultInfo{},
	)
}

func updateAttrV1Alpha2(newAPIBinding, oldAPIBinding *apisv1alpha2.APIBinding) admission.Attributes {
	return admission.NewAttributesRecord(
		helpers.ToUnstructuredOrDie(newAPIBinding),
		helpers.ToUnstructuredOrDie(oldAPIBinding),
		apisv1alpha2.Kind("APIBinding").WithVersion("v1alpha2"),
		"",
		newAPIBinding.Name,
		apisv1alpha2.Resource("apibindings").WithVersion("v1alpha2"),
		"",
		admission.Update,
		&metav1.CreateOptions{},
		false,
		&user.DefaultInfo{},
	)
}

func createAttrV1Alpha1(apiBinding *apisv1alpha1.APIBinding) admission.Attributes {
	return admission.NewAttributesRecord(
		helpers.ToUnstructuredOrDie(apiBinding),
		nil,
		apisv1alpha1.Kind("APIBinding").WithVersion("v1alpha1"),
		"",
		apiBinding.Name,
		apisv1alpha1.Resource("apibindings").WithVersion("v1alpha1"),
		"",
		admission.Create,
		&metav1.CreateOptions{},
		false,
		&user.DefaultInfo{},
	)
}

func updateAttrV1Alpha1(newAPIBinding, oldAPIBinding *apisv1alpha1.APIBinding) admission.Attributes {
	return admission.NewAttributesRecord(
		helpers.ToUnstructuredOrDie(newAPIBinding),
		helpers.ToUnstructuredOrDie(oldAPIBinding),
		apisv1alpha1.Kind("APIBinding").WithVersion("v1alpha1"),
		"",
		newAPIBinding.Name,
		apisv1alpha1.Resource("apibindings").WithVersion("v1alpha1"),
		"",
		admission.Update,
		&metav1.CreateOptions{},
		false,
		&user.DefaultInfo{},
	)
}

func TestAdmit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		attr           admission.Attributes
		authzDecision  authorizer.Decision
		authzError     error
		expectedErrors []string
		expectedObject runtime.Object
	}{
		{
			name: "Create: passes with no reference",
			attr: createAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").APIBinding,
			),
			expectedObject: helpers.ToUnstructuredOrDie(newAPIBindingV1Alpha2().withName("test").APIBinding),
		},
		{
			name: "Create v1alpha1: passes with no reference",
			attr: createAttrV1Alpha1(
				newAPIBindingV1Alpha1().withName("test").APIBinding,
			),
			expectedObject: helpers.ToUnstructuredOrDie(newAPIBindingV1Alpha1().withName("test").APIBinding),
		},
		{
			name: "Create: with absolute workspace reference",
			attr: createAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:aunt"), "someExport").APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
			expectedObject: helpers.ToUnstructuredOrDie(newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:aunt"), "someExport").
				withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-aunt:someExport")).APIBinding),
		},
		{
			name: "Create v1alpha1: with absolute workspace reference",
			attr: createAttrV1Alpha1(
				newAPIBindingV1Alpha1().withName("test").withReference(logicalcluster.NewPath("root:aunt"), "someExport").APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
			expectedObject: helpers.ToUnstructuredOrDie(newAPIBindingV1Alpha1().withName("test").withReference(logicalcluster.NewPath("root:aunt"), "someExport").
				withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-aunt:someExport")).APIBinding),
		},
		{
			name: "Create: with relative export reference",
			attr: createAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.Path{}, "someExport").APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
			expectedObject: helpers.ToUnstructuredOrDie(newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.Path{}, "someExport").
				withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-ws:someExport")).APIBinding),
		},
		{
			name: "Create: with root export reference",
			attr: createAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root"), "someExport").APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
			expectedObject: helpers.ToUnstructuredOrDie(newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root"), "someExport").
				withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root:someExport")).APIBinding),
		},
		{
			name: "Update: with export reference",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").APIBinding,
				newAPIBindingV1Alpha2().withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").APIBinding,
			),
			authzDecision:  authorizer.DecisionAllow,
			expectedObject: helpers.ToUnstructuredOrDie(newAPIBindingV1Alpha2().withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").APIBinding),
		},
		{
			name: "Update: with changing export reference",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").APIBinding,
				newAPIBindingV1Alpha2().withReference(logicalcluster.NewPath("root:aunt"), "someExport").APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
			expectedObject: helpers.ToUnstructuredOrDie(newAPIBindingV1Alpha2().withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
				withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).APIBinding),
		},
		{
			name: "Update: with changing export reference, absolute to relative",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().withReference(logicalcluster.Path{}, "someExport").APIBinding,
				newAPIBindingV1Alpha2().withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
			expectedObject: helpers.ToUnstructuredOrDie(newAPIBindingV1Alpha2().withReference(logicalcluster.Path{}, "someExport").
				withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-ws:someExport")).APIBinding),
		},
		{
			name: "Update v1alpha1: with changing export reference, absolute to relative",
			attr: updateAttrV1Alpha1(
				newAPIBindingV1Alpha1().withReference(logicalcluster.Path{}, "someExport").APIBinding,
				newAPIBindingV1Alpha1().withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
			expectedObject: helpers.ToUnstructuredOrDie(newAPIBindingV1Alpha1().withReference(logicalcluster.Path{}, "someExport").
				withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-ws:someExport")).APIBinding),
		},
		{
			name: "Update: no lookup if not changing",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().withReference(logicalcluster.NewPath("root:non-existing"), "someExport").APIBinding,
				newAPIBindingV1Alpha2().withReference(logicalcluster.NewPath("root:non-existing"), "someExport").APIBinding,
			),
			authzDecision:  authorizer.DecisionAllow,
			expectedObject: helpers.ToUnstructuredOrDie(newAPIBindingV1Alpha2().withReference(logicalcluster.NewPath("root:non-existing"), "someExport").APIBinding),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := &apiBindingAdmission{
				Handler: admission.NewHandler(admission.Create, admission.Update),
				createAuthorizer: func(clusterName logicalcluster.Name, client kcpkubernetesclientset.ClusterInterface, opts delegated.Options) (authorizer.Authorizer, error) {
					return &fakeAuthorizer{
						tc.authzDecision,
						tc.authzError,
					}, nil
				},
				getAPIExport: func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error) {
					switch path.Join(name).String() {
					case "root:org:ws:someExport", "root-org-ws:someExport":
						return newExport(logicalcluster.NewPath("root:org:ws"), "someExport").APIExport, nil
					case "root:aunt:someExport", "root-aunt:someExport":
						return newExport(logicalcluster.NewPath("root:aunt"), "someExport").APIExport, nil
					case "root:org:workspaceName:someExport", "root-org-workspaceName:someExport":
						return newExport(logicalcluster.NewPath("root:org:workspaceName"), "someExport").APIExport, nil
					case "root:org:foo:someExport", "root-org-foo:someExport":
						return newExport(logicalcluster.NewPath("root:org:foo"), "someExport").APIExport, nil

						// intentionally not the root export. Binding without looking up the root exports is needed for bootstrapping.
					}
					return nil, apierrors.NewNotFound(apisv1alpha2.Resource("apiexports"), name)
				},
			}

			ctx := request.WithCluster(context.Background(), request.Cluster{Name: logicalcluster.From(tc.attr.GetObject().(metav1.Object))})

			err := o.Admit(ctx, tc.attr, nil)

			wantErr := len(tc.expectedErrors) > 0
			require.Equal(t, wantErr, err != nil, "unexpected error: %v", err)

			if err != nil {
				t.Logf("Got admission errors: %v", err)
				for _, expected := range tc.expectedErrors {
					require.Contains(t, err.Error(), expected)
				}
			} else {
				require.Equal(t, tc.expectedObject, tc.attr.GetObject())
			}
		})
	}
}

// TestAdmitKeepsSchemaDefaults guards against Admit dropping the fields that
// are empty, but defaulted by the schema: an object without them differs from
// the stored one, and every update would increase metadata.generation.
func TestAdmitKeepsSchemaDefaults(t *testing.T) {
	t.Parallel()

	binding := func(claims ...map[string]interface{}) *unstructured.Unstructured {
		permissionClaims := make([]interface{}, 0, len(claims))
		for _, claim := range claims {
			permissionClaims = append(permissionClaims, claim)
		}
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": apisv1alpha2.SchemeGroupVersion.String(),
			"kind":       "APIBinding",
			"metadata": map[string]interface{}{
				"name":        "test",
				"annotations": map[string]interface{}{logicalcluster.AnnotationKey: "root:org:ws"},
				"labels": map[string]interface{}{
					apisv1alpha1.InternalAPIBindingExportLabelKey: toSha224Base62("root-org-ws:someExport"),
				},
			},
			"spec": map[string]interface{}{
				"reference": map[string]interface{}{
					"export": map[string]interface{}{"path": "root:org:ws", "name": "someExport"},
				},
				"permissionClaims": permissionClaims,
			},
		}}
	}
	claim := func(resource string, selector map[string]interface{}) map[string]interface{} {
		c := map[string]interface{}{
			// both are what the schema defaults a core resource to.
			"group":        "",
			"identityHash": "",
			"resource":     resource,
			"verbs":        []interface{}{"*"},
			"state":        "Accepted",
		}
		if selector != nil {
			c["selector"] = selector
		}
		return c
	}
	matchAll := map[string]interface{}{"matchAll": true}

	tests := []struct {
		name     string
		obj      *unstructured.Unstructured
		expected *unstructured.Unstructured
	}{
		{
			name:     "unchanged object is not touched",
			obj:      binding(claim("secrets", matchAll)),
			expected: binding(claim("secrets", matchAll)),
		},
		{
			name:     "subresource claim gets matchAll, defaults stay",
			obj:      binding(claim("secrets", matchAll), claim("pods/status", nil)),
			expected: binding(claim("secrets", matchAll), claim("pods/status", matchAll)),
		},
		{
			name: "subresource claim keeps the rest of its selector",
			obj:  binding(claim("pods/status", map[string]interface{}{"matchLabels": map[string]interface{}{"a": "b"}})),
			expected: binding(claim("pods/status", map[string]interface{}{
				"matchAll":    true,
				"matchLabels": map[string]interface{}{"a": "b"},
			})),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			attr := admission.NewAttributesRecord(
				tc.obj,
				tc.obj.DeepCopy(),
				apisv1alpha2.Kind("APIBinding").WithVersion("v1alpha2"),
				"",
				tc.obj.GetName(),
				apisv1alpha2.Resource("apibindings").WithVersion("v1alpha2"),
				"",
				admission.Update,
				&metav1.UpdateOptions{},
				false,
				&user.DefaultInfo{},
			)
			o := &apiBindingAdmission{Handler: admission.NewHandler(admission.Create, admission.Update)}
			ctx := request.WithCluster(context.Background(), request.Cluster{Name: "root:org:ws"})

			require.NoError(t, o.Admit(ctx, attr, nil))
			require.Equal(t, tc.expected, attr.GetObject())
		})
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		attr           admission.Attributes
		authzDecision  authorizer.Decision
		authzError     error
		expectedErrors []string
	}{
		{
			name: "Create: fails without reference",
			attr: createAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").APIBinding,
			),
			expectedErrors: []string{"spec.reference.export: Required value"},
		},
		{
			name: "Create v1alpha1: fails without reference",
			attr: createAttrV1Alpha1(
				newAPIBindingV1Alpha1().withName("test").APIBinding,
			),
			expectedErrors: []string{"spec.reference.export: Required value"},
		},
		{
			name: "Create: missing workspace reference exportName fails",
			attr: createAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root-org-workspaceName"), "").APIBinding,
			),
			expectedErrors: []string{"spec.reference.export.name: Required value"},
		},
		{
			name: "Create v1alpha1: missing workspace reference exportName fails",
			attr: createAttrV1Alpha1(
				newAPIBindingV1Alpha1().withName("test").withReference(logicalcluster.NewPath("root-org-workspaceName"), "").APIBinding,
			),
			expectedErrors: []string{"spec.reference.export.name: Required value"},
		},
		{
			name: "Create: complete workspaceName reference passes when authorized",
			attr: createAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
		},
		{
			name: "Create: root reference passes when authorized",
			attr: createAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root:someExport")).APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
		},
		{
			name: "Create v1alpha1: root reference passes when authorized",
			attr: createAttrV1Alpha1(
				newAPIBindingV1Alpha1().withName("test").withReference(logicalcluster.NewPath("root"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root:someExport")).APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
		},
		{
			name: "Create: complete root absolute workspace reference passes when authorized",
			attr: createAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root:someExport")).APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
		},
		{
			name: "Create: complete non-root absolute workspace reference passes when authorized",
			attr: createAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:aunt"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-aunt:someExport")).APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
		},
		{
			name: "Create: complete workspace reference fails with no authorization decision",
			attr: createAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).APIBinding,
			),
			authzDecision:  authorizer.DecisionNoOpinion,
			expectedErrors: []string{`no permission to bind to export root:org:workspaceName:someExport`},
		},
		{
			name: "Create: complete workspace reference fails when denied",
			attr: createAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).APIBinding,
			),
			authzDecision:  authorizer.DecisionDeny,
			expectedErrors: []string{`no permission to bind to export root:org:workspaceName:someExport`},
		},
		{
			name: "Create: complete workspace reference fails when there's an error checking authorization",
			attr: createAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).APIBinding,
			),
			authzError:     errors.New("some error here"),
			expectedErrors: []string{"no permission to bind to export root:org:workspaceName:someExport"},
		},
		{
			name: "Update: missing workspace reference exportName fails",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "").APIBinding,
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "export").APIBinding,
			),
			expectedErrors: []string{"spec.reference.export.name: Required value"},
		},
		{
			name: "Update: complete workspace reference passes when authorized",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).APIBinding,
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
		},
		{
			name: "Update: fails when export label is missing",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").APIBinding,
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).APIBinding,
			),
			authzDecision:  authorizer.DecisionAllow,
			expectedErrors: []string{"metadata.labels[internal.apis.kcp.io/export]: Invalid value: \"\": must be set to \"avKSFa3bDPry0NIAl3ECroTdaXPBY1dHReOilE\""},
		},
		{
			name: "Update: fails when export label is wrong",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someOtherExport")).APIBinding,
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).APIBinding,
			),
			authzDecision:  authorizer.DecisionAllow,
			expectedErrors: []string{"metadata.labels[internal.apis.kcp.io/export]: Invalid value: \"3O8yqCs4In4wWBmfjGQsNlMZi9SOHb8n1xCt1o\": must be set to \"avKSFa3bDPry0NIAl3ECroTdaXPBY1dHReOilE\""},
		},
		{
			name: "Update: complete workspace reference fails with no authorization decision",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).APIBinding,
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "anotherExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:anotherExport")).APIBinding,
			),
			authzDecision:  authorizer.DecisionNoOpinion,
			expectedErrors: []string{`no permission to bind to export root:org:workspaceName:someExport`},
		},
		{
			name: "Update: complete workspace reference fails when denied",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).APIBinding,
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "anotherExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:anotherExport")).APIBinding,
			),
			authzDecision:  authorizer.DecisionDeny,
			expectedErrors: []string{`no permission to bind to export root:org:workspaceName:someExport`},
		},
		{
			name: "Update: complete workspace reference fails when there's an error checking authorization",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).APIBinding,
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "anotherExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:anotherExport")).APIBinding,
			),
			authzError:     errors.New("some error here"),
			expectedErrors: []string{"no permission to bind to export root:org:workspaceName:someExport"},
		},
		{
			name: "Update: transition from '' to binding passes",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().
					withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).
					withPhase(apisv1alpha2.APIBindingPhaseBinding).APIBinding,
				newAPIBindingV1Alpha2().
					withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).
					withPhase("").APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
		},
		{
			name: "Update v1alpha1: transition from '' to binding passes",
			attr: updateAttrV1Alpha1(
				newAPIBindingV1Alpha1().
					withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).
					withPhase(apisv1alpha1.APIBindingPhaseBinding).APIBinding,
				newAPIBindingV1Alpha1().
					withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).
					withPhase("").APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
		},
		{
			name: "Update: transition from binding to bound passes",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().
					withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).
					withPhase(apisv1alpha2.APIBindingPhaseBound).APIBinding,
				newAPIBindingV1Alpha2().
					withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).
					withPhase(apisv1alpha2.APIBindingPhaseBinding).APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
		},
		{
			name: "Update: transition backwards from binding to '' fails",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().
					withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).
					withPhase("").APIBinding,
				newAPIBindingV1Alpha2().
					withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).
					withPhase(apisv1alpha2.APIBindingPhaseBinding).APIBinding,
			),
			authzDecision:  authorizer.DecisionAllow,
			expectedErrors: []string{`cannot transition from "Binding" to ""`},
		},
		{
			name: "Update: transition backwards from bound to '' fails",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().
					withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).
					withPhase("").APIBinding,
				newAPIBindingV1Alpha2().
					withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).
					withPhase(apisv1alpha2.APIBindingPhaseBound).APIBinding,
			),
			authzDecision:  authorizer.DecisionAllow,
			expectedErrors: []string{`cannot transition from "Bound" to ""`},
		},
		{
			name: "Update: transition backwards from bound to binding passes",
			attr: updateAttrV1Alpha2(
				newAPIBindingV1Alpha2().
					withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).
					withPhase(apisv1alpha2.APIBindingPhaseBinding).APIBinding,
				newAPIBindingV1Alpha2().
					withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport")).
					withPhase(apisv1alpha2.APIBindingPhaseBound).APIBinding,
			),
			authzDecision: authorizer.DecisionAllow,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := &apiBindingAdmission{
				Handler: admission.NewHandler(admission.Create, admission.Update),
				createAuthorizer: func(clusterName logicalcluster.Name, client kcpkubernetesclientset.ClusterInterface, opts delegated.Options) (authorizer.Authorizer, error) {
					return &fakeAuthorizer{
						tc.authzDecision,
						tc.authzError,
					}, nil
				},
				getAPIExport: func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error) {
					switch path.Join(name).String() {
					case "root:org:workspaceName:someExport", "root-org-workspaceName:someExport":
						return newExport(logicalcluster.NewPath("root:org:workspaceName"), name).APIExport, nil
					case "root:aunt:someExport", "root-aunt:someExport":
						return newExport(logicalcluster.NewPath("root:aunt"), name).APIExport, nil
					case "root:org:sibling:someExport", "root-org-sibling:someExport":
						return newExport(logicalcluster.NewPath("root:org:sibling"), name).APIExport, nil
					case "root:org:someExport", "root-org:someExport":
						return newExport(logicalcluster.NewPath("root:org"), name).APIExport, nil
					case "root:some-other-org:bla:someExport", "root-some-other-org-bla:someExport":
						return newExport(logicalcluster.NewPath("root:some-other-org:bla"), name).APIExport, nil

						// intentionally not the root export. Binding without looking up the root exports is needed for bootstrapping.
					}
					return nil, apierrors.NewNotFound(apisv1alpha2.Resource("apiexports"), path.Join(name).String())
				},
				getLogicalCluster: fakeLogicalClusters{}.get,
			}

			ctx := request.WithCluster(context.Background(), request.Cluster{Name: logicalcluster.From(tc.attr.GetObject().(metav1.Object))})

			err := o.Validate(ctx, tc.attr, nil)

			wantErr := len(tc.expectedErrors) > 0
			require.Equal(t, wantErr, err != nil, "err: %v", err)

			if err != nil {
				t.Logf("Got admission errors: %v", err)
				for _, expected := range tc.expectedErrors {
					require.Contains(t, err.Error(), expected)
				}
			}
		})
	}
}

type fakeAuthorizer struct {
	authorized authorizer.Decision
	err        error
}

func (a *fakeAuthorizer) Authorize(ctx context.Context, attr authorizer.Attributes) (authorized authorizer.Decision, reason string, err error) {
	return a.authorized, "reason", a.err
}

func TestValidateChecksTheBindingGroupsOfTheWorkspaceOnlyWhenTheRequesterIsRefused(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		attr            admission.Attributes
		logicalClusters fakeLogicalClusters
		allowedGroup    string
		failingGroup    string
		wantOutcome     func(t *testing.T, err error)
		wantAskedAbout  []user.Info
	}{
		{
			name:            "when the requester is allowed, the bind is admitted after one check for the requester exactly as the request carried it",
			attr:            createAttrV1Alpha2As(newAPIBindingToSomeExport().APIBinding, newRequester()),
			logicalClusters: logicalClustersWithPathRootOrgWS(),
			allowedGroup:    "team-a",
			wantOutcome:     requireAdmitted,
			wantAskedAbout:  []user.Info{newRequester()},
		},
		{
			name:            "when the requester is refused and the user holding the path groups is allowed, the bind is admitted after a second check for a user with no name, no UID, no extra and exactly the path groups of the workspace, the most specific first",
			attr:            createAttrV1Alpha2As(newAPIBindingToSomeExport().APIBinding, newRequester()),
			logicalClusters: logicalClustersWithPathRootOrgWS(),
			allowedGroup:    "system:kcp:binding:path:root:org",
			wantOutcome:     requireAdmitted,
			wantAskedAbout:  []user.Info{newRequester(), newRootOrgWSBindingGroupsUser()},
		},
		{
			name:            "when the requester and the user holding the path groups are both refused, the bind is refused with the unified forbidden error after two checks",
			attr:            createAttrV1Alpha2As(newAPIBindingToSomeExport().APIBinding, newRequester()),
			logicalClusters: logicalClustersWithPathRootOrgWS(),
			wantOutcome:     requireUnifiedForbidden,
			wantAskedAbout:  []user.Info{newRequester(), newRootOrgWSBindingGroupsUser()},
		},
		{
			name:            "when the requester is refused and the LogicalCluster is not found, the bind is refused with the unified forbidden error after one check",
			attr:            createAttrV1Alpha2As(newAPIBindingToSomeExport().APIBinding, newRequester()),
			logicalClusters: fakeLogicalClusters{},
			allowedGroup:    "system:kcp:binding:path:root:org",
			wantOutcome:     requireUnifiedForbidden,
			wantAskedAbout:  []user.Info{newRequester()},
		},
		{
			name:            "when the requester is refused and the LogicalCluster has no path annotation, the bind is refused with the unified forbidden error after one check, with no fallback to the cluster name",
			attr:            createAttrV1Alpha2As(newAPIBindingToSomeExport().APIBinding, newRequester()),
			logicalClusters: logicalClustersWithoutPath(),
			allowedGroup:    "system:kcp:binding:path:root-org-ws",
			wantOutcome:     requireUnifiedForbidden,
			wantAskedAbout:  []user.Info{newRequester()},
		},
		{
			name:            "when the requester is refused and reading the LogicalCluster fails with another error, Validate returns an internal error, not the forbidden error, after one check",
			attr:            createAttrV1Alpha2As(newAPIBindingToSomeExport().APIBinding, newRequester()),
			logicalClusters: fakeLogicalClusters{err: errors.New("the LogicalCluster informer is broken")},
			allowedGroup:    "system:kcp:binding:path:root:org",
			wantOutcome:     requireInternalErrorNotForbidden,
			wantAskedAbout:  []user.Info{newRequester()},
		},
		{
			name:            "when the requester is refused and the authorizer fails for the user holding the path groups, the bind is refused with the unified forbidden error",
			attr:            createAttrV1Alpha2As(newAPIBindingToSomeExport().APIBinding, newRequester()),
			logicalClusters: logicalClustersWithPathRootOrgWS(),
			failingGroup:    "system:kcp:binding:path:root:org:ws",
			wantOutcome:     requireUnifiedForbidden,
			wantAskedAbout:  []user.Info{newRequester(), newRootOrgWSBindingGroupsUser()},
		},
		{
			name: "on an update that changes the export reference, the user holding the path groups is checked as well when the requester is refused, and the bind is admitted",
			attr: updateAttrV1Alpha2As(
				newAPIBindingToSomeExport().APIBinding,
				newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "anotherExport").
					withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:anotherExport")).APIBinding,
				newRequester(),
			),
			logicalClusters: logicalClustersWithPathRootOrgWS(),
			allowedGroup:    "system:kcp:binding:path:root:org",
			wantOutcome:     requireAdmitted,
			wantAskedAbout:  []user.Info{newRequester(), newRootOrgWSBindingGroupsUser()},
		},
		{
			name: "on an update that changes neither the export reference nor the export label, no check runs and the update is admitted",
			attr: updateAttrV1Alpha2As(
				newAPIBindingToSomeExport().withPhase(apisv1alpha2.APIBindingPhaseBound).APIBinding,
				newAPIBindingToSomeExport().withPhase(apisv1alpha2.APIBindingPhaseBinding).APIBinding,
				newRequester(),
			),
			logicalClusters: logicalClustersWithPathRootOrgWS(),
			wantOutcome:     requireAdmitted,
			wantAskedAbout:  nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			authz := &groupRecordingAuthorizer{allowedGroup: tc.allowedGroup, failingGroup: tc.failingGroup}
			o := newValidatingPlugin(authz, tc.logicalClusters)
			ctx := request.WithCluster(context.Background(), request.Cluster{Name: "root-org-ws"})

			err := o.Validate(ctx, tc.attr, nil)

			tc.wantOutcome(t, err)
			require.Equal(t, tc.wantAskedAbout, authz.askedAbout, "the users the bind permission was checked for, in order")
		})
	}
}

func TestValidateLeavesTheRequesterUnchangedWhenItAlsoChecksTheUserHoldingThePathGroups(t *testing.T) {
	t.Parallel()
	authz := &groupRecordingAuthorizer{allowedGroup: "system:kcp:binding:path:root:org"}
	o := newValidatingPlugin(authz, logicalClustersWithPathRootOrgWS())
	requesterBefore := newRequester()
	attr := createAttrV1Alpha2As(newAPIBindingToSomeExport().APIBinding, newRequester())
	ctx := request.WithCluster(context.Background(), request.Cluster{Name: "root-org-ws"})

	err := o.Validate(ctx, attr, nil)

	require.NoError(t, err, "the requester is refused and the user holding the path groups of root:org:ws is allowed, so the bind must be admitted")
	require.Len(t, authz.askedAbout, 2, "the bind permission must have been checked for the requester and then for the user holding the path groups")
	require.Equal(t, requesterBefore, attr.GetUserInfo(), "Validate must leave the requester's user info on the admission attributes as it was")
}

func requireAdmitted(t *testing.T, err error) {
	t.Helper()
	require.NoError(t, err, "the bind must be admitted")
}

func requireUnifiedForbidden(t *testing.T, err error) {
	t.Helper()
	require.True(t, apierrors.IsForbidden(err), "the bind must be refused with a forbidden error, got: %v", err)
	require.ErrorContains(t, err, "unable to create APIBinding: no permission to bind to export root:org:workspaceName:someExport",
		"the refusal must be the unified forbidden error that does not leak workspace existence")
}

func requireInternalErrorNotForbidden(t *testing.T, err error) {
	t.Helper()
	require.True(t, apierrors.IsInternalError(err), "a failed read of the LogicalCluster must give an internal error, got: %v", err)
	require.False(t, apierrors.IsForbidden(err), "a failed read of the LogicalCluster must not look like a refused bind, got: %v", err)
}

type groupRecordingAuthorizer struct {
	allowedGroup string
	failingGroup string
	askedAbout   []user.Info
}

func (a *groupRecordingAuthorizer) Authorize(_ context.Context, attr authorizer.Attributes) (authorizer.Decision, string, error) {
	a.askedAbout = append(a.askedAbout, attr.GetUser())
	groups := attr.GetUser().GetGroups()
	if a.failingGroup != "" && slices.Contains(groups, a.failingGroup) {
		return authorizer.DecisionNoOpinion, "", errors.New("the authorizer failed")
	}
	if a.allowedGroup != "" && slices.Contains(groups, a.allowedGroup) {
		return authorizer.DecisionAllow, "", nil
	}
	return authorizer.DecisionNoOpinion, "", nil
}

func (a *groupRecordingAuthorizer) ConditionsAwareAuthorize(ctx context.Context, attrs authorizer.Attributes) authorizer.ConditionsAwareDecision {
	return authorizer.ConditionsAwareDecisionFromParts(a.Authorize(ctx, attrs))
}

func (a *groupRecordingAuthorizer) EvaluateConditions(_ context.Context, _ authorizer.ConditionsAwareDecision, _ authorizer.ConditionsData) (authorizer.Decision, string, error) {
	return authorizer.DecisionDeny, "", authorizer.ErrorConditionEvaluationNotSupported
}

type fakeLogicalClusters struct {
	byCluster map[logicalcluster.Name]*corev1alpha1.LogicalCluster
	err       error
}

func (f fakeLogicalClusters) get(clusterName logicalcluster.Name) (*corev1alpha1.LogicalCluster, error) {
	if f.err != nil {
		return nil, f.err
	}
	lc, ok := f.byCluster[clusterName]
	if !ok {
		return nil, apierrors.NewNotFound(corev1alpha1.Resource("logicalclusters"), corev1alpha1.LogicalClusterName)
	}
	return lc, nil
}

func logicalClustersWithPathRootOrgWS() fakeLogicalClusters {
	return newLogicalClustersOfRootOrgWS(map[string]string{
		logicalcluster.AnnotationKey:         "root-org-ws",
		core.LogicalClusterPathAnnotationKey: "root:org:ws",
	})
}

func logicalClustersWithoutPath() fakeLogicalClusters {
	return newLogicalClustersOfRootOrgWS(map[string]string{
		logicalcluster.AnnotationKey: "root-org-ws",
	})
}

func newLogicalClustersOfRootOrgWS(annotations map[string]string) fakeLogicalClusters {
	return fakeLogicalClusters{byCluster: map[logicalcluster.Name]*corev1alpha1.LogicalCluster{
		"root-org-ws": {
			ObjectMeta: metav1.ObjectMeta{
				Name:        corev1alpha1.LogicalClusterName,
				Annotations: annotations,
			},
		},
	}}
}

func newValidatingPlugin(authz authorizer.Authorizer, logicalClusters fakeLogicalClusters) *apiBindingAdmission {
	return &apiBindingAdmission{
		Handler: admission.NewHandler(admission.Create, admission.Update),
		createAuthorizer: func(logicalcluster.Name, kcpkubernetesclientset.ClusterInterface, delegated.Options) (authorizer.Authorizer, error) {
			return authz, nil
		},
		getAPIExport: func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error) {
			return newExport(path, name).APIExport, nil
		},
		getLogicalCluster: logicalClusters.get,
	}
}

func newRequester() *user.DefaultInfo {
	return &user.DefaultInfo{
		Name:   "alice",
		UID:    "alice-uid",
		Groups: []string{"team-a"},
		Extra: map[string][]string{
			rbacregistryvalidation.ScopeExtraKey: {"cluster:root-org-ws"},
		},
	}
}

func newRootOrgWSBindingGroupsUser() *user.DefaultInfo {
	return &user.DefaultInfo{Groups: []string{
		"system:kcp:binding:path:root:org:ws",
		"system:kcp:binding:path:root:org",
		"system:kcp:binding:path:root",
	}}
}

func newAPIBindingToSomeExport() *bindingBuilderV1Alpha2 {
	return newAPIBindingV1Alpha2().withName("test").withReference(logicalcluster.NewPath("root:org:workspaceName"), "someExport").
		withLabel(apisv1alpha1.InternalAPIBindingExportLabelKey, toSha224Base62("root-org-workspaceName:someExport"))
}

func createAttrV1Alpha2As(apiBinding *apisv1alpha2.APIBinding, requester user.Info) admission.Attributes {
	return admission.NewAttributesRecord(
		helpers.ToUnstructuredOrDie(apiBinding),
		nil,
		apisv1alpha2.Kind("APIBinding").WithVersion("v1alpha2"),
		"",
		apiBinding.Name,
		apisv1alpha2.Resource("apibindings").WithVersion("v1alpha2"),
		"",
		admission.Create,
		&metav1.CreateOptions{},
		false,
		requester,
	)
}

func updateAttrV1Alpha2As(newAPIBinding, oldAPIBinding *apisv1alpha2.APIBinding, requester user.Info) admission.Attributes {
	return admission.NewAttributesRecord(
		helpers.ToUnstructuredOrDie(newAPIBinding),
		helpers.ToUnstructuredOrDie(oldAPIBinding),
		apisv1alpha2.Kind("APIBinding").WithVersion("v1alpha2"),
		"",
		newAPIBinding.Name,
		apisv1alpha2.Resource("apibindings").WithVersion("v1alpha2"),
		"",
		admission.Update,
		&metav1.UpdateOptions{},
		false,
		requester,
	)
}

type bindingBuilderV1Alpha2 struct {
	*apisv1alpha2.APIBinding
}

func newAPIBindingV1Alpha2() *bindingBuilderV1Alpha2 {
	return &bindingBuilderV1Alpha2{
		APIBinding: &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					logicalcluster.AnnotationKey: "root-org-ws",
				},
			},
		},
	}
}

func (b *bindingBuilderV1Alpha2) withName(name string) *bindingBuilderV1Alpha2 {
	b.Name = name
	return b
}

func (b *bindingBuilderV1Alpha2) withReference(path logicalcluster.Path, exportName string) *bindingBuilderV1Alpha2 {
	b.Spec.Reference.Export = &apisv1alpha2.ExportBindingReference{
		Path: path.String(),
		Name: exportName,
	}
	return b
}

func (b *bindingBuilderV1Alpha2) withLabel(k, v string) *bindingBuilderV1Alpha2 {
	if b.Labels == nil {
		b.Labels = make(map[string]string)
	}
	b.Labels[k] = v
	return b
}

func (b *bindingBuilderV1Alpha2) withPhase(phase apisv1alpha2.APIBindingPhaseType) *bindingBuilderV1Alpha2 {
	b.Status.Phase = phase
	return b
}

type bindingBuilderV1Alpha1 struct {
	*apisv1alpha1.APIBinding
}

func newAPIBindingV1Alpha1() *bindingBuilderV1Alpha1 {
	return &bindingBuilderV1Alpha1{
		APIBinding: &apisv1alpha1.APIBinding{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					logicalcluster.AnnotationKey: "root-org-ws",
				},
			},
		},
	}
}

func (b *bindingBuilderV1Alpha1) withName(name string) *bindingBuilderV1Alpha1 {
	b.Name = name
	return b
}

func (b *bindingBuilderV1Alpha1) withReference(path logicalcluster.Path, exportName string) *bindingBuilderV1Alpha1 {
	b.Spec.Reference.Export = &apisv1alpha1.ExportBindingReference{
		Path: path.String(),
		Name: exportName,
	}
	return b
}

func (b *bindingBuilderV1Alpha1) withLabel(k, v string) *bindingBuilderV1Alpha1 {
	if b.Labels == nil {
		b.Labels = make(map[string]string)
	}
	b.Labels[k] = v
	return b
}

func (b *bindingBuilderV1Alpha1) withPhase(phase apisv1alpha1.APIBindingPhaseType) *bindingBuilderV1Alpha1 {
	b.Status.Phase = phase
	return b
}

func toSha224Base62(s string) string {
	return toBase62(sha256.Sum224([]byte(s)))
}

func toBase62(hash [28]byte) string {
	var i big.Int
	i.SetBytes(hash[:])
	return i.Text(62)
}

type apiExportBuilder struct {
	*apisv1alpha2.APIExport
}

func newExport(path logicalcluster.Path, name string) apiExportBuilder {
	clusterName := strings.ReplaceAll(path.String(), ":", "-")
	return apiExportBuilder{APIExport: &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Annotations: map[string]string{
				logicalcluster.AnnotationKey:         clusterName,
				core.LogicalClusterPathAnnotationKey: path.String(),
			},
		},
	}}
}

func TestValidateOverhangingPermissionClaims(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		annotations      func() map[string]string
		permissionClaims []apisv1alpha1.AcceptablePermissionClaim
		expectedError    string
	}{
		"NoAnnotations": {
			annotations:      func() map[string]string { return nil },
			permissionClaims: nil,
			expectedError:    "",
		},
		"EmptyJSON": {
			annotations: func() map[string]string {
				pc := apisv1alpha2.PermissionClaim{}
				data, err := json.Marshal(pc)
				if err != nil {
					t.Fatalf("failed to marshal: %v", err)
				}
				return map[string]string{
					apisv1alpha2.PermissionClaimsAnnotation: string(data),
				}
			},
			permissionClaims: nil,
			expectedError:    "failed to decode overhanging permission claims",
		},
		"EmptyPermissionClaimsAndAnnotation": {
			annotations: func() map[string]string {
				return map[string]string{
					apisv1alpha2.PermissionClaimsAnnotation: "[]",
				}
			},
			permissionClaims: []apisv1alpha1.AcceptablePermissionClaim{},
			expectedError:    "",
		},
		"ValidJSON": {
			annotations: func() map[string]string {
				s := []apisv1alpha2.PermissionClaim{{
					GroupResource: apisv1alpha2.GroupResource{
						Group:    "foo",
						Resource: "bar",
					},
					IdentityHash: "baz",
					Verbs:        []string{"get", "list"},
				}}
				data, err := json.Marshal(s)
				if err != nil {
					t.Fatalf("failed to marshal: %v", err)
				}
				return map[string]string{
					apisv1alpha2.ResourceSchemasAnnotation: string(data),
				}
			},
			permissionClaims: []apisv1alpha1.AcceptablePermissionClaim{
				{
					PermissionClaim: apisv1alpha1.PermissionClaim{
						GroupResource: apisv1alpha1.GroupResource{
							Group:    "foo",
							Resource: "bar",
						},
						All:          true,
						IdentityHash: "baz",
					},
				},
			},
			expectedError: "",
		},
		"MismatchInAnnotations": {
			annotations: func() map[string]string {
				s := []apisv1alpha2.PermissionClaim{
					{
						GroupResource: apisv1alpha2.GroupResource{
							Group:    "foo",
							Resource: "bar",
						},
						IdentityHash: "baz",
						Verbs:        []string{"get", "list"},
					},
					{
						GroupResource: apisv1alpha2.GroupResource{
							Group:    "foo",
							Resource: "baz",
						},
						IdentityHash: "bar",
						Verbs:        []string{"get"},
					},
				}
				data, err := json.Marshal(s)
				if err != nil {
					t.Fatalf("failed to marshal: %v", err)
				}
				return map[string]string{
					apisv1alpha2.PermissionClaimsAnnotation: string(data),
				}
			},
			permissionClaims: []apisv1alpha1.AcceptablePermissionClaim{
				{
					PermissionClaim: apisv1alpha1.PermissionClaim{
						GroupResource: apisv1alpha1.GroupResource{
							Group:    "foo",
							Resource: "bar",
						},
						All:          true,
						IdentityHash: "baz",
					},
				},
				{
					PermissionClaim: apisv1alpha1.PermissionClaim{
						GroupResource: apisv1alpha1.GroupResource{
							Group:    "test",
							Resource: "schema",
						},
						All:          true,
						IdentityHash: "random",
					},
				},
			},
			expectedError: "permission claims defined in annotation do not match permission claims defined in spec",
		},
		"InvalidJSON": {
			annotations: func() map[string]string {
				return map[string]string{
					apisv1alpha2.PermissionClaimsAnnotation: "invalid json",
				}
			},
			permissionClaims: nil,
			expectedError:    "failed to decode overhanging permission claims",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ae := &apisv1alpha1.APIBinding{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: tc.annotations(),
				},
				Spec: apisv1alpha1.APIBindingSpec{
					PermissionClaims: tc.permissionClaims,
				},
			}
			err := validateOverhangingPermissionClaims(context.TODO(), nil, ae)
			if tc.expectedError == "" {
				require.NoError(t, err)
			} else {
				require.Contains(t, err.Error(), tc.expectedError)
			}
		})
	}
}

// ConditionsAwareAuthorize. This authorizer is not conditions-aware and therefore returns unconditional Authorize decision.
func (a *fakeAuthorizer) ConditionsAwareAuthorize(ctx context.Context, attrs authorizer.Attributes) authorizer.ConditionsAwareDecision {
	return authorizer.ConditionsAwareDecisionFromParts(a.Authorize(ctx, attrs))
}

// EvaluateConditions fails closed because this authorizer is not conditions-aware.
func (a *fakeAuthorizer) EvaluateConditions(_ context.Context, _ authorizer.ConditionsAwareDecision, _ authorizer.ConditionsData) (authorizer.Decision, string, error) {
	return authorizer.DecisionDeny, "", authorizer.ErrorConditionEvaluationNotSupported
}
