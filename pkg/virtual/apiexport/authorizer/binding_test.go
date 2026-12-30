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
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
)

const (
	apidomainKey = "foo/bar"
)

var (
	defaultAPIExport = &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{
			Name: "bar",
		},
	}
)

func TestBoundAPIAuthorizer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                  string
		attr                  authorizer.Attributes
		apidomainKey          string
		getAPIExport          func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error)
		getAPIBindingByExport func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error)

		expectedErr      string
		expectedDecision authorizer.Decision
		expectedReason   string
	}{
		{
			name:             "invalid domain key",
			attr:             &authorizer.AttributesRecord{User: &user.DefaultInfo{}},
			apidomainKey:     "",
			expectedDecision: authorizer.DecisionNoOpinion,
			expectedErr:      "error getting valid cluster from context: cluster path is empty in the request context",
		},
		{
			name: "list request to the bound API",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "foo",
				Resource: "bar",
				Verb:     "list",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Status: apisv1alpha2.APIBindingStatus{
						BoundResources: []apisv1alpha2.BoundAPIResource{
							{
								Group:    "foo",
								Resource: "bar",
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return defaultAPIExport, nil
			},
			expectedDecision: authorizer.DecisionAllow,
		},
		{
			name: "list request to a non-bound API",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "foo",
				Resource: "baz",
				Verb:     "list",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Status: apisv1alpha2.APIBindingStatus{
						BoundResources: []apisv1alpha2.BoundAPIResource{
							{
								Group:    "foo",
								Resource: "bar",
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return defaultAPIExport, nil
			},
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   "failed to find suitable reason to allow access in APIBinding",
		},
		{
			name: "list request to the API bound via permission claims",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "foo",
				Resource: "bar",
				Verb:     "list",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar",
										},
										Verbs: []string{"list"},
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar",
								},
								Verbs: []string{"list"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionAllow,
		},
		{
			name: "list request to the API bound via permission claims allowing wildcard",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "foo",
				Resource: "bar",
				Verb:     "list",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar",
										},
										Verbs: []string{"*"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar",
								},
								Verbs: []string{"*"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionAllow,
		},
		{
			name: "list request to the API bound via permission claims allowing wildcard on the APIExport only",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "foo",
				Resource: "bar",
				Verb:     "list",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar",
										},
										Verbs: []string{"get", "list"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar",
								},
								Verbs: []string{"*"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionAllow,
		},
		{
			name: "list request to the API bound via permission claims allowing wildcard on the APIBinding only",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "foo",
				Resource: "bar",
				Verb:     "list",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar",
										},
										Verbs: []string{"*"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar",
								},
								Verbs: []string{"get", "list"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionAllow,
		},
		{
			name: "list request to the API bound via permission claims allowing wildcard (rejected claim)",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "foo",
				Resource: "bar",
				Verb:     "list",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar",
										},
										Verbs: []string{"*"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimRejected,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar",
								},
								Verbs: []string{"*"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   "failed to find suitable reason to allow access in APIBinding",
		},
		{
			name: "list request to the API bound via permission claims (rejected claim)",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "foo",
				Resource: "bar",
				Verb:     "list",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar",
										},
										Verbs: []string{"list"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimRejected,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar",
								},
								Verbs: []string{"list"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   "failed to find suitable reason to allow access in APIBinding",
		},
		{
			name: "list request when both APIExport and APIBinding do not allow list",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "foo",
				Resource: "bar",
				Verb:     "list",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar",
										},
										Verbs: []string{"get"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar",
								},
								Verbs: []string{"get"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   "failed to find suitable reason to allow access in APIBinding",
		},
		{
			name: "list request when APIExport allows list but APIBinding does not",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "foo",
				Resource: "bar",
				Verb:     "list",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar",
										},
										Verbs: []string{"get"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar",
								},
								Verbs: []string{"get", "list"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   "failed to find suitable reason to allow access in APIBinding",
		},
		{
			name: "list request when APIBinding allows list but APIExport does not",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "foo",
				Resource: "bar",
				Verb:     "list",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar",
										},
										Verbs: []string{"get", "list"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar",
								},
								Verbs: []string{"get"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   "failed to find suitable reason to allow access in APIBinding",
		},
		{
			name: "non-standard verb (connect)",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "foo",
				Resource: "bar",
				Verb:     "connect",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar",
										},
										Verbs: []string{"connect", "proxy"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar",
								},
								Verbs: []string{"connect", "proxy"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionAllow,
		},
		{
			name: "create events.k8s.io event via permission claim for core/v1 events",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "events.k8s.io",
				Resource: "events",
				Verb:     "create",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "",
											Resource: "events",
										},
										Verbs: []string{"create"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "",
									Resource: "events",
								},
								Verbs: []string{"create"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionAllow,
		},
		{
			name: "create events.k8s.io event via permission claim when Status.APIExportClusterName is not yet set (path fallback)",
			attr: &authorizer.AttributesRecord{
				User:     &user.DefaultInfo{},
				APIGroup: "events.k8s.io",
				Resource: "events",
				Verb:     "create",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				bindings := []*apisv1alpha2.APIBinding{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "bar",
						},
						Spec: apisv1alpha2.APIBindingSpec{
							Reference: apisv1alpha2.BindingReference{
								Export: &apisv1alpha2.ExportBindingReference{
									Path: apiExportCluster,
									Name: apiExportName,
								},
							},
							PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
								{
									ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
										PermissionClaim: apisv1alpha2.PermissionClaim{
											GroupResource: apisv1alpha2.GroupResource{
												Group:    "",
												Resource: "events",
											},
											Verbs: []string{"create"},
										},
										Selector: apisv1alpha2.PermissionClaimSelector{
											MatchAll: true,
										},
									},
									State: apisv1alpha2.ClaimAccepted,
								},
							},
						},
					},
				}
				for _, b := range bindings {
					if b.Spec.Reference.Export != nil && b.Spec.Reference.Export.Name == apiExportName {
						if b.Status.APIExportClusterName == apiExportCluster {
							return b, nil
						}
						if b.Status.APIExportClusterName == "" && b.Spec.Reference.Export.Path == apiExportCluster {
							return b, nil
						}
					}
				}
				return nil, fmt.Errorf("no suitable binding found")
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "",
									Resource: "events",
								},
								Verbs: []string{"create"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionAllow,
		},
		{
			name: "create token subresource claimed by both APIExport and APIBinding",
			attr: &authorizer.AttributesRecord{
				User:        &user.DefaultInfo{},
				APIGroup:    "",
				Resource:    "serviceaccounts",
				Subresource: "token",
				Verb:        "create",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "",
											Resource: "serviceaccounts",
										},
										Verbs: []string{"list"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "",
											Resource: "serviceaccounts/token",
										},
										Verbs: []string{"create"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "",
									Resource: "serviceaccounts",
								},
								Verbs: []string{"list"},
							},
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "",
									Resource: "serviceaccounts/token",
								},
								Verbs: []string{"create"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionAllow,
		},
		{
			name: "create token subresource denied when APIExport does not claim the subresource",
			attr: &authorizer.AttributesRecord{
				User:        &user.DefaultInfo{},
				APIGroup:    "",
				Resource:    "serviceaccounts",
				Subresource: "token",
				Verb:        "create",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "",
											Resource: "serviceaccounts",
										},
										Verbs: []string{"get", "create"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "",
									Resource: "serviceaccounts",
								},
								Verbs: []string{"get", "create"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   "failed to find suitable reason to allow access in APIBinding",
		},
		{
			name: "create token subresource denied when APIBinding does not accept the subresource claim",
			attr: &authorizer.AttributesRecord{
				User:        &user.DefaultInfo{},
				APIGroup:    "",
				Resource:    "serviceaccounts",
				Subresource: "token",
				Verb:        "create",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "",
											Resource: "serviceaccounts",
										},
										Verbs: []string{"get"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "",
									Resource: "serviceaccounts",
								},
								Verbs: []string{"get"},
							},
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "",
									Resource: "serviceaccounts/token",
								},
								Verbs: []string{"create"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   "failed to find suitable reason to allow access in APIBinding",
		},
		{
			// regression check for the status subresource that was/is implicit.
			name: "update status subresource allowed by parent resource claim",
			attr: &authorizer.AttributesRecord{
				User:        &user.DefaultInfo{},
				APIGroup:    "foo",
				Resource:    "bar",
				Subresource: "status",
				Verb:        "update",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar",
										},
										Verbs: []string{"update"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar",
								},
								Verbs: []string{"update"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionAllow,
		},
		{
			name: "update status subresource allowed by explicitly accepted status claim",
			attr: &authorizer.AttributesRecord{
				User:        &user.DefaultInfo{},
				APIGroup:    "foo",
				Resource:    "bar",
				Subresource: "status",
				Verb:        "update",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar",
										},
										Verbs: []string{"list"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar/status",
										},
										Verbs: []string{"update"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar",
								},
								Verbs: []string{"list"},
							},
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar/status",
								},
								Verbs: []string{"update"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionAllow,
		},
		{
			// once status is claimed explicitly it no longer inherits from the parent resource.
			name: "update status subresource denied when status claim exists but is not accepted",
			attr: &authorizer.AttributesRecord{
				User:        &user.DefaultInfo{},
				APIGroup:    "foo",
				Resource:    "bar",
				Subresource: "status",
				Verb:        "update",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar",
										},
										Verbs: []string{"update"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar",
								},
								Verbs: []string{"update"},
							},
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar/status",
								},
								Verbs: []string{"update"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   "failed to find suitable reason to allow access in APIBinding",
		},
		{
			// a status claim for a different identity must not shadow parent claim inheritance.
			name: "update status subresource allowed by parent claim when status claim has different identity",
			attr: &authorizer.AttributesRecord{
				User:        &user.DefaultInfo{},
				APIGroup:    "foo",
				Resource:    "bar",
				Subresource: "status",
				Verb:        "update",
			},
			apidomainKey: apidomainKey,
			getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIBindingSpec{
						PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
							{
								ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
									PermissionClaim: apisv1alpha2.PermissionClaim{
										GroupResource: apisv1alpha2.GroupResource{
											Group:    "foo",
											Resource: "bar",
										},
										IdentityHash: "identity-a",
										Verbs:        []string{"update"},
									},
									Selector: apisv1alpha2.PermissionClaimSelector{
										MatchAll: true,
									},
								},
								State: apisv1alpha2.ClaimAccepted,
							},
						},
					},
				}, nil
			},
			getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name: "bar",
					},
					Spec: apisv1alpha2.APIExportSpec{
						PermissionClaims: []apisv1alpha2.PermissionClaim{
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar",
								},
								IdentityHash: "identity-a",
								Verbs:        []string{"update"},
							},
							{
								GroupResource: apisv1alpha2.GroupResource{
									Group:    "foo",
									Resource: "bar/status",
								},
								IdentityHash: "identity-b",
								Verbs:        []string{"update"},
							},
						},
					},
				}, nil
			},
			expectedDecision: authorizer.DecisionAllow,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lc, _ := logicalcluster.NewPath(tc.apidomainKey).Name()
			ctx := request.WithCluster(context.Background(), request.Cluster{Name: lc})
			ctx = dynamiccontext.WithAPIDomainKey(ctx, dynamiccontext.APIDomainKey(tc.apidomainKey))
			auth := &boundAPIAuthorizer{
				getAPIExport: tc.getAPIExport,
				getAPIBindingsByExport: func(clusterName, apiExportName, apiExportCluster string) ([]*apisv1alpha2.APIBinding, error) {
					binding, err := tc.getAPIBindingByExport(clusterName, apiExportName, apiExportCluster)
					return []*apisv1alpha2.APIBinding{binding}, err
				},
				delegate: authorizer.AuthorizerFunc(func(ctx context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
					return tc.expectedDecision, "", nil
				}),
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

// TestBoundAPIAuthorizer_severalBindings validates that all APIBindings are considered when authorizing a request of an APIExport.
func TestBoundAPIAuthorizer_severalBindings(t *testing.T) {
	t.Parallel()

	secrets := apisv1alpha2.GroupResource{Resource: "secrets"}
	binding := func(name string, selector apisv1alpha2.PermissionClaimSelector, verbs ...string) *apisv1alpha2.APIBinding {
		return &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: apisv1alpha2.APIBindingSpec{PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{{
				ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
					PermissionClaim: apisv1alpha2.PermissionClaim{GroupResource: secrets, Verbs: verbs},
					Selector:        selector,
				},
				State: apisv1alpha2.ClaimAccepted,
			}}},
		}
	}
	createAll := binding("create-all", apisv1alpha2.PermissionClaimSelector{MatchAll: true}, "create")
	readSelected := binding("read-selected", apisv1alpha2.PermissionClaimSelector{
		LabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"readable": "yes"}},
	}, "get", "list", "watch")
	export := &apisv1alpha2.APIExport{Spec: apisv1alpha2.APIExportSpec{
		PermissionClaims: []apisv1alpha2.PermissionClaim{{GroupResource: secrets, Verbs: []string{"*"}}},
	}}

	for order, bindings := range map[string][]*apisv1alpha2.APIBinding{
		"create first": {createAll, readSelected},
		"read first":   {readSelected, createAll},
		"no binding":   nil,
	} {
		for verb, provided := range map[string]bool{"create": true, "get": true, "list": true, "watch": true, "update": false, "delete": false} {
			t.Run(order+" "+verb, func(t *testing.T) {
				t.Parallel()

				auth := &boundAPIAuthorizer{
					getAPIExport: func(string, string) (*apisv1alpha2.APIExport, error) { return export, nil },
					getAPIBindingsByExport: func(string, string, string) ([]*apisv1alpha2.APIBinding, error) {
						return bindings, nil
					},
					delegate: authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
						return authorizer.DecisionAllow, "", nil
					}),
				}
				ctx := request.WithCluster(t.Context(), request.Cluster{Name: "consumer"})
				ctx = dynamiccontext.WithAPIDomainKey(ctx, apidomainKey)

				decision, _, err := auth.Authorize(ctx, authorizer.AttributesRecord{Verb: verb, Resource: "secrets", ResourceRequest: true})
				require.NoError(t, err)
				expected := authorizer.DecisionDeny
				if provided && len(bindings) > 0 {
					expected = authorizer.DecisionAllow
				}
				require.Equal(t, expected, decision)
			})
		}
	}
}

func TestBoundAPIAuthorizer_wildcard(t *testing.T) {
	t.Parallel()

	auth := &boundAPIAuthorizer{
		delegate: authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
			return authorizer.DecisionAllow, "", nil
		}),
	}
	secrets := func(verb, subresource string) authorizer.AttributesRecord {
		return authorizer.AttributesRecord{Verb: verb, Resource: "secrets", Subresource: subresource, ResourceRequest: true}
	}

	cases := map[string]struct {
		attr     authorizer.AttributesRecord
		expected authorizer.Decision
	}{
		"list":                 {attr: secrets("list", ""), expected: authorizer.DecisionAllow},
		"watch":                {attr: secrets("watch", ""), expected: authorizer.DecisionAllow},
		"discovery":            {attr: authorizer.AttributesRecord{Verb: "get", Path: "/api/v1"}, expected: authorizer.DecisionAllow},
		"get":                  {attr: secrets("get", ""), expected: authorizer.DecisionDeny},
		"create":               {attr: secrets("create", ""), expected: authorizer.DecisionDeny},
		"update":               {attr: secrets("update", ""), expected: authorizer.DecisionDeny},
		"patch":                {attr: secrets("patch", ""), expected: authorizer.DecisionDeny},
		"delete":               {attr: secrets("delete", ""), expected: authorizer.DecisionDeny},
		"deletecollection":     {attr: secrets("deletecollection", ""), expected: authorizer.DecisionDeny},
		"update a subresource": {attr: secrets("update", "status"), expected: authorizer.DecisionDeny},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			ctx := request.WithCluster(t.Context(), request.Cluster{Wildcard: true})
			decision, _, err := auth.Authorize(ctx, cas.attr)
			require.NoError(t, err)
			require.Equal(t, cas.expected, decision)
		})
	}
}
