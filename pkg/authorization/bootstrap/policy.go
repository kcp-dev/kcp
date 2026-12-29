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

package bootstrap

import (
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/apiserver/pkg/authentication/user"
	rbacv1helpers "k8s.io/kubernetes/pkg/apis/rbac/v1"
	rbacrest "k8s.io/kubernetes/pkg/registry/rbac/rest"
	rbacregistryvalidation "k8s.io/kubernetes/pkg/registry/rbac/validation"
	"k8s.io/kubernetes/plugin/pkg/auth/authorizer/rbac/bootstrappolicy"

	"github.com/kcp-dev/sdk/apis/apis"
	"github.com/kcp-dev/sdk/apis/cache"
	"github.com/kcp-dev/sdk/apis/core"
	"github.com/kcp-dev/sdk/apis/migration"
	"github.com/kcp-dev/sdk/apis/tenancy"
)

const (
	// SystemKcpAdminGroup is global admin group. Members of this group have all permissions across all workspaces.
	SystemKcpAdminGroup = "system:kcp:admin"
	// SystemKcpWorkspaceBootstrapper is the group used to bootstrap resources, both during the root setup, as well
	// as when the default APIBinding initializing controller performs its bootstrapping for initializing workspaces.
	// We need a separate group (not the privileged system group) for this because system-owned workspaces (e.g. root:users) need
	// a workspace owner annotation set, and the owner annotation is skipped/not set for the privileged system group.
	SystemKcpWorkspaceBootstrapper = "system:kcp:tenancy:workspace-bootstrapper"
	// SystemLogicalClusterAdmin is a group used by the workspace scheduler to create LogicalCluster resources.
	// This group allows it to skip the entire authorization stack except the bootstrap policy authorizer.
	// Otherwise, the requests would be rejected because the LogicalCluster resource does not exist yet.
	SystemLogicalClusterAdmin = "system:kcp:logical-cluster-admin"
	// SystemExternalLogicalClusterAdmin is a group used by the workspace controllers to manage LogicalCluster
	// resources after creation, using a subset of permissions allowed for the internal logical-cluster-admin.
	SystemExternalLogicalClusterAdmin = "system:kcp:external-logical-cluster-admin"
	// SystemKcpWorkspaceAccessGroup is a group that gives a user system:authenticated access to a workspace.
	SystemKcpWorkspaceAccessGroup = "system:kcp:workspace:access"
	// SystemKcpMetricsReader is a ClusterRole that grants read access to the
	// shard-wide /metrics endpoint. A kcp-admin binds it inside :root to an
	// identity (User, Group, or ServiceAccount) used by prometheus or similar
	// scrapers. The binding is replicated to every shard via the cache server,
	// so a single :root binding authorizes scraping on all shards.
	SystemKcpMetricsReader = "system:kcp:metrics-reader"
	// SystemKcpInitializerGroupPrefix is the group prefix used by the initializing virtual workspace's
	// content proxy to mark a request as coming from an initializer. Concrete groups are formed as
	//   system:kcp:initializer:<initializer-name>
	// where <initializer-name> is the fully qualified initializer identifier produced by
	// initialization.InitializerForType (e.g. "root:org:tenant"). Clients cannot self-assert
	// these groups: the front-proxy strips them via --authentication-drop-groups before the
	// request ever reaches a shard, so seeing one on a shard is a trustworthy signal that the
	// request was forwarded by a VW proxy on behalf of that initializer. The VW does not
	// authorize the request itself; the shard's lifecycle groups authorizer allows it against
	// the WorkspaceType's initializerPermissions while the logical cluster is initializing
	// and the initializer is registered, and denies it otherwise.
	SystemKcpInitializerGroupPrefix = "system:kcp:initializer:"
	// SystemKcpTerminatorGroupPrefix is the group prefix used by the terminating virtual
	// workspace's content proxy. See SystemKcpInitializerGroupPrefix for semantics.
	SystemKcpTerminatorGroupPrefix = "system:kcp:terminator:"
	// SystemKcpAPIExportGroupPrefix is the group prefix used by the apiexport virtual workspace
	// to mark a request as forwarded for the owner of an APIExport. Concrete groups are formed as
	//   system:kcp:apiexport:<cluster-name>:<apiexport-name>
	// Clients cannot self-assert these groups, see SystemKcpInitializerGroupPrefix.
	// The shard's apiexport groups authorizer allows such a request if an APIBinding of the
	// logical cluster provides the requested resource to the APIExport, and denies it otherwise.
	SystemKcpAPIExportGroupPrefix = "system:kcp:apiexport:"

	// SystemKcpVirtualResourceForwarderGroup is the group of a shard forwarding a request for
	// a virtual resource to the endpoint an endpoint slice advertises for it. The shard has
	// authorized the caller by then, and the endpoint serves the request on its word.
	//
	// The endpoint is wherever the slice says, so this identity is presented at URLs a
	// provider chose, which may be kcp's own. It is therefore allowed nothing in kcp except
	// by the virtual workspaces that serve virtual resources, and like the groups above it
	// cannot be self-asserted.
	SystemKcpVirtualResourceForwarderGroup = "system:kcp:virtual-resource-forwarder"
)

const (
	// SystemMastersGroup is the group inherited from k8s codebase - all powerful, all knowing!
	// Users should not be added to this group.
	SystemMastersGroup = user.SystemPrivilegedGroup
)

// ReservedGroupPrefixes are group-name prefixes reserved for synthetic groups
// that only trusted kcp infrastructure may assert — the lifecycle groups
// (SystemKcpInitializerGroupPrefix, SystemKcpTerminatorGroupPrefix) injected by
// the initializing and terminating virtual-workspace content proxies to identify
// the initializer or terminator a request is made for (the shard authorizes such
// requests against the WorkspaceType's initializer/terminator permissions), the
// APIExport group (SystemKcpAPIExportGroupPrefix) injected by the apiexport virtual
// workspace, and the group of a shard forwarding a virtual resource request
// (SystemKcpVirtualResourceForwarderGroup).
var ReservedGroupPrefixes = []string{
	SystemKcpInitializerGroupPrefix,
	SystemKcpTerminatorGroupPrefix,
	SystemKcpAPIExportGroupPrefix,
	SystemKcpVirtualResourceForwarderGroup,
}

// HasReservedGroupPrefix reports whether group falls under a ReservedGroupPrefix,
// i.e. it is a synthetic group that only trusted infrastructure may assert.
func HasReservedGroupPrefix(group string) bool {
	for _, prefix := range ReservedGroupPrefixes {
		if strings.HasPrefix(group, prefix) {
			return true
		}
	}
	return false
}

// ReservedExtraKey reports whether key is a kcp-reserved extra key that only
// trusted kcp infrastructure may assert: any key containing "kcp.io" other
// than scopes, warrants and the service account cluster name. Scopes only
// narrow access, the other two are validated where they are accepted.
// Keys are compared case-insensitively, as an extra key is lowercased when it
// travels in an impersonation header.
func ReservedExtraKey(key string) bool {
	lower := strings.ToLower(key)
	switch lower {
	case rbacregistryvalidation.ScopeExtraKey, rbacregistryvalidation.WarrantExtraKey, serviceaccount.ClusterNameKey:
		return false
	}
	return strings.Contains(lower, "kcp.io")
}

// ClusterRoleBindings return default rolebindings to the default roles.
func clusterRoleBindings() []rbacv1.ClusterRoleBinding {
	return []rbacv1.ClusterRoleBinding{
		clusterRoleBindingCustomName(rbacv1helpers.NewClusterBinding("cluster-admin").Groups(SystemKcpAdminGroup).BindingOrDie(), "system:kcp:admin:cluster-admin"),
		clusterRoleBindingCustomName(rbacv1helpers.NewClusterBinding(SystemKcpWorkspaceBootstrapper).Groups(SystemKcpWorkspaceBootstrapper, "apis.kcp.io:binding:"+SystemKcpWorkspaceBootstrapper).BindingOrDie(), SystemKcpWorkspaceBootstrapper),
		clusterRoleBindingCustomName(rbacv1helpers.NewClusterBinding(SystemLogicalClusterAdmin).Groups(SystemLogicalClusterAdmin).BindingOrDie(), SystemLogicalClusterAdmin),
		clusterRoleBindingCustomName(rbacv1helpers.NewClusterBinding(SystemExternalLogicalClusterAdmin).Groups(SystemExternalLogicalClusterAdmin).BindingOrDie(), SystemExternalLogicalClusterAdmin),
	}
}

func clusterRoles() []rbacv1.ClusterRole {
	return []rbacv1.ClusterRole{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "system:kcp:tenancy:reader"},
			Rules: []rbacv1.PolicyRule{
				rbacv1helpers.NewRule("get", "list", "watch").Groups(tenancy.GroupName).Resources("workspaces").RuleOrDie(),
				rbacv1helpers.NewRule(bootstrappolicy.Read...).Groups(tenancy.GroupName).Resources("workspacetypes").RuleOrDie(),
				rbacv1helpers.NewRule("get", "list", "watch").Groups(core.GroupName).Resources("logicalclusters").RuleOrDie(),
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: SystemKcpWorkspaceBootstrapper},
			Rules: []rbacv1.PolicyRule{
				rbacv1helpers.NewRule("*").Groups("*").Resources("*").RuleOrDie(),
				rbacv1helpers.NewRule("*").URLs("*").RuleOrDie(),
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: SystemLogicalClusterAdmin},
			Rules: []rbacv1.PolicyRule{
				rbacv1helpers.NewRule("*").Groups(core.GroupName).Resources("logicalclusters", "logicalclusters/status").RuleOrDie(),
				rbacv1helpers.NewRule("delete", "update", "get").Groups(tenancy.GroupName).Resources("workspaces").RuleOrDie(),
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: SystemExternalLogicalClusterAdmin},
			Rules: []rbacv1.PolicyRule{
				rbacv1helpers.NewRule("delete", "update", "get").Groups(core.GroupName).Resources("logicalclusters", "logicalclusters/status").RuleOrDie(),
				rbacv1helpers.NewRule("delete", "update", "patch", "get").Groups(tenancy.GroupName).Resources("workspaces").RuleOrDie(),
				rbacv1helpers.NewRule("get").Groups("").Resources("serviceaccounts", "secrets").RuleOrDie(),
				rbacv1helpers.NewRule("access").URLs("/").RuleOrDie(),
				// Allow the in-process initializing/terminating virtual workspaces to delegate
				// authorization checks against the workspacetype's cluster via SubjectAccessReview.
				// The VW resolves access for the requesting user, not the SAR caller itself.
				rbacv1helpers.NewRule("create").Groups("authorization.k8s.io").Resources("subjectaccessreviews").RuleOrDie(),
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: SystemKcpWorkspaceAccessGroup},
			Rules: []rbacv1.PolicyRule{
				rbacv1helpers.NewRule("access").URLs("/").RuleOrDie(),
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: SystemKcpMetricsReader},
			Rules: []rbacv1.PolicyRule{
				rbacv1helpers.NewRule("get").URLs("/metrics").RuleOrDie(),
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: SystemExternalLogicalClusterAdmin},
			Rules: []rbacv1.PolicyRule{
				rbacv1helpers.NewRule("update", "patch", "get").Groups(apis.GroupName).Resources("apiexportendpointslices/status").RuleOrDie(),
				rbacv1helpers.NewRule("get", "list", "watch").Groups(apis.GroupName).Resources("apiexportendpointslices").RuleOrDie(),
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: SystemExternalLogicalClusterAdmin},
			Rules: []rbacv1.PolicyRule{
				rbacv1helpers.NewRule("update", "patch", "get").Groups(cache.GroupName).Resources("clustercachedresourceendpointslices/status").RuleOrDie(),
				rbacv1helpers.NewRule("get", "list", "watch").Groups(cache.GroupName).Resources("clustercachedresourceendpointslices").RuleOrDie(),
			},
		},
		{
			// Allow shards to retrieve WACs from other shards for per-workspace authentication.
			ObjectMeta: metav1.ObjectMeta{Name: SystemExternalLogicalClusterAdmin},
			Rules: []rbacv1.PolicyRule{
				rbacv1helpers.NewRule("get").Groups(tenancy.GroupName).Resources("workspaceauthenticationconfigurations").RuleOrDie(),
			},
		},
		{
			// logical cluster migration
			ObjectMeta: metav1.ObjectMeta{Name: SystemExternalLogicalClusterAdmin},
			Rules: []rbacv1.PolicyRule{
				// pull data and digests from origin to destination shard during migration
				rbacv1helpers.NewRule("create").Groups(migration.GroupName).Resources("logicalclusterdumps", "logicalclusterdigests").RuleOrDie(),
				// allows shards to update LogicalClusterMigrations wherever it is placed
				rbacv1helpers.NewRule("get", "update", "patch").Groups(migration.GroupName).Resources("logicalclustermigrations", "logicalclustermigrations/status").RuleOrDie(),
				// Allow restoring bounds CRDs.
				rbacv1helpers.NewRule("list").Groups(apis.GroupName).Resources("apibindings").RuleOrDie(),
				rbacv1helpers.NewRule("get").Groups(apis.GroupName).Resources("apiexports").RuleOrDie(),
				rbacv1helpers.NewRule("get").Groups(apis.GroupName).Resources("apiresourceschemas").RuleOrDie(),
				rbacv1helpers.NewRule("get", "create").Groups(apiextensions.GroupName).Resources("customresourcedefinitions").RuleOrDie(),
			},
		},
	}
}

func clusterRoleBindingCustomName(b rbacv1.ClusterRoleBinding, name string) rbacv1.ClusterRoleBinding {
	b.ObjectMeta.Name = name
	return b
}

func Policy() *rbacrest.PolicyData {
	return &rbacrest.PolicyData{
		ClusterRoles:        clusterRoles(),
		ClusterRoleBindings: clusterRoleBindings(),
	}
}
