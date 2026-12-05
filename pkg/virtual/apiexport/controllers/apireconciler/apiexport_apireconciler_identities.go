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

package apireconciler

import (
	"context"
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/forwardingregistry"

	"github.com/kcp-dev/kcp/pkg/indexers"
	"github.com/kcp-dev/kcp/pkg/logging"
	"github.com/kcp-dev/kcp/pkg/permissionclaim"
	apiexportbuiltin "github.com/kcp-dev/kcp/pkg/virtual/apiexport/schemas/builtin"
)

const (
	// apiExportByExportedGroupResource indexes APIExports by the
	// group/resources they export (spec.resources).
	apiExportByExportedGroupResource = "apireconciler-apiExportByExportedGroupResource"
	// apiExportByIdentityAgnosticClaim indexes APIExports by the
	// group/resources of their identity-agnostic permission claims.
	apiExportByIdentityAgnosticClaim = "apireconciler-apiExportByIdentityAgnosticClaim"
	// apiBindingByClusterAndAcceptedClaim indexes APIBindings by
	// cluster|group/resource of their accepted permission claims.
	apiBindingByClusterAndAcceptedClaim = "apireconciler-apiBindingByClusterAndAcceptedClaim"
)

func groupResourceKey(group, resource string) string {
	return schema.GroupResource{Group: group, Resource: resource}.String()
}

func clusterGroupResourceKey(cluster logicalcluster.Name, group, resource string) string {
	return cluster.String() + "|" + groupResourceKey(group, resource)
}

func indexAPIExportByExportedGroupResource(obj interface{}) ([]string, error) {
	export, ok := obj.(*apisv1alpha2.APIExport)
	if !ok {
		return nil, fmt.Errorf("obj %T is not an APIExport", obj)
	}
	keys := make([]string, 0, len(export.Spec.Resources))
	for _, r := range export.Spec.Resources {
		keys = append(keys, groupResourceKey(r.Group, r.Name))
	}
	return keys, nil
}

func indexAPIExportByIdentityAgnosticClaim(obj interface{}) ([]string, error) {
	export, ok := obj.(*apisv1alpha2.APIExport)
	if !ok {
		return nil, fmt.Errorf("obj %T is not an APIExport", obj)
	}
	var keys []string
	for _, claim := range export.Spec.PermissionClaims {
		if isIdentityAgnostic(claim.GroupResource) {
			keys = append(keys, groupResourceKey(claim.Group, claim.Resource))
		}
	}
	return keys, nil
}

func indexAPIBindingByClusterAndAcceptedClaim(obj interface{}) ([]string, error) {
	binding, ok := obj.(*apisv1alpha2.APIBinding)
	if !ok {
		return nil, fmt.Errorf("obj %T is not an APIBinding", obj)
	}
	cluster := logicalcluster.From(binding)
	var keys []string
	for _, claim := range binding.Spec.PermissionClaims {
		if claim.State == apisv1alpha2.ClaimAccepted {
			keys = append(keys, clusterGroupResourceKey(cluster, claim.Group, claim.Resource))
		}
	}
	return keys, nil
}

// isIdentityAgnostic reports whether a claim resolves per consumer workspace,
// i.e. it is neither a built-in API nor in apis.kcp.io, and is not a
// subresource claim (those are served through their parent).
func isIdentityAgnostic(gr apisv1alpha2.GroupResource) bool {
	return permissionclaim.IsIdentityAgnostic(gr, apiexportbuiltin.IsBuiltInAPI)
}

// staticIdentities returns an identities func for a resource stored under one
// fixed identity hash. An empty hash yields nil, which the forwarding registry
// treats as "no identity": the resource name is forwarded as-is.
func staticIdentities(identityHash string) forwardingregistry.IdentityHashesFunc {
	if identityHash == "" {
		return nil
	}
	hashes := []string{identityHash}
	return func(context.Context) []string {
		return hashes
	}
}

// dynamicIdentities returns an identities func for an identity-agnostic claim:
// on every request it re-derives, through the shared claim filter, the
// identities the request may reach. That is the same filter the maximal
// permission policy authorizer applies, so serving and authorization agree.
func (c *APIReconciler) dynamicIdentities(apiExport *apisv1alpha2.APIExport, gr schema.GroupResource) forwardingregistry.IdentityHashesFunc {
	// Only the stable coordinates of the export are captured, not the informer
	// object itself, so a stale copy can never pin an old state.
	exportCluster := logicalcluster.From(apiExport)
	exportName := apiExport.Name
	return func(ctx context.Context) []string {
		export, err := c.apiExportLister.Cluster(exportCluster).Get(exportName)
		if err != nil {
			utilruntime.HandleError(err)
			return []string{}
		}
		hashes, err := c.claimFilter.IdentityHashes(ctx, export, gr)
		if err != nil {
			utilruntime.HandleError(fmt.Errorf("error resolving identities for claimed resource %s of APIExport %s|%s: %w", gr, exportCluster, exportName, err))
			return []string{}
		}
		if hashes == nil {
			return []string{}
		}
		return hashes
	}
}

// findClaimedSchema returns the APIResourceSchema serving gr among the exports
// with a valid identity that carry identityHash, or nil if none does. Multiple
// exports may share an identity (same owner); they are visited in a
// deterministic order and the first match wins.
func (c *APIReconciler) findClaimedSchema(ctx context.Context, identityHash string, gr schema.GroupResource) (*apisv1alpha1.APIResourceSchema, error) {
	logger := klog.FromContext(ctx).WithValues("identity", identityHash)

	exports, err := indexers.ByIndex[*apisv1alpha2.APIExport](c.apiExportIndexer, indexers.APIExportByIdentity, identityHash)
	if err != nil {
		return nil, err
	}
	sort.Slice(exports, func(i, j int) bool {
		ci, cj := logicalcluster.From(exports[i]).String(), logicalcluster.From(exports[j]).String()
		if ci != cj {
			return ci < cj
		}
		return exports[i].Name < exports[j].Name
	})

	for _, export := range exports {
		if !conditions.IsTrue(export, apisv1alpha2.APIExportIdentityValid) {
			continue
		}
		schema, err := c.schemaFromExport(ctx, export, gr)
		if err != nil {
			return nil, err
		}
		if schema != nil {
			logger.V(4).Info("found APIResourceSchema for claimed resource", "schema", schema.Name, logging.FromPrefix("producer", export))
			return schema, nil
		}
	}
	return nil, nil
}

// findFallbackClaimedSchema returns the schema of gr from the oldest APIExport
// (creationTimestamp, then cluster, then name) with a valid identity that
// exports gr, anywhere (the APIExport informer is the cache one). It is used
// when no consumer on this shard resolves the claim yet, so that the claimed
// resource is still served (empty) on every shard serving the claiming export.
func (c *APIReconciler) findFallbackClaimedSchema(ctx context.Context, gr schema.GroupResource) (*apisv1alpha1.APIResourceSchema, error) {
	exports, err := indexers.ByIndex[*apisv1alpha2.APIExport](c.apiExportIndexer, apiExportByExportedGroupResource, gr.String())
	if err != nil {
		return nil, err
	}
	sort.Slice(exports, func(i, j int) bool {
		ti, tj := exports[i].CreationTimestamp, exports[j].CreationTimestamp
		if !ti.Equal(&tj) {
			return ti.Before(&tj)
		}
		ci, cj := logicalcluster.From(exports[i]).String(), logicalcluster.From(exports[j]).String()
		if ci != cj {
			return ci < cj
		}
		return exports[i].Name < exports[j].Name
	})
	for _, export := range exports {
		if !conditions.IsTrue(export, apisv1alpha2.APIExportIdentityValid) {
			continue
		}
		schema, err := c.schemaFromExport(ctx, export, gr)
		if err != nil {
			return nil, err
		}
		if schema != nil {
			klog.FromContext(ctx).V(4).Info("using fallback APIResourceSchema for claimed resource", "schema", schema.Name, logging.FromPrefix("producer", export))
			return schema, nil
		}
	}
	return nil, nil
}

func (c *APIReconciler) schemaFromExport(ctx context.Context, export *apisv1alpha2.APIExport, gr schema.GroupResource) (*apisv1alpha1.APIResourceSchema, error) {
	candidates, err := c.getSchemasFromAPIExport(ctx, export)
	if err != nil {
		return nil, err
	}
	return candidates[gr], nil
}

// claimedSchema picks the schema to serve an identity-agnostic claim for gr:
// preferably from a producer resolved through this shard's bindings, otherwise
// from the oldest valid producer exporting gr anywhere.
func (c *APIReconciler) claimedSchema(ctx context.Context, apiExport *apisv1alpha2.APIExport, gr schema.GroupResource) (*apisv1alpha1.APIResourceSchema, error) {
	resolved, err := c.claimFilter.Resolver().Resolve(apiExport, gr)
	if err != nil {
		return nil, err
	}
	for _, identity := range resolved {
		s, err := c.findClaimedSchema(ctx, identity.IdentityHash, gr)
		if err != nil {
			return nil, err
		}
		if s != nil {
			return s, nil
		}
	}
	return c.findFallbackClaimedSchema(ctx, gr)
}
