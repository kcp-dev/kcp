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

package authorization

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
)

func TestAPIExportGroupsAuthorizer(t *testing.T) {
	t.Parallel()

	const (
		consumer logicalcluster.Name = "consumer"
		provider logicalcluster.Name = "provider"
	)

	claim := func(resource string, verbs ...string) apisv1alpha2.PermissionClaim {
		return apisv1alpha2.PermissionClaim{
			GroupResource: apisv1alpha2.GroupResource{Resource: resource},
			Verbs:         verbs,
		}
	}
	scoped := func(state apisv1alpha2.AcceptablePermissionClaimState, claim apisv1alpha2.PermissionClaim) apisv1alpha2.AcceptablePermissionClaim {
		return apisv1alpha2.AcceptablePermissionClaim{
			ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{PermissionClaim: claim},
			State:                 state,
		}
	}

	// widgets exports widgets and claims configmaps, secrets, listing serviceaccounts, their token and some subresources
	export := &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets"},
		Spec: apisv1alpha2.APIExportSpec{
			PermissionClaims: []apisv1alpha2.PermissionClaim{
				claim("configmaps", "get", "patch"),
				claim("secrets", "*"),
				claim("serviceaccounts", "list"),
				claim("serviceaccounts/token", "create"),
				claim("pods", "delete"),
				claim("replicasets", "list"),
				claim("replicasets/scale", "update"),
				claim("nodes/proxy", "create"),
				claim("namespaces/scale", "get"),
			},
		},
	}
	// the consumer accepted all of them but the secrets
	binding := &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets"},
		Spec: apisv1alpha2.APIBindingSpec{
			Reference: apisv1alpha2.BindingReference{
				Export: &apisv1alpha2.ExportBindingReference{
					Path: "root:provider",
					Name: "widgets",
				},
			},
			PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
				scoped(apisv1alpha2.ClaimAccepted, claim("configmaps", "*")),
				scoped(apisv1alpha2.ClaimRejected, claim("secrets", "*")),
				scoped(apisv1alpha2.ClaimAccepted, claim("serviceaccounts", "list")),
				scoped(apisv1alpha2.ClaimAccepted, claim("serviceaccounts/token", "create")),
				scoped(apisv1alpha2.ClaimAccepted, claim("pods", "delete")),
				scoped(apisv1alpha2.ClaimAccepted, claim("replicasets", "list")),
				scoped(apisv1alpha2.ClaimAccepted, claim("replicasets/scale", "update")),
				scoped(apisv1alpha2.ClaimAccepted, claim("nodes/proxy", "create")),
				scoped(apisv1alpha2.ClaimRejected, claim("namespaces/scale", "get")),
			},
		},
		Status: apisv1alpha2.APIBindingStatus{
			APIExportClusterName: provider.String(),
			BoundResources: []apisv1alpha2.BoundAPIResource{{
				Group:    "example.io",
				Resource: "widgets",
			}},
		},
	}
	// another export of the provider the consumer did not bind
	unbound := &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "unbound"},
		Spec: apisv1alpha2.APIExportSpec{
			PermissionClaims: []apisv1alpha2.PermissionClaim{claim("configmaps", "*")},
		},
	}
	exports := map[string]*apisv1alpha2.APIExport{
		export.Name:  export,
		unbound.Name: unbound,
	}
	errLookup := errors.New("lookup failed")

	group := APIExportGroup(provider, export.Name)

	cases := map[string]struct {
		groups       []string
		phase        corev1alpha1.LogicalClusterPhaseType
		verb         string
		apiGroup     string
		resource     string
		subresource  string
		nonResource  bool
		deepSAR      bool
		bindingsErr  error
		wantDecision authorizer.Decision
		wantReason   string
		wantErr      error
	}{
		"bound resource is allowed with every verb": {
			groups:       []string{"team", group},
			verb:         "deletecollection",
			apiGroup:     "example.io",
			resource:     "widgets",
			wantDecision: authorizer.DecisionAllow,
			wantReason:   `provided to APIExport "provider"|"widgets" by APIBinding "widgets"`,
		},
		"bound resource is allowed when addressed by identity": {
			groups:       []string{group},
			verb:         "list",
			apiGroup:     "example.io",
			resource:     "widgets:abcdef",
			wantDecision: authorizer.DecisionAllow,
			wantReason:   `provided to APIExport "provider"|"widgets" by APIBinding "widgets"`,
		},
		"bound resource of another group is denied": {
			groups:       []string{group},
			verb:         "get",
			apiGroup:     "other.io",
			resource:     "widgets",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		"claimed verb is allowed": {
			groups:       []string{group},
			verb:         "patch",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionAllow,
			wantReason:   `provided to APIExport "provider"|"widgets" by APIBinding "widgets"`,
		},
		"update the virtual workspace sends for a claimed patch is allowed": {
			groups:       []string{group},
			verb:         "update",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionAllow,
			wantReason:   `provided to APIExport "provider"|"widgets" by APIBinding "widgets"`,
		},
		"get the virtual workspace sends before a claimed delete is allowed": {
			groups:       []string{group},
			verb:         "get",
			resource:     "pods",
			wantDecision: authorizer.DecisionAllow,
			wantReason:   `provided to APIExport "provider"|"widgets" by APIBinding "widgets"`,
		},
		// Locks in that the export side of a claim bounds the verbs, too.
		"verb only the binding allows is denied": {
			groups:       []string{group},
			verb:         "create",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		"update is not implied by a claimed delete": {
			groups:       []string{group},
			verb:         "update",
			resource:     "pods",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		"rejected claim is denied": {
			groups:       []string{group},
			verb:         "get",
			resource:     "secrets",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		"unclaimed resource is denied": {
			groups:       []string{group},
			verb:         "get",
			resource:     "namespaces",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		"claimed subresource is allowed": {
			groups:       []string{group},
			verb:         "create",
			resource:     "serviceaccounts",
			subresource:  "token",
			wantDecision: authorizer.DecisionAllow,
			wantReason:   `provided to APIExport "provider"|"widgets" by APIBinding "widgets"`,
		},
		// Locks in that a claimed token creation works without a claim to get the
		// service account: the virtual workspace reads it before it forwards the creation.
		"get the virtual workspace sends before a claimed built-in subresource creation is allowed": {
			groups:       []string{group},
			verb:         "get",
			resource:     "serviceaccounts",
			wantDecision: authorizer.DecisionAllow,
			wantReason:   `parent of a subresource provided to APIExport "provider"|"widgets" by APIBinding "widgets"`,
		},
		"get the virtual workspace sends before a claimed scale update is allowed": {
			groups:       []string{group},
			verb:         "get",
			apiGroup:     "",
			resource:     "replicasets:abcdef",
			wantDecision: authorizer.DecisionAllow,
			wantReason:   `parent of a subresource provided to APIExport "provider"|"widgets" by APIBinding "widgets"`,
		},
		"claimed subresource allows no other verb on its parent": {
			groups:       []string{group},
			verb:         "update",
			resource:     "serviceaccounts",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		"claimed subresource the virtual workspace reads no parent for allows nothing on its parent": {
			groups:       []string{group},
			verb:         "get",
			resource:     "nodes",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		"rejected subresource claim allows nothing on its parent": {
			groups:       []string{group},
			verb:         "get",
			resource:     "namespaces",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		"unclaimed subresource of a claimed resource is denied": {
			groups:       []string{group},
			verb:         "get",
			resource:     "pods",
			subresource:  "log",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		"APIBindings are readable": {
			groups:       []string{group},
			verb:         "list",
			apiGroup:     apisv1alpha2.SchemeGroupVersion.Group,
			resource:     "apibindings",
			wantDecision: authorizer.DecisionAllow,
			wantReason:   `APIBindings are readable for APIExport "provider"|"widgets"`,
		},
		"APIBindings are not writable": {
			groups:       []string{group},
			verb:         "update",
			apiGroup:     apisv1alpha2.SchemeGroupVersion.Group,
			resource:     "apibindings",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		"APIBinding status is denied": {
			groups:       []string{group},
			verb:         "get",
			apiGroup:     apisv1alpha2.SchemeGroupVersion.Group,
			resource:     "apibindings",
			subresource:  "status",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		// Locks in that the group is a ceiling: nothing of such an identity falls through to the grants.
		"export without an APIBinding is denied": {
			groups:       []string{APIExportGroup(provider, unbound.Name)},
			verb:         "get",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		"export of the same name in another cluster is denied": {
			groups:       []string{APIExportGroup("elsewhere", export.Name)},
			verb:         "get",
			apiGroup:     "example.io",
			resource:     "widgets",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		"export that does not exist is denied": {
			groups:       []string{APIExportGroup(provider, "gone")},
			verb:         "get",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		"group naming no export is denied": {
			groups:       []string{"system:kcp:apiexport:provider"},
			verb:         "get",
			apiGroup:     "example.io",
			resource:     "widgets",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not provided to the APIExport by an APIBinding",
		},
		"non-resource request is denied": {
			groups:       []string{group},
			verb:         "get",
			nonResource:  true,
			wantDecision: authorizer.DecisionDeny,
			wantReason:   "not a resource request",
		},
		"logical cluster that is not accessible is denied": {
			groups:       []string{group},
			phase:        corev1alpha1.LogicalClusterPhaseScheduling,
			verb:         "get",
			apiGroup:     "example.io",
			resource:     "widgets",
			wantDecision: authorizer.DecisionDeny,
			wantReason:   `not permitted due to phase "Scheduling"`,
		},
		"request without the group is not its concern": {
			groups:       []string{"team", "system:kcp:admin"},
			verb:         "get",
			apiGroup:     "example.io",
			resource:     "widgets",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   "no apiexport group",
		},
		"deep SAR is skipped": {
			groups:       []string{group},
			deepSAR:      true,
			verb:         "get",
			apiGroup:     "example.io",
			resource:     "widgets",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   "deep SAR request",
		},
		"lookup error allows nothing": {
			groups:       []string{group},
			bindingsErr:  errLookup,
			verb:         "get",
			apiGroup:     "example.io",
			resource:     "widgets",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   "error getting APIBindings",
			wantErr:      errLookup,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			ctx := genericapirequest.WithCluster(t.Context(), genericapirequest.Cluster{Name: consumer})
			if cas.deepSAR {
				ctx = context.WithValue(ctx, deepSARKey, true)
			}

			phase := cas.phase
			if phase == "" {
				phase = corev1alpha1.LogicalClusterPhaseReady
			}

			a := NewAPIExportGroupsAuthorizer(
				func(logicalcluster.Name) (*corev1alpha1.LogicalCluster, error) {
					return &corev1alpha1.LogicalCluster{Status: corev1alpha1.LogicalClusterStatus{Phase: phase}}, nil
				},
				func(cluster logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error) {
					if cas.bindingsErr != nil {
						return nil, cas.bindingsErr
					}
					if cluster != consumer {
						return nil, nil
					}
					return []*apisv1alpha2.APIBinding{binding}, nil
				},
				func(cluster logicalcluster.Name, name string) (*apisv1alpha2.APIExport, error) {
					found, ok := exports[name]
					if cluster != provider || !ok {
						return nil, apierrors.NewNotFound(apisv1alpha2.Resource("apiexports"), name)
					}
					return found, nil
				},
			)

			attr := authorizer.AttributesRecord{
				User:            &user.DefaultInfo{Name: "owner", Groups: cas.groups},
				Verb:            cas.verb,
				APIGroup:        cas.apiGroup,
				Resource:        cas.resource,
				Subresource:     cas.subresource,
				ResourceRequest: !cas.nonResource,
			}

			decision, reason, err := a.Authorize(ctx, attr)
			if cas.wantErr != nil {
				require.ErrorIs(t, err, cas.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, cas.wantDecision, decision)
			assert.Equal(t, cas.wantReason, reason)
		})
	}
}

// TestAPIExportGroupsAuthorizer_severalBindings validates that all APIBindings are considered when authorizing a request of an APIExport.
func TestAPIExportGroupsAuthorizer_severalBindings(t *testing.T) {
	t.Parallel()

	binding := func(name, resource string, verbs ...string) *apisv1alpha2.APIBinding {
		return &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: apisv1alpha2.APIBindingSpec{
				Reference: apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Name: "widgets"}},
				PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{{
					ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
						PermissionClaim: apisv1alpha2.PermissionClaim{
							GroupResource: apisv1alpha2.GroupResource{Resource: resource},
							Verbs:         verbs,
						},
					},
					State: apisv1alpha2.ClaimAccepted,
				}},
			},
			Status: apisv1alpha2.APIBindingStatus{APIExportClusterName: "provider"},
		}
	}
	export := &apisv1alpha2.APIExport{Spec: apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{
		{GroupResource: apisv1alpha2.GroupResource{Resource: "secrets"}, Verbs: []string{"create", "get", "list", "watch"}},
		{GroupResource: apisv1alpha2.GroupResource{Resource: "serviceaccounts"}, Verbs: []string{"list"}},
		{GroupResource: apisv1alpha2.GroupResource{Resource: "serviceaccounts/token"}, Verbs: []string{"create"}},
	}}}
	create := binding("a", "secrets", "create", "delete")
	read := binding("b", "secrets", "get", "list", "watch")
	token := binding("c", "serviceaccounts/token", "create")
	token.Spec.PermissionClaims = append(token.Spec.PermissionClaims, binding("", "serviceaccounts", "list").Spec.PermissionClaims...)

	for order, bindings := range map[string][]*apisv1alpha2.APIBinding{
		"create first": {create, read, token},
		"create last":  {token, read, create},
	} {
		a := NewAPIExportGroupsAuthorizer(
			func(logicalcluster.Name) (*corev1alpha1.LogicalCluster, error) {
				return &corev1alpha1.LogicalCluster{Status: corev1alpha1.LogicalClusterStatus{Phase: corev1alpha1.LogicalClusterPhaseReady}}, nil
			},
			func(logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error) { return bindings, nil },
			func(logicalcluster.Name, string) (*apisv1alpha2.APIExport, error) { return export, nil },
		)
		for request, expected := range map[[2]string]authorizer.Decision{
			{"create", "secrets"}:         authorizer.DecisionAllow,
			{"get", "secrets"}:            authorizer.DecisionAllow,
			{"list", "secrets"}:           authorizer.DecisionAllow,
			{"watch", "secrets"}:          authorizer.DecisionAllow,
			{"get", "serviceaccounts"}:    authorizer.DecisionAllow,
			{"delete", "secrets"}:         authorizer.DecisionDeny,
			{"update", "secrets"}:         authorizer.DecisionDeny,
			{"create", "serviceaccounts"}: authorizer.DecisionDeny,
		} {
			t.Run(order+" "+request[0]+" "+request[1], func(t *testing.T) {
				t.Parallel()

				ctx := genericapirequest.WithCluster(t.Context(), genericapirequest.Cluster{Name: "consumer"})
				decision, _, err := a.Authorize(ctx, authorizer.AttributesRecord{
					User:            &user.DefaultInfo{Name: "owner", Groups: []string{APIExportGroup("provider", "widgets")}},
					Verb:            request[0],
					Resource:        request[1],
					ResourceRequest: true,
				})
				require.NoError(t, err)
				require.Equal(t, expected, decision)
			})
		}
	}
}

func Test_apiExportGroups(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		groups        []string
		expected      []apiExportGroup
		expectedFound bool
	}{
		"no group": {
			groups: []string{"system:authenticated", "system:kcp:admin"},
		},
		"group names cluster and export": {
			groups:        []string{"team", APIExportGroup("provider", "widgets.example.io")},
			expected:      []apiExportGroup{{cluster: "provider", name: "widgets.example.io"}},
			expectedFound: true,
		},
		// Locks in that a malformed group still marks the identity, so it is denied instead of falling through.
		"group without export name is found but names nothing": {
			groups:        []string{"system:kcp:apiexport:provider"},
			expectedFound: true,
		},
		"group with a path instead of a cluster name is found but names nothing": {
			groups:        []string{"system:kcp:apiexport:root:provider:widgets"},
			expectedFound: true,
		},
		"bare prefix is found but names nothing": {
			groups:        []string{"system:kcp:apiexport:"},
			expectedFound: true,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			named, found := apiExportGroups(cas.groups)

			assert.Equal(t, cas.expected, named)
			assert.Equal(t, cas.expectedFound, found)
		})
	}
}
