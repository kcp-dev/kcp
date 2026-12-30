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

package permissionclaim

import (
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/apis/v1alpha2/permissionclaims"
	conditionsv1alpha1 "github.com/kcp-dev/sdk/apis/third_party/conditions/apis/conditions/v1alpha1"
)

func TestLabeler_LabelsFor_deletingAPIBinding(t *testing.T) {
	t.Parallel()

	secrets := schema.GroupResource{Group: "", Resource: "secrets"}
	claim := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{Group: secrets.Group, Resource: secrets.Resource},
		Verbs:         []string{"*"},
	}
	export := &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "stealer",
			Annotations: map[string]string{logicalcluster.AnnotationKey: "provider"},
		},
		Spec: apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{claim}},
	}
	newBinding := func(deleting, applied bool, condition *conditionsv1alpha1.Condition) *apisv1alpha2.APIBinding {
		b := &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "stealer",
				Annotations: map[string]string{logicalcluster.AnnotationKey: "consumer"},
			},
			Spec: apisv1alpha2.APIBindingSpec{
				Reference: apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Path: "root:provider", Name: "stealer"}},
				PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{{
					ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
						PermissionClaim: claim,
						Selector:        apisv1alpha2.PermissionClaimSelector{MatchAll: true},
					},
					State: apisv1alpha2.ClaimAccepted,
				}},
			},
		}
		if deleting {
			now := metav1.Now()
			b.DeletionTimestamp = &now
			b.Finalizers = []string{"apis.kcp.io/apibinding-finalizer"}
		}
		if applied {
			b.Status.AppliedPermissionClaims = []apisv1alpha2.ScopedPermissionClaim{b.Spec.PermissionClaims[0].ScopedPermissionClaim}
		}
		if condition != nil {
			b.Status.Conditions = conditionsv1alpha1.Conditions{*condition}
		}
		return b
	}

	expectedKey, expectedValue, err := permissionclaims.ToLabelKeyAndValue(logicalcluster.From(export), export.Name, claim)
	require.NoError(t, err)

	resourcesDeleted := func(status corev1.ConditionStatus, reason string) *conditionsv1alpha1.Condition {
		return &conditionsv1alpha1.Condition{Type: apisv1alpha2.BindingResourceDeleteSuccess, Status: status, Reason: reason}
	}
	labeled := map[string]string{expectedKey: expectedValue}

	for name, tc := range map[string]struct {
		deleting, applied bool
		condition         *conditionsv1alpha1.Condition
		want              map[string]string
	}{
		"live binding labels the claimed resource": {
			want: labeled,
		},
		"deleting binding keeps its applied claims at first": {
			deleting: true,
			applied:  true,
			want:     labeled,
		},
		"deleting binding keeps its applied claims for the finalizers": {
			deleting:  true,
			applied:   true,
			condition: resourcesDeleted(corev1.ConditionFalse, "SomeFinalizersRemain"),
			want:      labeled,
		},
		"deleting binding gets no new claims": {
			deleting: true,
			want:     map[string]string{},
		},
		"claims are withdrawn once the bound resources are gone": {
			deleting:  true,
			applied:   true,
			condition: resourcesDeleted(corev1.ConditionFalse, LabelsRemainReason),
			want:      map[string]string{},
		},
		"claims stay withdrawn when the deletion is done": {
			deleting:  true,
			applied:   true,
			condition: resourcesDeleted(corev1.ConditionTrue, ""),
			want:      map[string]string{},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			binding := newBinding(tc.deleting, tc.applied, tc.condition)
			l := &Labeler{
				listAPIBindingsAcceptingClaimedGroupResource: func(logicalcluster.Name, schema.GroupResource) ([]*apisv1alpha2.APIBinding, error) {
					return []*apisv1alpha2.APIBinding{binding}, nil
				},
				getAPIBinding: func(logicalcluster.Name, string) (*apisv1alpha2.APIBinding, error) { return binding, nil },
				getAPIExport:  func(logicalcluster.Path, string) (*apisv1alpha2.APIExport, error) { return export, nil },
			}

			got, err := l.LabelsFor(t.Context(), logicalcluster.Name("consumer"), secrets, "db-credentials", nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestLabeler_LabelsFor_readVerbs(t *testing.T) {
	t.Parallel()

	const claimed, noList, noWatch = "claimed", "no-list", "no-watch"
	secrets := schema.GroupResource{Resource: "secrets"}
	apiBindings := schema.GroupResource{Group: "apis.kcp.io", Resource: "apibindings"}
	readable := map[string]string{"readable": "yes"}

	type accepted struct {
		verbs    []string
		selector map[string]string
	}
	cases := map[string]struct {
		resource schema.GroupResource
		name     string
		exported []string
		accepted []accepted
		labels   map[string]string
		expected []string
	}{
		"list and watch allowed": {
			resource: secrets,
			exported: []string{"*"},
			accepted: []accepted{
				{
					verbs: []string{"get", "list", "watch"},
				},
			},
			expected: []string{claimed},
		},
		"wildcard on both sides": {
			resource: secrets,
			exported: []string{"*"},
			accepted: []accepted{
				{
					verbs: []string{"*"},
				},
			},
			expected: []string{claimed},
		},
		"only create accepted": {
			resource: secrets,
			exported: []string{"*"},
			accepted: []accepted{
				{
					verbs: []string{"create"},
				},
			},
			expected: []string{claimed, noList, noWatch},
		},
		"only create exported": {
			resource: secrets,
			exported: []string{"create"},
			accepted: []accepted{
				{
					verbs: []string{"*"},
				},
			},
			expected: []string{claimed, noList, noWatch},
		},
		"only list accepted": {
			resource: secrets,
			exported: []string{"*"},
			accepted: []accepted{
				{
					verbs: []string{"list"},
				},
			},
			expected: []string{claimed, noWatch},
		},
		"only watch accepted": {
			resource: secrets,
			exported: []string{"*"},
			accepted: []accepted{
				{
					verbs: []string{"watch"},
				},
			},
			expected: []string{claimed, noList},
		},
		"no verb in common": {
			resource: secrets,
			exported: []string{"create"},
			accepted: []accepted{
				{
					verbs: []string{"list"},
				},
			},
		},
		"not exported": {
			resource: secrets,
			accepted: []accepted{
				{
					verbs: []string{"*"},
				},
			},
		},
		"create all, read selected, match": {
			resource: secrets,
			exported: []string{"*"},
			accepted: []accepted{
				{
					verbs: []string{"create"},
				},
				{
					verbs:    []string{"list", "watch"},
					selector: readable,
				},
			},
			labels:   readable,
			expected: []string{claimed},
		},
		"read selected, create all, match": {
			resource: secrets,
			exported: []string{"*"},
			accepted: []accepted{
				{
					verbs:    []string{"list", "watch"},
					selector: readable,
				},
				{
					verbs: []string{"create"},
				},
			},
			labels:   readable,
			expected: []string{claimed},
		},
		"create all, read selected, no match": {
			resource: secrets,
			exported: []string{"*"},
			accepted: []accepted{
				{
					verbs: []string{"create"},
				},
				{
					verbs:    []string{"list", "watch"},
					selector: readable,
				},
			},
			expected: []string{claimed, noList, noWatch},
		},
		"read selected, create all, no match": {
			resource: secrets,
			exported: []string{"*"},
			accepted: []accepted{
				{
					verbs:    []string{"list", "watch"},
					selector: readable,
				},
				{
					verbs: []string{"create"},
				},
			},
			expected: []string{claimed, noList, noWatch},
		},
		// Lock in that the APIBinding to the APIExport stays readable whatever the claims allow.
		"own binding": {
			resource: apiBindings,
			name:     "own",
			exported: []string{"*"},
			accepted: []accepted{
				{
					verbs: []string{"create"},
				},
			},
			expected: []string{claimed},
		},
		"unrelated binding": {
			resource: apiBindings,
			name:     "unrelated",
			exported: []string{"*"},
			accepted: []accepted{
				{
					verbs: []string{"create"},
				},
			},
			expected: []string{claimed, noList, noWatch},
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			claim := apisv1alpha2.PermissionClaim{GroupResource: apisv1alpha2.GroupResource{Group: cas.resource.Group, Resource: cas.resource.Resource}}
			exports := map[string]*apisv1alpha2.APIExport{}
			for _, name := range []string{"export", "other"} {
				exports[name] = &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{logicalcluster.AnnotationKey: "provider"}},
				}
			}
			if cas.exported != nil {
				exportedClaim := claim
				exportedClaim.Verbs = cas.exported
				exports["export"].Spec.PermissionClaims = []apisv1alpha2.PermissionClaim{exportedClaim}
			}
			bindingTo := func(name string) *apisv1alpha2.APIBinding {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{logicalcluster.AnnotationKey: "consumer"}},
					Spec:       apisv1alpha2.APIBindingSpec{Reference: apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Path: "root:provider", Name: name}}},
				}
			}
			bindings := make([]*apisv1alpha2.APIBinding, 0, len(cas.accepted))
			for _, accepted := range cas.accepted {
				acceptedClaim := claim
				acceptedClaim.Verbs = accepted.verbs
				binding := bindingTo("export")
				binding.Spec.PermissionClaims = []apisv1alpha2.AcceptablePermissionClaim{{
					ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
						PermissionClaim: acceptedClaim,
						Selector: apisv1alpha2.PermissionClaimSelector{
							MatchAll:      accepted.selector == nil,
							LabelSelector: metav1.LabelSelector{MatchLabels: accepted.selector},
						},
					},
					State: apisv1alpha2.ClaimAccepted,
				}}
				bindings = append(bindings, binding)
			}
			labeler := &Labeler{
				listAPIBindingsAcceptingClaimedGroupResource: func(logicalcluster.Name, schema.GroupResource) ([]*apisv1alpha2.APIBinding, error) {
					return bindings, nil
				},
				getAPIBinding: func(_ logicalcluster.Name, name string) (*apisv1alpha2.APIBinding, error) {
					if name == "own" {
						return bindingTo("export"), nil
					}
					return bindingTo("other"), nil
				},
				getAPIExport: func(_ logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error) { return exports[name], nil },
			}

			labels, err := labeler.LabelsFor(t.Context(), "consumer", cas.resource, cas.name, cas.labels)
			require.NoError(t, err)

			claimKey, _, err := permissionclaims.ToLabelKeyAndValue("provider", "export", claim)
			require.NoError(t, err)
			var got []string
			for name, key := range map[string]string{claimed: claimKey, noList: permissionclaims.ToNoListLabelKey(claimKey), noWatch: permissionclaims.ToNoWatchLabelKey(claimKey)} {
				if _, found := labels[key]; found {
					got = append(got, name)
				}
			}
			require.ElementsMatch(t, cas.expected, got)
			require.Empty(t, validation.ValidateLabels(labels, field.NewPath("labels")))
		})
	}
}

// TestLabeler_LabelsFor_identity validates that a claim for an identity only labels objects of a resource the cluster binds with that identity.
func TestLabeler_LabelsFor_identity(t *testing.T) {
	t.Parallel()

	cowboys := schema.GroupResource{Group: "wildwest.dev", Resource: "cowboys"}
	claimFor := func(identity string) apisv1alpha2.PermissionClaim {
		return apisv1alpha2.PermissionClaim{
			GroupResource: apisv1alpha2.GroupResource{Group: cowboys.Group, Resource: cowboys.Resource},
			IdentityHash:  identity,
			Verbs:         []string{"*"},
		}
	}
	valueFor := func(identity string) string {
		_, value, err := permissionclaims.ToLabelKeyAndValue("provider", "claimer", claimFor(identity))
		require.NoError(t, err)
		return value
	}
	key, _, err := permissionclaims.ToLabelKeyAndValue("provider", "claimer", claimFor("a"))
	require.NoError(t, err)

	cases := map[string]struct {
		bound    string
		reserved bool
		exported string
		accepted []string
		expected map[string]string
	}{
		"claim for the identity the resource is bound with": {
			bound:    "a",
			exported: "a",
			accepted: []string{"a"},
			expected: map[string]string{key: valueFor("a")},
		},
		// Locks in that an object stored with one identity is not labeled for the claim of another the APIExport changed to.
		"claim for another identity than the resource is bound with": {
			bound:    "a",
			exported: "b",
			accepted: []string{"a", "b"},
			expected: map[string]string{},
		},
		"claim for an identity and a resource that is not bound": {
			exported: "a",
			accepted: []string{"a"},
			expected: map[string]string{},
		},
		"claim for an identity and a reserved API that is not bound": {
			reserved: true,
			exported: "a",
			accepted: []string{"a"},
			expected: map[string]string{key: valueFor("a")},
		},
		"claim for another identity than a reserved API is bound with": {
			bound:    "a",
			reserved: true,
			exported: "b",
			accepted: []string{"b"},
			expected: map[string]string{},
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			claimer := &apisv1alpha2.APIBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name: "claimer",
					Annotations: map[string]string{
						logicalcluster.AnnotationKey: "consumer",
					},
				},
				Spec: apisv1alpha2.APIBindingSpec{
					Reference: apisv1alpha2.BindingReference{
						Export: &apisv1alpha2.ExportBindingReference{
							Path: "root:provider",
							Name: "claimer",
						},
					},
				},
			}
			for _, identity := range cas.accepted {
				claimer.Spec.PermissionClaims = append(claimer.Spec.PermissionClaims, apisv1alpha2.AcceptablePermissionClaim{
					ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
						PermissionClaim: claimFor(identity),
						Selector:        apisv1alpha2.PermissionClaimSelector{MatchAll: true},
					},
					State: apisv1alpha2.ClaimAccepted,
				})
			}
			bindings := []*apisv1alpha2.APIBinding{claimer}
			if cas.bound != "" {
				bindings = append(bindings, &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "cowboys"},
					Status: apisv1alpha2.APIBindingStatus{BoundResources: []apisv1alpha2.BoundAPIResource{{
						Group:    cowboys.Group,
						Resource: cowboys.Resource,
						Schema:   apisv1alpha2.BoundAPIResourceSchema{IdentityHash: cas.bound},
					}}},
				})
			}
			labeler := &Labeler{
				listAPIBindingsAcceptingClaimedGroupResource: func(logicalcluster.Name, schema.GroupResource) ([]*apisv1alpha2.APIBinding, error) {
					return []*apisv1alpha2.APIBinding{claimer}, nil
				},
				listAPIBindings: func(logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error) { return bindings, nil },
				reserved:        func(schema.GroupResource) bool { return cas.reserved },
				getAPIExport: func(logicalcluster.Path, string) (*apisv1alpha2.APIExport, error) {
					return &apisv1alpha2.APIExport{
						ObjectMeta: metav1.ObjectMeta{
							Name: "claimer",
							Annotations: map[string]string{
								logicalcluster.AnnotationKey: "provider",
							},
						},
						Spec: apisv1alpha2.APIExportSpec{
							PermissionClaims: []apisv1alpha2.PermissionClaim{claimFor(cas.exported)},
						},
					}, nil
				},
			}

			labels, err := labeler.LabelsFor(t.Context(), "consumer", cowboys, "woody", nil)
			require.NoError(t, err)
			require.Equal(t, cas.expected, labels)
		})
	}
}

func TestAllowedVerbs(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		accepted, exported, expected []string
	}{
		"both name verbs":   {[]string{"get", "list"}, []string{"list", "watch"}, []string{"list"}},
		"nothing in common": {[]string{"get"}, []string{"create"}, nil},
		"exported wildcard": {[]string{"get", "list"}, []string{"*"}, []string{"get", "list"}},
		"accepted wildcard": {[]string{"*"}, []string{"create"}, []string{"create"}},
		"both wildcard":     {[]string{"*"}, []string{"*"}, []string{"*"}},
		"nothing exported":  {[]string{"*"}, nil, nil},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, sets.New(cas.expected...), AllowedVerbs(cas.accepted, cas.exported))
		})
	}
}
