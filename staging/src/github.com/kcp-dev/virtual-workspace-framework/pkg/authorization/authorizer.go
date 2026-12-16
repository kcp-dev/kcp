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

package authorization

import (
	"context"
	"fmt"

	"k8s.io/apiserver/pkg/authorization/authorizer"

	virtualcontext "github.com/kcp-dev/virtual-workspace-framework/pkg/context"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/impersonation"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/rootapiserver"
)

func NewVirtualWorkspaceAuthorizer(virtualWorkspaces func() []rootapiserver.NamedVirtualWorkspace) authorizer.Authorizer {
	return &virtualWorkspaceAuthorizer{
		virtualWorkspaces: virtualWorkspaces,
	}
}

var _ authorizer.Authorizer = (*virtualWorkspaceAuthorizer)(nil)

type virtualWorkspaceAuthorizer struct {
	virtualWorkspaces func() []rootapiserver.NamedVirtualWorkspace
}

func (a *virtualWorkspaceAuthorizer) Authorize(ctx context.Context, attrs authorizer.Attributes) (authorized authorizer.Decision, reason string, err error) {
	// Virtual workspaces do not support impersonation. Their authorizers decide
	// based on what the request path resolved to (the virtual workspace and e.g.
	// its APIExport or initializer), which they read from the context, and most
	// of them never look at the verb. The impersonation filter knows none of
	// that: it would take such a decision for "may impersonate", and cache it
	// under a key that is the same for every APIExport or initializer.
	//
	// Privileged callers, like a shard forwarding a user's request to an external
	// virtual workspace server, are authorized by the always-allow groups before
	// this authorizer is asked.
	if impersonation.IsAuthorizationVerb(attrs.GetVerb()) {
		return authorizer.DecisionDeny, "impersonation is not supported in virtual workspaces", nil
	}

	virtualWorkspaceName, _ := virtualcontext.VirtualWorkspaceNameFrom(ctx)
	if virtualWorkspaceName == "" {
		return authorizer.DecisionNoOpinion, "Path not resolved to a valid virtual workspace", nil
	}

	for _, vw := range a.virtualWorkspaces() {
		if vw.Name == virtualWorkspaceName {
			return vw.VirtualWorkspace.Authorize(ctx, attrs)
		}
	}

	// This should never happen if a virtual workspace name has been set in the context by the
	// ResolveRootPath method of one of the virtual workspaces.
	return authorizer.DecisionNoOpinion, "", fmt.Errorf("virtual Workspace %q not found", virtualWorkspaceName)
}

// ConditionsAwareAuthorize. This authorizer is not conditions-aware and therefore returns unconditional Authorize decision.
func (a *virtualWorkspaceAuthorizer) ConditionsAwareAuthorize(ctx context.Context, attrs authorizer.Attributes) authorizer.ConditionsAwareDecision {
	return authorizer.ConditionsAwareDecisionFromParts(a.Authorize(ctx, attrs))
}

// EvaluateConditions fails closed because this authorizer is not conditions-aware.
func (a *virtualWorkspaceAuthorizer) EvaluateConditions(_ context.Context, _ authorizer.ConditionsAwareDecision, _ authorizer.ConditionsData) (authorizer.Decision, string, error) {
	return authorizer.DecisionDeny, "", authorizer.ErrorConditionEvaluationNotSupported
}
