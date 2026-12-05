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
	"github.com/go-logr/logr"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/cache"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"

	"github.com/kcp-dev/kcp/pkg/indexers"
	"github.com/kcp-dev/kcp/pkg/logging"
)

// enqueueAPIBinding re-queues the claiming APIExports whose identity-agnostic
// claims may change schema source because of a change to this binding:
//
//   - the binding itself accepts an identity-agnostic claim, so the export it
//     points at gains or loses a consumer;
//   - the binding serves (bound resources) a group/resource that some binding
//     in the same workspace claims identity-agnostically, so those claiming
//     exports gain or lose a producer identity to resolve through.
func (c *APIReconciler) enqueueAPIBinding(obj interface{}, logger logr.Logger) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	if !identityAgnosticEnabled() {
		// claims naming an identity hash do not depend on consumer bindings.
		return
	}
	binding, ok := obj.(*apisv1alpha2.APIBinding)
	if !ok {
		return
	}
	logger = logging.WithObject(logger, binding).WithValues("reason", "APIBinding change")

	if acceptsIdentityAgnosticClaim(binding) {
		c.enqueueExportsByReference(binding, logger)
	}

	cluster := logicalcluster.From(binding)
	for _, bound := range binding.Status.BoundResources {
		claimers, err := indexers.ByIndex[*apisv1alpha2.APIBinding](c.apiBindingIndexer, apiBindingByClusterAndAcceptedClaim, clusterGroupResourceKey(cluster, bound.Group, bound.Resource))
		if err != nil {
			utilruntime.HandleError(err)
			continue
		}
		for _, claimer := range claimers {
			c.enqueueExportsByReference(claimer, logger.WithValues("boundResource", groupResourceKey(bound.Group, bound.Resource)))
		}
	}
}

// enqueueExportsByReference queues the APIExport a binding references. The
// reference may use the canonical path or the cluster name; the
// ByLogicalClusterPathAndName index answers both.
func (c *APIReconciler) enqueueExportsByReference(binding *apisv1alpha2.APIBinding, logger logr.Logger) {
	if binding.Spec.Reference.Export == nil {
		return
	}
	path := logicalcluster.NewPath(binding.Spec.Reference.Export.Path)
	if path.Empty() {
		path = logicalcluster.From(binding).Path()
	}
	key := path.Join(binding.Spec.Reference.Export.Name).String()
	exports, err := indexers.ByIndex[*apisv1alpha2.APIExport](c.apiExportIndexer, indexers.ByLogicalClusterPathAndName, key)
	if err != nil {
		utilruntime.HandleError(err)
		return
	}
	for _, export := range exports {
		c.enqueueAPIExport(export, logger)
	}
}

// enqueueClaimersOfExportedResources queues the APIExports with an
// identity-agnostic claim on any group/resource the given export exports: the
// export may be (or stop being) the producer their claimed schema comes from.
func (c *APIReconciler) enqueueClaimersOfExportedResources(apiExport *apisv1alpha2.APIExport, logger logr.Logger) {
	for _, r := range apiExport.Spec.Resources {
		claimers, err := indexers.ByIndex[*apisv1alpha2.APIExport](c.apiExportIndexer, apiExportByIdentityAgnosticClaim, groupResourceKey(r.Group, r.Name))
		if err != nil {
			utilruntime.HandleError(err)
			continue
		}
		for _, claimer := range claimers {
			if logicalcluster.From(claimer) == logicalcluster.From(apiExport) && claimer.Name == apiExport.Name {
				continue
			}
			c.queueAPIExport(claimer, logger.WithValues("reason", "producer APIExport change", "producedResource", groupResourceKey(r.Group, r.Name)))
		}
	}
}

func acceptsIdentityAgnosticClaim(binding *apisv1alpha2.APIBinding) bool {
	for _, claim := range binding.Spec.PermissionClaims {
		if claim.State == apisv1alpha2.ClaimAccepted && isIdentityAgnostic(claim.GroupResource) {
			return true
		}
	}
	return false
}
