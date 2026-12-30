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

package admission

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"

	"github.com/kcp-dev/kcp/pkg/reservedapis"
	"github.com/kcp-dev/kcp/pkg/virtual/apiexport"
)

const (
	apiDomainKey = "foo/bar"
)

var (
	scheme = runtime.NewScheme()
)

func apiBindingMatchAll(state apisv1alpha2.AcceptablePermissionClaimState) *apisv1alpha2.APIBinding {
	return &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cool-something",
		},
		Spec: apisv1alpha2.APIBindingSpec{
			Reference: apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Path: "foo", Name: "bar"}},
			PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
				{
					ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
						PermissionClaim: apisv1alpha2.PermissionClaim{
							GroupResource: apisv1alpha2.GroupResource{
								Group:    "",
								Resource: "configmaps",
							},
							Verbs: []string{"*"},
						},
						Selector: apisv1alpha2.PermissionClaimSelector{
							MatchAll: true,
						},
					},
					State: state,
				},
			},
		},
	}
}

func apiBindingMatchLabels(state apisv1alpha2.AcceptablePermissionClaimState) *apisv1alpha2.APIBinding {
	return &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cool-something",
		},
		Spec: apisv1alpha2.APIBindingSpec{
			Reference: apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Path: "foo", Name: "bar"}},
			PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
				{
					ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
						PermissionClaim: apisv1alpha2.PermissionClaim{
							GroupResource: apisv1alpha2.GroupResource{
								Group:    "",
								Resource: "configmaps",
							},
							Verbs: []string{"*"},
						},
						Selector: apisv1alpha2.PermissionClaimSelector{
							LabelSelector: metav1.LabelSelector{
								MatchLabels: map[string]string{
									"env": "test",
								},
							},
						},
					},
					State: state,
				},
			},
		},
	}
}

func apiBindingMatchExpressions(state apisv1alpha2.AcceptablePermissionClaimState) *apisv1alpha2.APIBinding {
	return &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cool-something",
		},
		Spec: apisv1alpha2.APIBindingSpec{
			Reference: apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Path: "foo", Name: "bar"}},
			PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
				{
					ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
						PermissionClaim: apisv1alpha2.PermissionClaim{
							GroupResource: apisv1alpha2.GroupResource{
								Group:    "",
								Resource: "configmaps",
							},
							Verbs: []string{"*"},
						},
						Selector: apisv1alpha2.PermissionClaimSelector{
							LabelSelector: metav1.LabelSelector{
								MatchExpressions: []metav1.LabelSelectorRequirement{
									{
										Key:      "env",
										Operator: metav1.LabelSelectorOpIn,
										Values:   []string{"test1", "test2"},
									},
								},
							},
						},
					},
					State: apisv1alpha2.ClaimAccepted,
				},
			},
		},
	}
}

func getAPIExport(_ logicalcluster.Name, _ string) (*apisv1alpha2.APIExport, error) {
	return &apisv1alpha2.APIExport{
		Spec: apisv1alpha2.APIExportSpec{
			PermissionClaims: []apisv1alpha2.PermissionClaim{{
				GroupResource: apisv1alpha2.GroupResource{Resource: "configmaps"},
				Verbs:         []string{"*"},
			}},
		},
	}, nil
}

// claimSelectors returns the claim selection the virtual workspace uses, on top of the given APIExport and APIBindings.
func claimSelectors(
	t *testing.T,
	getAPIExport func(logicalcluster.Name, string) (*apisv1alpha2.APIExport, error),
	getAPIBindings func(logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error),
) apiexport.ClaimSelectors {
	t.Helper()
	reservedAPIs, err := reservedapis.New()
	require.NoError(t, err)
	lookup := apiexport.Lookup{
		GetAPIExport:   getAPIExport,
		GetAPIBindings: getAPIBindings,
	}
	return lookup.ClaimSelectors(reservedAPIs.Reserved)
}

func init() {
	scheme.AddKnownTypes(corev1.SchemeGroupVersion,
		&corev1.ConfigMap{},
	)
}

func toUnstructuredOrDie(obj runtime.Object) *unstructured.Unstructured {
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		panic(err)
	}
	u := &unstructured.Unstructured{Object: raw}

	kinds, _, err := scheme.ObjectKinds(obj)
	if err != nil {
		panic(err)
	}
	if len(kinds) == 0 {
		panic(fmt.Errorf("unable to determine kind for %T", obj))
	}
	u.SetKind(kinds[0].Kind)
	u.SetAPIVersion(kinds[0].GroupVersion().String())

	return u
}

func createAttr(obj runtime.Object, resource schema.GroupVersionResource) admission.Attributes {
	u := toUnstructuredOrDie(obj)

	return admission.NewAttributesRecord(
		u,
		nil,
		u.GroupVersionKind(),
		u.GetNamespace(),
		u.GetName(),
		resource,
		"",
		admission.Create,
		&metav1.CreateOptions{},
		false,
		&user.DefaultInfo{},
	)
}

func updateAttr(obj runtime.Object, resource schema.GroupVersionResource) admission.Attributes {
	u := toUnstructuredOrDie(obj)

	return admission.NewAttributesRecord(
		u,
		u,
		u.GroupVersionKind(),
		u.GetNamespace(),
		u.GetName(),
		resource,
		"",
		admission.Update,
		&metav1.UpdateOptions{},
		false,
		&user.DefaultInfo{},
	)
}

func TestAdmit(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		apidomainKey          string
		resource              schema.GroupVersionResource
		obj                   runtime.Object
		update                bool
		wantLabels            map[string]string
		wantError             string
		getAPIBindingByExport func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error)
	}{
		"valid matchAll": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:     false,
			wantLabels: nil,
			wantError:  "",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchAll(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"valid matchLabels, object without labels": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update: false,
			wantLabels: map[string]string{
				"env": "test",
			},
			wantError: "",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchLabels(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"valid matchLabels, object without labels, update op": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update: true,
			wantLabels: map[string]string{
				"env": "test",
			},
			wantError: "",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchLabels(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"valid matchLabels, object with prior labels": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
					Labels: map[string]string{
						"test": "test",
					},
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update: false,
			wantLabels: map[string]string{
				"env":  "test",
				"test": "test",
			},
			wantError: "",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchLabels(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"valid matchLabels, object with selector label": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
					Labels: map[string]string{
						"env":  "test",
						"test": "test",
					},
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update: false,
			wantLabels: map[string]string{
				"env":  "test",
				"test": "test",
			},
			wantError: "",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchLabels(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"valid matchExpressions": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:     false,
			wantLabels: nil,
			wantError:  "",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchExpressions(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"matchAll with rejected permission claim": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:     false,
			wantLabels: nil,
			wantError:  "",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchAll(apisv1alpha2.ClaimRejected), nil
			},
		},
		"matchLabels with rejected permission claim": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:     false,
			wantLabels: nil,
			wantError:  "",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchLabels(apisv1alpha2.ClaimRejected), nil
			},
		},
		"missing apiDomainKey": {
			apidomainKey: "",
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj:          &corev1.ConfigMap{},
			update:       false,
			wantLabels:   nil,
			wantError:    "error getting valid cluster from context:",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return nil, nil
			},
		},
		"malformed apiDomainKey": {
			apidomainKey: "foo",
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj:          &corev1.ConfigMap{},
			update:       false,
			wantLabels:   nil,
			wantError:    "invalid API domain key",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return nil, nil
			},
		},
		"matchLabels with protected label change": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
					Labels: map[string]string{
						"env": "prod",
					},
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:     false,
			wantLabels: nil,
			wantError:  "protected label env must have value test",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchLabels(apisv1alpha2.ClaimAccepted), nil
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lc, _ := logicalcluster.NewPath(tc.apidomainKey).Name()
			ctx := request.WithCluster(context.Background(), request.Cluster{Name: lc})
			ctx = dynamiccontext.WithAPIDomainKey(ctx, dynamiccontext.APIDomainKey(tc.apidomainKey))

			var attr admission.Attributes
			if tc.update {
				attr = updateAttr(tc.obj, tc.resource)
			} else {
				attr = createAttr(tc.obj, tc.resource)
			}

			sa := &selectorAdmission{claimSelectors: claimSelectors(t, getAPIExport, func(cluster logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error) {
				binding, err := tc.getAPIBindingByExport(cluster.String(), "bar", "foo")
				return []*apisv1alpha2.APIBinding{binding}, err
			})}
			if err := sa.Admit(ctx, attr, nil); err != nil {
				require.Contains(t, err.Error(), tc.wantError)
				return
			}
			if tc.wantError != "" {
				t.Errorf("no error returned but expected: %s", tc.wantError)
			}

			gotLabels := toUnstructuredOrDie(attr.GetObject()).GetLabels()
			if !equality.Semantic.DeepEqual(gotLabels, tc.wantLabels) {
				t.Errorf("unexpected labels:\n%s", cmp.Diff(gotLabels, tc.wantLabels))
			}
		})
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		apidomainKey          string
		resource              schema.GroupVersionResource
		obj                   runtime.Object
		update                bool
		wantError             string
		getAPIBindingByExport func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error)
	}{
		"valid matchAll": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:    false,
			wantError: "",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchAll(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"valid matchLabels with label on the object": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
					Labels: map[string]string{
						"env": "test",
					},
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:    false,
			wantError: "",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchLabels(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"valid matchLabels with label on the object, update op": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
					Labels: map[string]string{
						"env": "test",
					},
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:    true,
			wantError: "",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchLabels(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"rejected permission claim": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:    false,
			wantError: "no accepted permission claim grants the request",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchLabels(apisv1alpha2.ClaimRejected), nil
			},
		},
		"valid matchLabels with selector and additional labels on the object": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
					Labels: map[string]string{
						"env":  "test",
						"test": "test",
					},
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:    false,
			wantError: "",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchLabels(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"valid matchExpressions, first label in selector": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
					Labels: map[string]string{
						"env": "test1",
					},
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:    false,
			wantError: "",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchExpressions(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"valid matchExpressions, second label in selector": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
					Labels: map[string]string{
						"env": "test2",
					},
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:    false,
			wantError: "",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchExpressions(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"missing apiDomainKey": {
			apidomainKey: "",
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj:          &corev1.ConfigMap{},
			update:       false,
			wantError:    "error getting valid cluster from context:",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return nil, nil
			},
		},
		"malformed apiDomainKey": {
			apidomainKey: "foo",
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj:          &corev1.ConfigMap{},
			update:       false,
			wantError:    "invalid API domain key",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return nil, nil
			},
		},
		"matchLabels, object missing labels": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:    false,
			wantError: "object does not match required labels",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchLabels(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"matchLabels, object having different labels": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
					Labels: map[string]string{
						"test": "test",
					},
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:    false,
			wantError: "object does not match required labels",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchLabels(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"matchLabels, object having wrong selector label value": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
					Labels: map[string]string{
						"env": "prod",
					},
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:    false,
			wantError: "object does not match required labels",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchLabels(apisv1alpha2.ClaimAccepted), nil
			},
		},
		"matchExpressions, object having wrong selector label value": {
			apidomainKey: apiDomainKey,
			resource:     corev1.SchemeGroupVersion.WithResource("configmaps"),
			obj: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cool-something",
					Namespace: metav1.NamespaceDefault,
					Labels: map[string]string{
						"env": "prod",
					},
				},
				Data: map[string]string{
					"test": "test",
				},
			},
			update:    false,
			wantError: "object does not match required labels",
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return apiBindingMatchExpressions(apisv1alpha2.ClaimAccepted), nil
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lc, _ := logicalcluster.NewPath(tc.apidomainKey).Name()
			ctx := request.WithCluster(context.Background(), request.Cluster{Name: lc})
			ctx = dynamiccontext.WithAPIDomainKey(ctx, dynamiccontext.APIDomainKey(tc.apidomainKey))

			var attr admission.Attributes
			if tc.update {
				attr = updateAttr(tc.obj, tc.resource)
			} else {
				attr = createAttr(tc.obj, tc.resource)
			}

			sa := &selectorAdmission{claimSelectors: claimSelectors(t, getAPIExport, func(cluster logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error) {
				binding, err := tc.getAPIBindingByExport(cluster.String(), "bar", "foo")
				return []*apisv1alpha2.APIBinding{binding}, err
			})}
			if err := sa.Validate(ctx, attr, nil); err != nil {
				require.Contains(t, err.Error(), tc.wantError)
				return
			}
			if tc.wantError != "" {
				t.Errorf("no error returned but expected: %s", tc.wantError)
			}
		})
	}
}

// TestSelectorAdmission_severalBindings validates that a write is admitted by a claim that both grants its verb and selects the object.
func TestSelectorAdmission_severalBindings(t *testing.T) {
	t.Parallel()

	withVerbs := func(name string, binding *apisv1alpha2.APIBinding, verbs ...string) *apisv1alpha2.APIBinding {
		binding.Name = name
		binding.Spec.PermissionClaims[0].Verbs = verbs
		return binding
	}
	selected := map[string]string{"env": "test"}
	all, some := apiBindingMatchAll, apiBindingMatchLabels

	cases := map[string]struct {
		bindings   []*apisv1alpha2.APIBinding
		attr       func(runtime.Object, schema.GroupVersionResource) admission.Attributes
		labels     map[string]string
		verb       string
		wantLabels map[string]string
		wantError  string
	}{
		"create on all objects gets no labels of the read claim": {
			bindings: []*apisv1alpha2.APIBinding{
				withVerbs("a", all(apisv1alpha2.ClaimAccepted), "create"),
				withVerbs("b", some(apisv1alpha2.ClaimAccepted), "get", "list", "watch"),
			},
			attr: createAttr,
			verb: "create",
		},
		"update of selected objects is not widened by create on all objects": {
			bindings: []*apisv1alpha2.APIBinding{
				withVerbs("a", all(apisv1alpha2.ClaimAccepted), "create"),
				withVerbs("b", some(apisv1alpha2.ClaimAccepted), "update"),
			},
			attr:      updateAttr,
			labels:    map[string]string{"env": "prod"},
			verb:      "update",
			wantError: "protected label env must have value test",
		},
		"patch needs a claim for patch": {
			bindings: []*apisv1alpha2.APIBinding{
				withVerbs("a", all(apisv1alpha2.ClaimAccepted), "update"),
				withVerbs("b", some(apisv1alpha2.ClaimAccepted), "get"),
			},
			attr:      updateAttr,
			verb:      "patch",
			wantError: "no accepted permission claim grants the request",
		},
		"server-side apply creating an object needs a claim for create": {
			bindings: []*apisv1alpha2.APIBinding{
				withVerbs("a", all(apisv1alpha2.ClaimAccepted), "patch"),
				withVerbs("b", some(apisv1alpha2.ClaimAccepted), "get"),
			},
			attr:      createAttr,
			verb:      "patch",
			wantError: "no accepted permission claim grants the request",
		},
		"delete of selected objects is not widened by create on all objects": {
			bindings: []*apisv1alpha2.APIBinding{
				withVerbs("a", all(apisv1alpha2.ClaimAccepted), "create"),
				withVerbs("b", some(apisv1alpha2.ClaimAccepted), "delete"),
			},
			attr:      deleteAttr,
			verb:      "delete",
			wantError: "object does not match required labels",
		},
		"delete of a selected object": {
			bindings: []*apisv1alpha2.APIBinding{
				withVerbs("a", all(apisv1alpha2.ClaimAccepted), "create"),
				withVerbs("b", some(apisv1alpha2.ClaimAccepted), "delete"),
			},
			attr:       deleteAttr,
			labels:     selected,
			verb:       "delete",
			wantLabels: selected,
		},
		"either claim granting the verb is enough": {
			bindings: []*apisv1alpha2.APIBinding{
				withVerbs("a", some(apisv1alpha2.ClaimAccepted), "create"),
				withVerbs("b", apiBindingMatchExpressions(apisv1alpha2.ClaimAccepted), "create"),
			},
			attr:       createAttr,
			labels:     map[string]string{"env": "test1"},
			verb:       "create",
			wantLabels: map[string]string{"env": "test1"},
		},
	}

	for title, cas := range cases {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, reversed %v", title, reverse), func(t *testing.T) {
				t.Parallel()

				bindings := slices.Clone(cas.bindings)
				if reverse {
					slices.Reverse(bindings)
				}
				sa := &selectorAdmission{claimSelectors: claimSelectors(t, getAPIExport, func(logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error) {
					return bindings, nil
				})}
				attr := cas.attr(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "object", Namespace: "default", Labels: maps.Clone(cas.labels)}}, corev1.SchemeGroupVersion.WithResource("configmaps"))
				ctx := request.WithCluster(t.Context(), request.Cluster{Name: "consumer"})
				ctx = dynamiccontext.WithAPIDomainKey(ctx, apiDomainKey)
				ctx = request.WithRequestInfo(ctx, &request.RequestInfo{Verb: cas.verb})

				err := sa.Admit(ctx, attr, nil)
				if err == nil {
					err = sa.Validate(ctx, attr, nil)
				}
				if cas.wantError != "" {
					require.ErrorContains(t, err, cas.wantError)
					return
				}
				require.NoError(t, err)
				obj := attr.GetObject()
				if obj == nil {
					obj = attr.GetOldObject()
				}
				require.Equal(t, cas.wantLabels, toUnstructuredOrDie(obj).GetLabels())
			})
		}
	}
}

// TestSelectorAdmission_identity validates that a write is only admitted by a claim for the identity the request is stored with.
func TestSelectorAdmission_identity(t *testing.T) {
	t.Parallel()

	cowboys := schema.GroupVersionResource{Group: "wildwest.dev", Version: "v1alpha1", Resource: "cowboys"}
	claim := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{Group: cowboys.Group, Resource: cowboys.Resource},
		IdentityHash:  "a",
		Verbs:         []string{"create"},
	}
	binding := &apisv1alpha2.APIBinding{Spec: apisv1alpha2.APIBindingSpec{
		Reference: apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Path: "foo", Name: "bar"}},
		PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{{
			ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{PermissionClaim: claim, Selector: apisv1alpha2.PermissionClaimSelector{MatchAll: true}},
			State:                 apisv1alpha2.ClaimAccepted,
		}},
	}}

	cases := map[string]struct {
		identity  string
		wantError string
	}{
		"identity of the claim": {identity: "a"},
		// Locks in that a create dispatched to the storage of one identity is not admitted by the claim for another.
		"identity of another claim":                   {identity: "b", wantError: "no accepted permission claim grants the request"},
		"no identity for an API that is not reserved": {wantError: "not a reserved API"},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			sa := &selectorAdmission{claimSelectors: claimSelectors(t,
				func(logicalcluster.Name, string) (*apisv1alpha2.APIExport, error) {
					return &apisv1alpha2.APIExport{Spec: apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{claim}}}, nil
				},
				func(logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error) {
					return []*apisv1alpha2.APIBinding{binding}, nil
				},
			)}
			attr := createAttr(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "object", Namespace: "default"}}, cowboys)
			ctx := request.WithCluster(t.Context(), request.Cluster{Name: "consumer"})
			ctx = dynamiccontext.WithAPIDomainKey(ctx, apiDomainKey)
			ctx = request.WithRequestInfo(ctx, &request.RequestInfo{Verb: "create"})
			if cas.identity != "" {
				ctx = apiexport.WithDispatch(ctx, apiexport.Dispatch{IdentityHash: cas.identity})
			}

			err := sa.Admit(ctx, attr, nil)
			if err == nil {
				err = sa.Validate(ctx, attr, nil)
			}
			if cas.wantError != "" {
				require.ErrorContains(t, err, cas.wantError)
				return
			}
			require.NoError(t, err)
		})
	}
}

func deleteAttr(obj runtime.Object, resource schema.GroupVersionResource) admission.Attributes {
	u := toUnstructuredOrDie(obj)

	return admission.NewAttributesRecord(
		nil,
		u,
		u.GroupVersionKind(),
		u.GetNamespace(),
		u.GetName(),
		resource,
		"",
		admission.Delete,
		&metav1.DeleteOptions{},
		false,
		&user.DefaultInfo{},
	)
}
