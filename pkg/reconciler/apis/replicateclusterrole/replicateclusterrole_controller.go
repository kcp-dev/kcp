/*
Copyright 2023 The kcp Authors.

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

package replicateclusterrole

import (
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	kcprbacinformers "github.com/kcp-dev/client-go/informers/rbac/v1"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/sdk/apis/apis"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	"github.com/kcp-dev/sdk/apis/cache"

	"github.com/kcp-dev/kcp/pkg/reconciler/cache/labelclusterroles"
)

const (
	ControllerName = "kcp-apis-replicate-clusterrole"

	// ClaimVerb is the RBAC verb a producer grants in its own workspace to open
	// its resources to the permission claims of other APIExports.
	ClaimVerb = "claim"
)

// NewController returns a new controller for labelling ClusterRole that should be replicated.
func NewController(
	kubeClusterClient kcpkubernetesclientset.ClusterInterface,
	clusterRoleInformer kcprbacinformers.ClusterRoleClusterInformer,
	clusterRoleBindingInformer kcprbacinformers.ClusterRoleBindingClusterInformer,
) labelclusterroles.Controller {
	return labelclusterroles.NewController(
		ControllerName,
		apis.GroupName,
		HasBindOrContentRule,
		HasMaximalPermissionClaimSubject,
		kubeClusterClient,
		clusterRoleInformer,
		clusterRoleBindingInformer,
	)
}

// HasBindOrContentRule returns true for ClusterRoles that must be replicated to the cache
// server so that admission on other shards can authorize references into this workspace:
// "bind" on apiexports (APIBinding, APIExportEndpointSlice), any verb on apiexports/content,
// and "bind" on clustercachedresources (ClusterCachedResourceEndpointSlice).
//
// It also returns true for ClusterRoles with a rule granting the "claim" verb (or "*") on
// any group and resource: the producer of an API opens its resources to permission claims
// of other APIExports with "claim", and the claiming APIExport's virtual workspace, which
// may run against another shard, checks it with a deep SubjectAccessReview in the
// producer's workspace.
func HasBindOrContentRule(clusterName logicalcluster.Name, cr *rbacv1.ClusterRole) bool {
	for _, rule := range cr.Rules {
		apiGroups := sets.New[string](rule.APIGroups...)
		resources := sets.New[string](rule.Resources...)
		verbs := sets.New[string](rule.Verbs...)
		if verbs.Has(ClaimVerb) || verbs.Has("*") {
			return true
		}
		if apiGroups.Has(apis.GroupName) || apiGroups.Has("*") {
			if (resources.Has("apiexports") || resources.Has("*")) && (verbs.Has("bind") || verbs.Has("*")) {
				return true
			}
			if resources.Has("apiexports/content") || resources.Has("*") {
				return true
			}
		}
		if apiGroups.Has(cache.GroupName) || apiGroups.Has("*") {
			if (resources.Has("clustercachedresources") || resources.Has("*")) && (verbs.Has("bind") || verbs.Has("*")) {
				return true
			}
		}
	}
	return false
}

func HasMaximalPermissionClaimSubject(clusterName logicalcluster.Name, crb *rbacv1.ClusterRoleBinding) bool {
	for _, s := range crb.Subjects {
		if strings.HasPrefix(s.Name, apisv1alpha1.MaximalPermissionPolicyRBACUserGroupPrefix) && (s.Kind == rbacv1.UserKind || s.Kind == rbacv1.GroupKind) && s.APIGroup == rbacv1.GroupName {
			return true
		}
	}
	return false
}
