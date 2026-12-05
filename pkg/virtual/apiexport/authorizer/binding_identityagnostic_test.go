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

package authorizer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/request"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"

	kcpfeatures "github.com/kcp-dev/kcp/pkg/features"
)

// boundAPIClaimCase is a binding and an export that both claim foo/bar (and
// the export also foo/bar/status) with different identity hashes.
func boundAPIClaimCase(attr authorizer.Attributes) (*boundAPIAuthorizer, context.Context) {
	claim := func(resource, identity string) apisv1alpha2.PermissionClaim {
		return apisv1alpha2.PermissionClaim{
			GroupResource: apisv1alpha2.GroupResource{Group: "foo", Resource: resource},
			IdentityHash:  identity,
			Verbs:         []string{"get", "update"},
		}
	}
	auth := &boundAPIAuthorizer{
		getAPIExport: func(string, string) (*apisv1alpha2.APIExport, error) {
			return &apisv1alpha2.APIExport{
				ObjectMeta: metav1.ObjectMeta{Name: "export"},
				Spec: apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{
					claim("bar", "identity-export"),
					claim("bar/status", "identity-other"),
				}},
			}, nil
		},
		getAPIBindingByExport: func(string, string, string) (*apisv1alpha2.APIBinding, error) {
			return &apisv1alpha2.APIBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "binding"},
				Spec: apisv1alpha2.APIBindingSpec{PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{{
					ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
						PermissionClaim: claim("bar", "identity-binding"),
						Selector:        apisv1alpha2.PermissionClaimSelector{MatchAll: true},
					},
					State: apisv1alpha2.ClaimAccepted,
				}}},
			}, nil
		},
		delegate: authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
			return authorizer.DecisionAllow, "delegated", nil
		}),
	}
	ctx := request.WithCluster(context.Background(), request.Cluster{Name: logicalcluster.Name("consumer")})
	ctx = dynamiccontext.WithAPIDomainKey(ctx, "provider/export")
	return auth, ctx
}

// TestBoundAPIAuthorizerClaimMatchingByGate flips a process-wide feature gate,
// so it must not run in parallel with other top-level tests.
//
//nolint:paralleltest // flips the process-global IdentityAgnosticPermissionClaims feature gate
func TestBoundAPIAuthorizerClaimMatchingByGate(t *testing.T) {
	get := &authorizer.AttributesRecord{User: &user.DefaultInfo{}, Verb: "get", APIGroup: "foo", Resource: "bar", ResourceRequest: true}
	updateStatus := &authorizer.AttributesRecord{User: &user.DefaultInfo{}, Verb: "update", APIGroup: "foo", Resource: "bar", Subresource: "status", ResourceRequest: true}

	//nolint:paralleltest // flips the process-global IdentityAgnosticPermissionClaims feature gate
	for _, tc := range []struct {
		name     string
		enabled  bool
		attr     authorizer.Attributes
		decision authorizer.Decision
	}{
		// gate off: claims match by group, resource and identity hash (HEAD).
		{name: "gate off: differing identity does not match", attr: get, decision: authorizer.DecisionDeny},
		{name: "gate off: status denied, parent claim identity differs from the export's", attr: updateStatus, decision: authorizer.DecisionDeny},
		// gate on: stored hashes are ignored, claims match by group and resource.
		{name: "gate on: differing identity matches", enabled: true, attr: get, decision: authorizer.DecisionAllow},
		{name: "gate on: explicit status claim shadows parent inheritance regardless of identity", enabled: true, attr: updateStatus, decision: authorizer.DecisionDeny},
	} {
		t.Run(tc.name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultMutableFeatureGate, kcpfeatures.IdentityAgnosticPermissionClaims, tc.enabled)
			auth, ctx := boundAPIClaimCase(tc.attr)
			dec, _, err := auth.Authorize(ctx, tc.attr)
			require.NoError(t, err)
			require.Equal(t, tc.decision, dec)
		})
	}
}
