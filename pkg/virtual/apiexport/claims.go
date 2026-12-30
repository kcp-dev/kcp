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
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"

	"github.com/kcp-dev/kcp/pkg/authorization"
)

// ClaimSelectors returns the selectors of the permission claims that grant attr
// to the APIExport the request is served for.
// The claims are those the logical cluster of the request accepted for the identity the request was dispatched with.
// An object is granted if any of the selectors selects it.
type ClaimSelectors func(ctx context.Context, attr authorizer.Attributes) ([]apisv1alpha2.PermissionClaimSelector, error)

// Lookup reads the APIExports and APIBindings the virtual workspace decides on.
type Lookup struct {
	GetAPIExport func(cluster logicalcluster.Name, name string) (*apisv1alpha2.APIExport, error)
	// GetAPIBindings returns all APIBindings of a logical cluster.
	GetAPIBindings func(cluster logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error)
}

// Bindings returns the APIBindings of the logical cluster consumer to the APIExport.
func (l Lookup) Bindings(consumer, exportCluster logicalcluster.Name, exportName string) ([]*apisv1alpha2.APIBinding, error) {
	bindings, err := l.GetAPIBindings(consumer)
	if err != nil {
		return nil, fmt.Errorf("error getting APIBindings: %w", err)
	}
	return authorization.APIBindingsForExport(bindings, exportCluster.String(), exportName), nil
}

// ClaimSelectors returns the ClaimSelectors on top of the lookup.
// reserved reports whether a resource is a reserved API, only these are served without an identity.
func (l Lookup) ClaimSelectors(reserved func(resource schema.GroupResource) bool) ClaimSelectors {
	return func(ctx context.Context, attr authorizer.Attributes) ([]apisv1alpha2.PermissionClaimSelector, error) {
		cluster, err := genericapirequest.ValidClusterFrom(ctx)
		if err != nil {
			return nil, fmt.Errorf("error getting valid cluster from context: %w", err)
		}
		request, err := RequestFrom(ctx)
		if err != nil {
			return nil, err
		}

		resource := schema.GroupResource{Group: attr.GetAPIGroup(), Resource: attr.GetResource()}
		identityHash := request.DispatchedTo.IdentityHash
		if identityHash == "" && !reserved(resource) {
			// without an identity the claims of every identity would grant the request
			return nil, fmt.Errorf("%s is served without an identity but is not a reserved API", resource)
		}

		export, err := l.GetAPIExport(request.ExportCluster, request.ExportName)
		if err != nil {
			return nil, fmt.Errorf("error getting APIExport: %w", err)
		}
		bindings, err := l.Bindings(cluster.Name, request.ExportCluster, request.ExportName)
		if err != nil {
			return nil, err
		}

		return authorization.APIExportSelectors(export, bindings, attr, identityHash), nil
	}
}
