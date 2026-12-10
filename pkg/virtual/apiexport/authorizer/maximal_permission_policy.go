/*
Copyright 2022 The kcp Authors.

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
	"strings"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/sdk/apis/apis"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	apisv1alpha2informers "github.com/kcp-dev/sdk/client/informers/externalversions/apis/v1alpha2"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"

	"github.com/kcp-dev/kcp/pkg/authorization/delegated"
	"github.com/kcp-dev/kcp/pkg/indexers"
	"github.com/kcp-dev/kcp/pkg/permissionclaim"
	builtinapiexport "github.com/kcp-dev/kcp/pkg/virtual/apiexport/schemas/builtin"
)

type maximalPermissionAuthorizer struct {
	getAPIExport            func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error)
	newDeepSARAuthorizer    func(clusterName logicalcluster.Name) (authorizer.Authorizer, error)
	getAPIExportsByIdentity func(identityHash string) ([]*apisv1alpha2.APIExport, error)

	// claimFilter resolves identity-agnostic claims to the producers that
	// grant the `claim` verb to the request user. It is the same filter the
	// forwarding storage uses, so authorization and serving agree.
	claimFilter claimFilter

	isBuiltIn func(gr apis.GroupResource) bool
}

// claimFilter is the subset of *permissionclaim.ClaimFilter used here.
type claimFilter interface {
	ResolveAllowed(ctx context.Context, claimingExport *apisv1alpha2.APIExport, gr schema.GroupResource, subresource string, u user.Info) ([]permissionclaim.AllowedIdentity, error)
	ResolveAllowedInCluster(ctx context.Context, cluster logicalcluster.Name, gr schema.GroupResource, subresource string, u user.Info) (permissionclaim.ClaimedIdentity, []*apisv1alpha2.APIExport, bool, error)
}

// NewMaximalPermissionAuthorizer creates an authorizer that checks the maximal permission policy
// for the requested resource if the resource is a claimed resource in the requested API export.
// The check is omitted if the requested resource itself is not associated with an API export.
//
// With the IdentityAgnosticPermissionClaims feature gate disabled, the producer is the
// APIExport carrying the identity hash named by the claim.
//
// With the gate enabled, for a claimed resource
// of the requested API export, checks that a producer opened the resource to the
// request user (RBAC verb `claim` in the producer's workspace), and then the maximal
// permission policies of those producers. The check is omitted if the requested
// resource itself is not claimed, or is a built-in or apis.kcp.io resource.
//
// For a wildcard request the identities visible to the user are filtered by the
// same claimFilter the forwarding storage uses; an empty set is allowed and serves
// nothing.
func NewMaximalPermissionAuthorizer(deepSARClient kcpkubernetesclientset.ClusterInterface, apiExportInformer apisv1alpha2informers.APIExportClusterInformer, filter *permissionclaim.ClaimFilter) authorizer.Authorizer {
	apiExportLister := apiExportInformer.Lister()
	apiExportIndexer := apiExportInformer.Informer().GetIndexer()

	return &maximalPermissionAuthorizer{
		getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
			return apiExportLister.Cluster(logicalcluster.Name(clusterName)).Get(apiExportName)
		},
		getAPIExportsByIdentity: func(identityHash string) ([]*apisv1alpha2.APIExport, error) {
			return indexers.ByIndex[*apisv1alpha2.APIExport](apiExportIndexer, indexers.APIExportByIdentity, identityHash)
		},
		newDeepSARAuthorizer: func(clusterName logicalcluster.Name) (authorizer.Authorizer, error) {
			return delegated.NewDelegatedAuthorizer(clusterName, deepSARClient, delegated.Options{})
		},
		claimFilter: filter,
		isBuiltIn:   builtinapiexport.IsBuiltInAPI,
	}
}

func (a *maximalPermissionAuthorizer) Authorize(ctx context.Context, attr authorizer.Attributes) (authorizer.Decision, string, error) {
	apiDomainKey := dynamiccontext.APIDomainKeyFrom(ctx)
	parts := strings.Split(string(apiDomainKey), "/")
	if len(parts) < 2 {
		return authorizer.DecisionNoOpinion, "", fmt.Errorf("invalid API domain key")
	}

	claimingAPIExportCluster := parts[0]
	claimingAPIExportName := parts[1]

	claimingAPIExport, err := a.getAPIExport(claimingAPIExportCluster, claimingAPIExportName)
	if kerrors.IsNotFound(err) {
		return authorizer.DecisionNoOpinion, "", fmt.Errorf("API export not found: %w", err)
	}
	if err != nil {
		return authorizer.DecisionNoOpinion, "", err
	}

	claim, found := getClaim(claimingAPIExport, attr)
	if !found {
		// it's a resource in the claiming API export, hence unclaimed
		return authorizer.DecisionAllow, fmt.Sprintf("unclaimed resource in API export: %q, workspace :%q",
			claimingAPIExport.Name, logicalcluster.From(claimingAPIExport)), nil
	}
	if !identityAgnosticEnabled() {
		return a.authorizeByIdentityHash(ctx, attr, claimingAPIExport, claim.IdentityHash)
	}
	if !permissionclaim.IsIdentityAgnostic(claim.GroupResource, a.isBuiltIn) {
		// it's a native k8s resource (secret, configmap, ...), or a system kcp CRD resource (apis.kcp.io)
		// For neither case a producer or a maximum permission policy can exist.
		return authorizer.DecisionAllow, fmt.Sprintf("unclaimable resource, built-in or apis.kcp.io claim in API export: %q, workspace :%q",
			claimingAPIExport.Name, logicalcluster.From(claimingAPIExport)), nil
	}

	cluster, err := genericapirequest.ValidClusterFrom(ctx)
	if err != nil {
		return authorizer.DecisionNoOpinion, "", fmt.Errorf("error getting valid cluster from context: %w", err)
	}
	gr := schema.GroupResource{Group: claim.Group, Resource: claim.Resource}
	subresource := attr.GetSubresource()

	// The producers carrying the identity the claim resolves to and granting
	// `claim` to the request user in their workspace.
	var producers []*apisv1alpha2.APIExport
	if cluster.Wildcard {
		allowed, err := a.claimFilter.ResolveAllowed(ctx, claimingAPIExport, gr, subresource, attr.GetUser())
		if err != nil {
			return authorizer.DecisionNoOpinion, "", fmt.Errorf("error resolving claimed resource %q: %w", gr, err)
		}
		if len(allowed) == 0 {
			// Nothing on this shard is visible to the user. Serving nothing is
			// fail-closed, and the forwarding storage, using the same filter,
			// returns an empty list or an empty watch. Denying would break
			// controllers that list every shard of the export.
			return authorizer.DecisionAllow, fmt.Sprintf("no producer of claimed resource %q grants %q on this shard, serving nothing", gr, permissionclaim.ClaimVerb), nil
		}
		for _, identity := range allowed {
			producers = append(producers, identity.Producers...)
		}
	} else {
		_, granting, found, err := a.claimFilter.ResolveAllowedInCluster(ctx, cluster.Name, gr, subresource, attr.GetUser())
		if err != nil {
			return authorizer.DecisionNoOpinion, "", fmt.Errorf("error resolving claimed resource %q: %w", gr, err)
		}
		if !found {
			return authorizer.DecisionDeny, fmt.Sprintf("no APIBinding providing claimed resource %q found in workspace %q", gr, cluster.Name), nil
		}
		if len(granting) == 0 {
			return authorizer.DecisionDeny, fmt.Sprintf("no producer of claimed resource %q grants verb %q for %s to the user", gr, permissionclaim.ClaimVerb, claimedResourceString(gr, subresource)), nil
		}
		producers = granting
	}

	// All maximum permission policies of the granting exports must grant access.
	return a.authorizeMaximalPermissionPolicies(ctx, attr, producers)
}

// authorizeByIdentityHash is the authorization of a claim naming the identity
// hash of its producer (IdentityAgnosticPermissionClaims disabled).
func (a *maximalPermissionAuthorizer) authorizeByIdentityHash(ctx context.Context, attr authorizer.Attributes, claimingAPIExport *apisv1alpha2.APIExport, claimedIdentityHash string) (authorizer.Decision, string, error) {
	if claimedIdentityHash == "" {
		// it's a native k8s resource (secret, configmap, ...), or a system kcp CRD resource (apis.kcp.io)
		// For neither case a maximum permission policy can exist.
		return authorizer.DecisionAllow, fmt.Sprintf("unclaimable resource, identity hash not set in claiming API export: %q, workspace :%q",
			claimingAPIExport.Name, logicalcluster.From(claimingAPIExport)), nil
	}

	candidates, err := a.getAPIExportsByIdentity(claimedIdentityHash)
	if err != nil {
		return authorizer.DecisionNoOpinion, "", fmt.Errorf("error getting API export identity: %q: %w", claimedIdentityHash, err)
	}

	// only apply MaximalPermissionPolicies from APIExports with valid
	// identity hashes, otherwise anyone can create an APIExport with
	// the publicly known identity hash and apply a stricter
	// MaximalPermissionPolicy than the actual provider intends.
	apiExportsProvidingClaimedResources := make([]*apisv1alpha2.APIExport, 0, len(candidates))
	for _, candidate := range candidates {
		if conditions.IsTrue(candidate, apisv1alpha2.APIExportIdentityValid) {
			apiExportsProvidingClaimedResources = append(apiExportsProvidingClaimedResources, candidate)
		}
	}

	if len(apiExportsProvidingClaimedResources) == 0 {
		// a claimed identity hash exists but no API export with a valid identity can be found referring to it
		// (potentially eventually consistent). In this case be safe and deny the request, forcing the caller to retry.
		return authorizer.DecisionDeny, fmt.Sprintf("no API export with valid identity found for identity hash: %q", claimedIdentityHash), nil
	}

	return a.authorizeMaximalPermissionPolicies(ctx, attr, apiExportsProvidingClaimedResources)
}

// authorizeMaximalPermissionPolicies requires every producer's local maximal
// permission policy to allow the request.
func (a *maximalPermissionAuthorizer) authorizeMaximalPermissionPolicies(ctx context.Context, attr authorizer.Attributes, producers []*apisv1alpha2.APIExport) (authorizer.Decision, string, error) {
	// multiple claimed API exports can share the same identity hash (even in different workspaces).
	// All maximum permission policies of exports with a valid identity must grant access because at this point
	// no deterministic API export can be picked.
	for _, apiExportProvidingClaimedResource := range producers {
		if apiExportProvidingClaimedResource.Spec.MaximalPermissionPolicy == nil {
			continue
		}

		if apiExportProvidingClaimedResource.Spec.MaximalPermissionPolicy.Local == nil {
			continue
		}

		authz, err := a.newDeepSARAuthorizer(logicalcluster.From(apiExportProvidingClaimedResource))
		if err != nil {
			return authorizer.DecisionNoOpinion, "", fmt.Errorf("error executing deep SAR in API export name: %q, workspace: %q: %w",
				apiExportProvidingClaimedResource.Name, logicalcluster.From(apiExportProvidingClaimedResource), err)
		}

		dec, reason, err := authz.Authorize(ctx, prefixAttributes(attr))
		if err != nil {
			return authorizer.DecisionNoOpinion, "", fmt.Errorf("error authorizing against API export name: %q, workspace: %q: %w",
				apiExportProvidingClaimedResource.Name, logicalcluster.From(apiExportProvidingClaimedResource), err)
		}

		// all maximum permission policies must grant access
		if dec != authorizer.DecisionAllow {
			return authorizer.DecisionNoOpinion, fmt.Sprintf("API export: %q, workspace: %q RBAC decision: %v",
				apiExportProvidingClaimedResource.Name, logicalcluster.From(apiExportProvidingClaimedResource), reason), nil
		}
	}

	return authorizer.DecisionAllow, "all claimed API exports granted access", nil
}

func claimedResourceString(gr schema.GroupResource, subresource string) string {
	if subresource == "" {
		return gr.String()
	}
	return gr.Resource + "/" + subresource + "." + gr.Group
}

func getClaim(apiExport *apisv1alpha2.APIExport, attr authorizer.Attributes) (apisv1alpha2.PermissionClaim, bool) {
	normalizedGR := permissionclaim.NormalizeEventGroupResource(schema.GroupResource{Group: attr.GetAPIGroup(), Resource: attr.GetResource()})
	for i := range apiExport.Spec.PermissionClaims {
		if apiExport.Spec.PermissionClaims[i].Resource == normalizedGR.Resource &&
			apiExport.Spec.PermissionClaims[i].Group == normalizedGR.Group {
			return apiExport.Spec.PermissionClaims[i], true
		}
	}
	return apisv1alpha2.PermissionClaim{}, false
}

func prefixAttributes(attr authorizer.Attributes) *authorizer.AttributesRecord {
	return &authorizer.AttributesRecord{
		User:            permissionclaim.PrefixUser(attr.GetUser()),
		Verb:            attr.GetVerb(),
		Namespace:       attr.GetNamespace(),
		APIGroup:        attr.GetAPIGroup(),
		APIVersion:      attr.GetAPIVersion(),
		Resource:        attr.GetResource(),
		Subresource:     attr.GetSubresource(),
		Name:            attr.GetName(),
		ResourceRequest: attr.IsResourceRequest(),
		Path:            attr.GetPath(),
	}
}

// ConditionsAwareAuthorize. This authorizer is not conditions-aware and therefore returns unconditional Authorize decision.
func (a *maximalPermissionAuthorizer) ConditionsAwareAuthorize(ctx context.Context, attrs authorizer.Attributes) authorizer.ConditionsAwareDecision {
	return authorizer.ConditionsAwareDecisionFromParts(a.Authorize(ctx, attrs))
}

// EvaluateConditions fails closed because this authorizer is not conditions-aware.
func (a *maximalPermissionAuthorizer) EvaluateConditions(_ context.Context, _ authorizer.ConditionsAwareDecision, _ authorizer.ConditionsData) (authorizer.Decision, string, error) {
	return authorizer.DecisionDeny, "", authorizer.ErrorConditionEvaluationNotSupported
}
