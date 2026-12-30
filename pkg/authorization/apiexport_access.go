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
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/authorization/authorizer"

	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"

	"github.com/kcp-dev/kcp/pkg/permissionclaim"
)

// WildcardVerb in a permission claim stands for every verb.
const WildcardVerb = "*"

// APIBindingsForExport returns the APIBindings among bindings that bind the
// APIExport exportName of the logical cluster exportCluster, sorted by name.
// A logical cluster can bind the same APIExport more than once.
func APIBindingsForExport(bindings []*apisv1alpha2.APIBinding, exportCluster, exportName string) []*apisv1alpha2.APIBinding {
	var found []*apisv1alpha2.APIBinding
	for _, binding := range bindings {
		if binding == nil {
			continue
		}

		if binding.Spec.Reference.Export == nil || binding.Spec.Reference.Export.Name != exportName {
			continue
		}

		// During binding initialization, Status.APIExportClusterName may not be set yet.
		// Fall back to matching via the spec path.
		if binding.Status.APIExportClusterName == exportCluster ||
			binding.Status.APIExportClusterName == "" && binding.Spec.Reference.Export.Path == exportCluster {
			found = append(found, binding)
		}
	}

	slices.SortFunc(found, func(a, b *apisv1alpha2.APIBinding) int {
		return strings.Compare(a.Name, b.Name)
	})
	return found
}

// APIExportSelectors returns the selectors of the objects bindings provide to
// the owner of export for the verb of attr.
// Every selector comes from a single permission claim that also grants the verb,
// so an object is provided if any of them selects it.
// The request is not provided at all if there is none.
func APIExportSelectors(export *apisv1alpha2.APIExport, bindings []*apisv1alpha2.APIBinding, attr authorizer.Attributes, identityHash string) []apisv1alpha2.PermissionClaimSelector {
	verbClaimed := func(claimed sets.Set[string]) bool {
		return claimed.HasAny(attr.GetVerb(), WildcardVerb)
	}

	selectors := make([]apisv1alpha2.PermissionClaimSelector, 0, len(bindings))
	for _, binding := range bindings {
		selectors = append(selectors, providedSelectors(export, binding, attr, identityHash, verbClaimed)...)
	}
	return selectors
}

// APIExportProvides reports whether binding provides any object of the resource
// of attr to the owner of export: as a resource bound from the export, or through
// a permission claim of the export that the binding accepted.
// Every verb is provided on a bound resource.
// verbClaimed decides whether the verbs a permission claim allows cover the request.
func APIExportProvides(export *apisv1alpha2.APIExport, binding *apisv1alpha2.APIBinding, attr authorizer.Attributes, verbClaimed func(claimed sets.Set[string]) bool) bool {
	return len(providedSelectors(export, binding, attr, "", verbClaimed)) > 0
}

// providedSelectors returns the selectors of the objects APIExportProvides reports on.
// A claim for a subresource only applies to the objects that the claim for its
// parent resource selects, in the same APIBinding and for the same identity.
func providedSelectors(export *apisv1alpha2.APIExport, binding *apisv1alpha2.APIBinding, attr authorizer.Attributes, identityHash string, verbClaimed func(claimed sets.Set[string]) bool) []apisv1alpha2.PermissionClaimSelector {
	// check if request is for a bound resource.
	for _, resource := range binding.Status.BoundResources {
		if resource.Group == attr.GetAPIGroup() && resource.Resource == attr.GetResource() &&
			(identityHash == "" || resource.Schema.IdentityHash == identityHash) {
			return []apisv1alpha2.PermissionClaimSelector{{MatchAll: true}}
		}
	}

	// Another finalizer can retain the binding after its claims have been withdrawn.
	if permissionclaim.Withdrawn(binding) {
		return nil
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
	var selectors []apisv1alpha2.PermissionClaimSelector
	for _, permissionClaim := range binding.Spec.PermissionClaims {
		if permissionClaim.State != apisv1alpha2.ClaimAccepted {
			// if the claim is not accepted it cannot be used.
			continue
		}

		if !binding.DeletionTimestamp.IsZero() && !permissionclaim.GrantedDuringDeletion(binding, permissionClaim.PermissionClaim) {
			continue
		}

		if permissionClaim.Group != normalizedGR.Group {
			continue
		}

		if identityHash != "" && permissionClaim.IdentityHash != identityHash {
			// the claim grants objects stored with another identity
			continue
		}

		selector := permissionClaim.Selector
		switch {
		case permissionClaim.Resource == claimedResource:
			// claim for the requested resource/subresource
			if sub != "" {
				parent, found := parentClaim(export, binding, permissionClaim.PermissionClaim, normalizedGR.Resource)
				if !found {
					continue
				}
				selector = permissionclaim.Intersect(selector, parent.Selector)
			}
		case sub == "status" && permissionClaim.Resource == normalizedGR.Resource:
			// status inherits the parent claim unless the export
			// claims status for the same identity
			if exportClaimsResource(export, normalizedGR.Group, claimedResource, permissionClaim.IdentityHash) {
				continue
			}
		default:
			continue
		}

		allowedVerbs := permissionclaim.AllowedVerbs(permissionClaim.Verbs, permissionclaim.ExportedVerbs(export, permissionClaim.PermissionClaim))
		if verbClaimed(allowedVerbs) {
			selectors = append(selectors, selector)
		}
	}

	return selectors
}

// parentClaim returns the claim binding accepted for the parent resource of the subresource claim.
// The export claims a resource only once, so its identity is the one the resource is served with.
func parentClaim(export *apisv1alpha2.APIExport, binding *apisv1alpha2.APIBinding, claim apisv1alpha2.PermissionClaim, resource string) (apisv1alpha2.ScopedPermissionClaim, bool) {
	claim.Resource = resource
	for _, accepted := range binding.Spec.PermissionClaims {
		if !binding.DeletionTimestamp.IsZero() && !permissionclaim.GrantedDuringDeletion(binding, accepted.PermissionClaim) {
			continue
		}
		if accepted.State == apisv1alpha2.ClaimAccepted && accepted.EqualGRI(claim) &&
			permissionclaim.AllowedVerbs(accepted.Verbs, permissionclaim.ExportedVerbs(export, claim)).Len() > 0 {
			return accepted.ScopedPermissionClaim, true
		}
	}
	return apisv1alpha2.ScopedPermissionClaim{}, false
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
