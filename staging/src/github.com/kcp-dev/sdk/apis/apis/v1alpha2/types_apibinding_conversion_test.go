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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
)

func TestConvertV1Alpha1APIBinding(t *testing.T) {
	t.Parallel()
	testcases := []apisv1alpha1.APIBinding{
		{
			Spec: apisv1alpha1.APIBindingSpec{},
		},
		{
			Spec: apisv1alpha1.APIBindingSpec{
				Reference: apisv1alpha1.BindingReference{
					Export: &apisv1alpha1.ExportBindingReference{
						Path: "foo",
						Name: "bar",
					},
				},
			},
		},
		{
			Spec: apisv1alpha1.APIBindingSpec{
				Reference: apisv1alpha1.BindingReference{
					Export: &apisv1alpha1.ExportBindingReference{
						Path: "foo",
						Name: "bar",
					},
				},
				PermissionClaims: []apisv1alpha1.AcceptablePermissionClaim{{
					PermissionClaim: apisv1alpha1.PermissionClaim{
						GroupResource: apisv1alpha1.GroupResource{
							Resource: "configmaps",
						},
						All: true,
					},
					State: apisv1alpha1.ClaimAccepted,
				}},
			},
		},
		{
			Spec: apisv1alpha1.APIBindingSpec{
				Reference: apisv1alpha1.BindingReference{
					Export: &apisv1alpha1.ExportBindingReference{
						Path: "foo",
						Name: "bar",
					},
				},
				PermissionClaims: []apisv1alpha1.AcceptablePermissionClaim{{
					PermissionClaim: apisv1alpha1.PermissionClaim{
						GroupResource: apisv1alpha1.GroupResource{
							Resource: "configmaps",
						},
						ResourceSelector: []apisv1alpha1.ResourceSelector{
							{
								Name:      "test",
								Namespace: "default",
							},
						},
					},
					State: apisv1alpha1.ClaimAccepted,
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
				t.Fatalf("Failed to convert v1alpha1 to v1alpha2: %v", err)
			}

			v1, err := scheme.ConvertToVersion(v2, apisv1alpha1.SchemeGroupVersion)
			if err != nil {
				t.Fatalf("Failed to convert v1alpha2 back to v1alpha1: %v", err)
			}

			v1.GetObjectKind().SetGroupVersionKind(testcase.GroupVersionKind())

			if changes := cmp.Diff(&testcase, v1); changes != "" {
				t.Fatalf("unexpected diff:\n%s", changes)
			}
		})
	}
}

func TestConvertV1Alpha2APIBindings(t *testing.T) {
	t.Parallel()
	testcases := []APIBinding{
		{
			Spec: APIBindingSpec{},
		},
		{
			Spec: APIBindingSpec{
				Reference: BindingReference{
					Export: &ExportBindingReference{
						Path: "foo",
						Name: "bar",
					},
				},
			},
		},
		{
			Spec: APIBindingSpec{
				Reference: BindingReference{
					Export: &ExportBindingReference{
						Path: "foo",
						Name: "bar",
					},
				},
				PermissionClaims: []AcceptablePermissionClaim{{
					ScopedPermissionClaim: ScopedPermissionClaim{
						PermissionClaim: PermissionClaim{
							GroupResource: GroupResource{
								Resource: "configmaps",
							},
							Verbs: []string{"get"},
						},
						Selector: PermissionClaimSelector{
							MatchAll: true,
						},
					},
					State: ClaimAccepted,
				}},
			},
		},
		{
			Spec: APIBindingSpec{
				Reference: BindingReference{
					Export: &ExportBindingReference{
						Path: "foo",
						Name: "bar",
					},
				},
				PermissionClaims: []AcceptablePermissionClaim{{
					ScopedPermissionClaim: ScopedPermissionClaim{
						PermissionClaim: PermissionClaim{
							GroupResource: GroupResource{
								Resource: "configmaps",
							},
							Verbs: []string{"get"},
						},
						Selector: PermissionClaimSelector{
							LabelSelector: metav1.LabelSelector{
								MatchLabels: map[string]string{
									"test": "label",
								},
							},
						},
					},
					State: ClaimAccepted,
				}},
			},
		},
		{
			Spec: APIBindingSpec{
				Reference: BindingReference{
					Export: &ExportBindingReference{
						Path: "foo",
						Name: "bar",
					},
				},
				PermissionClaims: []AcceptablePermissionClaim{{
					ScopedPermissionClaim: ScopedPermissionClaim{
						PermissionClaim: PermissionClaim{
							GroupResource: GroupResource{
								Resource: "configmaps",
							},
							Verbs: []string{"get"},
						},
						Selector: PermissionClaimSelector{
							LabelSelector: metav1.LabelSelector{
								MatchExpressions: []metav1.LabelSelectorRequirement{
									{
										Key:      "test",
										Operator: metav1.LabelSelectorOpIn,
										Values:   []string{"expression"},
									},
								},
							},
						},
					},
					State: ClaimAccepted,
				}},
			},
		},
		{
			Spec: APIBindingSpec{
				Reference: BindingReference{
					Export: &ExportBindingReference{
						Path: "foo",
						Name: "bar",
					},
				},
				DeletionPolicy: APIBindingDeletionPolicyWaitForSuccessor,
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
			v2obj := v2.(*APIBinding)
			delete(v2obj.Annotations, PermissionClaimsV1Alpha1Annotation)
			if len(v2obj.Annotations) == 0 {
				v2obj.Annotations = nil
			}

			v2.GetObjectKind().SetGroupVersionKind(testcase.GroupVersionKind())

			if changes := cmp.Diff(&testcase, v2); changes != "" {
				t.Fatalf("unexpected diff:\n%s", changes)
			}
		})
	}
}

// TestConvertV1Alpha2APIBindingToValidV1Alpha1PermissionClaims makes sure that every PermissionClaim of an APIBinding
// that is read as v1alpha1 satisfies the v1alpha1 validation rule ("exactly one of all and resourceSelector"), also
// for a label selector claim and for a binding that never was a v1alpha1 object, which has no annotation that retains
// All and ResourceSelector.
func TestConvertV1Alpha2APIBindingToValidV1Alpha1PermissionClaims(t *testing.T) {
	t.Parallel()

	labelSelector := PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"test": "label"}}}
	claim := func(resource string, selector PermissionClaimSelector, verbs ...string) ScopedPermissionClaim {
		if len(verbs) == 0 {
			verbs = []string{"*"}
		}
		return ScopedPermissionClaim{
			PermissionClaim: PermissionClaim{GroupResource: GroupResource{Resource: resource}, Verbs: verbs},
			Selector:        selector,
		}
	}
	binding := &APIBinding{
		Spec: APIBindingSpec{
			Reference: BindingReference{Export: &ExportBindingReference{Path: "foo", Name: "bar"}},
			PermissionClaims: []AcceptablePermissionClaim{
				{ScopedPermissionClaim: claim("configmaps", labelSelector, "get", "list"), State: ClaimAccepted},
				{ScopedPermissionClaim: claim("secrets", PermissionClaimSelector{MatchAll: true}), State: ClaimAccepted},
			},
		},
		Status: APIBindingStatus{
			AppliedPermissionClaims: []ScopedPermissionClaim{claim("configmaps", labelSelector, "get", "list"), claim("secrets", PermissionClaimSelector{MatchAll: true})},
			ExportPermissionClaims:  []PermissionClaim{{GroupResource: GroupResource{Resource: "configmaps"}, Verbs: []string{"get"}}},
		},
	}

	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := apisv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	converted, err := scheme.ConvertToVersion(binding.DeepCopy(), apisv1alpha1.SchemeGroupVersion)
	if err != nil {
		t.Fatalf("Failed to convert v1alpha2 to v1alpha1: %v", err)
	}
	v1, ok := converted.(*apisv1alpha1.APIBinding)
	if !ok {
		t.Fatalf("unexpected type %T", converted)
	}

	claims := make([]apisv1alpha1.PermissionClaim, 0, 5)
	for _, apc := range v1.Spec.PermissionClaims {
		claims = append(claims, apc.PermissionClaim)
	}
	claims = append(claims, v1.Status.AppliedPermissionClaims...)
	claims = append(claims, v1.Status.ExportPermissionClaims...)
	if len(claims) != 5 {
		t.Fatalf("expected 5 claims, got %d", len(claims))
	}
	for _, pc := range claims {
		if pc.All == (len(pc.ResourceSelector) > 0) {
			t.Errorf("claim on %s must have exactly one of all and resourceSelector: all=%v resourceSelector=%v", pc.Resource, pc.All, pc.ResourceSelector)
		}
	}

	// The label selector is not lost by the default.
	back, err := scheme.ConvertToVersion(v1, SchemeGroupVersion)
	if err != nil {
		t.Fatalf("Failed to convert v1alpha1 back to v1alpha2: %v", err)
	}
	back.GetObjectKind().SetGroupVersionKind(binding.GroupVersionKind())
	if changes := cmp.Diff(binding.Spec, back.(*APIBinding).Spec); changes != "" {
		t.Fatalf("unexpected spec diff after the round trip:\n%s", changes)
	}
	if changes := cmp.Diff(binding.Status.AppliedPermissionClaims, back.(*APIBinding).Status.AppliedPermissionClaims); changes != "" {
		t.Fatalf("unexpected applied claims diff after the round trip:\n%s", changes)
	}
	if changes := cmp.Diff(binding.Status.ExportPermissionClaims, back.(*APIBinding).Status.ExportPermissionClaims); changes != "" {
		t.Fatalf("unexpected export claims diff after the round trip:\n%s", changes)
	}

	// Pin what happens when a v1alpha1 writer drops the annotations that carry the v1alpha2 claims: the defaulted
	// claim on All comes back as a match-all claim with all verbs. Before the default, that write was rejected by the
	// v1alpha1 validation rule instead.
	stripped := v1.DeepCopy()
	stripped.Annotations = nil
	widened, err := scheme.ConvertToVersion(stripped, SchemeGroupVersion)
	if err != nil {
		t.Fatalf("Failed to convert v1alpha1 without annotations to v1alpha2: %v", err)
	}
	got := widened.(*APIBinding).Spec.PermissionClaims[0]
	if !got.Selector.MatchAll || len(got.Selector.MatchLabels) != 0 || !cmp.Equal(got.Verbs, []string{"*"}) {
		t.Fatalf("expected the claim without annotations to read as match-all with all verbs, got %+v", got)
	}
}
