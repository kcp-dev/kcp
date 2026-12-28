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
	"testing"

	"github.com/stretchr/testify/require"

	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/client-go/rest"
	rbacregistryvalidation "k8s.io/kubernetes/pkg/registry/rbac/validation"

	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
)

func TestOwnerImpersonationConfig(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		createdBy *corev1alpha1.OwnerUserInfo
		want      rest.ImpersonationConfig
		wantErr   string
	}{
		{
			name:    "no owner",
			wantErr: "no createdBy recorded",
		},
		{
			name: "system:masters owner",
			createdBy: &corev1alpha1.OwnerUserInfo{
				Username: "tenant",
				Groups:   []string{"system:authenticated", "system:masters"},
			},
			wantErr: "refusing to impersonate",
		},
		{
			name: "system:kcp:admin owner is allowed, operators create workspaces",
			createdBy: &corev1alpha1.OwnerUserInfo{
				Username: "kcp-admin",
				Groups:   []string{"system:kcp:admin", "system:authenticated"},
			},
			want: rest.ImpersonationConfig{
				UserName: "kcp-admin",
				Groups:   []string{"system:kcp:admin", "system:authenticated"},
				Extra:    map[string][]string{},
			},
		},
		{
			name: "reserved extra key",
			createdBy: &corev1alpha1.OwnerUserInfo{
				Username: "tenant",
				Groups:   []string{"system:authenticated"},
				Extra:    map[string]authenticationv1.ExtraValue{"authorization.kcp.io/warrant-forged": {"{}"}},
			},
			wantErr: "reserved extra key",
		},
		{
			name: "workspace bootstrapper owner is allowed",
			createdBy: &corev1alpha1.OwnerUserInfo{
				Username: "kcp-bootstrapper",
				Groups:   []string{"system:authenticated", "system:kcp:tenancy:workspace-bootstrapper"},
			},
			want: rest.ImpersonationConfig{
				UserName: "kcp-bootstrapper",
				Groups:   []string{"system:authenticated", "system:kcp:tenancy:workspace-bootstrapper"},
				Extra:    map[string][]string{},
			},
		},
		{
			name: "warrant is dropped whatever the spelling of its key",
			createdBy: &corev1alpha1.OwnerUserInfo{
				Username: "tenant",
				Extra: map[string]authenticationv1.ExtraValue{
					rbacregistryvalidation.WarrantExtraKey: {`{"user":"other"}`},
					"Authorization.KCP.IO/Warrant":         {`{"user":"other"}`},
					"key":                                  {"value"},
				},
			},
			want: rest.ImpersonationConfig{
				UserName: "tenant",
				Extra:    map[string][]string{"key": {"value"}},
			},
		},
		{
			name: "regular owner",
			createdBy: &corev1alpha1.OwnerUserInfo{
				Username: "tenant",
				UID:      "uid",
				Groups:   []string{"system:authenticated", "team"},
				Extra:    map[string]authenticationv1.ExtraValue{"key": {"value"}},
			},
			want: rest.ImpersonationConfig{
				UserName: "tenant",
				UID:      "uid",
				Groups:   []string{"system:authenticated", "team"},
				Extra:    map[string][]string{"key": {"value"}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := OwnerImpersonationConfig(tt.createdBy)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}
