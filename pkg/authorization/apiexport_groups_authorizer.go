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
	"context"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"

	apiexportbuiltin "github.com/kcp-dev/kcp/pkg/virtual/apiexport/schemas/builtin"
)

// APIBindingsGetter returns the APIBindings of a logical cluster.
type APIBindingsGetter func(cluster logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error)

// APIExportGetter returns the APIExport with the given name in a logical cluster.
type APIExportGetter func(cluster logicalcluster.Name, name string) (*apisv1alpha2.APIExport, error)

// forwardedVerbs are the verbs the apiexport virtual workspace sends to a
// shard for a verb it authorized: it reads an object before it writes or
// deletes it, and writes the result of a patch as an update.
var forwardedVerbs = map[string][]string{
	"update": {"get"},
	"patch":  {"get", "update"},
	"delete": {"get"},
}

// scaleParentReadVerbs are the verbs on the scale subresource the apiexport
// virtual workspace reads the scaled object for before it forwards them.
var scaleParentReadVerbs = []string{"get", "update", "patch"}

// builtInSubresourceParentReadVerbs are the verbs on a subresource of a built-in
// resource, e.g. serviceaccounts/token, the apiexport virtual workspace reads
// the parent object for before it forwards them.
var builtInSubresourceParentReadVerbs = []string{"create"}

// apiBindingReadVerbs are the verbs the apiexport virtual workspace serves APIBindings with.
var apiBindingReadVerbs = []string{"get", "list", "watch"}

// NewAPIExportGroupsAuthorizer returns an authorizer that decides requests
// carrying a synthetic group of the apiexport virtual workspace.
// It allows what an APIBinding of the logical cluster provides to the APIExport
// the group names: the resources bound from it, the permission claims accepted
// for it and reading the APIBindings. Every other request of such an identity
// is denied.
// Requests without such a group are not its concern and get no opinion.
func NewAPIExportGroupsAuthorizer(getLogicalCluster LogicalClusterGetter, getAPIBindings APIBindingsGetter, getAPIExport APIExportGetter) authorizer.Authorizer {
	return &apiExportGroupsAuthorizer{
		getLogicalCluster: getLogicalCluster,
		getAPIBindings:    getAPIBindings,
		getAPIExport:      getAPIExport,
	}
}

type apiExportGroupsAuthorizer struct {
	getLogicalCluster LogicalClusterGetter
	getAPIBindings    APIBindingsGetter
	getAPIExport      APIExportGetter
}

func (a *apiExportGroupsAuthorizer) Authorize(ctx context.Context, attr authorizer.Attributes) (authorizer.Decision, string, error) {
	if IsDeepSubjectAccessReviewFrom(ctx, attr) {
		// a deep SAR asks what the policy would decide, not what the owner of an APIExport may do
		return authorizer.DecisionNoOpinion, "deep SAR request", nil
	}

	cluster := genericapirequest.ClusterFrom(ctx)
	if cluster == nil || cluster.Name.Empty() {
		return authorizer.DecisionNoOpinion, "empty cluster name", nil
	}

	if attr.GetUser() == nil {
		return authorizer.DecisionNoOpinion, "no apiexport group", nil
	}
	exports, found := apiExportGroups(attr.GetUser().GetGroups())
	if !found {
		return authorizer.DecisionNoOpinion, "no apiexport group", nil
	}

	// The request comes from the apiexport virtual workspace, what the APIBinding
	// provides is the ceiling of what it may do, so it must not fall through to the grants.
	deny := func(reason string) (authorizer.Decision, string, error) {
		return authorizer.DecisionDeny, reason, nil
	}

	if !attr.IsResourceRequest() {
		return deny("not a resource request")
	}

	logicalCluster, err := a.getLogicalCluster(cluster.Name)
	if err != nil {
		if errors.IsNotFound(err) {
			return deny("LogicalCluster not found")
		}
		return authorizer.DecisionNoOpinion, "error getting LogicalCluster", err
	}
	if !contentAccessible(logicalCluster.Status.Phase) {
		return deny(fmt.Sprintf("not permitted due to phase %q", logicalCluster.Status.Phase))
	}

	// The virtual workspace addresses a resource by the identity of its APIExport,
	// <resource>:<identity hash>, which APIBindings do not carry in the resource.
	// The identity selects the API the shard serves the request with, a wrong one finds none.
	resource, _, _ := strings.Cut(attr.GetResource(), ":")
	attr = withResource{Attributes: attr, resource: resource}

	bindings, err := a.getAPIBindings(cluster.Name)
	if err != nil {
		return authorizer.DecisionNoOpinion, "error getting APIBindings", err
	}

	for _, named := range exports {
		exportBindings := APIBindingsForExport(bindings, named.cluster.String(), named.name)
		if len(exportBindings) == 0 {
			continue
		}

		export, err := a.getAPIExport(named.cluster, named.name)
		if err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			return authorizer.DecisionNoOpinion, "error getting APIExport", err
		}

		if attr.GetAPIGroup() == apisv1alpha2.SchemeGroupVersion.Group && attr.GetResource() == "apibindings" &&
			attr.GetSubresource() == "" && slices.Contains(apiBindingReadVerbs, attr.GetVerb()) {
			return authorizer.DecisionAllow, fmt.Sprintf("APIBindings are readable for APIExport %q|%q", named.cluster, named.name), nil
		}

		// The virtual workspace restricts the request to the objects the claims select, which are unknown here.
		for _, binding := range exportBindings {
			if APIExportProvides(export, binding, attr, forwardedVerbClaimed(attr.GetVerb())) {
				return authorizer.DecisionAllow, fmt.Sprintf("provided to APIExport %q|%q by APIBinding %q", named.cluster, named.name, binding.Name), nil
			}

			if providesParentRead(export, binding, attr) {
				return authorizer.DecisionAllow, fmt.Sprintf("parent of a subresource provided to APIExport %q|%q by APIBinding %q", named.cluster, named.name, binding.Name), nil
			}
		}
	}

	return deny("not provided to the APIExport by an APIBinding")
}

// providesParentRead reports whether attr is the read of an object the apiexport
// virtual workspace sends before it forwards a request for a subresource of
// that object which binding provides to the owner of export.
// The virtual workspace does not serve that read to its clients.
func providesParentRead(export *apisv1alpha2.APIExport, binding *apisv1alpha2.APIBinding, attr authorizer.Attributes) bool {
	if attr.GetVerb() != "get" || attr.GetSubresource() != "" {
		return false
	}

	for _, claim := range binding.Spec.PermissionClaims {
		parent, subresource, found := strings.Cut(claim.Resource, "/")
		if !found || claim.Group != attr.GetAPIGroup() || parent != attr.GetResource() {
			continue
		}

		var verbs []string
		if subresource == "scale" {
			verbs = scaleParentReadVerbs
		} else if _, builtIn := apiexportbuiltin.BuiltInSubresources[schema.GroupResource{Group: claim.Group, Resource: parent}][subresource]; builtIn {
			verbs = builtInSubresourceParentReadVerbs
		}

		subresourceAttr := authorizer.AttributesRecord{
			APIGroup:        attr.GetAPIGroup(),
			Resource:        attr.GetResource(),
			Subresource:     subresource,
			ResourceRequest: true,
		}
		verbClaimed := func(claimed sets.Set[string]) bool {
			return claimed.HasAny(append([]string{WildcardVerb}, verbs...)...)
		}
		if len(verbs) > 0 && APIExportProvides(export, binding, subresourceAttr, verbClaimed) {
			return true
		}
	}

	return false
}

type withResource struct {
	authorizer.Attributes
	resource string
}

func (w withResource) GetResource() string {
	return w.resource
}

// forwardedVerbClaimed returns whether the verbs a permission claim allows
// cover verb, as sent by the apiexport virtual workspace, see forwardedVerbs.
func forwardedVerbClaimed(verb string) func(claimed sets.Set[string]) bool {
	return func(claimed sets.Set[string]) bool {
		if claimed.HasAny(verb, WildcardVerb) {
			return true
		}
		for authorized := range claimed {
			if slices.Contains(forwardedVerbs[authorized], verb) {
				return true
			}
		}
		return false
	}
}

// ConditionsAwareAuthorize. This authorizer is not conditions-aware and therefore returns unconditional Authorize decision.
func (a *apiExportGroupsAuthorizer) ConditionsAwareAuthorize(ctx context.Context, attrs authorizer.Attributes) authorizer.ConditionsAwareDecision {
	return authorizer.ConditionsAwareDecisionFromParts(a.Authorize(ctx, attrs))
}

// EvaluateConditions fails closed because this authorizer is not conditions-aware.
func (a *apiExportGroupsAuthorizer) EvaluateConditions(_ context.Context, _ authorizer.ConditionsAwareDecision, _ authorizer.ConditionsData) (authorizer.Decision, string, error) {
	return authorizer.DecisionDeny, "", authorizer.ErrorConditionEvaluationNotSupported
}
