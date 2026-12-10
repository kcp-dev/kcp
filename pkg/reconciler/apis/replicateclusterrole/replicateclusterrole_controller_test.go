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

package replicateclusterrole

import (
	"testing"

	"github.com/stretchr/testify/require"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kcp-dev/logicalcluster/v3"
)

func TestHasBindOrContentRule(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		rules []rbacv1.PolicyRule
		want  bool
	}{
		"no rules": {},
		"unrelated rule": {
			rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get", "list"}}},
		},
		"bind on apiexports": {
			rules: []rbacv1.PolicyRule{{APIGroups: []string{"apis.kcp.io"}, Resources: []string{"apiexports"}, Verbs: []string{"bind"}}},
			want:  true,
		},
		"get on apiexports": {
			rules: []rbacv1.PolicyRule{{APIGroups: []string{"apis.kcp.io"}, Resources: []string{"apiexports"}, Verbs: []string{"get"}}},
		},
		"apiexports/content": {
			rules: []rbacv1.PolicyRule{{APIGroups: []string{"apis.kcp.io"}, Resources: []string{"apiexports/content"}, Verbs: []string{"get"}}},
			want:  true,
		},
		"bind on clustercachedresources": {
			rules: []rbacv1.PolicyRule{{APIGroups: []string{"cache.kcp.io"}, Resources: []string{"clustercachedresources"}, Verbs: []string{"bind"}}},
			want:  true,
		},
		"claim on a third party resource": {
			rules: []rbacv1.PolicyRule{{APIGroups: []string{"wildwest.dev"}, Resources: []string{"cowboys", "cowboys/status"}, Verbs: []string{"claim"}}},
			want:  true,
		},
		"claim on subresource wildcard": {
			rules: []rbacv1.PolicyRule{{APIGroups: []string{"wildwest.dev"}, Resources: []string{"cowboys/*"}, Verbs: []string{"claim"}}},
			want:  true,
		},
		"claim next to other verbs in a later rule": {
			rules: []rbacv1.PolicyRule{
				{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}},
				{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"get", "claim"}},
			},
			want: true,
		},
		"all verbs on a third party resource": {
			rules: []rbacv1.PolicyRule{{APIGroups: []string{"wildwest.dev"}, Resources: []string{"cowboys"}, Verbs: []string{"*"}}},
			want:  true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cr := &rbacv1.ClusterRole{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Rules:      tc.rules,
			}
			require.Equal(t, tc.want, HasBindOrContentRule(logicalcluster.Name("producer"), cr))
		})
	}
}

func TestHasMaximalPermissionClaimSubject(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		subject rbacv1.Subject
		want    bool
	}{
		"prefixed user": {
			subject: rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "apis.kcp.io:binding:user-1"},
			want:    true,
		},
		"prefixed group": {
			subject: rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "apis.kcp.io:binding:system:kcp:admin"},
			want:    true,
		},
		"unprefixed user": {
			subject: rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "user-1"},
		},
		"prefixed service account name": {
			subject: rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "apis.kcp.io:binding:sa", Namespace: "default"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			crb := &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Subjects:   []rbacv1.Subject{tc.subject},
			}
			require.Equal(t, tc.want, HasMaximalPermissionClaimSubject(logicalcluster.Name("producer"), crb))
		})
	}
}
