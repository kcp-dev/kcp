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

package permissionclaim

import (
	"slices"

	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
)

// LabelsRemainReason is the reason for condition BindingResourceDeleteSuccess that the instances of the bound
// resources are gone, but the claim labels have not been withdrawn from the claimed objects yet.
const LabelsRemainReason = "PermissionClaimLabelsRemain"

// Withdrawn reports whether the claim labels of binding are withdrawn from the claimed objects.
// When an APIBinding is being deleted the objects of its bound
// resources must be cleaned up by the providers, who need the claims to
// do the cleanup.
func Withdrawn(binding *apisv1alpha2.APIBinding) bool {
	if binding.DeletionTimestamp.IsZero() {
		return false
	}
	return conditions.IsTrue(binding, apisv1alpha2.BindingResourceDeleteSuccess) ||
		conditions.GetReason(binding, apisv1alpha2.BindingResourceDeleteSuccess) == LabelsRemainReason
}

// grantedDuringDeletion reports whether a deleting binding still grants claim.
func grantedDuringDeletion(binding *apisv1alpha2.APIBinding, claim apisv1alpha2.PermissionClaim) bool {
	return slices.ContainsFunc(binding.Status.AppliedPermissionClaims, func(applied apisv1alpha2.ScopedPermissionClaim) bool {
		return applied.EqualGRI(claim)
	})
}
