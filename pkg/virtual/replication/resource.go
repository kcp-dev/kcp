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

package replication

import (
	"slices"

	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	cachev1alpha1 "github.com/kcp-dev/sdk/apis/cache/v1alpha1"
	cachev1alpha1helper "github.com/kcp-dev/sdk/apis/cache/v1alpha1/helper"
)

// ResourceSchemaFor returns the resource of export that is stored in endpointSlice or nil if there is none.
//
// What the virtual workspace serves and what it authorizes must be the same resource.
// References of other kinds may carry the name of the endpoint slice and do not count.
func ResourceSchemaFor(export *apisv1alpha2.APIExport, endpointSlice *cachev1alpha1.ClusterCachedResourceEndpointSlice) *apisv1alpha2.ResourceSchema {
	resIdx := slices.IndexFunc(export.Spec.Resources, func(res apisv1alpha2.ResourceSchema) bool {
		return cachev1alpha1helper.IsClusterCachedResourceEndpointSliceResourceStorage(&res.Storage) &&
			res.Storage.Virtual.Reference.Name == endpointSlice.Name
	})
	if resIdx < 0 {
		return nil
	}
	return &export.Spec.Resources[resIdx]
}
