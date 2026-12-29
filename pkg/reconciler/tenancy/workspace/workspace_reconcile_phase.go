/*
Copyright 2021 The kcp Authors.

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
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/logicalcluster/v3"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	conditionsv1alpha1 "github.com/kcp-dev/sdk/apis/third_party/conditions/apis/conditions/v1alpha1"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
)

type phaseReconciler struct {
	getLogicalCluster func(ctx context.Context, cluster logicalcluster.Path) (*corev1alpha1.LogicalCluster, error)
	getShard          func(name string) (*corev1alpha1.Shard, error)

	requeueAfter func(workspace *tenancyv1alpha1.Workspace, after time.Duration)
}

// logicalClusterTimeout is the time limit for a logical cluster to
// appear for the shard before marking its corresponding Workspace as
// Unavailable.
const logicalClusterTimeout = time.Minute

func (r *phaseReconciler) reconcile(ctx context.Context, workspace *tenancyv1alpha1.Workspace) (reconcileStatus, error) {
	logger := klog.FromContext(ctx).WithValues("reconciler", "phase")

	if workspace.Spec.Mount == nil {
		switch workspace.Status.Phase {
		case corev1alpha1.LogicalClusterPhaseScheduling:
			if workspace.Spec.URL != "" && workspace.Spec.Cluster != "" {
				workspace.Status.Phase = corev1alpha1.LogicalClusterPhaseInitializing
			}
		case corev1alpha1.LogicalClusterPhaseInitializing:
			logger = logger.WithValues("cluster", workspace.Spec.Cluster)

			logicalCluster, err := r.getLogicalCluster(ctx, logicalcluster.NewPath(workspace.Spec.Cluster))
			if err != nil && !apierrors.IsNotFound(err) {
				return reconcileStatusStopAndRequeue, err
			} else if apierrors.IsNotFound(err) {
				// The LogicalCluster may not be visible through the front-proxy yet
				// because the shard index hasn't caught up.
				shardName, hasShard := workspace.Annotations[corev1alpha1.LogicalClusterShardAnnotationKey]
				if hasShard {
					shard, shardErr := r.getShard(shardName)
					if shardErr == nil && shard.DeletionTimestamp.IsZero() {
						if workspace.CreationTimestamp.IsZero() || time.Since(workspace.CreationTimestamp.Time) < logicalClusterTimeout {
							logger.V(3).Info("LogicalCluster not found but shard is alive, requeueing", "shard", shard.Name)
							r.requeueAfter(workspace, 1*time.Second)
							return reconcileStatusContinue, nil
						}
					}
				}
				conditions.MarkFalse(workspace, tenancyv1alpha1.WorkspaceInitialized,
					tenancyv1alpha1.WorkspaceInitializedWorkspaceDisappeared,
					conditionsv1alpha1.ConditionSeverityError,
					"LogicalCluster %s not found", workspace.Spec.Cluster,
				)
				return reconcileStatusContinue, nil
			}

			// set terminators during initializiation, as we want to show them to the user already
			workspace.Status.Terminators = logicalCluster.Status.Terminators

			// A LogicalCluster gets its initializers copied from spec to status by
			// admission, and only on the transition of its own phase to Initializing.
			// Before that transition lands, an empty status.initializers means "not
			// assigned yet", not "none to wait for", and reading it as readiness
			// declares the workspace ready while its default APIBindings are still
			// being created -- so callers see the workspace ready and the APIs it
			// promises missing.
			switch logicalCluster.Status.Phase {
			case "", corev1alpha1.LogicalClusterPhaseScheduling:
				// This window is milliseconds wide in the normal case, so poll fast at
				// first, but back off for a LogicalCluster that is genuinely stuck
				// rather than spinning on it.
				after := time.Since(logicalCluster.CreationTimestamp.Time) / 5
				if minDuration := 100 * time.Millisecond; after < minDuration {
					after = minDuration
				}
				if maxDuration := 10 * time.Second; after > maxDuration {
					after = maxDuration
				}
				logger.V(3).Info("LogicalCluster has not reached Initializing yet, requeuing", "phase", logicalCluster.Status.Phase, "after", after)
				conditions.MarkFalse(workspace, tenancyv1alpha1.WorkspaceInitialized, tenancyv1alpha1.WorkspaceInitializedInitializerExists, conditionsv1alpha1.ConditionSeverityInfo, "LogicalCluster is not initializing yet")
				r.requeueAfter(workspace, after)
				return reconcileStatusContinue, nil
			}

			workspace.Status.Initializers = logicalCluster.Status.Initializers

			if initializers := workspace.Status.Initializers; len(initializers) > 0 {
				after := time.Since(logicalCluster.CreationTimestamp.Time) / 5
				if maxDuration := time.Minute * 10; after > maxDuration {
					after = maxDuration
				}
				logger.V(3).Info("LogicalCluster still has initializers, requeuing", "initializers", initializers, "after", after)
				conditions.MarkFalse(workspace, tenancyv1alpha1.WorkspaceInitialized, tenancyv1alpha1.WorkspaceInitializedInitializerExists, conditionsv1alpha1.ConditionSeverityInfo, "Initializers still exist: %v", workspace.Status.Initializers)
				r.requeueAfter(workspace, after)
				return reconcileStatusContinue, nil
			}

			logger.V(3).Info("LogicalCluster is ready")
			workspace.Status.Phase = corev1alpha1.LogicalClusterPhaseReady
			conditions.MarkTrue(workspace, tenancyv1alpha1.WorkspaceInitialized)

		case corev1alpha1.LogicalClusterPhaseUnavailable:
			if conditions.IsFalse(workspace, tenancyv1alpha1.WorkspaceInitialized) && conditions.GetReason(workspace, tenancyv1alpha1.WorkspaceInitialized) == tenancyv1alpha1.WorkspaceInitializedWorkspaceDisappeared {
				shardName, hasShard := workspace.Annotations[corev1alpha1.LogicalClusterShardAnnotationKey]
				if hasShard {
					shard, shardErr := r.getShard(shardName)
					if shardErr == nil && shard.DeletionTimestamp.IsZero() {
						_, err := r.getLogicalCluster(ctx, logicalcluster.NewPath(workspace.Spec.Cluster))
						if apierrors.IsNotFound(err) {
							return reconcileStatusStopAndRequeue, nil
						}
						if err != nil {
							return reconcileStatusStopAndRequeue, err
						}
						// Only resetting the condition. Terminal condition phase will update the phase and the
						// next reconcile will continue where the workspace left off.
						logger.V(3).Info("LogicalCluster reappeared, recovering workspace", "cluster", workspace.Spec.Cluster)
						conditions.MarkTrue(workspace, tenancyv1alpha1.WorkspaceInitialized)
						// Immediately request requeueing to recover the workspace faster.
						r.requeueAfter(workspace, time.Second)
					}
				}
			}
			if updateTerminalConditionPhase(workspace) {
				return reconcileStatusStopAndRequeue, nil
			}
			return reconcileStatusContinue, nil

		case corev1alpha1.LogicalClusterPhaseReady,
			corev1alpha1.LogicalClusterPhaseTerminating,
			corev1alpha1.LogicalClusterPhaseDeleting:
			// On delete we need to wait for the logical cluster to be deleted
			// before we can mark the workspace as deleted.
			if !workspace.DeletionTimestamp.IsZero() {
				logger = logger.WithValues("cluster", workspace.Spec.Cluster)

				logicalCluster, err := r.getLogicalCluster(ctx, logicalcluster.NewPath(workspace.Spec.Cluster))
				if err != nil && !apierrors.IsNotFound(err) {
					return reconcileStatusStopAndRequeue, err
				} else if apierrors.IsNotFound(err) {
					logger.Info("LogicalCluster disappeared")
					conditions.MarkTrue(workspace, tenancyv1alpha1.WorkspaceContentDeleted)
					return reconcileStatusContinue, nil
				}

				// Mirror terminators from the LogicalCluster, then derive the phase the
				// same way the LogicalCluster's phase reconciler does. Computing locally
				// (instead of mirroring logicalCluster.Status.Phase) avoids a window
				// where the WS phase stays Ready because the LC phase reconciler — a
				// separate controller — has not yet flipped LC.Status.Phase to
				// Terminating/Deleting. Without this, users see Phase=Ready on a
				// workspace that has DeletionTimestamp set.
				workspace.Status.Terminators = logicalCluster.Status.Terminators
				if len(workspace.Status.Terminators) > 0 {
					workspace.Status.Phase = corev1alpha1.LogicalClusterPhaseTerminating
				} else {
					workspace.Status.Phase = corev1alpha1.LogicalClusterPhaseDeleting
				}

				if !conditions.IsTrue(workspace, tenancyv1alpha1.WorkspaceContentDeleted) {
					// Adaptive requeue: poll at 1/5 of the time since deletion started,
					// clamped to [1s, 5m]. Prefer logicalCluster.DeletionTimestamp once set
					// so a workspace delayed by other finalizers still polls fast when
					// LogicalCluster deletion begins, and fall back to
					// workspace.DeletionTimestamp before that.
					// If the LogicalCluster never finishes deleting, the workspace stays in this
					// branch indefinitely, requeuing every 5 minutes. There is no timeout or
					// force-delete path here: exit only happens when getLogicalCluster returns
					// NotFound, or something else sets WorkspaceContentDeleted=True. The mirrored
					// condition reason/message below is the only signal of why it's stuck.
					deletionStart := workspace.DeletionTimestamp.Time
					if !logicalCluster.DeletionTimestamp.IsZero() {
						deletionStart = logicalCluster.DeletionTimestamp.Time
					}
					after := time.Since(deletionStart) / 5
					if minDuration := 1 * time.Second; after < minDuration {
						after = minDuration
					}
					if maxDuration := 5 * time.Minute; after > maxDuration {
						after = maxDuration
					}
					cond := conditions.Get(logicalCluster, tenancyv1alpha1.WorkspaceContentDeleted)
					if cond != nil {
						conditions.Set(workspace, cond)
						logger.V(3).Info("LogicalCluster is still deleting, requeuing", "reason", cond.Reason, "message", cond.Message, "after", after)
					} else {
						logger.V(3).Info("LogicalCluster is still deleting, requeuing", "after", after)
					}
					r.requeueAfter(workspace, after)
					return reconcileStatusContinue, nil
				}

				logger.Info("workspace content is deleted")
				return reconcileStatusContinue, nil
			}
		}
	}

	// if workspace is ready, we check if it suppose to be ready by checking conditions.
	if updateTerminalConditionPhase(workspace) {
		logger.Info("workspace phase changed", "status", workspace.Status)
		return reconcileStatusStopAndRequeue, nil
	}

	return reconcileStatusContinue, nil
}

// updateTerminalConditionPhase checks if the workspace is ready by checking conditions and sets the phase accordingly.
// It returns true if the phase was changed, false otherwise.
func updateTerminalConditionPhase(workspace *tenancyv1alpha1.Workspace) bool {
	// terminating/deleting workspaces are not subject to Unavailable/Ready transitions;
	// failing conditions (e.g. WorkspaceContentDeleted=False while waiting on
	// terminators) are expected during termination.
	if workspace.Status.Phase == corev1alpha1.LogicalClusterPhaseTerminating ||
		workspace.Status.Phase == corev1alpha1.LogicalClusterPhaseDeleting {
		return false
	}

	var notReady bool
	for _, c := range workspace.Status.Conditions {
		if c.Status == v1.ConditionFalse && strings.HasPrefix(string(c.Type), "Workspace") {
			notReady = true
			break
		}
	}

	if notReady && workspace.Status.Phase != corev1alpha1.LogicalClusterPhaseUnavailable {
		workspace.Status.Phase = corev1alpha1.LogicalClusterPhaseUnavailable
		return true
	}
	if !notReady && workspace.Status.Phase == corev1alpha1.LogicalClusterPhaseUnavailable {
		workspace.Status.Phase = recoveredPhase(workspace)
		return true
	}
	return false
}

// recoveredPhase returns the phase an Unavailable workspace goes back to once no
// condition holds it there anymore.
//
// The regular lifecycle of a (non-mounted) workspace is:
//
//	Scheduling ──(spec.URL+spec.Cluster set)──> Initializing ──(no initializers left)──> Ready
//
// Any phase can drop to Unavailable when a Workspace* condition turns False, and
// that can happen before the workspace was ever initialized, e.g. when no shard is
// schedulable yet right after startup:
//
//	Scheduling ──(WorkspaceScheduled=False)──> Unavailable ──(WorkspaceScheduled=True)──> ?
//
// Going straight to Ready there skips Initializing and reports the workspace ready
// while its LogicalCluster still has initializers, i.e. before its default
// APIBindings exist. So the workspace resumes the lifecycle where it left off, and
// only a workspace that already passed Initializing returns to Ready directly:
//
//	Unavailable ──(mounted, or WorkspaceInitialized=True)──> Ready
//	Unavailable ──(spec.URL or spec.Cluster empty)─────────> Scheduling
//	Unavailable ──(scheduled, not initialized yet)─────────> Initializing ──> Ready
func recoveredPhase(workspace *tenancyv1alpha1.Workspace) corev1alpha1.LogicalClusterPhaseType {
	// mounted workspaces have no LogicalCluster to initialize; their readiness is
	// driven by the mount.
	if workspace.Spec.Mount != nil || conditions.IsTrue(workspace, tenancyv1alpha1.WorkspaceInitialized) {
		return corev1alpha1.LogicalClusterPhaseReady
	}
	if workspace.Spec.URL == "" || workspace.Spec.Cluster == "" {
		return corev1alpha1.LogicalClusterPhaseScheduling
	}
	return corev1alpha1.LogicalClusterPhaseInitializing
}
