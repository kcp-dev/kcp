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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	rbacregistryvalidation "k8s.io/kubernetes/pkg/registry/rbac/validation"
)

func TestWarrantsGateAuthorizer(t *testing.T) {
	t.Parallel()

	warrant := map[string][]string{rbacregistryvalidation.WarrantExtraKey: {`{"user":"other"}`}}

	cases := map[string]struct {
		enabled      bool
		user         user.Info
		wantDecision authorizer.Decision
	}{
		"user without a warrant is not its concern": {
			user:         &user.DefaultInfo{Name: "alice", Extra: map[string][]string{rbacregistryvalidation.ScopeExtraKey: {"cluster:abc"}}},
			wantDecision: authorizer.DecisionNoOpinion,
		},
		"user with a warrant is denied": {
			user:         &user.DefaultInfo{Name: "alice", Extra: warrant},
			wantDecision: authorizer.DecisionDeny,
		},
		// Locks in that kcp components cannot use warrants either.
		"system:masters with a warrant is denied": {
			user:         &user.DefaultInfo{Name: "shard-admin", Groups: []string{user.SystemPrivilegedGroup}, Extra: warrant},
			wantDecision: authorizer.DecisionDeny,
		},
		"warrant that cannot be decoded is denied": {
			user:         &user.DefaultInfo{Name: "alice", Extra: map[string][]string{rbacregistryvalidation.WarrantExtraKey: {"not-json"}}},
			wantDecision: authorizer.DecisionDeny,
		},
		"user with a warrant is not its concern while warrants are enabled": {
			enabled:      true,
			user:         &user.DefaultInfo{Name: "alice", Extra: warrant},
			wantDecision: authorizer.DecisionNoOpinion,
		},
		"request without a user is not its concern": {
			wantDecision: authorizer.DecisionNoOpinion,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			attr := authorizer.AttributesRecord{Verb: "get", Resource: "configmaps", ResourceRequest: true}
			if cas.user != nil {
				attr.User = cas.user
			}

			decision, _, err := NewWarrantsGateAuthorizer(cas.enabled).Authorize(t.Context(), attr)
			require.NoError(t, err)
			assert.Equal(t, cas.wantDecision, decision)
		})
	}
}
