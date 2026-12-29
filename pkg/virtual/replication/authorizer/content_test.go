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

package authorizer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	cachev1alpha1 "github.com/kcp-dev/sdk/apis/cache/v1alpha1"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"

	"github.com/kcp-dev/kcp/pkg/authorization/bootstrap"
	"github.com/kcp-dev/kcp/pkg/reconciler/apis/apibinding"
)

type alwaysDenyAuthrizer struct{}

func (*alwaysDenyAuthrizer) Authorize(ctx context.Context, attr authorizer.Attributes) (authorizer.Decision, string, error) {
	return authorizer.DecisionDeny, "alwaysDeny", nil
}

type alwaysAllowAuthrizer struct{}

func (*alwaysAllowAuthrizer) Authorize(ctx context.Context, attr authorizer.Attributes) (authorizer.Decision, string, error) {
	return authorizer.DecisionAllow, "alwaysAllow", nil
}

func TestContentAuthorizer(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		a    contentAuthorizer
		ctx  context.Context //nolint:containedctx // Mock ctx needed by Authorizer().
		attr authorizer.Attributes

		expectedDecision authorizer.Decision
		expectedReason   string
		expectedErrorStr string
	}{
		"non-readonly verbs should fail": {
			attr: authorizer.AttributesRecord{
				Verb: "create",
			},
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   "write access to Replication virtual workspace is not allowed",
		},
		"missing API domain key in context": {
			ctx: context.Background(),
			attr: authorizer.AttributesRecord{
				Verb: "get",
			},
			expectedDecision: authorizer.DecisionNoOpinion,
			expectedErrorStr: "invalid API domain key",
		},
		"missing target cluster in context": {
			ctx: dynamiccontext.WithAPIDomainKey(context.Background(), "ClusterCachedResourceCluster/clustercachedresource-1"),
			attr: authorizer.AttributesRecord{
				Verb: "get",
			},
			expectedDecision: authorizer.DecisionNoOpinion,
			expectedErrorStr: "error getting valid cluster from context: no cluster in the request context",
		},
		"missing ClusterCachedResourceEndpointSlice": {
			a: contentAuthorizer{
				getClusterCachedResourceEndpointSlice: func(cluster logicalcluster.Name, name string) (*cachev1alpha1.ClusterCachedResourceEndpointSlice, error) {
					return nil, apierrors.NewNotFound(cachev1alpha1.Resource("clustercachedresourceendpointslices"), name)
				},
			},
			attr: authorizer.AttributesRecord{
				Verb: "get",
			},
			ctx: dynamiccontext.WithAPIDomainKey(
				genericapirequest.WithCluster(
					context.Background(), genericapirequest.Cluster{Name: "TargetCluster"},
				),
				"ClusterCachedResourceCluster/clustercachedresource-1",
			),
			expectedDecision: authorizer.DecisionNoOpinion,
			expectedErrorStr: `clustercachedresourceendpointslices.cache.kcp.io "clustercachedresource-1" not found`,
		},
		"wildcard request and deny": {
			a: contentAuthorizer{
				getClusterCachedResourceEndpointSlice: func(cluster logicalcluster.Name, name string) (*cachev1alpha1.ClusterCachedResourceEndpointSlice, error) {
					return &cachev1alpha1.ClusterCachedResourceEndpointSlice{
						ObjectMeta: metav1.ObjectMeta{
							Name: "clustercachedresource-1",
						},
						Spec: cachev1alpha1.ClusterCachedResourceEndpointSliceSpec{
							APIExport: cachev1alpha1.ExportBindingReference{
								Path: "root:provider",
								Name: "apiexport-1",
							},
						},
					}, nil
				},
				getAPIExportByPath: func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error) {
					return &apisv1alpha2.APIExport{
						Spec: apisv1alpha2.APIExportSpec{
							Resources: []apisv1alpha2.ResourceSchema{
								{
									Group: "group",
									Name:  "resource",
									Storage: apisv1alpha2.ResourceSchemaStorage{
										Virtual: &apisv1alpha2.ResourceSchemaStorageVirtual{
											Reference: corev1.TypedLocalObjectReference{
												APIGroup: &cachev1alpha1.SchemeGroupVersion.Group,
												Kind:     "ClusterCachedResourceEndpointSlice",
												Name:     "clustercachedresource-1",
											},
										},
									},
								},
							},
						},
						Status: apisv1alpha2.APIExportStatus{
							IdentityHash: "APIExportIdentity",
						},
					}, nil
				},
				newDelegatedAuthorizer: func(cluster logicalcluster.Name) (authorizer.Authorizer, error) {
					return &alwaysDenyAuthrizer{}, nil
				},
			},
			attr: authorizer.AttributesRecord{
				Verb: "get",
				User: &user.DefaultInfo{},
			},
			ctx: dynamiccontext.WithAPIDomainKey(
				genericapirequest.WithCluster(
					context.Background(), genericapirequest.Cluster{Wildcard: true},
				),
				"ClusterCachedResourceCluster/clustercachedresource-1",
			),
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   "alwaysDeny",
		},
		"wildcard request and allow": {
			a: contentAuthorizer{
				getClusterCachedResourceEndpointSlice: func(cluster logicalcluster.Name, name string) (*cachev1alpha1.ClusterCachedResourceEndpointSlice, error) {
					return &cachev1alpha1.ClusterCachedResourceEndpointSlice{
						ObjectMeta: metav1.ObjectMeta{
							Name: "clustercachedresource-1",
						},
						Spec: cachev1alpha1.ClusterCachedResourceEndpointSliceSpec{
							APIExport: cachev1alpha1.ExportBindingReference{
								Path: "root:provider",
								Name: "apiexport-1",
							},
						},
					}, nil
				},
				getAPIExportByPath: func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error) {
					return &apisv1alpha2.APIExport{
						Spec: apisv1alpha2.APIExportSpec{
							Resources: []apisv1alpha2.ResourceSchema{
								{
									Group: "group",
									Name:  "resource",
									Storage: apisv1alpha2.ResourceSchemaStorage{
										Virtual: &apisv1alpha2.ResourceSchemaStorageVirtual{
											Reference: corev1.TypedLocalObjectReference{
												APIGroup: &cachev1alpha1.SchemeGroupVersion.Group,
												Kind:     "ClusterCachedResourceEndpointSlice",
												Name:     "clustercachedresource-1",
											},
										},
									},
								},
							},
						},
						Status: apisv1alpha2.APIExportStatus{
							IdentityHash: "APIExportIdentity",
						},
					}, nil
				},
				newDelegatedAuthorizer: func(cluster logicalcluster.Name) (authorizer.Authorizer, error) {
					return &alwaysAllowAuthrizer{}, nil
				},
			},
			attr: authorizer.AttributesRecord{
				Verb: "get",
				User: &user.DefaultInfo{},
			},
			ctx: dynamiccontext.WithAPIDomainKey(
				genericapirequest.WithCluster(
					context.Background(), genericapirequest.Cluster{Wildcard: true},
				),
				"ClusterCachedResourceCluster/clustercachedresource-1",
			),
			expectedDecision: authorizer.DecisionAllow,
			expectedReason:   "found ClusterCachedResource reference",
		},
		"cluster request and no APIBinding": {
			a: contentAuthorizer{
				getClusterCachedResourceEndpointSlice: func(cluster logicalcluster.Name, name string) (*cachev1alpha1.ClusterCachedResourceEndpointSlice, error) {
					return &cachev1alpha1.ClusterCachedResourceEndpointSlice{
						ObjectMeta: metav1.ObjectMeta{
							Name: "clustercachedresource-1",
						},
						Spec: cachev1alpha1.ClusterCachedResourceEndpointSliceSpec{
							APIExport: cachev1alpha1.ExportBindingReference{
								Path: "root:provider",
								Name: "apiexport-1",
							},
						},
					}, nil
				},
				getAPIExportByPath: func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error) {
					return &apisv1alpha2.APIExport{
						Spec: apisv1alpha2.APIExportSpec{
							Resources: []apisv1alpha2.ResourceSchema{
								{
									Group: "group",
									Name:  "resource",
									Storage: apisv1alpha2.ResourceSchemaStorage{
										Virtual: &apisv1alpha2.ResourceSchemaStorageVirtual{
											Reference: corev1.TypedLocalObjectReference{
												APIGroup: &cachev1alpha1.SchemeGroupVersion.Group,
												Kind:     "ClusterCachedResourceEndpointSlice",
												Name:     "clustercachedresource-1",
											},
										},
									},
								},
							},
						},
						Status: apisv1alpha2.APIExportStatus{
							IdentityHash: "APIExportIdentity",
						},
					}, nil
				},
				getLogicalCluster: func(clusterName logicalcluster.Name) (*corev1alpha1.LogicalCluster, error) {
					return &corev1alpha1.LogicalCluster{}, nil
				},
				getAPIBinding: func(cluster logicalcluster.Name, name string) (*apisv1alpha2.APIBinding, error) {
					return nil, nil
				},
			},
			attr: authorizer.AttributesRecord{
				Verb:            "get",
				User:            &user.DefaultInfo{},
				APIGroup:        "group",
				APIVersion:      "v1",
				Resource:        "resources",
				ResourceRequest: true,
			},
			ctx: dynamiccontext.WithAPIDomainKey(
				genericapirequest.WithCluster(
					context.Background(), genericapirequest.Cluster{Name: "TargetCluster"},
				),
				"ClusterCachedResourceCluster/clustercachedresource-1",
			),
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   "could not find suitable APIBinding in target logical cluster",
		},
		"cluster request and deny": {
			a: contentAuthorizer{
				getClusterCachedResourceEndpointSlice: func(cluster logicalcluster.Name, name string) (*cachev1alpha1.ClusterCachedResourceEndpointSlice, error) {
					return &cachev1alpha1.ClusterCachedResourceEndpointSlice{
						ObjectMeta: metav1.ObjectMeta{
							Name: "clustercachedresource-1",
						},
						Spec: cachev1alpha1.ClusterCachedResourceEndpointSliceSpec{
							APIExport: cachev1alpha1.ExportBindingReference{
								Path: "root:provider",
								Name: "apiexport-1",
							},
						},
					}, nil
				},
				getAPIExportByPath: func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error) {
					return &apisv1alpha2.APIExport{
						Spec: apisv1alpha2.APIExportSpec{
							Resources: []apisv1alpha2.ResourceSchema{
								{
									Group: "group",
									Name:  "resource",
									Storage: apisv1alpha2.ResourceSchemaStorage{
										Virtual: &apisv1alpha2.ResourceSchemaStorageVirtual{
											Reference: corev1.TypedLocalObjectReference{
												APIGroup: &cachev1alpha1.SchemeGroupVersion.Group,
												Kind:     "ClusterCachedResourceEndpointSlice",
												Name:     "clustercachedresource-1",
											},
										},
									},
								},
							},
						},
						Status: apisv1alpha2.APIExportStatus{
							IdentityHash: "APIExportIdentity",
						},
					}, nil
				},
				getLogicalCluster: func(clusterName logicalcluster.Name) (*corev1alpha1.LogicalCluster, error) {
					return &corev1alpha1.LogicalCluster{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								apibinding.ResourceBindingsAnnotationKey: `{"resource.group": {"n": "apibinding-1"}}`,
							},
						},
					}, nil
				},
				getAPIBinding: func(cluster logicalcluster.Name, name string) (*apisv1alpha2.APIBinding, error) {
					return &apisv1alpha2.APIBinding{
						Spec: apisv1alpha2.APIBindingSpec{
							Reference: apisv1alpha2.BindingReference{
								Export: &apisv1alpha2.ExportBindingReference{
									Path: "root:provider",
									Name: "apiexport-1",
								},
							},
						},
					}, nil
				},
				newDelegatedAuthorizer: func(cluster logicalcluster.Name) (authorizer.Authorizer, error) {
					return &alwaysDenyAuthrizer{}, nil
				},
			},
			attr: authorizer.AttributesRecord{
				Verb:            "get",
				User:            &user.DefaultInfo{},
				APIGroup:        "group",
				APIVersion:      "v1",
				Resource:        "resources",
				ResourceRequest: true,
			},
			ctx: dynamiccontext.WithAPIDomainKey(
				genericapirequest.WithCluster(
					context.Background(), genericapirequest.Cluster{Name: "TargetCluster"},
				),
				"ClusterCachedResourceCluster/clustercachedresource-1",
			),
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   "alwaysDeny",
		},
		"cluster request and allow": {
			a: contentAuthorizer{
				getClusterCachedResourceEndpointSlice: func(cluster logicalcluster.Name, name string) (*cachev1alpha1.ClusterCachedResourceEndpointSlice, error) {
					return &cachev1alpha1.ClusterCachedResourceEndpointSlice{
						ObjectMeta: metav1.ObjectMeta{
							Name: "clustercachedresource-1",
						},
						Spec: cachev1alpha1.ClusterCachedResourceEndpointSliceSpec{
							APIExport: cachev1alpha1.ExportBindingReference{
								Path: "root:provider",
								Name: "apiexport-1",
							},
						},
					}, nil
				},
				getAPIExportByPath: func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error) {
					return &apisv1alpha2.APIExport{
						Spec: apisv1alpha2.APIExportSpec{
							Resources: []apisv1alpha2.ResourceSchema{
								{
									Group: "group",
									Name:  "resource",
									Storage: apisv1alpha2.ResourceSchemaStorage{
										Virtual: &apisv1alpha2.ResourceSchemaStorageVirtual{
											Reference: corev1.TypedLocalObjectReference{
												APIGroup: &cachev1alpha1.SchemeGroupVersion.Group,
												Kind:     "ClusterCachedResourceEndpointSlice",
												Name:     "clustercachedresource-1",
											},
										},
									},
								},
							},
						},
						Status: apisv1alpha2.APIExportStatus{
							IdentityHash: "APIExportIdentity",
						},
					}, nil
				},
				getLogicalCluster: func(clusterName logicalcluster.Name) (*corev1alpha1.LogicalCluster, error) {
					return &corev1alpha1.LogicalCluster{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								apibinding.ResourceBindingsAnnotationKey: `{"resource.group": {"n": "apibinding-1"}}`,
							},
						},
					}, nil
				},
				getAPIBinding: func(cluster logicalcluster.Name, name string) (*apisv1alpha2.APIBinding, error) {
					return &apisv1alpha2.APIBinding{
						Spec: apisv1alpha2.APIBindingSpec{
							Reference: apisv1alpha2.BindingReference{
								Export: &apisv1alpha2.ExportBindingReference{
									Path: "root:provider",
									Name: "apiexport-1",
								},
							},
						},
					}, nil
				},
				newDelegatedAuthorizer: func(cluster logicalcluster.Name) (authorizer.Authorizer, error) {
					return &alwaysAllowAuthrizer{}, nil
				},
			},
			attr: authorizer.AttributesRecord{
				Verb:            "get",
				User:            &user.DefaultInfo{},
				APIGroup:        "group",
				APIVersion:      "v1",
				Resource:        "resources",
				ResourceRequest: true,
			},
			ctx: dynamiccontext.WithAPIDomainKey(
				genericapirequest.WithCluster(
					context.Background(), genericapirequest.Cluster{Name: "TargetCluster"},
				),
				"ClusterCachedResourceCluster/clustercachedresource-1",
			),
			expectedDecision: authorizer.DecisionAllow,
			expectedReason:   "found ClusterCachedResource reference",
		},
	}
	for tname, tt := range tests {
		t.Run(tname, func(t *testing.T) {
			t.Parallel()
			dec, reason, err := tt.a.Authorize(tt.ctx, tt.attr)
			if tt.expectedErrorStr == "" {
				require.NoError(t, err, "was not expecting to return an error")
			} else {
				require.Equal(t, tt.expectedErrorStr, err.Error(), "unexpected error")
			}
			require.Equal(t, tt.expectedDecision, dec, "unexpected decision")
			require.Equal(t, tt.expectedReason, reason, "unexpected reason")
		})
	}
}

// ConditionsAwareAuthorize. This authorizer is not conditions-aware and therefore returns unconditional Authorize decision.
func (a *alwaysDenyAuthrizer) ConditionsAwareAuthorize(ctx context.Context, attrs authorizer.Attributes) authorizer.ConditionsAwareDecision {
	return authorizer.ConditionsAwareDecisionFromParts(a.Authorize(ctx, attrs))
}

// EvaluateConditions fails closed because this authorizer is not conditions-aware.
func (a *alwaysDenyAuthrizer) EvaluateConditions(_ context.Context, _ authorizer.ConditionsAwareDecision, _ authorizer.ConditionsData) (authorizer.Decision, string, error) {
	return authorizer.DecisionDeny, "", authorizer.ErrorConditionEvaluationNotSupported
}

// ConditionsAwareAuthorize. This authorizer is not conditions-aware and therefore returns unconditional Authorize decision.
func (a *alwaysAllowAuthrizer) ConditionsAwareAuthorize(ctx context.Context, attrs authorizer.Attributes) authorizer.ConditionsAwareDecision {
	return authorizer.ConditionsAwareDecisionFromParts(a.Authorize(ctx, attrs))
}

// EvaluateConditions fails closed because this authorizer is not conditions-aware.
func (a *alwaysAllowAuthrizer) EvaluateConditions(_ context.Context, _ authorizer.ConditionsAwareDecision, _ authorizer.ConditionsData) (authorizer.Decision, string, error) {
	return authorizer.DecisionDeny, "", authorizer.ErrorConditionEvaluationNotSupported
}

// A shard forwarding a request for the virtual resource is admitted on the
// strength of the binding in the caller's workspace, and of nothing else.
func TestContentAuthorizerForwarder(t *testing.T) {
	t.Parallel()

	forwarder := &user.DefaultInfo{
		Name:   "system:kcp:virtual-resource-forwarder",
		Groups: []string{bootstrap.SystemKcpVirtualResourceForwarderGroup, user.AllAuthenticated},
	}
	// boundExportPath is the export the caller's workspace binds the resource from, none if empty.
	newAuthorizer := func(boundExportPath string) contentAuthorizer {
		return contentAuthorizer{
			getClusterCachedResourceEndpointSlice: func(cluster logicalcluster.Name, name string) (*cachev1alpha1.ClusterCachedResourceEndpointSlice, error) {
				return &cachev1alpha1.ClusterCachedResourceEndpointSlice{
					ObjectMeta: metav1.ObjectMeta{Name: "clustercachedresource-1"},
					Spec: cachev1alpha1.ClusterCachedResourceEndpointSliceSpec{
						APIExport: cachev1alpha1.ExportBindingReference{Path: "root:provider", Name: "apiexport-1"},
					},
				}, nil
			},
			getAPIExportByPath: func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{
					ObjectMeta: metav1.ObjectMeta{
						Name:        name,
						Annotations: map[string]string{logicalcluster.AnnotationKey: path.String()},
					},
					Spec: apisv1alpha2.APIExportSpec{Resources: []apisv1alpha2.ResourceSchema{{
						Group: "group",
						Name:  "resource",
						Storage: apisv1alpha2.ResourceSchemaStorage{Virtual: &apisv1alpha2.ResourceSchemaStorageVirtual{
							Reference: corev1.TypedLocalObjectReference{
								APIGroup: &cachev1alpha1.SchemeGroupVersion.Group,
								Kind:     "ClusterCachedResourceEndpointSlice",
								Name:     "clustercachedresource-1",
							},
						}},
					}}},
				}, nil
			},
			getLogicalCluster: func(clusterName logicalcluster.Name) (*corev1alpha1.LogicalCluster, error) {
				lc := &corev1alpha1.LogicalCluster{}
				if boundExportPath != "" {
					lc.Annotations = map[string]string{apibinding.ResourceBindingsAnnotationKey: `{"resource.group": {"n": "apibinding-1"}}`}
				}
				return lc, nil
			},
			getAPIBinding: func(cluster logicalcluster.Name, name string) (*apisv1alpha2.APIBinding, error) {
				return &apisv1alpha2.APIBinding{
					Spec: apisv1alpha2.APIBindingSpec{
						Reference: apisv1alpha2.BindingReference{
							Export: &apisv1alpha2.ExportBindingReference{
								Path: boundExportPath,
								Name: "apiexport-1",
							},
						},
					},
				}, nil
			},
			// The forwarder holds no apiexports/content, and is not asked for it.
			newDelegatedAuthorizer: func(cluster logicalcluster.Name) (authorizer.Authorizer, error) {
				return &alwaysDenyAuthrizer{}, nil
			},
		}
	}
	ctx := dynamiccontext.WithAPIDomainKey(
		genericapirequest.WithCluster(context.Background(), genericapirequest.Cluster{Name: "TargetCluster"}),
		"ClusterCachedResourceCluster/clustercachedresource-1",
	)
	attr := func(verb string, u user.Info) authorizer.Attributes {
		return authorizer.AttributesRecord{Verb: verb, User: u, APIGroup: "group", APIVersion: "v1", Resource: "resources", ResourceRequest: true}
	}

	a := newAuthorizer("root:provider")
	dec, _, err := a.Authorize(ctx, attr("list", forwarder))
	require.NoError(t, err)
	require.Equal(t, authorizer.DecisionAllow, dec, "the workspace is bound to the export")

	dec, _, err = a.Authorize(ctx, attr("list", &user.DefaultInfo{Name: forwarder.Name}))
	require.NoError(t, err)
	require.Equal(t, authorizer.DecisionDeny, dec, "the name alone is not the forwarder")

	dec, _, err = a.Authorize(ctx, attr("update", forwarder))
	require.NoError(t, err)
	require.Equal(t, authorizer.DecisionDeny, dec, "the virtual workspace is read-only to everybody")

	a = newAuthorizer("")
	dec, _, err = a.Authorize(ctx, attr("list", forwarder))
	require.NoError(t, err)
	require.Equal(t, authorizer.DecisionDeny, dec, "the workspace is not bound to the export")

	// A workspace that binds a resource of the same name from an export of its
	// own passed for one that binds this export.
	a = newAuthorizer("root:other")
	dec, _, err = a.Authorize(ctx, attr("list", forwarder))
	require.NoError(t, err)
	require.Equal(t, authorizer.DecisionDeny, dec, "the workspace binds the resource from another export")
}
