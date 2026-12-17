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

package shared

import (
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/client-go/rest"
	rbacregistryvalidation "k8s.io/kubernetes/pkg/registry/rbac/validation"

	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"

	authorizationbootstrap "github.com/kcp-dev/kcp/pkg/authorization/bootstrap"
)

// forbiddenOwnerGroups are groups that must never be impersonated through a
// lifecycle content proxy. The proxy impersonates with the virtual workspace's
// own credentials, which are privileged, so the shard's impersonation
// gatekeeper cannot catch a privileged group here.
//
// Only system:masters is refused, because workspace admission skips recording
// an owner entirely for a system:masters caller: the group can therefore only
// reach spec.createdBy through a forged owner annotation. The other privileged
// groups are recorded legitimately — an operator creating a workspace is in
// system:kcp:admin, and kcp records system:kcp:tenancy:workspace-bootstrapper
// as the owner of system-owned workspaces — so refusing them would break the
// initialization of ordinary workspaces.
var forbiddenOwnerGroups = sets.New(
	authorizationbootstrap.SystemMastersGroup,
)

// OwnerImpersonationConfig returns the impersonation config for proxying a
// lifecycle controller's request as the recorded creator of a logical cluster.
//
// It fails closed on a creator that carries a privileged group or a reserved
// kcp.io extra key. Workspace admission does not record such an owner, so one
// appearing here means spec.createdBy was derived from a forged owner
// annotation, and impersonating it would hand the lifecycle controller more
// access than the workspace's own tenant has.
func OwnerImpersonationConfig(createdBy *corev1alpha1.OwnerUserInfo) (rest.ImpersonationConfig, error) {
	if createdBy == nil {
		return rest.ImpersonationConfig{}, errors.New("no createdBy recorded")
	}
	if forbidden := forbiddenOwnerGroups.Intersection(sets.New(createdBy.Groups...)); forbidden.Len() > 0 {
		return rest.ImpersonationConfig{}, fmt.Errorf("refusing to impersonate owner %q in privileged group(s) %v", createdBy.Username, sets.List(forbidden))
	}

	extra := make(map[string][]string, len(createdBy.Extra))
	for k, v := range createdBy.Extra {
		if forbiddenOwnerExtra(k) {
			return rest.ImpersonationConfig{}, fmt.Errorf("refusing to impersonate owner %q with reserved extra key %q", createdBy.Username, k)
		}
		extra[k] = v
	}
	return rest.ImpersonationConfig{
		UserName: createdBy.Username,
		UID:      createdBy.UID,
		Groups:   createdBy.Groups,
		Extra:    extra,
	}, nil
}

// forbiddenOwnerExtra reports whether key is a kcp-reserved extra key, matching
// what the shard's impersonation gatekeeper refuses: scopes only narrow access,
// and warrants and service account cluster names are confined to the request's
// cluster by impersonation scoping.
func forbiddenOwnerExtra(key string) bool {
	lower := strings.ToLower(key)
	switch lower {
	case rbacregistryvalidation.ScopeExtraKey, rbacregistryvalidation.WarrantExtraKey, serviceaccount.ClusterNameKey:
		return false
	}
	return strings.Contains(lower, "kcp.io")
}
