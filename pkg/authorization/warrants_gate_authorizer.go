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

	"k8s.io/apiserver/pkg/authorization/authorizer"
	rbacregistryvalidation "k8s.io/kubernetes/pkg/registry/rbac/validation"
)

// NewWarrantsGateAuthorizer returns an authorizer that denies every request
// of a user carrying a warrant unless enabled, whoever the user is.
// It has no opinion on any other request.
func NewWarrantsGateAuthorizer(enabled bool) authorizer.Authorizer {
	return &warrantsGateAuthorizer{enabled: enabled}
}

type warrantsGateAuthorizer struct {
	enabled bool
}

func (a *warrantsGateAuthorizer) Authorize(_ context.Context, attr authorizer.Attributes) (authorizer.Decision, string, error) {
	if a.enabled {
		return authorizer.DecisionNoOpinion, "warrants are enabled", nil
	}
	if attr.GetUser() == nil {
		return authorizer.DecisionNoOpinion, "no warrant", nil
	}
	// nested warrants live in the extra of a warrant, so there is none without this key
	if _, found := attr.GetUser().GetExtra()[rbacregistryvalidation.WarrantExtraKey]; !found {
		return authorizer.DecisionNoOpinion, "no warrant", nil
	}
	return authorizer.DecisionDeny, "warrants are disabled, see the Warrants feature gate", nil
}

// ConditionsAwareAuthorize. This authorizer is not conditions-aware and therefore returns unconditional Authorize decision.
func (a *warrantsGateAuthorizer) ConditionsAwareAuthorize(ctx context.Context, attrs authorizer.Attributes) authorizer.ConditionsAwareDecision {
	return authorizer.ConditionsAwareDecisionFromParts(a.Authorize(ctx, attrs))
}

// EvaluateConditions fails closed because this authorizer is not conditions-aware.
func (a *warrantsGateAuthorizer) EvaluateConditions(_ context.Context, _ authorizer.ConditionsAwareDecision, _ authorizer.ConditionsData) (authorizer.Decision, string, error) {
	return authorizer.DecisionDeny, "", authorizer.ErrorConditionEvaluationNotSupported
}
