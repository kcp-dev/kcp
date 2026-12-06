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
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
)

func TestLifecycleGroupsAuthorizer(t *testing.T) {
	t.Parallel()

	const (
		initializer       corev1alpha1.LogicalClusterInitializer = "root:org:scoped"
		systemInitializer corev1alpha1.LogicalClusterInitializer = "system:apibindings"
		unknown           corev1alpha1.LogicalClusterInitializer = "root:org:unknown"
		terminator        corev1alpha1.LogicalClusterTerminator  = "root:org:scoped"
	)

	// initializers may read configmaps, terminators may delete them
	workspaceType := &tenancyv1alpha1.WorkspaceType{
		Spec: tenancyv1alpha1.WorkspaceTypeSpec{
			InitializerPermissions: []rbacv1.PolicyRule{{
				APIGroups: []string{""},
				Resources: []string{"configmaps"},
				Verbs:     []string{"get"},
			}},
			TerminatorPermissions: []rbacv1.PolicyRule{{
				APIGroups: []string{""},
				Resources: []string{"configmaps"},
				Verbs:     []string{"delete"},
			}},
		},
	}
	errLookup := errors.New("lookup failed")

	cases := map[string]struct {
		requested    logicalcluster.Name
		phase        corev1alpha1.LogicalClusterPhaseType
		initializers []corev1alpha1.LogicalClusterInitializer
		terminators  []corev1alpha1.LogicalClusterTerminator
		groups       []string
		verb         string
		resource     string
		deepSAR      bool
		lookupErr    error
		wantDecision authorizer.Decision
		wantReason   string
		wantErr      error
	}{
		"registered initializer is allowed what its WorkspaceType permits": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseInitializing,
			initializers: []corev1alpha1.LogicalClusterInitializer{initializer},
			groups:       []string{InitializerGroup(initializer)},
			verb:         "get",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionAllow,
			wantReason:   `lifecycle permissions in phase "Initializing"`,
		},
		"registered initializer is not allowed another verb": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseInitializing,
			initializers: []corev1alpha1.LogicalClusterInitializer{initializer},
			groups:       []string{InitializerGroup(initializer)},
			verb:         "delete",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   `not covered by lifecycle permissions in phase "Initializing"`,
		},
		"registered initializer is not allowed another resource": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseInitializing,
			initializers: []corev1alpha1.LogicalClusterInitializer{initializer},
			groups:       []string{InitializerGroup(initializer)},
			verb:         "get",
			resource:     "secrets",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   `not covered by lifecycle permissions in phase "Initializing"`,
		},
		"registered terminator in terminating phase is allowed what its WorkspaceType permits": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseTerminating,
			terminators:  []corev1alpha1.LogicalClusterTerminator{terminator},
			groups:       []string{TerminatorGroup(terminator)},
			verb:         "delete",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionAllow,
			wantReason:   `lifecycle permissions in phase "Terminating"`,
		},
		"unregistered terminator in terminating phase is not allowed": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseTerminating,
			terminators:  []corev1alpha1.LogicalClusterTerminator{terminator},
			groups:       []string{TerminatorGroup("probe")},
			verb:         "delete",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   `not covered by lifecycle permissions in phase "Terminating"`,
		},
		"registered terminator in deleting phase is not allowed": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseDeleting,
			terminators:  []corev1alpha1.LogicalClusterTerminator{terminator},
			groups:       []string{TerminatorGroup(terminator)},
			verb:         "delete",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   `not covered by lifecycle permissions in phase "Deleting"`,
		},
		"terminator is not granted the initializer permissions": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseTerminating,
			terminators:  []corev1alpha1.LogicalClusterTerminator{terminator},
			groups:       []string{TerminatorGroup(terminator)},
			verb:         "get",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   `not covered by lifecycle permissions in phase "Terminating"`,
		},
		"terminator in deleting phase with no terminators is not allowed": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseDeleting,
			groups:       []string{TerminatorGroup(terminator)},
			verb:         "delete",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   `not covered by lifecycle permissions in phase "Deleting"`,
		},
		"registered initializer in ready phase is not allowed": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseReady,
			initializers: []corev1alpha1.LogicalClusterInitializer{initializer},
			groups:       []string{InitializerGroup(initializer)},
			verb:         "get",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   `not covered by lifecycle permissions in phase "Ready"`,
		},
		"initializer group in terminating phase is not allowed": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseTerminating,
			initializers: []corev1alpha1.LogicalClusterInitializer{initializer},
			terminators:  []corev1alpha1.LogicalClusterTerminator{terminator},
			groups:       []string{InitializerGroup(initializer)},
			verb:         "get",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   `not covered by lifecycle permissions in phase "Terminating"`,
		},
		"name registered as terminator is not accepted as initializer group": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseInitializing,
			terminators:  []corev1alpha1.LogicalClusterTerminator{terminator},
			groups:       []string{InitializerGroup(corev1alpha1.LogicalClusterInitializer(terminator))},
			verb:         "get",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   `not covered by lifecycle permissions in phase "Initializing"`,
		},
		"system initializer grants nothing": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseInitializing,
			initializers: []corev1alpha1.LogicalClusterInitializer{systemInitializer},
			groups:       []string{InitializerGroup(systemInitializer)},
			verb:         "get",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   `not covered by lifecycle permissions in phase "Initializing"`,
		},
		"initializer of an unknown WorkspaceType grants nothing": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseInitializing,
			initializers: []corev1alpha1.LogicalClusterInitializer{unknown},
			groups:       []string{InitializerGroup(unknown)},
			verb:         "get",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   `not covered by lifecycle permissions in phase "Initializing"`,
		},
		"WorkspaceType lookup error is returned": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseInitializing,
			initializers: []corev1alpha1.LogicalClusterInitializer{initializer},
			groups:       []string{InitializerGroup(initializer)},
			verb:         "get",
			resource:     "configmaps",
			lookupErr:    errLookup,
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   "error getting WorkspaceType",
			wantErr:      errLookup,
		},
		"no lifecycle group": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseInitializing,
			initializers: []corev1alpha1.LogicalClusterInitializer{initializer},
			groups:       []string{"system:authenticated"},
			verb:         "get",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   "no lifecycle group",
		},
		"deep SAR is skipped": {
			requested:    logicalcluster.Name("root:ws"),
			phase:        corev1alpha1.LogicalClusterPhaseTerminating,
			terminators:  []corev1alpha1.LogicalClusterTerminator{terminator},
			groups:       []string{TerminatorGroup(terminator)},
			verb:         "delete",
			resource:     "configmaps",
			deepSAR:      true,
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   "deep SAR request",
		},
		"lifecycle group without logical cluster": {
			requested:    logicalcluster.Name("root:gone"),
			phase:        corev1alpha1.LogicalClusterPhaseInitializing,
			initializers: []corev1alpha1.LogicalClusterInitializer{initializer},
			groups:       []string{InitializerGroup(initializer)},
			verb:         "get",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   "LogicalCluster not found",
		},
		"empty cluster is skipped": {
			requested:    logicalcluster.Name(""),
			phase:        corev1alpha1.LogicalClusterPhaseInitializing,
			initializers: []corev1alpha1.LogicalClusterInitializer{initializer},
			groups:       []string{InitializerGroup(initializer)},
			verb:         "get",
			resource:     "configmaps",
			wantDecision: authorizer.DecisionNoOpinion,
			wantReason:   "empty cluster name",
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			ctx = genericapirequest.WithCluster(ctx, genericapirequest.Cluster{Name: cas.requested})
			if cas.deepSAR {
				ctx = context.WithValue(ctx, deepSARKey, true)
			}

			logicalCluster := newLogicalCluster(logicalcluster.Name("root:ws"), cas.phase)
			logicalCluster.Status.Initializers = cas.initializers
			logicalCluster.Status.Terminators = cas.terminators

			getWorkspaceType := func(path logicalcluster.Path, name string) (*tenancyv1alpha1.WorkspaceType, error) {
				if cas.lookupErr != nil {
					return nil, cas.lookupErr
				}
				if path.String() == "root:org" && name == "scoped" {
					return workspaceType, nil
				}
				return nil, apierrors.NewNotFound(tenancyv1alpha1.Resource("workspacetypes"), name)
			}

			a := NewLifecycleGroupsAuthorizer(stubLogicalClusterGetter(logicalCluster), getWorkspaceType)

			attr := authorizer.AttributesRecord{
				User: &user.DefaultInfo{
					Name:   "lifecycle-caller",
					Groups: cas.groups,
				},
				Verb:            cas.verb,
				Resource:        cas.resource,
				Namespace:       "default",
				ResourceRequest: true,
			}

			decision, reason, err := a.Authorize(ctx, attr)
			require.ErrorIs(t, err, cas.wantErr)
			require.Equal(t, cas.wantDecision, decision)
			require.Equal(t, cas.wantReason, reason)
		})
	}
}
