/*
Copyright 2025 The kcp Authors.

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

package authorizer

import (
	"context"
	"fmt"
	"slices"
	"strings"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	apisv1alpha2informers "github.com/kcp-dev/sdk/client/informers/externalversions/apis/v1alpha2"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"

	"github.com/kcp-dev/kcp/pkg/permissionclaim"
)

type boundAPIAuthorizer struct {
	getAPIExport          func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error)
	getAPIBindingByExport func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error)

	delegate authorizer.Authorizer
}

const wildcardVerb = "*"

var readOnlyVerbs = []string{"get", "list", "watch"}

func NewBoundAPIAuthorizer(delegate authorizer.Authorizer, apiBindingInformer apisv1alpha2informers.APIBindingClusterInformer, apiExportInformer apisv1alpha2informers.APIExportClusterInformer, kubeClusterClient kcpkubernetesclientset.ClusterInterface) authorizer.Authorizer {
	apiExportLister := apiExportInformer.Lister()
	apiBindingLister := apiBindingInformer.Lister()

	return &boundAPIAuthorizer{
		delegate: delegate,
		getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
			return apiExportLister.Cluster(logicalcluster.Name(clusterName)).Get(apiExportName)
		},
		getAPIBindingByExport: func(clusterName, apiExportName, apiExportCluster string) (*apisv1alpha2.APIBinding, error) {
			bindings, err := apiBindingLister.Cluster(logicalcluster.Name(clusterName)).List(labels.Everything())
			if err != nil {
				return nil, err
			}

			for _, binding := range bindings {
				if binding == nil {
					continue
				}

				if binding.Spec.Reference.Export == nil || binding.Spec.Reference.Export.Name != apiExportName {
					continue
				}

				if binding.Status.APIExportClusterName == apiExportCluster {
					return binding, nil
				}

				// During binding initialization, Status.APIExportClusterName may not be set yet.
				// Fall back to matching via the spec path.
				if binding.Status.APIExportClusterName == "" && binding.Spec.Reference.Export.Path == apiExportCluster {
					return binding, nil
				}
			}

			return nil, fmt.Errorf("no suitable binding found")
		},
	}
}

// exportClaimsResource reports whether the APIExport claims group/resource for identityHash.
// With the IdentityAgnosticPermissionClaims feature gate enabled the identity hash is ignored.
func exportClaimsResource(export *apisv1alpha2.APIExport, group, resource, identityHash string) bool {
	identityAgnostic := identityAgnosticEnabled()
	for _, claim := range export.Spec.PermissionClaims {
		if claim.Group == group && claim.Resource == resource && (identityAgnostic || claim.IdentityHash == identityHash) {
			return true
		}
	}
	return false
}

func (a *boundAPIAuthorizer) Authorize(ctx context.Context, attr authorizer.Attributes) (authorizer.Decision, string, error) {
	targetCluster, err := genericapirequest.ValidClusterFrom(ctx)
	if err != nil {
		return authorizer.DecisionNoOpinion, "", fmt.Errorf("error getting valid cluster from context: %w", err)
	}

	if targetCluster.Wildcard || attr.GetResource() == "" {
		// if the target is the wildcard cluster or it's a non-resource URL request,
		// we can skip checking the APIBinding in the target cluster.
		return a.delegate.Authorize(ctx, attr)
	}

	apiDomainKey := dynamiccontext.APIDomainKeyFrom(ctx)
	parts := strings.Split(string(apiDomainKey), "/")
	if len(parts) < 2 {
		return authorizer.DecisionNoOpinion, "", fmt.Errorf("invalid API domain key")
	}
	apiExportCluster, apiExportName := parts[0], parts[1]

	apiExport, err := a.getAPIExport(apiExportCluster, apiExportName)
	if kerrors.IsNotFound(err) {
		return authorizer.DecisionNoOpinion, "", fmt.Errorf("API export not found: %w", err)
	}
	if err != nil {
		return authorizer.DecisionNoOpinion, "", err
	}

	apiBinding, err := a.getAPIBindingByExport(targetCluster.Name.String(), apiExportName, apiExportCluster)
	if err != nil {
		return authorizer.DecisionDeny, "could not find suitable APIBinding in target logical cluster", nil //nolint:nilerr // this is on purpose, we want to deny, not return a server error
	}

	// check if request is for a bound resource.
	for _, resource := range apiBinding.Status.BoundResources {
		if resource.Group == attr.GetAPIGroup() && resource.Resource == attr.GetResource() {
			return a.delegate.Authorize(ctx, attr)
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
	for _, permissionClaim := range apiBinding.Spec.PermissionClaims {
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
			if exportClaimsResource(apiExport, normalizedGR.Group, claimedResource, permissionClaim.IdentityHash) {
				continue
			}
		default:
			continue
		}

		apiBindingVerbs := sets.New(permissionClaim.Verbs...)

		apiExportVerbs := sets.New[string]()
		for _, exportPermpermissionClaim := range apiExport.Spec.PermissionClaims {
			if claimsMatch(exportPermpermissionClaim, permissionClaim.PermissionClaim) {
				apiExportVerbs.Insert(exportPermpermissionClaim.Verbs...)
				break
			}
		}

		// a wildcard on either side allows everything the other side allows.
		var allowedVerbs sets.Set[string]
		switch {
		case apiExportVerbs.Has(wildcardVerb):
			allowedVerbs = apiBindingVerbs
		case apiBindingVerbs.Has(wildcardVerb):
			allowedVerbs = apiExportVerbs
		default:
			allowedVerbs = apiBindingVerbs.Intersection(apiExportVerbs)
		}

		if !allowedVerbs.HasAny(attr.GetVerb(), wildcardVerb) {
			// if the requested verb is not found, the claim cannot be used.
			continue
		}

		return a.delegate.Authorize(ctx, attr)
	}

	// special case: APIBindings are always available from an APIExport VW,
	// but the provider should only be allowed to access them read-only to avoid privilege escalation.
	if attr.GetAPIGroup() == apisv1alpha2.SchemeGroupVersion.Group && attr.GetResource() == "apibindings" {
		if !slices.Contains(readOnlyVerbs, attr.GetVerb()) {
			return authorizer.DecisionNoOpinion, "write access to APIBinding is not allowed from virtual workspace", nil
		}

		return a.delegate.Authorize(ctx, attr)
	}

	// if we cannot find the API bound to the logical cluster, we deny.
	// The APIExport owner has not been invited in.
	return authorizer.DecisionDeny, "failed to find suitable reason to allow access in APIBinding", nil
}

// ConditionsAwareAuthorize. This authorizer is not conditions-aware and therefore returns unconditional Authorize decision.
func (a *boundAPIAuthorizer) ConditionsAwareAuthorize(ctx context.Context, attrs authorizer.Attributes) authorizer.ConditionsAwareDecision {
	return authorizer.ConditionsAwareDecisionFromParts(a.Authorize(ctx, attrs))
}

// EvaluateConditions fails closed because this authorizer is not conditions-aware.
func (a *boundAPIAuthorizer) EvaluateConditions(_ context.Context, _ authorizer.ConditionsAwareDecision, _ authorizer.ConditionsData) (authorizer.Decision, string, error) {
	return authorizer.DecisionDeny, "", authorizer.ErrorConditionEvaluationNotSupported
}

// claimsMatch matches an export's claim against a binding's accepted claim:
// by group, resource and identity hash, or, with the
// IdentityAgnosticPermissionClaims feature gate enabled, by group and resource
// only (a stored identity hash is ignored).
func claimsMatch(exportClaim, bindingClaim apisv1alpha2.PermissionClaim) bool {
	if identityAgnosticEnabled() {
		return exportClaim.Group == bindingClaim.Group && exportClaim.Resource == bindingClaim.Resource
	}
	return exportClaim.EqualGRI(bindingClaim)
}
