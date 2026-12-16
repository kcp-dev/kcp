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

// Package scheduling picks the shard a new LogicalCluster is placed on.
package scheduling

import (
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/labels"

	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/proxy/scheduling/algorithm"
)

// P2CCount picks the shard with Power of Two Choices, comparing shards by
// their number of LogicalClusters.
const P2CCount = "p2c-count"

// ShardLister lists the shards a LogicalCluster can be placed on.
type ShardLister interface {
	List(selector labels.Selector) ([]*corev1alpha1.Shard, error)
}

// LogicalClusterCounter reports how many LogicalClusters a shard hosts.
type LogicalClusterCounter interface {
	LogicalClusterCount(shardName string) (count int, complete bool)
}

// Scheduler picks a shard for a new LogicalCluster to be placed on.
//
// It first generates a list of candidates, based on the following criteria:
//   - Cordoned shards, shards at their hard workspace limit, or shards which have
//     not finished synching indexers are ignored during scheduling.
//   - Shards at their soft workspace limit are only used if there is no other available.
//
// Afterwards it submits the list of candidates to the passed in scheduling algorithm to
// make a scheduling decision.
type Scheduler struct {
	shardLister           ShardLister
	logicalClusterCounter LogicalClusterCounter
	algorithm             algorithm.Algorithm
}

// NewScheduler returns a Scheduler.
func NewScheduler(alg algorithm.Algorithm, shardLister ShardLister, logicalClusters LogicalClusterCounter) *Scheduler {
	return &Scheduler{
		shardLister:           shardLister,
		logicalClusterCounter: logicalClusters,
		algorithm:             alg,
	}
}

var ErrNoShardAvailable = errors.New("no shard available for scheduling")

// Schedule returns the shard a new LogicalCluster should be placed on.
// ErrNoShardsAvailable is returned if no shard can take a new LogicalCluster.
func (s *Scheduler) Schedule() (string, error) {
	shards, err := s.shardLister.List(labels.Everything())
	if err != nil {
		return "", fmt.Errorf("error listing shards for scheduling: %w", err)
	}

	candidates, err := s.findValidTargets(shards)
	if err != nil {
		return "", err
	}
	return s.algorithm.Pick(candidates).Shard, nil
}

// findValidTargets returns the shards that can take a new LogicalCluster.
// Cordoned shards, shards at their hard workspace limit, or shards which have
// not finished synching indexers are ignored. Shards at their soft workspace
// limit are only used if there is no other available.
func (s *Scheduler) findValidTargets(shards []*corev1alpha1.Shard) ([]algorithm.Candidate, error) {
	preferred := make([]algorithm.Candidate, 0, len(shards))
	var softLimited []algorithm.Candidate

	for _, shard := range shards {
		if _, cordoned := shard.Annotations[corev1alpha1.ShardUnschedulableAnnotationKey]; cordoned {
			continue
		}
		count, complete := s.logicalClusterCounter.LogicalClusterCount(shard.Name)
		if !complete {
			continue
		}
		if reachedHardLimit(shard, count) {
			continue
		}

		candidate := algorithm.Candidate{Shard: shard.Name, Load: count}
		if reachedSoftLimit(shard, count) {
			softLimited = append(softLimited, candidate)
			continue
		}
		preferred = append(preferred, candidate)
	}

	if len(preferred) > 0 {
		return preferred, nil
	}
	if len(softLimited) > 0 {
		return softLimited, nil
	}
	return nil, ErrNoShardAvailable
}

func reachedHardLimit(shard *corev1alpha1.Shard, count int) bool {
	if shard.Spec.ResourceLimits == nil {
		return false
	}
	limit := shard.Spec.ResourceLimits.Hard[corev1alpha1.ResourceWorkspaces]

	// since missing limit is negative number, we need to check for both
	return limit.Value() > 0 && int64(count) >= limit.Value()
}

func reachedSoftLimit(shard *corev1alpha1.Shard, count int) bool {
	if shard.Spec.ResourceLimits == nil {
		return false
	}
	limit := shard.Spec.ResourceLimits.Soft[corev1alpha1.ResourceWorkspaces]

	// since missing limit is negative number, we need to check for both
	return limit.Value() > 0 && int64(count) >= limit.Value()
}
