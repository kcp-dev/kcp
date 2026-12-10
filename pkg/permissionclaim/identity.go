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
	"context"
	"fmt"
	"sort"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/tools/cache"
	rbacregistryvalidation "k8s.io/kubernetes/pkg/registry/rbac/validation"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/sdk/apis/apis"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"

	"github.com/kcp-dev/kcp/pkg/authorization/delegated"
	"github.com/kcp-dev/kcp/pkg/indexers"
)

// ClaimVerb is the RBAC verb a producer grants, in the workspace of the
// APIExport that exports a resource, to let the users of a claiming APIExport's
// virtual workspace reach that resource through a permission claim.
const ClaimVerb = "claim"

// ClaimDenyCacheTTL is how long a denied "claim" decision is cached per
// producer workspace before the producer's RBAC is consulted again.
const ClaimDenyCacheTTL = 5 * time.Second

// IsIdentityAgnostic reports whether a permission claim resolves its identity
// per consumer workspace. Every claim does, except claims for built-in APIs and
// for the apis.kcp.io group: those carry no identity by construction and are
// handled by their own code paths.
func IsIdentityAgnostic(gr apis.GroupResource, isBuiltIn func(apis.GroupResource) bool) bool {
	if isBuiltIn != nil && isBuiltIn(gr) {
		return false
	}
	return gr.GetGroup() != apisv1alpha2.SchemeGroupVersion.Group
}

// ClaimedIdentity is one identity under which a claimed resource is bound in a
// consumer workspace, together with the binding that established it.
type ClaimedIdentity struct {
	// IdentityHash is the identity hash of the APIExport the consumer bound for
	// the claimed resource.
	IdentityHash string
	// Schema is the bound schema in the consumer workspace: its name, UID, and
	// the identity hash of the export it belongs to.
	Schema apisv1alpha2.BoundAPIResourceSchema
	// Cluster is the consumer workspace.
	Cluster logicalcluster.Name
}

// IdentityResolver resolves, for a claiming APIExport and a claimed
// group/resource, the identities under which that resource is bound in the
// consumer workspaces that accepted the claim. It only sees the APIBindings of
// the shard whose indexer it was built with, which is exactly the set a shard's
// virtual workspace or authorizer needs.
type IdentityResolver struct {
	apiBindingIndexer cache.Indexer
}

// NewIdentityResolver builds a resolver over the given APIBinding indexer. The
// indexer must have indexers.APIBindingsByAPIExport and
// indexers.APIBindingByBoundResources registered.
func NewIdentityResolver(apiBindingIndexer cache.Indexer) *IdentityResolver {
	return &IdentityResolver{apiBindingIndexer: apiBindingIndexer}
}

// InstallIdentityResolverIndexers registers the indexers NewIdentityResolver needs.
func InstallIdentityResolverIndexers(apiBindingIndexer cache.Indexer) {
	indexers.AddIfNotPresentOrDie(apiBindingIndexer, cache.Indexers{
		indexers.APIBindingsByAPIExport:     indexers.IndexAPIBindingByAPIExport,
		indexers.APIBindingByBoundResources: indexers.IndexAPIBindingByBoundResources,
	})
}

// Resolve returns the distinct identities under which gr is bound in the
// consumer workspaces on this shard that hold an APIBinding to the claiming
// export with an accepted claim for gr. The result is sorted by identity hash
// so callers get a deterministic order.
//
// A consumer that accepted the claim but has no binding serving gr contributes
// nothing: the resource is simply absent for that workspace.
func (r *IdentityResolver) Resolve(export *apisv1alpha2.APIExport, gr schema.GroupResource) ([]ClaimedIdentity, error) {
	bindings, err := r.consumerBindings(export)
	if err != nil {
		return nil, err
	}
	// visit consumers in a stable order so the representative cluster of an
	// identity does not depend on indexer iteration order.
	sort.Slice(bindings, func(i, j int) bool {
		ci, cj := logicalcluster.From(bindings[i]).String(), logicalcluster.From(bindings[j]).String()
		if ci != cj {
			return ci < cj
		}
		return bindings[i].Name < bindings[j].Name
	})

	byHash := map[string]ClaimedIdentity{}
	for _, binding := range bindings {
		if !acceptsClaim(binding, gr) {
			continue
		}
		identity, found, err := r.identityInCluster(logicalcluster.From(binding), gr)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		if _, seen := byHash[identity.IdentityHash]; !seen {
			byHash[identity.IdentityHash] = identity
		}
	}

	result := make([]ClaimedIdentity, 0, len(byHash))
	for _, identity := range byHash {
		result = append(result, identity)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].IdentityHash < result[j].IdentityHash })
	return result, nil
}

// ResolveInCluster returns the identity under which gr is bound in the given
// consumer workspace, if the workspace holds a binding serving gr. It does not
// check that the workspace accepted a claim; callers that need that gate it
// separately (the bound API authorizer already does).
func (r *IdentityResolver) ResolveInCluster(cluster logicalcluster.Name, gr schema.GroupResource) (ClaimedIdentity, bool, error) {
	return r.identityInCluster(cluster, gr)
}

// consumerBindings lists the bindings on this shard that reference the export.
// The by-export index is keyed by the path the binding used, so both the
// canonical path (root:org:provider) and the cluster-name path are queried.
func (r *IdentityResolver) consumerBindings(export *apisv1alpha2.APIExport) ([]*apisv1alpha2.APIBinding, error) {
	keys := []string{
		logicalcluster.From(export).Path().Join(export.Name).String(),
	}
	if canonical, ok := export.Annotations[core.LogicalClusterPathAnnotationKey]; ok && canonical != "" {
		keys = append(keys, logicalcluster.NewPath(canonical).Join(export.Name).String())
	}

	seen := map[string]struct{}{}
	var result []*apisv1alpha2.APIBinding
	for _, key := range keys {
		objs, err := r.apiBindingIndexer.ByIndex(indexers.APIBindingsByAPIExport, key)
		if err != nil {
			return nil, fmt.Errorf("error listing APIBindings for export %q: %w", key, err)
		}
		for _, obj := range objs {
			binding, ok := obj.(*apisv1alpha2.APIBinding)
			if !ok {
				return nil, fmt.Errorf("unexpected type %T in APIBinding indexer", obj)
			}
			id := logicalcluster.From(binding).String() + "|" + binding.Name
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			result = append(result, binding)
		}
	}
	return result, nil
}

func (r *IdentityResolver) identityInCluster(cluster logicalcluster.Name, gr schema.GroupResource) (ClaimedIdentity, bool, error) {
	objs, err := r.apiBindingIndexer.ByIndex(indexers.APIBindingByBoundResources, indexers.APIBindingBoundResourceValue(cluster, gr.Group, gr.Resource))
	if err != nil {
		return ClaimedIdentity{}, false, fmt.Errorf("error listing APIBindings bound to %s in %s: %w", gr, cluster, err)
	}
	for _, obj := range objs {
		binding, ok := obj.(*apisv1alpha2.APIBinding)
		if !ok {
			return ClaimedIdentity{}, false, fmt.Errorf("unexpected type %T in APIBinding indexer", obj)
		}
		for _, bound := range binding.Status.BoundResources {
			if bound.Group != gr.Group || bound.Resource != gr.Resource || bound.Schema.IdentityHash == "" {
				continue
			}
			return ClaimedIdentity{
				IdentityHash: bound.Schema.IdentityHash,
				Schema:       bound.Schema,
				Cluster:      cluster,
			}, true, nil
		}
	}
	return ClaimedIdentity{}, false, nil
}

func acceptsClaim(binding *apisv1alpha2.APIBinding, gr schema.GroupResource) bool {
	for _, claim := range binding.Spec.PermissionClaims {
		if claim.State == apisv1alpha2.ClaimAccepted && claim.Group == gr.Group && claim.Resource == gr.Resource {
			return true
		}
	}
	return false
}

// ProducerAllowsFunc reports whether the producer APIExport opens gr (and
// subresource, if not empty) to user for claiming. The user is the request
// user of the claiming APIExport's virtual workspace, unprefixed.
type ProducerAllowsFunc func(ctx context.Context, producer *apisv1alpha2.APIExport, gr schema.GroupResource, subresource string, u user.Info) (bool, error)

// ClaimFilter is the single source of truth for which identities of an
// identity-agnostic permission claim a request may reach. Both the forwarding
// storage of the claiming APIExport's virtual workspace (through
// IdentityHashesFunc) and its maximal permission policy authorizer go through
// it, so they cannot disagree about what is visible.
//
// An identity is kept when at least one APIExport with that identity and a
// valid identity (condition APIExportIdentityValid) grants the `claim` verb on
// the claimed group/resource to the request user in its own workspace.
type ClaimFilter struct {
	resolver       *IdentityResolver
	getProducers   func(identityHash string) ([]*apisv1alpha2.APIExport, error)
	producerAllows ProducerAllowsFunc
}

// NewClaimFilter builds a filter. getProducers returns the APIExports carrying
// an identity hash (typically indexers.APIExportByIdentity on the cache
// APIExport informer); producers without a valid identity are dropped here.
func NewClaimFilter(resolver *IdentityResolver, getProducers func(identityHash string) ([]*apisv1alpha2.APIExport, error), producerAllows ProducerAllowsFunc) *ClaimFilter {
	return &ClaimFilter{
		resolver:       resolver,
		getProducers:   getProducers,
		producerAllows: producerAllows,
	}
}

// NewClaimFilterFromIndexers builds a filter over a shard-local APIBinding
// indexer and an APIExport indexer that sees every producer (the cache
// APIExport informer), registering the indexers it needs.
func NewClaimFilterFromIndexers(apiBindingIndexer, apiExportIndexer cache.Indexer, producerAllows ProducerAllowsFunc) *ClaimFilter {
	InstallIdentityResolverIndexers(apiBindingIndexer)
	indexers.AddIfNotPresentOrDie(apiExportIndexer, cache.Indexers{
		indexers.APIExportByIdentity: indexers.IndexAPIExportByIdentity,
	})
	return NewClaimFilter(
		NewIdentityResolver(apiBindingIndexer),
		func(identityHash string) ([]*apisv1alpha2.APIExport, error) {
			return indexers.ByIndex[*apisv1alpha2.APIExport](apiExportIndexer, indexers.APIExportByIdentity, identityHash)
		},
		producerAllows,
	)
}

// Resolver returns the underlying identity resolver.
func (f *ClaimFilter) Resolver() *IdentityResolver {
	return f.resolver
}

// AllowedIdentity is a resolved identity together with the producers
// carrying it that grant the claim to the request user.
type AllowedIdentity struct {
	ClaimedIdentity
	// Producers are the APIExports with this identity and a valid identity
	// that grant `claim`. Never empty for a returned AllowedIdentity.
	Producers []*apisv1alpha2.APIExport
}

// ValidProducers returns the APIExports with the given identity hash whose
// identity is valid, sorted deterministically.
func (f *ClaimFilter) ValidProducers(identityHash string) ([]*apisv1alpha2.APIExport, error) {
	candidates, err := f.getProducers(identityHash)
	if err != nil {
		return nil, fmt.Errorf("error getting APIExports for identity %q: %w", identityHash, err)
	}
	// only producers with a valid identity count, otherwise anyone could
	// create an APIExport with the publicly known identity hash and open (or
	// restrict) the resource on the real producer's behalf.
	valid := make([]*apisv1alpha2.APIExport, 0, len(candidates))
	for _, candidate := range candidates {
		if conditions.IsTrue(candidate, apisv1alpha2.APIExportIdentityValid) {
			valid = append(valid, candidate)
		}
	}
	sort.Slice(valid, func(i, j int) bool {
		ci, cj := logicalcluster.From(valid[i]).String(), logicalcluster.From(valid[j]).String()
		if ci != cj {
			return ci < cj
		}
		return valid[i].Name < valid[j].Name
	})
	return valid, nil
}

// GrantingProducers returns the valid producers with the given identity that
// grant `claim` on gr/subresource to u.
func (f *ClaimFilter) GrantingProducers(ctx context.Context, identityHash string, gr schema.GroupResource, subresource string, u user.Info) ([]*apisv1alpha2.APIExport, error) {
	producers, err := f.ValidProducers(identityHash)
	if err != nil {
		return nil, err
	}
	var granting []*apisv1alpha2.APIExport
	for _, producer := range producers {
		ok, err := f.producerAllows(ctx, producer, gr, subresource, u)
		if err != nil {
			return nil, fmt.Errorf("error checking %q verb for %s in APIExport %s|%s: %w", ClaimVerb, gr, logicalcluster.From(producer), producer.Name, err)
		}
		if ok {
			granting = append(granting, producer)
		}
	}
	return granting, nil
}

// ResolveAllowed returns, for a wildcard request, the identities gr resolves
// to on this shard for the claiming export whose producers grant the claim to
// u. An empty result means nothing is visible to u; that is not an error.
func (f *ClaimFilter) ResolveAllowed(ctx context.Context, claimingExport *apisv1alpha2.APIExport, gr schema.GroupResource, subresource string, u user.Info) ([]AllowedIdentity, error) {
	identities, err := f.resolver.Resolve(claimingExport, gr)
	if err != nil {
		return nil, err
	}
	var result []AllowedIdentity
	for _, identity := range identities {
		granting, err := f.GrantingProducers(ctx, identity.IdentityHash, gr, subresource, u)
		if err != nil {
			return nil, err
		}
		if len(granting) == 0 {
			continue
		}
		result = append(result, AllowedIdentity{ClaimedIdentity: identity, Producers: granting})
	}
	return result, nil
}

// ResolveAllowedInCluster returns, for a per-cluster request in consumer
// workspace cluster, the identity gr is bound under there and the producers
// granting the claim to u. found is false when no binding in the workspace
// serves gr; granting producers may be empty when the identity resolved but
// no producer opens it to u.
func (f *ClaimFilter) ResolveAllowedInCluster(ctx context.Context, cluster logicalcluster.Name, gr schema.GroupResource, subresource string, u user.Info) (identity ClaimedIdentity, granting []*apisv1alpha2.APIExport, found bool, err error) {
	identity, found, err = f.resolver.ResolveInCluster(cluster, gr)
	if err != nil || !found {
		return ClaimedIdentity{}, nil, found, err
	}
	granting, err = f.GrantingProducers(ctx, identity.IdentityHash, gr, subresource, u)
	if err != nil {
		return ClaimedIdentity{}, nil, false, err
	}
	return identity, granting, true, nil
}

// IdentityHashes returns the identity hashes a request in ctx may reach for an
// identity-agnostic claim of the given export: for a wildcard request every
// identity of ResolveAllowed, for a per-cluster request the workspace's
// identity if its producer grants the claim. The user, cluster and
// subresource are taken from ctx. Anything that cannot be determined yields
// nothing (fail closed).
func (f *ClaimFilter) IdentityHashes(ctx context.Context, claimingExport *apisv1alpha2.APIExport, gr schema.GroupResource) ([]string, error) {
	u, ok := genericapirequest.UserFrom(ctx)
	if !ok {
		return nil, fmt.Errorf("no user in request context")
	}
	cluster, err := genericapirequest.ValidClusterFrom(ctx)
	if err != nil {
		return nil, err
	}
	subresource := ""
	if info, ok := genericapirequest.RequestInfoFrom(ctx); ok && info != nil {
		subresource = info.Subresource
	}

	if !cluster.Wildcard {
		identity, granting, found, err := f.ResolveAllowedInCluster(ctx, cluster.Name, gr, subresource, u)
		if err != nil || !found || len(granting) == 0 {
			return nil, err
		}
		return []string{identity.IdentityHash}, nil
	}

	allowed, err := f.ResolveAllowed(ctx, claimingExport, gr, subresource, u)
	if err != nil {
		return nil, err
	}
	hashes := make([]string, 0, len(allowed))
	for _, identity := range allowed {
		hashes = append(hashes, identity.IdentityHash)
	}
	return hashes, nil
}

// PrefixUser returns the user as the subject of a producer-side RBAC check
// (maximal permission policy or `claim`): the user and its groups are prefixed
// with apisv1alpha1.MaximalPermissionPolicyRBACUserGroupPrefix, service
// accounts are rewritten to their global form, and service accounts lose
// their workspace scoping (the check runs in the producer's workspace, not in
// the one their token is scoped to).
func PrefixUser(u user.Info) user.Info {
	// Use rbacregistryvalidation.PrefixUser to properly handle ServiceAccount
	// rewriting. For SAs with a cluster scope, this rewrites the user name from
	// "system:serviceaccount:<ns>:<name>" to
	// "apis.kcp.io:binding:system:kcp:serviceaccount:<cluster>:<ns>:<name>"
	// which allows RBAC to be set up for cross-cluster SA access.
	prefixed := rbacregistryvalidation.PrefixUser(u, apisv1alpha1.MaximalPermissionPolicyRBACUserGroupPrefix)

	// Strip scope-related Extra keys from ServiceAccounts only. Regular users
	// don't have this scoping issue, so we preserve their Extra fields.
	if rbacregistryvalidation.IsServiceAccount(u) {
		prefixed = stripScopesFromUser(prefixed)
	}
	return prefixed
}

// stripScopesFromUser returns a copy of the user with scope-related Extra keys removed.
func stripScopesFromUser(u user.Info) user.Info {
	extra := u.GetExtra()
	if extra == nil {
		return u
	}

	_, hasScopes := extra[rbacregistryvalidation.ScopeExtraKey]
	_, hasClusterName := extra["authentication.kcp.io/cluster-name"]
	if !hasScopes && !hasClusterName {
		return u
	}

	newExtra := make(map[string][]string, len(extra))
	for k, v := range extra {
		if k == rbacregistryvalidation.ScopeExtraKey || k == "authentication.kcp.io/cluster-name" {
			continue
		}
		newExtra[k] = v
	}

	return &user.DefaultInfo{
		Name:   u.GetName(),
		UID:    u.GetUID(),
		Groups: u.GetGroups(),
		Extra:  newExtra,
	}
}

// ClaimAttributes returns the attributes of the `claim` access check in the
// producer's workspace for a request by u on gr/subresource.
func ClaimAttributes(gr schema.GroupResource, subresource string, u user.Info) *authorizer.AttributesRecord {
	return &authorizer.AttributesRecord{
		User:            PrefixUser(u),
		Verb:            ClaimVerb,
		APIGroup:        gr.Group,
		Resource:        gr.Resource,
		Subresource:     subresource,
		ResourceRequest: true,
	}
}

// NewProducerAllowsFromAuthorizers returns a ProducerAllowsFunc that runs the
// `claim` check against the authorizer returned for the producer's cluster.
func NewProducerAllowsFromAuthorizers(authorizerFor func(cluster logicalcluster.Name) (authorizer.Authorizer, error)) ProducerAllowsFunc {
	return func(ctx context.Context, producer *apisv1alpha2.APIExport, gr schema.GroupResource, subresource string, u user.Info) (bool, error) {
		authz, err := authorizerFor(logicalcluster.From(producer))
		if err != nil {
			return false, err
		}
		dec, _, err := authz.Authorize(ctx, ClaimAttributes(gr, subresource, u))
		if err != nil {
			return false, err
		}
		return dec == authorizer.DecisionAllow, nil
	}
}

// NewDelegatedProducerAllows returns a ProducerAllowsFunc doing a deep
// SubjectAccessReview in the producer's workspace through
// delegated.NewDelegatedAuthorizer. The per-cluster delegated authorizers are
// kept around so their decision cache (allow 5m, deny ClaimDenyCacheTTL) is effective across
// requests.
func NewDelegatedProducerAllows(deepSARClient kcpkubernetesclientset.ClusterInterface) ProducerAllowsFunc {
	authorizers := delegated.NewCachingAuthorizer(deepSARClient, nil, delegated.CachingOptions{
		Options: delegated.Options{
			// A producer that has just granted "claim" should be reachable
			// within seconds, not after the default 30s; a denied claimer
			// retrying in a loop still costs at most one SubjectAccessReview
			// per producer every ClaimDenyCacheTTL. Allowed decisions keep the
			// default TTL, which bounds how long a revoked grant stays usable.
			DenyCacheTTL: ClaimDenyCacheTTL,
		},
	})
	return NewProducerAllowsFromAuthorizers(authorizers.Get)
}
