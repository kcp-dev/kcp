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

package authorizer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	conditionsv1alpha1 "github.com/kcp-dev/sdk/apis/third_party/conditions/apis/conditions/v1alpha1"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"

	"github.com/kcp-dev/kcp/pkg/virtual/apiexport/controllers/apireconciler"
)

// TestMaximalPermissionPolicyAuthorizer_dispatched validates that the maximal permission policy
// of the identity a request is served with decides, not the one the APIExport claims by now.
func TestMaximalPermissionPolicyAuthorizer_dispatched(t *testing.T) {
	t.Parallel()

	claiming := func(identities ...string) *apisv1alpha2.APIExport {
		export := &apisv1alpha2.APIExport{ObjectMeta: metav1.ObjectMeta{Name: "claimer"}}
		for _, identity := range identities {
			export.Spec.PermissionClaims = append(export.Spec.PermissionClaims, apisv1alpha2.PermissionClaim{
				GroupResource: apisv1alpha2.GroupResource{Group: "wildwest.dev", Resource: "cowboys"},
				IdentityHash:  identity,
			})
		}
		return export
	}
	claimOf := func(identity string) *apireconciler.Dispatch {
		return &apireconciler.Dispatch{
			IdentityHash:        identity,
			Claimed:             true,
			ClaimedIdentityHash: identity,
		}
	}

	cases := map[string]struct {
		export   *apisv1alpha2.APIExport
		dispatch *apireconciler.Dispatch
		expected authorizer.Decision
	}{
		"not dispatched, claimed identity allows":  {export: claiming("allowing"), expected: authorizer.DecisionAllow},
		"not dispatched, claimed identity denies":  {export: claiming("denying"), expected: authorizer.DecisionNoOpinion},
		"dispatched to the identity still claimed": {export: claiming("allowing"), dispatch: claimOf("allowing"), expected: authorizer.DecisionAllow},
		// Locks in that changing the claim to an identity that allows the caller does not open the API still served with the former identity.
		"dispatched to a denying identity, claim changed to an allowing one": {export: claiming("allowing"), dispatch: claimOf("denying"), expected: authorizer.DecisionNoOpinion},
		"dispatched to a denying identity, claim removed":                    {export: claiming(), dispatch: claimOf("denying"), expected: authorizer.DecisionNoOpinion},
		"dispatched to an API the export did not claim":                      {export: claiming("denying"), dispatch: &apireconciler.Dispatch{IdentityHash: "own"}, expected: authorizer.DecisionAllow},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			auth := &maximalPermissionAuthorizer{
				getAPIExport: func(string, string) (*apisv1alpha2.APIExport, error) { return cas.export, nil },
				getAPIExportsByIdentity: func(identityHash string) ([]*apisv1alpha2.APIExport, error) {
					return []*apisv1alpha2.APIExport{{
						ObjectMeta: metav1.ObjectMeta{
							Name:        identityHash,
							Annotations: map[string]string{logicalcluster.AnnotationKey: identityHash},
						},
						Spec: apisv1alpha2.APIExportSpec{
							MaximalPermissionPolicy: &apisv1alpha2.MaximalPermissionPolicy{Local: &apisv1alpha2.LocalAPIExportPolicy{}},
						},
						Status: apisv1alpha2.APIExportStatus{
							Conditions: conditionsv1alpha1.Conditions{{Type: apisv1alpha2.APIExportIdentityValid, Status: corev1.ConditionTrue}},
						},
					}}, nil
				},
				newDeepSARAuthorizer: func(clusterName logicalcluster.Name) (authorizer.Authorizer, error) {
					return authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
						if clusterName == "allowing" {
							return authorizer.DecisionAllow, "", nil
						}
						return authorizer.DecisionDeny, "", nil
					}), nil
				},
			}
			ctx := dynamiccontext.WithAPIDomainKey(t.Context(), "provider/claimer")
			if cas.dispatch != nil {
				ctx = apireconciler.WithDispatch(ctx, *cas.dispatch)
			}

			decision, _, err := auth.Authorize(ctx, &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				Verb:     "list",
				APIGroup: "wildwest.dev",
				Resource: "cowboys",
			})
			require.NoError(t, err)
			require.Equal(t, cas.expected, decision)
		})
	}
}

func TestMaximalPermissionPolicyAuthorizer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                    string
		attr                    authorizer.Attributes
		apidomainKey            string
		getAPIExport            func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error)
		getAPIExportsByIdentity func(identityHash string) ([]*apisv1alpha2.APIExport, error)
		newDeepSARAuthorizer    func(clusterName logicalcluster.Name) (authorizer.Authorizer, error)

		expectedErr      string
		expectedDecision authorizer.Decision
		expectedReason   string
	}{
		{
			name:             "invalid domain key",
			attr:             &authorizer.AttributesRecord{User: &user.DefaultInfo{}},
			apidomainKey:     "",
			expectedDecision: authorizer.DecisionNoOpinion,
			expectedErr:      "invalid API domain key",
		},
		{
			name:         "no claimed identities",
			attr:         &authorizer.AttributesRecord{User: &user.DefaultInfo{}},
			apidomainKey: "foo/bar",
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "fooExport",
						Annotations: map[string]string{
							logicalcluster.AnnotationKey: "someWorkspace",
						},
					},
				}, nil
			},

			expectedDecision: authorizer.DecisionAllow,
			expectedReason:   `unclaimed resource in API export: "fooExport", workspace :"someWorkspace"`,
		},
		{
			name: "claimed identity without identity hash",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "claimedGroup",
				Resource: "claimedResource",
			},
			apidomainKey: "foo/bar",
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "fooExport",
						Annotations: map[string]string{
							logicalcluster.AnnotationKey: "someWorkspace",
						},
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "someGroup",
									Resource: "someResource",
								},
							},
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "claimedGroup",
									Resource: "claimedResource",
								},
							},
						},
					},
				}, nil
			},

			expectedDecision: authorizer.DecisionAllow,
			expectedReason:   `unclaimable resource, identity hash not set in claiming API export: "fooExport", workspace :"someWorkspace"`,
		},
		{
			name: "claimed identity without api export",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "claimedGroup",
				Resource: "claimedResource",
			},
			apidomainKey: "foo/bar",
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "fooExport",
						Annotations: map[string]string{
							logicalcluster.AnnotationKey: "someWorkspace",
						},
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "someGroup",
									Resource: "someResource",
								},
							},
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "claimedGroup",
									Resource: "claimedResource",
								},
								IdentityHash: "123",
							},
						},
					},
				}, nil
			},
			getAPIExportsByIdentity: func(identityHash string) ([]*apisv1alpha2.APIExport, error) {
				return []*apisv1alpha2.APIExport{}, nil
			},

			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   `no API export with valid identity found for identity hash: "123"`,
		},
		{
			name: "claimed identity with api export having no maximum permission policy",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "claimedGroup",
				Resource: "claimedResource",
			},
			apidomainKey: "foo/bar",
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "fooExport",
						Annotations: map[string]string{
							logicalcluster.AnnotationKey: "someWorkspace",
						},
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "someGroup",
									Resource: "someResource",
								},
							},
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "claimedGroup",
									Resource: "claimedResource",
								},
								IdentityHash: "123",
							},
						},
					},
				}, nil
			},
			getAPIExportsByIdentity: func(identityHash string) ([]*apisv1alpha2.APIExport, error) {
				return []*apisv1alpha2.APIExport{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "foo",
						},
						Status: apisv1alpha2.APIExportStatus{
							Conditions: conditionsv1alpha1.Conditions{
								{Type: apisv1alpha2.APIExportIdentityValid, Status: corev1.ConditionTrue},
							},
						},
					},
				}, nil
			},

			expectedDecision: authorizer.DecisionAllow,
			expectedReason:   `all claimed API exports granted access`,
		},
		{
			name: "claimed identity with api export having maximum permission policy granting access",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "claimedGroup",
				Resource: "claimedResource",
			},
			apidomainKey: "foo/bar",
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "fooExport",
						Annotations: map[string]string{
							logicalcluster.AnnotationKey: "someWorkspace",
						},
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "someGroup",
									Resource: "someResource",
								},
							},
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "claimedGroup",
									Resource: "claimedResource",
								},
								IdentityHash: "123",
							},
						},
					},
				}, nil
			},
			getAPIExportsByIdentity: func(identityHash string) ([]*apisv1alpha2.APIExport, error) {
				return []*apisv1alpha2.APIExport{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "foo",
						},
						Spec: apisv1alpha2.APIExportSpec{
							MaximalPermissionPolicy: &apisv1alpha2.MaximalPermissionPolicy{Local: &apisv1alpha2.LocalAPIExportPolicy{}},
						},
						Status: apisv1alpha2.APIExportStatus{
							Conditions: conditionsv1alpha1.Conditions{
								{Type: apisv1alpha2.APIExportIdentityValid, Status: corev1.ConditionTrue},
							},
						},
					},
				}, nil
			},
			newDeepSARAuthorizer: func(clusterName logicalcluster.Name) (authorizer.Authorizer, error) {
				return authorizer.AuthorizerFunc(func(ctx context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
					return authorizer.DecisionAllow, "", nil
				}), nil
			},

			expectedDecision: authorizer.DecisionAllow,
			expectedReason:   `all claimed API exports granted access`,
		},
		{
			name: "claimed identity with api export having maximum permission policy denying access",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "claimedGroup",
				Resource: "claimedResource",
			},
			apidomainKey: "foo/bar",
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "fooExport",
						Annotations: map[string]string{
							logicalcluster.AnnotationKey: "someWorkspace",
						},
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "someGroup",
									Resource: "someResource",
								},
							},
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "claimedGroup",
									Resource: "claimedResource",
								},
								IdentityHash: "123",
							},
						},
					},
				}, nil
			},
			getAPIExportsByIdentity: func(identityHash string) ([]*apisv1alpha2.APIExport, error) {
				return []*apisv1alpha2.APIExport{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "fooExport",
							Annotations: map[string]string{
								logicalcluster.AnnotationKey: "someWorkspace",
							},
						},
						Spec: apisv1alpha2.APIExportSpec{
							MaximalPermissionPolicy: &apisv1alpha2.MaximalPermissionPolicy{Local: &apisv1alpha2.LocalAPIExportPolicy{}},
						},
						Status: apisv1alpha2.APIExportStatus{
							Conditions: conditionsv1alpha1.Conditions{
								{Type: apisv1alpha2.APIExportIdentityValid, Status: corev1.ConditionTrue},
							},
						},
					},
				}, nil
			},
			newDeepSARAuthorizer: func(clusterName logicalcluster.Name) (authorizer.Authorizer, error) {
				return authorizer.AuthorizerFunc(func(ctx context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
					return authorizer.DecisionDeny, "access denied", nil
				}), nil
			},

			expectedDecision: authorizer.DecisionNoOpinion,
			expectedReason:   `API export: "fooExport", workspace: "someWorkspace" RBAC decision: access denied`,
		},
		{
			name: "claimed identity with api export having invalid identity is ignored",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "claimedGroup",
				Resource: "claimedResource",
			},
			apidomainKey: "foo/bar",
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "fooExport",
						Annotations: map[string]string{
							logicalcluster.AnnotationKey: "someWorkspace",
						},
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "claimedGroup",
									Resource: "claimedResource",
								},
								IdentityHash: "123",
							},
						},
					},
				}, nil
			},
			getAPIExportsByIdentity: func(identityHash string) ([]*apisv1alpha2.APIExport, error) {
				return []*apisv1alpha2.APIExport{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "valid",
							Annotations: map[string]string{
								logicalcluster.AnnotationKey: "ws",
							},
						},
						Spec: apisv1alpha2.APIExportSpec{
							MaximalPermissionPolicy: &apisv1alpha2.MaximalPermissionPolicy{Local: &apisv1alpha2.LocalAPIExportPolicy{}},
						},
						Status: apisv1alpha2.APIExportStatus{
							Conditions: conditionsv1alpha1.Conditions{
								{Type: apisv1alpha2.APIExportIdentityValid, Status: corev1.ConditionTrue},
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "stale",
							Annotations: map[string]string{
								logicalcluster.AnnotationKey: "ws-stale",
							},
						},
						Spec: apisv1alpha2.APIExportSpec{
							MaximalPermissionPolicy: &apisv1alpha2.MaximalPermissionPolicy{Local: &apisv1alpha2.LocalAPIExportPolicy{}},
						},
						Status: apisv1alpha2.APIExportStatus{
							Conditions: conditionsv1alpha1.Conditions{
								{
									Type:   apisv1alpha2.APIExportIdentityValid,
									Status: corev1.ConditionFalse,
									Reason: apisv1alpha2.IdentityVerificationFailedReason,
								},
							},
						},
					},
				}, nil
			},
			newDeepSARAuthorizer: func(clusterName logicalcluster.Name) (authorizer.Authorizer, error) {
				return authorizer.AuthorizerFunc(func(ctx context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
					if clusterName == "ws" {
						return authorizer.DecisionAllow, "", nil
					}
					return authorizer.DecisionDeny, "access denied", nil
				}), nil
			},

			expectedDecision: authorizer.DecisionAllow,
			expectedReason:   `all claimed API exports granted access`,
		},
		{
			name: "claimed identity with only api exports having invalid identity",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "claimedGroup",
				Resource: "claimedResource",
			},
			apidomainKey: "foo/bar",
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "fooExport",
						Annotations: map[string]string{
							logicalcluster.AnnotationKey: "someWorkspace",
						},
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "claimedGroup",
									Resource: "claimedResource",
								},
								IdentityHash: "123",
							},
						},
					},
				}, nil
			},
			getAPIExportsByIdentity: func(identityHash string) ([]*apisv1alpha2.APIExport, error) {
				return []*apisv1alpha2.APIExport{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "stale",
							Annotations: map[string]string{
								logicalcluster.AnnotationKey: "ws-stale",
							},
						},
						Spec: apisv1alpha2.APIExportSpec{
							MaximalPermissionPolicy: &apisv1alpha2.MaximalPermissionPolicy{Local: &apisv1alpha2.LocalAPIExportPolicy{}},
						},
						Status: apisv1alpha2.APIExportStatus{
							Conditions: conditionsv1alpha1.Conditions{
								{
									Type:   apisv1alpha2.APIExportIdentityValid,
									Status: corev1.ConditionFalse,
									Reason: apisv1alpha2.IdentityVerificationFailedReason,
								},
							},
						},
					},
				}, nil
			},
			newDeepSARAuthorizer: func(clusterName logicalcluster.Name) (authorizer.Authorizer, error) {
				return authorizer.AuthorizerFunc(func(ctx context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
					return authorizer.DecisionAllow, "", nil
				}), nil
			},

			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   `no API export with valid identity found for identity hash: "123"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := dynamiccontext.WithAPIDomainKey(context.Background(), dynamiccontext.APIDomainKey(tc.apidomainKey))
			auth := &maximalPermissionAuthorizer{
				getAPIExport:            tc.getAPIExport,
				getAPIExportsByIdentity: tc.getAPIExportsByIdentity,
				newDeepSARAuthorizer:    tc.newDeepSARAuthorizer,
			}
			dec, reason, err := auth.Authorize(ctx, tc.attr)
			errString := ""
			if err != nil {
				errString = err.Error()
			}
			require.Equal(t, tc.expectedErr, errString)
			require.Equal(t, tc.expectedDecision, dec)
			require.Equal(t, tc.expectedReason, reason)
		})
	}
}
