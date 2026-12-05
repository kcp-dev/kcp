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

package framework

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/authorization/bootstrap"
)

// ClaimVerb is the RBAC verb a producer grants in its own workspace to open
// one of its exported resources to permission claims of other APIExports.
const ClaimVerb = "claim"

// ClaimUserSubject returns the RBAC subject for user as seen by the claim
// check: the request user of the claiming APIExport's virtual workspace,
// prefixed with apis.kcp.io:binding:.
func ClaimUserSubject(user string) rbacv1.Subject {
	return rbacv1.Subject{
		APIGroup: rbacv1.GroupName,
		Kind:     rbacv1.UserKind,
		Name:     apisv1alpha1.MaximalPermissionPolicyRBACUserGroupPrefix + user,
	}
}

// ClaimGroupSubject returns the RBAC subject for group as seen by the claim
// check, prefixed with apis.kcp.io:binding:.
func ClaimGroupSubject(group string) rbacv1.Subject {
	return rbacv1.Subject{
		APIGroup: rbacv1.GroupName,
		Kind:     rbacv1.GroupKind,
		Name:     apisv1alpha1.MaximalPermissionPolicyRBACUserGroupPrefix + group,
	}
}

// ClaimServiceAccountSubject returns the RBAC subject for a ServiceAccount of
// cluster as seen by the claim check. ServiceAccounts are rewritten to their
// global form system:kcp:serviceaccount:<cluster>:<namespace>:<name> before
// being prefixed.
func ClaimServiceAccountSubject(cluster logicalcluster.Name, namespace, name string) rbacv1.Subject {
	return ClaimUserSubject(fmt.Sprintf("system:kcp:serviceaccount:%s:%s:%s", cluster, namespace, name))
}

// ClaimKcpAdminSubject is the claim subject of the kcp-admin user that the
// base/admin kubeconfigs of the test servers use (member of system:kcp:admin).
func ClaimKcpAdminSubject() rbacv1.Subject {
	return ClaimGroupSubject(bootstrap.SystemKcpAdminGroup)
}

// GrantClaim creates, in the producer workspace producerPath, a ClusterRole
// granting the claim verb on the given resources of group (and all their
// subresources) and a ClusterRoleBinding of it to subjects. This is what a
// producer does to let other APIExports' permission claims on its resources
// be served. Both objects are deleted on test cleanup.
func GrantClaim(ctx context.Context, t *testing.T, kubeClusterClient kcpkubernetesclientset.ClusterInterface, producerPath logicalcluster.Path, group string, resources []string, subjects ...rbacv1.Subject) {
	t.Helper()

	require.NotEmpty(t, resources, "GrantClaim needs at least one resource")
	require.NotEmpty(t, subjects, "GrantClaim needs at least one subject")

	// RBAC has no "<resource>/*" form (only "*/<subresource>" is a wildcard),
	// so subresources must be listed explicitly, e.g. "cowboys/status".
	rbacResources := append([]string{}, resources...)

	t.Logf("Granting %q on %v.%s in producer workspace %q to %v", ClaimVerb, resources, group, producerPath, subjects)

	role, err := kubeClusterClient.Cluster(producerPath).RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "claim-",
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{group},
				Resources: rbacResources,
				Verbs:     []string{ClaimVerb},
			},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err, "failed to create claim ClusterRole in %q", producerPath)

	binding, err := kubeClusterClient.Cluster(producerPath).RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: role.Name,
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "ClusterRole",
			Name:     role.Name,
		},
		Subjects: subjects,
	}, metav1.CreateOptions{})
	require.NoError(t, err, "failed to create claim ClusterRoleBinding in %q", producerPath)

	t.Cleanup(func() {
		// t.Context() is already cancelled when cleanups run.
		ctx := context.Background()
		if err := kubeClusterClient.Cluster(producerPath).RbacV1().ClusterRoleBindings().Delete(ctx, binding.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Logf("failed to delete claim ClusterRoleBinding %s|%s: %v", producerPath, binding.Name, err)
		}
		if err := kubeClusterClient.Cluster(producerPath).RbacV1().ClusterRoles().Delete(ctx, role.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Logf("failed to delete claim ClusterRole %s|%s: %v", producerPath, role.Name, err)
		}
	})
}
