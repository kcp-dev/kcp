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

package workspace

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kcp-dev/logicalcluster/v3"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	conditionsv1alpha1 "github.com/kcp-dev/sdk/apis/third_party/conditions/apis/conditions/v1alpha1"
)

func TestReconcilePhase(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name              string
		input             *tenancyv1alpha1.Workspace
		getLogicalCluster func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error)
		getShard          func(name string) (*corev1alpha1.Shard, error)

		wantPhase     corev1alpha1.LogicalClusterPhaseType
		wantStatus    reconcileStatus
		wantCondition conditionsv1alpha1.Condition
		wantRequeue   bool
	}{
		{
			name: "workspace is scheduling but not yet initialized",
			input: &tenancyv1alpha1.Workspace{
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseScheduling,
				},
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseScheduling,
			wantStatus: reconcileStatusContinue,
			wantCondition: conditionsv1alpha1.Condition{
				Type:   tenancyv1alpha1.WorkspaceInitialized,
				Status: corev1.ConditionFalse,
			},
		},
		{
			name: "workspace is scheduled and moved to initializing",
			input: &tenancyv1alpha1.Workspace{
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseScheduling,
				},
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseInitializing,
			wantStatus: reconcileStatusContinue,
		},
		{
			name: "workspace is initializing and logical cluster is not found but shard is alive",
			input: &tenancyv1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						corev1alpha1.LogicalClusterShardAnnotationKey: "shard-1",
					},
				},
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseInitializing,
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return nil, apierrors.NewNotFound(corev1alpha1.Resource("logicalcluster"), "cluster-1")
			},
			getShard: func(name string) (*corev1alpha1.Shard, error) {
				return &corev1alpha1.Shard{ObjectMeta: metav1.ObjectMeta{Name: "shard-1"}}, nil
			},
			wantPhase:   corev1alpha1.LogicalClusterPhaseInitializing,
			wantStatus:  reconcileStatusContinue,
			wantRequeue: true,
		},
		{
			name: "workspace is initializing and logical cluster is not found and shard is gone",
			input: &tenancyv1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						corev1alpha1.LogicalClusterShardAnnotationKey: "shard-1",
					},
				},
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseInitializing,
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return nil, apierrors.NewNotFound(corev1alpha1.Resource("logicalcluster"), "cluster-1")
			},
			getShard: func(name string) (*corev1alpha1.Shard, error) {
				return nil, apierrors.NewNotFound(corev1alpha1.Resource("shard"), "shard-1")
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseInitializing,
			wantStatus: reconcileStatusContinue,
			wantCondition: conditionsv1alpha1.Condition{
				Type:     tenancyv1alpha1.WorkspaceInitialized,
				Status:   corev1.ConditionFalse,
				Severity: conditionsv1alpha1.ConditionSeverityError,
				Reason:   tenancyv1alpha1.WorkspaceInitializedWorkspaceDisappeared,
				Message:  "LogicalCluster cluster-1 not found",
			},
		},
		{
			name: "workspace is initializing and logical cluster is not found and no shard annotation",
			input: &tenancyv1alpha1.Workspace{
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseInitializing,
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return nil, apierrors.NewNotFound(corev1alpha1.Resource("logicalcluster"), "cluster-1")
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseInitializing,
			wantStatus: reconcileStatusContinue,
			wantCondition: conditionsv1alpha1.Condition{
				Type:     tenancyv1alpha1.WorkspaceInitialized,
				Status:   corev1.ConditionFalse,
				Severity: conditionsv1alpha1.ConditionSeverityError,
				Reason:   tenancyv1alpha1.WorkspaceInitializedWorkspaceDisappeared,
				Message:  "LogicalCluster cluster-1 not found",
			},
		},
		{
			name: "workspace is initializing and logicalCluster not yet initialized",
			input: &tenancyv1alpha1.Workspace{
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseInitializing,
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return &corev1alpha1.LogicalCluster{
					Status: corev1alpha1.LogicalClusterStatus{
						Phase: corev1alpha1.LogicalClusterPhaseInitializing,
						Initializers: []corev1alpha1.LogicalClusterInitializer{
							"initializer-1",
						},
					},
				}, nil
			},
			wantPhase:   corev1alpha1.LogicalClusterPhaseInitializing,
			wantStatus:  reconcileStatusContinue,
			wantRequeue: true,
		},
		{
			// An empty status.initializers only means "none to wait for" once the
			// LogicalCluster is past Scheduling: admission copies spec.initializers
			// into status on that transition, so reading it earlier would make the
			// workspace ready before its default APIBindings exist.
			name: "workspace is initializing and logicalCluster has not left Scheduling",
			input: &tenancyv1alpha1.Workspace{
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseInitializing,
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return &corev1alpha1.LogicalCluster{
					Status: corev1alpha1.LogicalClusterStatus{
						Phase: corev1alpha1.LogicalClusterPhaseScheduling,
					},
				}, nil
			},
			wantPhase:   corev1alpha1.LogicalClusterPhaseInitializing,
			wantStatus:  reconcileStatusContinue,
			wantRequeue: true,
			wantCondition: conditionsv1alpha1.Condition{
				Type:     tenancyv1alpha1.WorkspaceInitialized,
				Status:   corev1.ConditionFalse,
				Severity: conditionsv1alpha1.ConditionSeverityInfo,
				Reason:   tenancyv1alpha1.WorkspaceInitializedInitializerExists,
				Message:  "LogicalCluster is not initializing yet",
			},
		},
		{
			// The same window, seen a moment earlier: the LogicalCluster exists but
			// its own phase reconciler has not given it one yet.
			name: "workspace is initializing and logicalCluster has no phase yet",
			input: &tenancyv1alpha1.Workspace{
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseInitializing,
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return &corev1alpha1.LogicalCluster{}, nil
			},
			wantPhase:   corev1alpha1.LogicalClusterPhaseInitializing,
			wantStatus:  reconcileStatusContinue,
			wantRequeue: true,
		},
		{
			name: "workspace is initializing and logicalCluster initialized",
			input: &tenancyv1alpha1.Workspace{
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseInitializing,
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return &corev1alpha1.LogicalCluster{
					Status: corev1alpha1.LogicalClusterStatus{
						Phase:        corev1alpha1.LogicalClusterPhaseInitializing,
						Initializers: []corev1alpha1.LogicalClusterInitializer{},
					},
				}, nil
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseReady,
			wantStatus: reconcileStatusContinue,
		},
		{
			name: "workspace is ready - no-op",
			input: &tenancyv1alpha1.Workspace{
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseReady,
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return &corev1alpha1.LogicalCluster{
					Status: corev1alpha1.LogicalClusterStatus{
						Initializers: []corev1alpha1.LogicalClusterInitializer{},
					},
				}, nil
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseReady,
			wantStatus: reconcileStatusContinue,
		},
		{
			name: "workspace is ready - but condition is not ready",
			input: &tenancyv1alpha1.Workspace{
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseReady,
					Conditions: []conditionsv1alpha1.Condition{
						{
							Type:   tenancyv1alpha1.MountConditionReady,
							Status: corev1.ConditionFalse,
						},
					},
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return &corev1alpha1.LogicalCluster{
					Status: corev1alpha1.LogicalClusterStatus{
						Initializers: []corev1alpha1.LogicalClusterInitializer{},
					},
				}, nil
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseUnavailable,
			wantStatus: reconcileStatusStopAndRequeue,
		},
		{
			name: "workspace is no ready - but condition is ready",
			input: &tenancyv1alpha1.Workspace{
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseUnavailable,
					Conditions: []conditionsv1alpha1.Condition{
						{
							Type:   tenancyv1alpha1.WorkspaceInitialized,
							Status: corev1.ConditionTrue,
						},
						{
							Type:   tenancyv1alpha1.MountConditionReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return &corev1alpha1.LogicalCluster{
					Status: corev1alpha1.LogicalClusterStatus{
						Initializers: []corev1alpha1.LogicalClusterInitializer{},
					},
				}, nil
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseReady,
			wantStatus: reconcileStatusStopAndRequeue,
		},
		{
			name: "non blocking condition is not ready",
			input: &tenancyv1alpha1.Workspace{
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseUnavailable,
					Conditions: []conditionsv1alpha1.Condition{
						{
							Type:   tenancyv1alpha1.WorkspaceInitialized,
							Status: corev1.ConditionTrue,
						},
						{
							Type:   conditionsv1alpha1.ConditionType("UpdateIsNeeded"),
							Status: corev1.ConditionFalse,
						},
					},
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return &corev1alpha1.LogicalCluster{
					Status: corev1alpha1.LogicalClusterStatus{
						Initializers: []corev1alpha1.LogicalClusterInitializer{},
					},
				}, nil
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseReady,
			wantStatus: reconcileStatusStopAndRequeue,
		},
		{
			name: "workspace was unavailable before it was initialized and is scheduled now - resumes Initializing instead of Ready",
			input: &tenancyv1alpha1.Workspace{
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseUnavailable,
					Conditions: []conditionsv1alpha1.Condition{
						{
							Type:   tenancyv1alpha1.WorkspaceScheduled,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseInitializing,
			wantStatus: reconcileStatusStopAndRequeue,
		},
		{
			name: "workspace was unavailable before it was scheduled and no condition blocks it anymore - resumes Scheduling instead of Ready",
			input: &tenancyv1alpha1.Workspace{
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseUnavailable,
				},
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseScheduling,
			wantStatus: reconcileStatusStopAndRequeue,
		},
		{
			name: "mounted workspace is unavailable and mount is ready again - Ready",
			input: &tenancyv1alpha1.Workspace{
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL: "http://example.com",
					Mount: &tenancyv1alpha1.Mount{
						Reference: tenancyv1alpha1.ObjectReference{
							APIVersion: "proxy.example.com/v1alpha1",
							Kind:       "KubeCluster",
							Name:       "cluster-1",
						},
					},
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseUnavailable,
					Conditions: []conditionsv1alpha1.Condition{
						{
							Type:   tenancyv1alpha1.MountConditionReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseReady,
			wantStatus: reconcileStatusStopAndRequeue,
		},
		{
			name: "workspace is unavailable due to disappeared logical cluster and shard is alive - recovers when LC reappears",
			input: &tenancyv1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						corev1alpha1.LogicalClusterShardAnnotationKey: "shard-1",
					},
				},
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseUnavailable,
					Conditions: []conditionsv1alpha1.Condition{
						{
							Type:     tenancyv1alpha1.WorkspaceInitialized,
							Status:   corev1.ConditionFalse,
							Severity: conditionsv1alpha1.ConditionSeverityError,
							Reason:   tenancyv1alpha1.WorkspaceInitializedWorkspaceDisappeared,
							Message:  "LogicalCluster cluster-1 not found",
						},
					},
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return &corev1alpha1.LogicalCluster{
					Status: corev1alpha1.LogicalClusterStatus{
						Initializers: []corev1alpha1.LogicalClusterInitializer{},
					},
				}, nil
			},
			getShard: func(name string) (*corev1alpha1.Shard, error) {
				return &corev1alpha1.Shard{ObjectMeta: metav1.ObjectMeta{Name: "shard-1"}}, nil
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseReady,
			wantStatus: reconcileStatusStopAndRequeue,
			wantCondition: conditionsv1alpha1.Condition{
				Type:   tenancyv1alpha1.WorkspaceInitialized,
				Status: corev1.ConditionTrue,
			},
			wantRequeue: true,
		},
		{
			name: "workspace is unavailable due to disappeared logical cluster and shard is alive - requeues when LC still not found",
			input: &tenancyv1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						corev1alpha1.LogicalClusterShardAnnotationKey: "shard-1",
					},
				},
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseUnavailable,
					Conditions: []conditionsv1alpha1.Condition{
						{
							Type:     tenancyv1alpha1.WorkspaceInitialized,
							Status:   corev1.ConditionFalse,
							Severity: conditionsv1alpha1.ConditionSeverityError,
							Reason:   tenancyv1alpha1.WorkspaceInitializedWorkspaceDisappeared,
							Message:  "LogicalCluster cluster-1 not found",
						},
					},
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return nil, apierrors.NewNotFound(corev1alpha1.Resource("logicalcluster"), "cluster-1")
			},
			getShard: func(name string) (*corev1alpha1.Shard, error) {
				return &corev1alpha1.Shard{ObjectMeta: metav1.ObjectMeta{Name: "shard-1"}}, nil
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseUnavailable,
			wantStatus: reconcileStatusStopAndRequeue,
		},
		{
			name: "workspace is unavailable due to disappeared logical cluster and shard is gone - no recovery",
			input: &tenancyv1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						corev1alpha1.LogicalClusterShardAnnotationKey: "shard-1",
					},
				},
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseUnavailable,
					Conditions: []conditionsv1alpha1.Condition{
						{
							Type:     tenancyv1alpha1.WorkspaceInitialized,
							Status:   corev1.ConditionFalse,
							Severity: conditionsv1alpha1.ConditionSeverityError,
							Reason:   tenancyv1alpha1.WorkspaceInitializedWorkspaceDisappeared,
							Message:  "LogicalCluster cluster-1 not found",
						},
					},
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return nil, apierrors.NewNotFound(corev1alpha1.Resource("logicalcluster"), "cluster-1")
			},
			getShard: func(name string) (*corev1alpha1.Shard, error) {
				return nil, apierrors.NewNotFound(corev1alpha1.Resource("shard"), "shard-1")
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseUnavailable,
			wantStatus: reconcileStatusContinue,
		},
		{
			name: "workspace ready and being deleted, LogicalCluster has terminators - phase becomes Terminating",
			input: &tenancyv1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
				},
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseReady,
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return &corev1alpha1.LogicalCluster{
					Status: corev1alpha1.LogicalClusterStatus{
						Terminators: []corev1alpha1.LogicalClusterTerminator{"terminator-1"},
					},
				}, nil
			},
			wantPhase:   corev1alpha1.LogicalClusterPhaseTerminating,
			wantStatus:  reconcileStatusContinue,
			wantRequeue: true,
		},
		{
			name: "workspace ready and being deleted, LogicalCluster has no terminators - phase becomes Deleting",
			input: &tenancyv1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
				},
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseReady,
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return &corev1alpha1.LogicalCluster{
					Status: corev1alpha1.LogicalClusterStatus{
						Terminators: []corev1alpha1.LogicalClusterTerminator{},
					},
				}, nil
			},
			wantPhase:   corev1alpha1.LogicalClusterPhaseDeleting,
			wantStatus:  reconcileStatusContinue,
			wantRequeue: true,
		},
		{
			name: "workspace terminating, LogicalCluster terminators cleared - transitions to Deleting",
			input: &tenancyv1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
				},
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase:       corev1alpha1.LogicalClusterPhaseTerminating,
					Terminators: []corev1alpha1.LogicalClusterTerminator{"terminator-1"},
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return &corev1alpha1.LogicalCluster{
					Status: corev1alpha1.LogicalClusterStatus{
						Terminators: []corev1alpha1.LogicalClusterTerminator{},
					},
				}, nil
			},
			wantPhase:   corev1alpha1.LogicalClusterPhaseDeleting,
			wantStatus:  reconcileStatusContinue,
			wantRequeue: true,
		},
		{
			name: "workspace being deleted, LogicalCluster is gone - WorkspaceContentDeleted set",
			input: &tenancyv1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
				},
				Spec: tenancyv1alpha1.WorkspaceSpec{
					URL:     "http://example.com",
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseDeleting,
				},
			},
			getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
				return nil, apierrors.NewNotFound(corev1alpha1.Resource("logicalcluster"), "cluster-1")
			},
			wantPhase:  corev1alpha1.LogicalClusterPhaseDeleting,
			wantStatus: reconcileStatusContinue,
			wantCondition: conditionsv1alpha1.Condition{
				Type:   tenancyv1alpha1.WorkspaceContentDeleted,
				Status: corev1.ConditionTrue,
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			requeued := false
			reconciler := phaseReconciler{
				getLogicalCluster: testCase.getLogicalCluster,
				getShard:          testCase.getShard,
				requeueAfter: func(workspace *tenancyv1alpha1.Workspace, after time.Duration) {
					requeued = true
				},
			}
			status, err := reconciler.reconcile(context.Background(), testCase.input)

			require.NoError(t, err)
			require.Equal(t, testCase.wantStatus, status)
			require.Equal(t, testCase.wantPhase, testCase.input.Status.Phase)
			require.Equal(t, testCase.wantRequeue, requeued, "unexpected requeue state")

			for _, condition := range testCase.input.Status.Conditions {
				if condition.Type == testCase.wantCondition.Type {
					require.Equal(t, testCase.wantCondition.Status, condition.Status)
					require.Equal(t, testCase.wantCondition.Severity, condition.Severity)
					require.Equal(t, testCase.wantCondition.Reason, condition.Reason)
					require.Equal(t, testCase.wantCondition.Message, condition.Message)
				}
			}
		})
	}
}

func TestReconcilePhaseDeletionRequeueBackoff(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		wsDeletionAge time.Duration
		lcDeletionAge *time.Duration
		wantMin       time.Duration
		wantMax       time.Duration
	}{
		{
			name:          "old logical cluster just deleted clamps to 1s floor",
			wsDeletionAge: 0,
			wantMin:       time.Second,
			wantMax:       time.Second,
		},
		{
			name:          "future deletion timestamp clamps to 1s floor",
			wsDeletionAge: -30 * time.Second,
			wantMin:       time.Second,
			wantMax:       time.Second,
		},
		{
			name:          "deleting for 30s backs off to ~6s",
			wsDeletionAge: 30 * time.Second,
			wantMin:       5 * time.Second,
			wantMax:       7 * time.Second,
		},
		{
			name:          "stuck deletion caps at 5m",
			wsDeletionAge: time.Hour,
			wantMin:       5 * time.Minute,
			wantMax:       5 * time.Minute,
		},
		{
			name:          "prefers logicalCluster DeletionTimestamp when workspace waited on other finalizers",
			wsDeletionAge: time.Hour,
			lcDeletionAge: new(time.Duration(0)),
			wantMin:       time.Second,
			wantMax:       time.Second,
		},
		{
			name:          "uses logicalCluster DeletionTimestamp for backoff when set",
			wsDeletionAge: time.Hour,
			lcDeletionAge: new(30 * time.Second),
			wantMin:       5 * time.Second,
			wantMax:       7 * time.Second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			now := time.Now()
			ws := &tenancyv1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: &metav1.Time{Time: now.Add(-tc.wsDeletionAge)},
				},
				Spec: tenancyv1alpha1.WorkspaceSpec{
					Cluster: "cluster-1",
				},
				Status: tenancyv1alpha1.WorkspaceStatus{
					Phase: corev1alpha1.LogicalClusterPhaseDeleting,
				},
			}

			lc := &corev1alpha1.LogicalCluster{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Hour)),
				},
			}
			if tc.lcDeletionAge != nil {
				lc.DeletionTimestamp = &metav1.Time{Time: now.Add(-*tc.lcDeletionAge)}
			}

			var gotAfter time.Duration
			reconciler := phaseReconciler{
				getLogicalCluster: func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error) {
					return lc, nil
				},
				requeueAfter: func(_ *tenancyv1alpha1.Workspace, after time.Duration) {
					gotAfter = after
				},
			}

			status, err := reconciler.reconcile(context.Background(), ws)
			require.NoError(t, err)
			require.Equal(t, reconcileStatusContinue, status)
			require.GreaterOrEqual(t, gotAfter, tc.wantMin)
			require.LessOrEqual(t, gotAfter, tc.wantMax)
		})
	}
}
