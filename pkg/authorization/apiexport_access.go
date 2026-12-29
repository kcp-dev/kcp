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
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/authorization/authorizer"

	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"

	"github.com/kcp-dev/kcp/pkg/permissionclaim"
)

// WildcardVerb in a permission claim stands for every verb.
const WildcardVerb = "*"

// APIBindingForExport returns the APIBinding among bindings that binds the
// APIExport exportName of the logical cluster exportCluster, nil if there is none.
func APIBindingForExport(bindings []*apisv1alpha2.APIBinding, exportCluster, exportName string) *apisv1alpha2.APIBinding {
	for _, binding := range bindings {
		if binding == nil {
			continue
		}

		if binding.Spec.Reference.Export == nil || binding.Spec.Reference.Export.Name != exportName {
			continue
		}

		if binding.Status.APIExportClusterName == exportCluster {
			return binding
		}

		// During binding initialization, Status.APIExportClusterName may not be set yet.
		// Fall back to matching via the spec path.
		if binding.Status.APIExportClusterName == "" && binding.Spec.Reference.Export.Path == exportCluster {
			return binding
		}
	}

	return nil
}

// APIExportProvides reports whether binding provides the resource of attr to
// the owner of export: as a resource bound from the export, or through a
// permission claim of the export that the binding accepted.
// Every verb is provided on a bound resource.
// verbClaimed decides whether the verbs a permission claim allows cover the request.
func APIExportProvides(export *apisv1alpha2.APIExport, binding *apisv1alpha2.APIBinding, attr authorizer.Attributes, verbClaimed func(claimed sets.Set[string]) bool) bool {
	// check if request is for a bound resource.
	for _, resource := range binding.Status.BoundResources {
		if resource.Group == attr.GetAPIGroup() && resource.Resource == attr.GetResource() {
			return true
		}
	}

	// check if a resource claim for this resource has been accepted and has correct verbs.
	// normalize the requested group/resource to handle the events.k8s.io ↔ core/v1 equivalence.
	normalizedGR := permissionclaim.NormalizeEventGroupResource(schema.GroupResource{Group: attr.GetAPIGroup(), Resource: attr.GetResource()})
	sub := attr.GetSubresource()
	claimedResource := normalizedGR.Resource
	if sub != "" {
		// subresources must be claimed explicitly, except status which
		// may inherit the parent resource claim
		claimedResource = normalizedGR.Resource + "/" + sub
	}
	for _, permissionClaim := range binding.Spec.PermissionClaims {
		if permissionClaim.State != apisv1alpha2.ClaimAccepted {
			// if the claim is not accepted it cannot be used.
			continue
		}

		if permissionClaim.Group != normalizedGR.Group {
			continue
		}

		switch {
		case permissionClaim.Resource == claimedResource:
			// claim for the requested resource/subresource
		case sub == "status" && permissionClaim.Resource == normalizedGR.Resource:
			// status inherits the parent claim unless the export
			// claims status for the same identity
			if exportClaimsResource(export, normalizedGR.Group, claimedResource, permissionClaim.IdentityHash) {
				continue
			}
		default:
			continue
		}

		apiBindingVerbs := sets.New(permissionClaim.Verbs...)

		apiExportVerbs := sets.New[string]()
		for _, exportPermissionClaim := range export.Spec.PermissionClaims {
			if exportPermissionClaim.EqualGRI(permissionClaim.PermissionClaim) {
				apiExportVerbs.Insert(exportPermissionClaim.Verbs...)
				break
			}
		}

		// a wildcard on either side allows everything the other side allows.
		var allowedVerbs sets.Set[string]
		switch {
		case apiExportVerbs.Has(WildcardVerb):
			allowedVerbs = apiBindingVerbs
		case apiBindingVerbs.Has(WildcardVerb):
			allowedVerbs = apiExportVerbs
		default:
			allowedVerbs = apiBindingVerbs.Intersection(apiExportVerbs)
		}

		if verbClaimed(allowedVerbs) {
			return true
		}
	}

	return false
}

// exportClaimsResource reports whether the APIExport claims group/resource for identityHash.
func exportClaimsResource(export *apisv1alpha2.APIExport, group, resource, identityHash string) bool {
	for _, claim := range export.Spec.PermissionClaims {
		if claim.Group == group && claim.Resource == resource && claim.IdentityHash == identityHash {
			return true
		}
	}
	return false
}
