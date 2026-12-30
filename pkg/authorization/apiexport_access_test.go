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
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authorization/authorizer"

	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
)

func TestAPIBindingsForExport(t *testing.T) {
	t.Parallel()

	binding := func(name, exportPath, exportName, statusCluster string) *apisv1alpha2.APIBinding {
		return &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: apisv1alpha2.APIBindingSpec{
				Reference: apisv1alpha2.BindingReference{
					Export: &apisv1alpha2.ExportBindingReference{
						Path: exportPath,
						Name: exportName,
					},
				},
			},
			Status: apisv1alpha2.APIBindingStatus{APIExportClusterName: statusCluster},
		}
	}

	cases := map[string]struct {
		bindings []*apisv1alpha2.APIBinding
		expected []string
	}{
		"no bindings": {},
		"bound binding is matched by the resolved cluster": {
			bindings: []*apisv1alpha2.APIBinding{
				binding("other", "root:provider", "widgets", "elsewhere"),
				binding("bound", "root:provider", "widgets", "provider"),
			},
			expected: []string{"bound"},
		},
		"all bindings of the export are found sorted by name": {
			bindings: []*apisv1alpha2.APIBinding{
				binding("second", "root:provider", "widgets", "provider"),
				binding("first", "root:provider", "widgets", "provider"),
			},
			expected: []string{"first", "second"},
		},
		"initializing binding without a resolved cluster is matched by its spec path": {
			bindings: []*apisv1alpha2.APIBinding{binding("initializing", "provider", "widgets", "")},
			expected: []string{"initializing"},
		},
		// Locks in that the spec path is only a fallback: once resolved, the status decides.
		"binding resolved to another cluster is not matched by its spec path": {
			bindings: []*apisv1alpha2.APIBinding{binding("resolved", "provider", "widgets", "elsewhere")},
		},
		"initializing binding with another spec path is not matched": {
			bindings: []*apisv1alpha2.APIBinding{binding("initializing", "root:provider", "widgets", "")},
		},
		"binding of another export in the same cluster is not matched": {
			bindings: []*apisv1alpha2.APIBinding{binding("gadgets", "root:provider", "gadgets", "provider")},
		},
		"nil binding and binding without an export reference are skipped": {
			bindings: []*apisv1alpha2.APIBinding{
				nil,
				{ObjectMeta: metav1.ObjectMeta{Name: "unreferenced"}, Status: apisv1alpha2.APIBindingStatus{APIExportClusterName: "provider"}},
				binding("bound", "root:provider", "widgets", "provider"),
			},
			expected: []string{"bound"},
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			var found []string
			for _, binding := range APIBindingsForExport(cas.bindings, "provider", "widgets") {
				found = append(found, binding.Name)
			}
			require.Equal(t, cas.expected, found)
		})
	}
}

func TestAPIExportSelectors(t *testing.T) {
	t.Parallel()

	matchAll := apisv1alpha2.PermissionClaimSelector{MatchAll: true}
	readable := apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"readable": "yes"}}}
	claim := func(resource string, verbs ...string) apisv1alpha2.PermissionClaim {
		return apisv1alpha2.PermissionClaim{GroupResource: apisv1alpha2.GroupResource{Resource: resource}, Verbs: verbs}
	}
	binding := func(name string, selector apisv1alpha2.PermissionClaimSelector, claims ...apisv1alpha2.PermissionClaim) *apisv1alpha2.APIBinding {
		b := &apisv1alpha2.APIBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
		for _, claim := range claims {
			b.Spec.PermissionClaims = append(b.Spec.PermissionClaims, apisv1alpha2.AcceptablePermissionClaim{
				ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{PermissionClaim: claim, Selector: selector},
				State:                 apisv1alpha2.ClaimAccepted,
			})
		}
		return b
	}

	withIdentity := func(identity string, claim apisv1alpha2.PermissionClaim) apisv1alpha2.PermissionClaim {
		claim.IdentityHash = identity
		return claim
	}

	export := &apisv1alpha2.APIExport{Spec: apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{
		claim("secrets", "create", "get", "update"),
		claim("serviceaccounts", "*"),
		claim("serviceaccounts/token", "create"),
		withIdentity("a", claim("cowboys", "get")),
		withIdentity("b", claim("cowboys/status", "update")),
	}}}
	other := apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"other": "yes"}}}
	createAll := binding("create-all", matchAll, claim("secrets", "create"), claim("serviceaccounts", "*"))
	readSelected := binding("read-selected", readable, claim("secrets", "get", "list"))
	// the claim for the parent resource selects other objects than the one for the subresource
	mint := binding("mint", readable, claim("serviceaccounts/token", "create"))
	mint.Spec.PermissionClaims = append(mint.Spec.PermissionClaims, binding("", other, claim("serviceaccounts", "list")).Spec.PermissionClaims...)
	mintWithoutParent := binding("mint-without-parent", matchAll, claim("serviceaccounts/token", "create"))
	cowboys := binding("cowboys", matchAll, withIdentity("a", claim("cowboys", "get")), withIdentity("b", claim("cowboys/status", "update")))
	bound := binding("bound", matchAll)
	bound.Status.BoundResources = []apisv1alpha2.BoundAPIResource{{Resource: "widgets"}}
	bindings := []*apisv1alpha2.APIBinding{bound, cowboys, createAll, mint, mintWithoutParent, readSelected}

	cases := map[string]struct {
		verb, resource, subresource string
		identity                    string
		expected                    []apisv1alpha2.PermissionClaimSelector
	}{
		"verb of the claim on all objects": {
			verb:     "create",
			resource: "secrets",
			expected: []apisv1alpha2.PermissionClaimSelector{matchAll},
		},
		"verb of the claim on selected objects": {
			verb:     "get",
			resource: "secrets",
			expected: []apisv1alpha2.PermissionClaimSelector{readable},
		},
		"status inherits the claims of its parent": {
			verb:        "get",
			resource:    "secrets",
			subresource: "status",
			expected:    []apisv1alpha2.PermissionClaimSelector{readable},
		},
		// Locks in that the claim for the parent resource of another APIBinding does not count.
		"subresource is limited to what the parent claim of the same binding selects": {
			verb:        "create",
			resource:    "serviceaccounts",
			subresource: "token",
			expected: []apisv1alpha2.PermissionClaimSelector{{
				LabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"readable": "yes", "other": "yes"}},
			}},
		},
		// Locks in that status claimed for one identity does not grant writes to the resource served with another.
		"subresource claimed for another identity than its parent": {
			verb:        "update",
			resource:    "cowboys",
			subresource: "status",
		},
		"claim for the identity the request is stored with": {
			verb:     "get",
			resource: "cowboys",
			identity: "a",
			expected: []apisv1alpha2.PermissionClaimSelector{matchAll},
		},
		// Locks in that a request dispatched to the storage of one identity is not granted by the claim for another.
		"claim for another identity than the request is stored with": {
			verb:     "get",
			resource: "cowboys",
			identity: "b",
		},
		"resource bound with another identity than the request is stored with": {
			verb:     "get",
			resource: "widgets",
			identity: "b",
		},
		"verb the export does not claim": {
			verb:     "list",
			resource: "secrets",
		},
		"resource bound by another binding": {
			verb:     "get",
			resource: "widgets",
			expected: []apisv1alpha2.PermissionClaimSelector{matchAll},
		},
		"resource neither bound nor claimed by any one": {
			verb:     "get",
			resource: "configmaps",
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			attr := authorizer.AttributesRecord{Verb: cas.verb, Resource: cas.resource, Subresource: cas.subresource, ResourceRequest: true}
			reversed := slices.Clone(bindings)
			slices.Reverse(reversed)

			require.ElementsMatch(t, cas.expected, APIExportSelectors(export, bindings, attr, cas.identity))
			require.ElementsMatch(t, cas.expected, APIExportSelectors(export, reversed, attr, cas.identity), "the order of the bindings must not matter")
		})
	}
}
