/*
Copyright 2024 The kcp Authors.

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

package builder

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"

	"github.com/kcp-dev/logicalcluster/v3"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
)

// allowAllCache hands out an authorizer that allows everything, i.e. the user
// holds the "initialize" verb on the WorkspaceType.
type allowAllCache struct{}

func (allowAllCache) Get(logicalcluster.Name) (authorizer.Authorizer, error) {
	return authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
		return authorizer.DecisionAllow, "", nil
	}), nil
}

// TestAuthorizerDeniesImpersonation makes sure that holding the "initialize"
// verb does not allow impersonating through the virtual workspace, with neither
// the legacy verb nor the constrained impersonation verbs. The latter are what
// the impersonation filter asks for first.
func TestAuthorizerDeniesImpersonation(t *testing.T) {
	t.Parallel()

	ctx := dynamiccontext.WithAPIDomainKey(context.Background(), "root:org:type")
	alice := &user.DefaultInfo{Name: "alice"}

	for verb, want := range map[string]authorizer.Decision{
		"list": authorizer.DecisionAllow,

		"impersonate":                     authorizer.DecisionDeny,
		"impersonate:user-info":           authorizer.DecisionDeny,
		"impersonate:serviceaccount":      authorizer.DecisionDeny,
		"impersonate:arbitrary-node":      authorizer.DecisionDeny,
		"impersonate:associated-node":     authorizer.DecisionDeny,
		"impersonate-on:user-info:list":   authorizer.DecisionDeny,
		"impersonate-on:serviceaccount:*": authorizer.DecisionDeny,
	} {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()

			got, _, err := authorizerWithCache(ctx, allowAllCache{}, authorizer.AttributesRecord{User: alice, Verb: verb})
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}
