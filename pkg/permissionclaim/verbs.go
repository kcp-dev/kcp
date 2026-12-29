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
	"k8s.io/apimachinery/pkg/util/sets"

	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
)

const wildcardVerb = "*"

// AllowedVerbs returns the verbs allowed by both the accepted and the exported verbs of a permission claim.
// A wildcard on either side allows everything the other side allows.
func AllowedVerbs(accepted, exported []string) sets.Set[string] {
	acceptedVerbs, exportedVerbs := sets.New(accepted...), sets.New(exported...)
	switch {
	case exportedVerbs.Has(wildcardVerb):
		return acceptedVerbs
	case acceptedVerbs.Has(wildcardVerb):
		return exportedVerbs
	default:
		return acceptedVerbs.Intersection(exportedVerbs)
	}
}

// ExportedVerbs returns the verbs of the permission claim of the APIExport matching claim, nil if there is none.
func ExportedVerbs(export *apisv1alpha2.APIExport, claim apisv1alpha2.PermissionClaim) []string {
	for _, exported := range export.Spec.PermissionClaims {
		if exported.EqualGRI(claim) {
			return exported.Verbs
		}
	}
	return nil
}
