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

package builder

import (
	"testing"

	"github.com/stretchr/testify/require"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/rest"
	rbacregistryvalidation "k8s.io/kubernetes/pkg/registry/rbac/validation"

	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
)

func TestInitializerImpersonationConfig(t *testing.T) {
	t.Parallel()

	caller := &user.DefaultInfo{Name: "controller", UID: "1", Groups: []string{"team"}, Extra: map[string][]string{"k": {"v"}}}
	owner := &corev1alpha1.OwnerUserInfo{Username: "owner", Groups: []string{"owners"}}
	withRules := &tenancyv1alpha1.WorkspaceType{Spec: tenancyv1alpha1.WorkspaceTypeSpec{
		Initializer:            true,
		InitializerPermissions: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}}},
	}}
	withoutRules := &tenancyv1alpha1.WorkspaceType{Spec: tenancyv1alpha1.WorkspaceTypeSpec{Initializer: true}}

	tests := map[string]struct {
		initializer corev1alpha1.LogicalClusterInitializer
		wst         *tenancyv1alpha1.WorkspaceType
		caller      user.Info
		want        rest.ImpersonationConfig
		wantErr     string
	}{
		"type with permissions keeps the caller identity": {
			initializer: "root:example",
			wst:         withRules,
			caller:      caller,
			want: rest.ImpersonationConfig{
				UserName: "controller",
				UID:      "1",
				Groups:   []string{"system:kcp:initializer:root:example", "team"},
				Extra:    map[string][]string{"k": {"v"}},
			},
		},
		"warrant of the caller is dropped whatever the spelling of its key": {
			initializer: "root:example",
			wst:         withRules,
			caller: &user.DefaultInfo{Name: "controller", Extra: map[string][]string{
				rbacregistryvalidation.WarrantExtraKey: {`{"user":"other"}`},
				"Authorization.KCP.IO/Warrant":         {`{"user":"other"}`},
				"k":                                    {"v"},
			}},
			want: rest.ImpersonationConfig{
				UserName: "controller",
				Groups:   []string{"system:kcp:initializer:root:example"},
				Extra:    map[string][]string{"k": {"v"}},
			},
		},
		"type without permissions is refused instead of impersonating the owner": {
			initializer: "root:example",
			wst:         withoutRules,
			caller:      caller,
			wantErr:     "does not set spec.initializerPermissions",
		},
		"missing caller is refused": {
			initializer: "root:example",
			wst:         withRules,
			wantErr:     "no user information",
		},
		"system initializer impersonates the owner": {
			initializer: tenancyv1alpha1.WorkspaceAPIBindingsInitializer,
			caller:      caller,
			want: rest.ImpersonationConfig{
				UserName: "owner",
				Groups:   []string{"owners"},
				Extra:    map[string][]string{},
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := initializerImpersonationConfig(tt.initializer, tt.wst, tt.caller, owner)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Empty(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}
