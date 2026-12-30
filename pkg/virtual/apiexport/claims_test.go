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

package apiexport

import (
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
)

func TestLookup_ClaimSelectors(t *testing.T) {
	t.Parallel()

	selected := apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"claimed": "yes"}}}
	claim := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{Group: "wildwest.dev", Resource: "cowboys"},
		IdentityHash:  "a",
		Verbs:         []string{"get"},
	}
	bindingTo := func(export string) *apisv1alpha2.APIBinding {
		return &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{Name: export},
			Spec: apisv1alpha2.APIBindingSpec{
				Reference: apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Name: export}},
				PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{{
					ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{PermissionClaim: claim, Selector: selected},
					State:                 apisv1alpha2.ClaimAccepted,
				}},
			},
			Status: apisv1alpha2.APIBindingStatus{APIExportClusterName: "provider"},
		}
	}
	lookup := Lookup{
		GetAPIExport: func(logicalcluster.Name, string) (*apisv1alpha2.APIExport, error) {
			return &apisv1alpha2.APIExport{Spec: apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{claim}}}, nil
		},
		GetAPIBindings: func(cluster logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error) {
			if cluster != "consumer" {
				return nil, nil
			}
			return []*apisv1alpha2.APIBinding{bindingTo("export"), bindingTo("other")}, nil
		},
	}
	claimSelectors := lookup.ClaimSelectors(func(resource schema.GroupResource) bool { return resource.Group == "" })

	cases := map[string]struct {
		cluster   logicalcluster.Name
		domainKey dynamiccontext.APIDomainKey
		identity  string
		expected  []apisv1alpha2.PermissionClaimSelector
		wantError string
	}{
		"claim accepted for the APIExport of the request": {
			cluster:   "consumer",
			domainKey: "provider/export",
			identity:  "a",
			expected:  []apisv1alpha2.PermissionClaimSelector{selected},
		},
		"logical cluster without an APIBinding to the APIExport": {
			cluster:   "elsewhere",
			domainKey: "provider/export",
			identity:  "a",
			expected:  []apisv1alpha2.PermissionClaimSelector{},
		},
		"APIExport no APIBinding refers to": {
			cluster:   "consumer",
			domainKey: "provider/unbound",
			identity:  "a",
			expected:  []apisv1alpha2.PermissionClaimSelector{},
		},
		"request dispatched with another identity than the claim": {
			cluster:   "consumer",
			domainKey: "provider/export",
			identity:  "b",
			expected:  []apisv1alpha2.PermissionClaimSelector{},
		},
		"request without identity for an API that is not reserved": {
			cluster:   "consumer",
			domainKey: "provider/export",
			wantError: "not a reserved API",
		},
		"invalid API domain key": {
			cluster:   "consumer",
			domainKey: "export",
			identity:  "a",
			wantError: "invalid API domain key",
		},
		"no logical cluster": {
			domainKey: "provider/export",
			identity:  "a",
			wantError: "error getting valid cluster from context",
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			ctx := dynamiccontext.WithAPIDomainKey(t.Context(), cas.domainKey)
			if cas.cluster != "" {
				ctx = genericapirequest.WithCluster(ctx, genericapirequest.Cluster{Name: cas.cluster})
			}
			if cas.identity != "" {
				ctx = WithDispatch(ctx, Dispatch{IdentityHash: cas.identity})
			}

			selectors, err := claimSelectors(ctx, authorizer.AttributesRecord{
				Verb:            "get",
				APIGroup:        "wildwest.dev",
				Resource:        "cowboys",
				ResourceRequest: true,
			})
			if cas.wantError != "" {
				require.ErrorContains(t, err, cas.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, cas.expected, selectors)
		})
	}
}
