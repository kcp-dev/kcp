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

package scheduling

import (
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/proxy/scheduling/algorithm"
)

func TestDetermineCandidates(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		shards         []*corev1alpha1.Shard
		counts         fakeCounts
		wantCandidates []algorithm.Candidate
		wantErr        error
	}{
		"no shards": {
			wantErr: ErrNoShardAvailable,
		},
		"all shards with a complete count are candidates": {
			shards: []*corev1alpha1.Shard{shard("alpha"), shard("beta")},
			counts: fakeCounts{"alpha": 3, "beta": 0},
			wantCandidates: []algorithm.Candidate{
				{Shard: "alpha", Load: 3},
				{Shard: "beta", Load: 0},
			},
		},
		"shard with an incomplete count is left out": {
			shards:         []*corev1alpha1.Shard{shard("alpha"), shard("beta")},
			counts:         fakeCounts{"alpha": 3},
			wantCandidates: []algorithm.Candidate{{Shard: "alpha", Load: 3}},
		},
		"cordoned shard is left out": {
			shards:         []*corev1alpha1.Shard{shard("alpha"), shard("beta", cordoned)},
			counts:         fakeCounts{"alpha": 3, "beta": 0},
			wantCandidates: []algorithm.Candidate{{Shard: "alpha", Load: 3}},
		},
		"shard at its hard limit is left out": {
			shards:         []*corev1alpha1.Shard{shard("alpha", limits(0, 3)), shard("beta", limits(0, 3))},
			counts:         fakeCounts{"alpha": 3, "beta": 2},
			wantCandidates: []algorithm.Candidate{{Shard: "beta", Load: 2}},
		},
		"shard at its soft limit is left out while another is below": {
			shards:         []*corev1alpha1.Shard{shard("alpha", limits(3, 0)), shard("beta", limits(3, 0))},
			counts:         fakeCounts{"alpha": 3, "beta": 2},
			wantCandidates: []algorithm.Candidate{{Shard: "beta", Load: 2}},
		},
		"shards at their soft limit are used if there is no other": {
			shards: []*corev1alpha1.Shard{shard("alpha", limits(3, 5)), shard("beta", limits(3, 5)), shard("gamma", limits(3, 5))},
			counts: fakeCounts{"alpha": 3, "beta": 4, "gamma": 5},
			wantCandidates: []algorithm.Candidate{
				{Shard: "alpha", Load: 3},
				{Shard: "beta", Load: 4},
			},
		},
		"non-positive limits are disabled": {
			shards:         []*corev1alpha1.Shard{shard("alpha", limits(0, -1))},
			counts:         fakeCounts{"alpha": 3},
			wantCandidates: []algorithm.Candidate{{Shard: "alpha", Load: 3}},
		},
		"no shard can take a LogicalCluster": {
			shards:  []*corev1alpha1.Shard{shard("alpha", cordoned), shard("beta", limits(0, 1)), shard("gamma")},
			counts:  fakeCounts{"alpha": 0, "beta": 1},
			wantErr: ErrNoShardAvailable,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			scheduler := &Scheduler{logicalClusterCounter: tt.counts}

			got, err := scheduler.findValidTargets(tt.shards)

			require.ErrorIs(t, err, tt.wantErr)
			require.Equal(t, tt.wantCandidates, got)
		})
	}
}

// fakeCounts holds the complete counts. A shard without an entry is incomplete.
type fakeCounts map[string]int

func (c fakeCounts) LogicalClusterCount(shardName string) (int, bool) {
	count, complete := c[shardName]
	return count, complete
}

func shard(name string, mutators ...func(*corev1alpha1.Shard)) *corev1alpha1.Shard {
	s := &corev1alpha1.Shard{ObjectMeta: metav1.ObjectMeta{Name: name}}
	for _, mutate := range mutators {
		mutate(s)
	}
	return s
}

func cordoned(s *corev1alpha1.Shard) {
	s.Annotations = map[string]string{corev1alpha1.ShardUnschedulableAnnotationKey: "true"}
}

func limits(soft, hard int64) func(*corev1alpha1.Shard) {
	return func(s *corev1alpha1.Shard) {
		s.Spec.ResourceLimits = &corev1alpha1.ShardResourceLimits{
			Soft: corev1.ResourceList{corev1alpha1.ResourceWorkspaces: *resource.NewQuantity(soft, resource.DecimalSI)},
			Hard: corev1.ResourceList{corev1alpha1.ResourceWorkspaces: *resource.NewQuantity(hard, resource.DecimalSI)},
		}
	}
}
