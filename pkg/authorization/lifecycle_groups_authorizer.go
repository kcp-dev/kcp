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
	goerrors "errors"
	"fmt"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/kubernetes/plugin/pkg/auth/authorizer/rbac"

	"github.com/kcp-dev/logicalcluster/v3"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	"github.com/kcp-dev/sdk/apis/tenancy/initialization"
	"github.com/kcp-dev/sdk/apis/tenancy/termination"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/authorization/bootstrap"
	virtualshared "github.com/kcp-dev/kcp/pkg/virtual/shared"
)

// WorkspaceTypeGetter returns the WorkspaceType with the given name in the workspace at path.
type WorkspaceTypeGetter func(path logicalcluster.Path, name string) (*tenancyv1alpha1.WorkspaceType, error)

// NewLifecycleGroupsAuthorizer returns an authorizer that decides requests
// carrying a lifecycle group according to the initializer or terminator
// permissions of the WorkspaceType the group names.
// It only allows while the logical cluster is in the matching phase
// and has the initializer or terminator registered, every other request
// of a lifecycle identity is denied.
// Requests without a lifecycle group are not its concern and get no opinion.
func NewLifecycleGroupsAuthorizer(getLogicalCluster LogicalClusterGetter, getWorkspaceType WorkspaceTypeGetter) authorizer.Authorizer {
	return &lifecycleGroupsAuthorizer{
		getLogicalCluster: getLogicalCluster,
		getWorkspaceType:  getWorkspaceType,
	}
}

type lifecycleGroupsAuthorizer struct {
	getLogicalCluster LogicalClusterGetter
	getWorkspaceType  WorkspaceTypeGetter
}

func (a *lifecycleGroupsAuthorizer) Authorize(ctx context.Context, attr authorizer.Attributes) (authorizer.Decision, string, error) {
	if IsDeepSubjectAccessReviewFrom(ctx, attr) {
		// a deep SAR asks what the policy would decide, not what a lifecycle identity may do
		return authorizer.DecisionNoOpinion, "deep SAR request", nil
	}

	cluster := genericapirequest.ClusterFrom(ctx)
	if cluster == nil || cluster.Name.Empty() {
		return authorizer.DecisionNoOpinion, "empty cluster name", nil
	}

	if attr.GetUser() == nil || !hasLifecycleGroup(attr.GetUser().GetGroups()) {
		return authorizer.DecisionNoOpinion, "no lifecycle group", nil
	}
	groups := attr.GetUser().GetGroups()

	logicalCluster, err := a.getLogicalCluster(cluster.Name)
	if err != nil {
		if errors.IsNotFound(err) {
			return authorizer.DecisionNoOpinion, "LogicalCluster not found", nil
		}
		return authorizer.DecisionNoOpinion, "error getting LogicalCluster", err
	}

	var rules []rbacv1.PolicyRule
	switch logicalCluster.Status.Phase {
	case corev1alpha1.LogicalClusterPhaseInitializing:
		rules, err = lifecyclePermissions(
			"initializer",
			a.getWorkspaceType,
			registeredLifecycleGroups(groups, bootstrap.SystemKcpInitializerGroupPrefix, logicalCluster.Status.Initializers),
			initialization.TypeFrom,
			func(workspaceType *tenancyv1alpha1.WorkspaceType) []rbacv1.PolicyRule {
				return workspaceType.Spec.InitializerPermissions
			},
		)
	// LogicalClusterPhaseDeleting is intentionally excluded: the phase
	// reconciler only transitions to Deleting once Status.Terminators is
	// empty, so no terminator operates in that phase.
	case corev1alpha1.LogicalClusterPhaseTerminating:
		rules, err = lifecyclePermissions(
			"terminator",
			a.getWorkspaceType,
			registeredLifecycleGroups(groups, bootstrap.SystemKcpTerminatorGroupPrefix, logicalCluster.Status.Terminators),
			termination.TypeFrom,
			func(workspaceType *tenancyv1alpha1.WorkspaceType) []rbacv1.PolicyRule {
				return workspaceType.Spec.TerminatorPermissions
			},
		)
	}
	if err != nil {
		return authorizer.DecisionNoOpinion, "error getting WorkspaceType", err
	}

	if rbac.RulesAllow(attr, rules...) {
		return authorizer.DecisionAllow, fmt.Sprintf("lifecycle permissions in phase %q", logicalCluster.Status.Phase), nil
	}

	// The request comes from an initializer or terminator, its permissions are
	// the ceiling of what it may do, so it must not fall through to the grants.
	return authorizer.DecisionDeny, fmt.Sprintf("not covered by lifecycle permissions in phase %q", logicalCluster.Status.Phase), nil
}

// lifecyclePermissions returns the rules the WorkspaceTypes of the initializers or terminators grant.
// role is "initializer" or "terminator" and only used in errors.
// typeFrom parses an initializer or terminator into the cluster and name of its WorkspaceType.
// permissions selects the rules of a WorkspaceType.
// Malformed, system and unknown WorkspaceType origins grant nothing.
func lifecyclePermissions[T ~string](
	role string,
	getWorkspaceType WorkspaceTypeGetter,
	lifecycles []T,
	typeFrom func(T) (logicalcluster.Name, string, error),
	permissions func(*tenancyv1alpha1.WorkspaceType) []rbacv1.PolicyRule,
) ([]rbacv1.PolicyRule, error) {
	var rules []rbacv1.PolicyRule
	for _, lifecycle := range lifecycles {
		workspaceType, err := virtualshared.ResolveLifecycleWorkspaceType(
			role, string(lifecycle),
			func() (logicalcluster.Name, string, error) { return typeFrom(lifecycle) },
			getWorkspaceType,
		)
		if goerrors.Is(err, virtualshared.ErrMalformedLifecycle) || errors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if workspaceType == nil {
			continue
		}

		rules = append(rules, permissions(workspaceType)...)
	}
	return rules, nil
}

// ConditionsAwareAuthorize. This authorizer is not conditions-aware and therefore returns unconditional Authorize decision.
func (a *lifecycleGroupsAuthorizer) ConditionsAwareAuthorize(ctx context.Context, attrs authorizer.Attributes) authorizer.ConditionsAwareDecision {
	return authorizer.ConditionsAwareDecisionFromParts(a.Authorize(ctx, attrs))
}

// EvaluateConditions fails closed because this authorizer is not conditions-aware.
func (a *lifecycleGroupsAuthorizer) EvaluateConditions(_ context.Context, _ authorizer.ConditionsAwareDecision, _ authorizer.ConditionsData) (authorizer.Decision, string, error) {
	return authorizer.DecisionDeny, "", authorizer.ErrorConditionEvaluationNotSupported
}
