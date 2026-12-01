/*
Copyright 2023 The kcp Authors.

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

package index

import (
	"context"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/kcp-dev/logicalcluster/v3"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	conditionsv1alpha1 "github.com/kcp-dev/sdk/apis/third_party/conditions/apis/conditions/v1alpha1"
)

type shardStub struct {
	name string
	url  string
}

func TestLookup(t *testing.T) {
	t.Parallel()
	scenarios := []struct {
		name                           string
		targetPath                     logicalcluster.Path
		initialShardsToUpsert          []shardStub
		initialWorkspacesToUpsert      map[string][]*tenancyv1alpha1.Workspace
		initialLogicalClustersToUpsert map[string][]*corev1alpha1.LogicalCluster

		expectedShard   string
		expectedCluster logicalcluster.Name
		expectFound     bool
		expectedURL     string
		expectedError   int
	}{
		{
			name: "an empty indexer is usable",
		},
		{
			name:       "empty path",
			targetPath: logicalcluster.NewPath(""),
		},
		{
			name: "a ns must be scheduled to be considered",
			initialShardsToUpsert: []shardStub{{
				name: "root",
				url:  "https://root.kcp.dev",
			}},
			initialWorkspacesToUpsert: map[string][]*tenancyv1alpha1.Workspace{
				"root": {func() *tenancyv1alpha1.Workspace {
					ws := newWorkspace("org", "root", "organization")
					ws.Status.Phase = corev1alpha1.LogicalClusterPhaseScheduling
					return ws
				}()},
			},
			initialLogicalClustersToUpsert: map[string][]*corev1alpha1.LogicalCluster{
				"root": {newLogicalCluster("root"), newLogicalCluster("organization")},
			},
			targetPath: logicalcluster.NewPath("root:organization"),
		},
		{
			name: "single shard: a logical cluster for root:organization workspace is found",
			initialShardsToUpsert: []shardStub{{
				name: "root",
				url:  "https://root.kcp.dev",
			}},
			initialWorkspacesToUpsert: map[string][]*tenancyv1alpha1.Workspace{
				"root": {newWorkspace("org", "root", "one"), newWorkspace("rh", "one", "two")},
			},
			initialLogicalClustersToUpsert: map[string][]*corev1alpha1.LogicalCluster{
				"root": {newLogicalCluster("root"), newLogicalCluster("one"), newLogicalCluster("two")},
			},
			targetPath:      logicalcluster.NewPath("root:org"),
			expectFound:     true,
			expectedCluster: "one",
			expectedShard:   "root",
		},
		{
			name: "multiple shards: a logical cluster for root:org workspace is found",
			initialShardsToUpsert: []shardStub{
				{
					name: "root",
					url:  "https://root.kcp.dev",
				},
				{
					name: "beta",
					url:  "https://beta.kcp.dev",
				},
			},
			initialWorkspacesToUpsert: map[string][]*tenancyv1alpha1.Workspace{
				"root": {newWorkspace("org", "root", "one"), newWorkspace("rh", "one", "two")},
			},
			initialLogicalClustersToUpsert: map[string][]*corev1alpha1.LogicalCluster{
				"root": {newLogicalCluster("root")},
				"beta": {newLogicalCluster("one"), newLogicalCluster("two")},
			},
			targetPath:      logicalcluster.NewPath("root:org"),
			expectFound:     true,
			expectedCluster: "one",
			expectedShard:   "beta",
		},
		{
			name: "multiple shards: a logical cluster for root:org:rh workspace is found",
			initialShardsToUpsert: []shardStub{
				{
					name: "root",
					url:  "https://root.kcp.dev",
				},
				{
					name: "beta",
					url:  "https://beta.kcp.dev",
				},
				{
					name: "gama",
					url:  "https://gama.kcp.dev",
				},
			},
			initialWorkspacesToUpsert: map[string][]*tenancyv1alpha1.Workspace{
				"root": {newWorkspace("org", "root", "one")},
				"beta": {newWorkspace("rh", "one", "two")},
			},
			initialLogicalClustersToUpsert: map[string][]*corev1alpha1.LogicalCluster{
				"root": {newLogicalCluster("root")},
				"beta": {newLogicalCluster("one")},
				"gama": {newLogicalCluster("two")},
			},
			targetPath:      logicalcluster.NewPath("root:org:rh"),
			expectFound:     true,
			expectedCluster: "two",
			expectedShard:   "gama",
		},
		{
			name: "multiple shards: a logical cluster for one:rh workspace is found",
			initialShardsToUpsert: []shardStub{
				{
					name: "root",
					url:  "https://root.kcp.dev",
				},
				{
					name: "beta",
					url:  "https://beta.kcp.dev",
				},
				{
					name: "gama",
					url:  "https://gama.kcp.dev",
				},
			},
			initialWorkspacesToUpsert: map[string][]*tenancyv1alpha1.Workspace{
				"root": {newWorkspace("org", "root", "one")},
				"beta": {newWorkspace("rh", "one", "two")},
			},
			initialLogicalClustersToUpsert: map[string][]*corev1alpha1.LogicalCluster{
				"root": {newLogicalCluster("root")},
				"beta": {newLogicalCluster("one")},
				"gama": {newLogicalCluster("two")},
			},
			targetPath:      logicalcluster.NewPath("one:rh"),
			expectFound:     true,
			expectedCluster: "two",
			expectedShard:   "gama",
		},
		{
			name: "multiple shards: a logical cluster for does-not-exists:rh workspace is NOT found",
			initialShardsToUpsert: []shardStub{
				{
					name: "root",
					url:  "https://root.kcp.dev",
				},
				{
					name: "beta",
					url:  "https://beta.kcp.dev",
				},
				{
					name: "gama",
					url:  "https://gama.kcp.dev",
				},
			},
			initialWorkspacesToUpsert: map[string][]*tenancyv1alpha1.Workspace{
				"root": {newWorkspace("org", "root", "one")},
				"beta": {newWorkspace("rh", "one", "two")},
			},
			initialLogicalClustersToUpsert: map[string][]*corev1alpha1.LogicalCluster{
				"root": {newLogicalCluster("root")},
				"beta": {newLogicalCluster("one")},
				"gama": {newLogicalCluster("two")},
			},
			targetPath:  logicalcluster.NewPath("does-not-exists:rh"),
			expectFound: false,
		},
		{
			name: "multiple shards: a logical cluster for root:one:rh workspace is NOT found",
			initialShardsToUpsert: []shardStub{
				{
					name: "root",
					url:  "https://root.kcp.dev",
				},
				{
					name: "beta",
					url:  "https://beta.kcp.dev",
				},
				{
					name: "gama",
					url:  "https://gama.kcp.dev",
				},
			},
			initialWorkspacesToUpsert: map[string][]*tenancyv1alpha1.Workspace{
				"root": {newWorkspace("org", "root", "one")},
				"beta": {newWorkspace("rh", "one", "two")},
			},
			initialLogicalClustersToUpsert: map[string][]*corev1alpha1.LogicalCluster{
				"root": {newLogicalCluster("root")},
				"beta": {newLogicalCluster("one")},
				"gama": {newLogicalCluster("two")},
			},
			targetPath:  logicalcluster.NewPath("root:one:rh"),
			expectFound: false,
		},
		{
			name: "multiple shards: one:rh workspace is a mount with URL",
			initialShardsToUpsert: []shardStub{
				{
					name: "root",
					url:  "https://root.kcp.dev",
				},
				{
					name: "beta",
					url:  "https://beta.kcp.dev",
				},
				{
					name: "gama",
					url:  "https://gama.kcp.dev",
				},
			},
			initialWorkspacesToUpsert: map[string][]*tenancyv1alpha1.Workspace{
				"root": {newWorkspace("org", "root", "one")},
				"beta": {
					withURL(
						withPhase(
							newWorkspaceWithMount("mount", "one", "", tenancyv1alpha1.ObjectReference{
								Kind:       "KubeCluster",
								Name:       "prod-cluster",
								APIVersion: "proxy.kcp.dev/v1alpha1",
							}),
							"Ready"),
						"https://kcp.dev.local/services/custom-url/proxy")},
			},
			initialLogicalClustersToUpsert: map[string][]*corev1alpha1.LogicalCluster{
				"root": {newLogicalCluster("root")},
				"beta": {newLogicalCluster("one")},
				"gama": {newLogicalCluster("two")},
			},
			targetPath:      logicalcluster.NewPath("one:mount"),
			expectFound:     true,
			expectedCluster: "",
			expectedShard:   "beta",
			expectedURL:     "https://kcp.dev.local/services/custom-url/proxy",
		},
		{
			name: "multiple shards: one:rh workspace is a mount, but phase is Unavailable",
			initialShardsToUpsert: []shardStub{
				{
					name: "root",
					url:  "https://root.kcp.dev",
				},
				{
					name: "beta",
					url:  "https://beta.kcp.dev",
				},
				{
					name: "gama",
					url:  "https://gama.kcp.dev",
				},
			},
			initialWorkspacesToUpsert: map[string][]*tenancyv1alpha1.Workspace{
				"root": {newWorkspace("org", "root", "one")},
				"beta": {withURL(withPhase(newWorkspaceWithMount("rh", "one", "", tenancyv1alpha1.ObjectReference{
					Kind:       "KubeCluster",
					Name:       "prod-cluster",
					APIVersion: "proxy.kcp.dev/v1alpha1",
				}), corev1alpha1.LogicalClusterPhaseUnavailable), "https://kcp.dev.local/services/custom-url/proxy")},
			},
			initialLogicalClustersToUpsert: map[string][]*corev1alpha1.LogicalCluster{
				"root": {newLogicalCluster("root")},
				"beta": {newLogicalCluster("one")},
				"gama": {newLogicalCluster("two")},
			},
			targetPath:      logicalcluster.NewPath("one:rh"),
			expectFound:     true,
			expectedError:   503,
			expectedCluster: "",
			expectedShard:   "beta",
			expectedURL:     "https://kcp.dev.local/services/custom-url/proxy",
		},
	}

	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			target := New(nil)
			for _, shard := range scenario.initialShardsToUpsert {
				target.UpsertShard(shard.name, shard.url)
			}
			for shardName, workspaces := range scenario.initialWorkspacesToUpsert {
				for _, ws := range workspaces {
					target.UpsertWorkspace(shardName, ws)
				}
			}
			for shardName, logicalclusters := range scenario.initialLogicalClustersToUpsert {
				for _, lc := range logicalclusters {
					target.UpsertLogicalCluster(shardName, lc)
				}
			}

			r, found := target.Lookup(scenario.targetPath)
			if scenario.expectFound && !found {
				t.Fatalf("expected to lookup the path = %v", scenario.targetPath)
			}
			if !scenario.expectFound && found {
				t.Errorf("didn't expect to lookup the path = %v", scenario.targetPath)
			}
			if !scenario.expectFound {
				return
			}
			if r.Shard != scenario.expectedShard {
				t.Errorf("unexpected shard = %v, for path = %v, expected = %v", r.Shard, scenario.targetPath, scenario.expectedShard)
			}
			if r.Cluster != scenario.expectedCluster {
				t.Errorf("unexpected cluster = %v, for path = %v, expected = %v", r.Cluster, scenario.targetPath, scenario.expectedCluster)
			}
			if r.URL != scenario.expectedURL {
				t.Errorf("unexpected url = %v, for path = %v, expected = %v", r.URL, scenario.targetPath, scenario.expectedURL)
			}
			if r.ErrorCode != scenario.expectedError {
				t.Errorf("unexpected error code = %v, for path = %v, expected = %v", r.ErrorCode, scenario.targetPath, scenario.expectedError)
			}
		})
	}
}

func TestLookupUnavailableByClusterName(t *testing.T) {
	t.Parallel()
	target := New(nil)
	target.UpsertShard("root", "https://root.io")
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))
	target.UpsertWorkspace("root", withPhase(newWorkspace("down", "root", "34"), corev1alpha1.LogicalClusterPhaseUnavailable))
	target.UpsertLogicalCluster("root", newLogicalCluster("34"))

	for _, path := range []string{"root:down", "34"} {
		r, found := target.Lookup(logicalcluster.NewPath(path))
		if !found {
			t.Fatalf("%q: expected to be found", path)
		}
		if r.ErrorCode != 503 {
			t.Fatalf("%q: expected error code 503, got %d", path, r.ErrorCode)
		}
	}

	// recovery clears the error code for both forms
	target.UpsertWorkspace("root", newWorkspace("down", "root", "34"))
	for _, path := range []string{"root:down", "34"} {
		r, found := target.Lookup(logicalcluster.NewPath(path))
		if !found {
			t.Fatalf("%q: expected to be found", path)
		}
		if r.ErrorCode != 0 {
			t.Fatalf("%q: expected no error code, got %d", path, r.ErrorCode)
		}
	}
}

func TestLookupSegmentBelowMount(t *testing.T) {
	t.Parallel()
	target := New(nil)
	target.UpsertShard("root", "https://root.io")
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))
	target.UpsertWorkspace("root", withURL(newWorkspaceWithMount("mnt", "root", "", tenancyv1alpha1.ObjectReference{Kind: "Thing", Name: "x"}), "https://mount.example.com"))

	r, found := target.Lookup(logicalcluster.NewPath("root:mnt"))
	if !found || !r.IsMount() {
		t.Fatalf("root:mnt: expected a mount, got found=%v %+v", found, r)
	}

	if _, found := target.Lookup(logicalcluster.NewPath("root:mnt:sub")); found {
		t.Fatal("root:mnt:sub: expected not to be found")
	}
}

func TestDeleteShard(t *testing.T) {
	t.Parallel()
	target := New(nil)

	// ensure deleting not existing shard won't blow up
	target.DeleteShard("root")

	target.UpsertShard("root", "https://root.io")
	target.UpsertShard("amber", "https://amber.io")
	target.UpsertWorkspace("root", newWorkspace("org", "root", "34"))
	target.UpsertWorkspace("root", newWorkspace("org1", "root", "43"))
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))
	target.UpsertLogicalCluster("root", newLogicalCluster("34"))
	target.UpsertLogicalCluster("amber", newLogicalCluster("43"))

	r, found := target.Lookup(logicalcluster.NewPath("root:org1"))
	validateLookupOutput(t, logicalcluster.NewPath("root:org"), r.Shard, r.Cluster, r.URL, found, "amber", "43", "", true)

	// delete the shard and ensure we cannot look up a path on it
	target.DeleteShard("amber")
	r, found = target.Lookup(logicalcluster.NewPath("root:org1"))
	validateLookupOutput(t, logicalcluster.NewPath("root:org"), r.Shard, r.Cluster, r.URL, found, "", "", "", false)

	r, found = target.Lookup(logicalcluster.NewPath("root:org"))
	validateLookupOutput(t, logicalcluster.NewPath("root:org"), r.Shard, r.Cluster, r.URL, found, "root", "34", "", true)
}

func TestDeleteLogicalCluster(t *testing.T) {
	t.Parallel()
	target := New(nil)

	// ensure deleting not existent logical cluster won't blow up
	target.DeleteLogicalCluster("root", newLogicalCluster("34"))

	target.UpsertShard("root", "https://root.io")
	target.UpsertWorkspace("root", newWorkspace("org", "root", "34"))
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))
	target.UpsertLogicalCluster("root", newLogicalCluster("34"))

	r, found := target.Lookup(logicalcluster.NewPath("root:org"))
	validateLookupOutput(t, logicalcluster.NewPath("root:org"), r.Shard, r.Cluster, r.URL, found, "root", "34", "", true)

	// ensure that after deleting the logical cluster it cannot be looked up
	target.DeleteLogicalCluster("root", newLogicalCluster("34"))

	r, found = target.Lookup(logicalcluster.NewPath("root:org"))
	validateLookupOutput(t, logicalcluster.NewPath("root:org"), r.Shard, r.Cluster, r.URL, found, "", "", "", false)

	r, found = target.Lookup(logicalcluster.NewPath("root"))
	validateLookupOutput(t, logicalcluster.NewPath("root:org"), r.Shard, r.Cluster, r.URL, found, "root", "root", "", true)
}

// TestDeleteLogicalClusterScrubsAllMaps guards against the bug where
// DeleteLogicalCluster cleaned only 2 of 7 per-cluster maps, leaving stale
// entries whenever the LogicalCluster delete event arrived before (or
// without) the matching Workspace delete event.
func TestDeleteLogicalClusterScrubsAllMaps(t *testing.T) {
	t.Parallel()
	target := New(nil)

	target.UpsertShard("root", "https://root.io")

	// "34" exists both as a child (org workspace under root points at it)
	// and as a parent (it has its own sub-workspace "sub" pointing at "99").
	target.UpsertWorkspace("root", newWorkspace("org", "root", "34"))
	target.UpsertWorkspace("root", newWorkspaceWithMount("mounted", "34", "55",
		tenancyv1alpha1.ObjectReference{APIVersion: "v1", Kind: "Cluster", Name: "m"}))
	target.UpsertWorkspace("root", withPhase(newWorkspace("broken", "34", "66"),
		corev1alpha1.LogicalClusterPhaseUnavailable))
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))
	target.UpsertLogicalCluster("root", newLogicalCluster("34"))

	// Sanity: all 7 maps must hold an entry that references "34".
	assertHasCluster := func(name string, presence bool) {
		t.Helper()
		c := logicalcluster.Name("34")
		_, child := target.shardClusterWorkspaceName["root"][c]
		_, parent := target.shardClusterParentCluster["root"][c]
		_, asParentInName := target.shardClusterWorkspaceNameCluster["root"][c]
		_, asParentInMount := target.shardClusterWorkspaceMount["root"][c]
		_, asParentInError := target.shardClusterWorkspaceNameErrorCode["root"][c]
		_, asType := target.shardClusterWorkspaceType["root"][c]
		_, asShard := target.clusterShards[c]
		got := map[string]bool{
			"shardClusterWorkspaceName":          child,
			"shardClusterParentCluster":          parent,
			"shardClusterWorkspaceNameCluster":   asParentInName,
			"shardClusterWorkspaceMount":         asParentInMount,
			"shardClusterWorkspaceNameErrorCode": asParentInError,
			"shardClusterWorkspaceType":          asType,
			"clusterShards":                      asShard,
		}
		for k, v := range got {
			if v != presence {
				t.Errorf("[%s] map %q for cluster %q: got presence=%v, want %v", name, k, c, v, presence)
			}
		}
	}
	assertHasCluster("pre-delete", true)

	// Simulate the race: LogicalCluster delete arrives before any of the
	// Workspace delete events.
	target.DeleteLogicalCluster("root", newLogicalCluster("34"))

	// All 7 maps must now be free of any reference to "34".
	assertHasCluster("post-delete", false)
}

// TestDeleteLogicalCluster_ScrubsAllMaps verifies DeleteLogicalCluster removes
// every per-cluster entry, including ones populated by UpsertWorkspace before
// the matching Workspace delete event is observed. The leak this guards against
// is that the LogicalCluster delete may race ahead of the Workspace delete (or
// the Workspace event may be missed entirely on the front proxy informer), in
// which case the per-cluster maps would otherwise retain entries indefinitely.
func TestDeleteLogicalCluster_ScrubsAllMaps(t *testing.T) {
	t.Parallel()
	target := New(nil)
	target.UpsertShard("root", "https://root.io")
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))

	// Parent "root" contains workspace "org" with scheduled cluster "orgcluster",
	// plus an unavailable workspace and a mounted one — exercises every map.
	target.UpsertWorkspace("root", newWorkspace("org", "root", "orgcluster"))
	target.UpsertWorkspace("root", withPhase(newWorkspace("bad", "root", "badcluster"), corev1alpha1.LogicalClusterPhaseUnavailable))
	target.UpsertWorkspace("root", newWorkspaceWithMount("mnt", "root", "mntcluster", tenancyv1alpha1.ObjectReference{Name: "ref"}))
	target.UpsertLogicalCluster("root", newLogicalCluster("orgcluster"))
	target.UpsertLogicalCluster("root", newLogicalCluster("badcluster"))
	target.UpsertLogicalCluster("root", newLogicalCluster("mntcluster"))

	// Sanity: every map has the parent's bucket populated.
	if _, ok := target.shardClusterWorkspaceNameCluster["root"][logicalcluster.Name("root")]; !ok {
		t.Fatal("setup: shardClusterWorkspaceNameCluster[root][root] should be populated")
	}
	if _, ok := target.shardClusterWorkspaceMount["root"][logicalcluster.Name("root")]; !ok {
		t.Fatal("setup: shardClusterWorkspaceMount[root][root] should be populated")
	}
	if _, ok := target.shardClusterWorkspaceNameErrorCode["root"][logicalcluster.Name("root")]; !ok {
		t.Fatal("setup: shardClusterWorkspaceNameErrorCode[root][root] should be populated")
	}
	if _, ok := target.shardClusterWorkspaceName["root"][logicalcluster.Name("orgcluster")]; !ok {
		t.Fatal("setup: shardClusterWorkspaceName[root][orgcluster] should be populated")
	}
	if _, ok := target.shardClusterParentCluster["root"][logicalcluster.Name("orgcluster")]; !ok {
		t.Fatal("setup: shardClusterParentCluster[root][orgcluster] should be populated")
	}

	// Delete the CHILD logical cluster directly, without first deleting the
	// Workspace CR. This is the out-of-order case the cleanup must handle.
	target.DeleteLogicalCluster("root", newLogicalCluster("orgcluster"))

	if _, ok := target.shardClusterWorkspaceName["root"][logicalcluster.Name("orgcluster")]; ok {
		t.Error("shardClusterWorkspaceName[root][orgcluster] leaked after child LogicalCluster delete")
	}
	if _, ok := target.shardClusterParentCluster["root"][logicalcluster.Name("orgcluster")]; ok {
		t.Error("shardClusterParentCluster[root][orgcluster] leaked after child LogicalCluster delete")
	}
	if _, ok := target.clusterShards[logicalcluster.Name("orgcluster")]; ok {
		t.Error("clusterShards[orgcluster] leaked after LogicalCluster delete")
	}

	// Delete the PARENT logical cluster while child workspace entries still exist
	// in the parent-keyed buckets. The whole bucket should be dropped.
	target.DeleteLogicalCluster("root", newLogicalCluster("root"))

	if _, ok := target.shardClusterWorkspaceNameCluster["root"][logicalcluster.Name("root")]; ok {
		t.Error("shardClusterWorkspaceNameCluster[root][root] leaked after parent LogicalCluster delete")
	}
	if _, ok := target.shardClusterWorkspaceMount["root"][logicalcluster.Name("root")]; ok {
		t.Error("shardClusterWorkspaceMount[root][root] leaked after parent LogicalCluster delete")
	}
	if _, ok := target.shardClusterWorkspaceNameErrorCode["root"][logicalcluster.Name("root")]; ok {
		t.Error("shardClusterWorkspaceNameErrorCode[root][root] leaked after parent LogicalCluster delete")
	}
	if _, ok := target.shardClusterWorkspaceType["root"][logicalcluster.Name("root")]; ok {
		t.Error("shardClusterWorkspaceType[root][root] leaked after parent LogicalCluster delete")
	}
}

func TestDeleteWorkspace(t *testing.T) {
	t.Parallel()
	target := New(nil)

	// ensure deleting not existent workspace won't blow up
	target.DeleteWorkspace("root", newWorkspace("org", "root", "34"))

	target.UpsertShard("root", "https://root.io")
	target.UpsertWorkspace("root", newWorkspace("org", "root", "34"))
	target.UpsertWorkspace("root", newWorkspace("org1", "root", "43"))
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))
	target.UpsertLogicalCluster("root", newLogicalCluster("34"))
	target.UpsertLogicalCluster("root", newLogicalCluster("43"))

	r, found := target.Lookup(logicalcluster.NewPath("root:org"))
	validateLookupOutput(t, logicalcluster.NewPath("root:org"), r.Shard, r.Cluster, r.URL, found, "root", "34", "", true)

	target.DeleteWorkspace("root", newWorkspace("org", "root", "34"))

	r, found = target.Lookup(logicalcluster.NewPath("root:org"))
	validateLookupOutput(t, logicalcluster.NewPath("root:org"), r.Shard, r.Cluster, r.URL, found, "", "", "", false)

	r, found = target.Lookup(logicalcluster.NewPath("root:org1"))
	validateLookupOutput(t, logicalcluster.NewPath("root:org"), r.Shard, r.Cluster, r.URL, found, "root", "43", "", true)
}

func TestUpsertLogicalCluster(t *testing.T) {
	t.Parallel()
	target := New(nil)

	target.UpsertShard("root", "https://root.io")
	target.UpsertShard("amber", "https://amber.io")
	target.UpsertWorkspace("root", newWorkspace("org", "root", "34"))
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))
	target.UpsertLogicalCluster("root", newLogicalCluster("34"))

	r, found := target.Lookup(logicalcluster.NewPath("root:org"))
	validateLookupOutput(t, logicalcluster.NewPath("root:org"), r.Shard, r.Cluster, r.URL, found, "root", "34", "", true)

	target.UpsertLogicalCluster("amber", newLogicalCluster("34"))
	r, found = target.Lookup(logicalcluster.NewPath("root:org"))
	validateLookupOutput(t, logicalcluster.NewPath("root:org"), r.Shard, r.Cluster, r.URL, found, "amber", "34", "", true)
}

// Since LookupURL uses Lookup method the following test is just a smoke tests.
func TestLookupURL(t *testing.T) {
	t.Parallel()
	target := New(nil)

	target.UpsertShard("root", "https://root.io")
	target.UpsertWorkspace("root", newWorkspace("org", "root", "34"))
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))
	target.UpsertLogicalCluster("root", newLogicalCluster("34"))

	r, found := target.LookupURL(logicalcluster.NewPath("root:org"))
	if !found {
		t.Fatalf("expected to find a URL for %q path", "root:org")
	}
	if r.URL != "https://root.io/clusters/34" {
		t.Fatalf("unexpected url. returned = %v, expected = %v for %q path", r.URL, "https://root.io/clusters/34", "root:org")
	}

	r, found = target.LookupURL(logicalcluster.NewPath("root:org:rh"))
	if found {
		t.Fatalf("didn't expected to find a URL for %q path", "root:org:rh")
	}
	if len(r.URL) > 0 {
		t.Fatalf("unexpected url = %v returned for %q path", r.URL, "root:org:rh")
	}
}

func TestUpsertShard(t *testing.T) {
	t.Parallel()
	target := New(nil)

	target.UpsertShard("root", "https://root.io")
	target.UpsertWorkspace("root", newWorkspace("org", "root", "34"))
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))
	target.UpsertLogicalCluster("root", newLogicalCluster("34"))

	r, found := target.LookupURL(logicalcluster.NewPath("root:org"))
	if !found {
		t.Fatalf("expected to find a URL for %q path", "root:org")
	}
	if r.URL != "https://root.io/clusters/34" {
		t.Fatalf("unexpected url = %v returned, expected = %v for %q path", r.URL, "https://root.io/clusters/34", "root:org")
	}

	target.UpsertShard("root", "https://new-root.io")
	r, found = target.LookupURL(logicalcluster.NewPath("root:org"))
	if !found {
		t.Fatalf("expected to find a URL for %q path", "root:org")
	}
	if r.URL != "https://new-root.io/clusters/34" {
		t.Fatalf("unexpected url = %v returned, expected = %v for %q path", r.URL, "https://new-root.io/clusters/34", "root:org")
	}
}

func TestUpsertWorkspace(t *testing.T) {
	t.Parallel()
	target := New(nil)

	target.UpsertShard("root", "https://root.io")
	target.UpsertWorkspace("root", newWorkspace("org", "root", "34"))
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))
	target.UpsertLogicalCluster("root", newLogicalCluster("34"))
	target.UpsertLogicalCluster("root", newLogicalCluster("44"))

	r, found := target.Lookup(logicalcluster.NewPath("root:org"))
	validateLookupOutput(t, logicalcluster.NewPath("root:org"), r.Shard, r.Cluster, r.URL, found, "root", "34", "", true)

	target.UpsertWorkspace("root", newWorkspace("org", "root", "44"))
	r, found = target.Lookup(logicalcluster.NewPath("root:org"))
	validateLookupOutput(t, logicalcluster.NewPath("root:org"), r.Shard, r.Cluster, r.URL, found, "root", "44", "", true)
}

func validateLookupOutput(t *testing.T, path logicalcluster.Path, shard string, cluster logicalcluster.Name, url string, found bool, expectedShard string, expectedCluster logicalcluster.Name, expectedURL string, expectToFind bool) {
	t.Helper()

	if found != expectToFind {
		t.Fatalf("found != expectedToFind, for %q path", path)
	}
	if cluster != expectedCluster {
		t.Fatalf("unexpected logical cluster = %v, expected = %v for %q path", cluster, expectedCluster, path)
	}
	if shard != expectedShard {
		t.Fatalf("unexpected shard = %v, expected = %v, for %q path", shard, expectedShard, path)
	}
	if url != expectedURL {
		t.Fatalf("unexpected url = %v, expected = %v, for %q path", url, expectedURL, path)
	}
}

func newWorkspace(name, cluster, scheduledCluster string) *tenancyv1alpha1.Workspace {
	return &tenancyv1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{"kcp.io/cluster": cluster}},
		Spec:       tenancyv1alpha1.WorkspaceSpec{Cluster: scheduledCluster},
		Status:     tenancyv1alpha1.WorkspaceStatus{Phase: corev1alpha1.LogicalClusterPhaseReady},
	}
}

func newWorkspaceWithMount(name, cluster, scheduledCluster string, ref tenancyv1alpha1.ObjectReference) *tenancyv1alpha1.Workspace {
	ws := newWorkspace(name, cluster, scheduledCluster)
	ws.Spec.Mount = &tenancyv1alpha1.Mount{Reference: ref}
	return ws
}

func WithCondition(ws *tenancyv1alpha1.Workspace, condition conditionsv1alpha1.Condition) *tenancyv1alpha1.Workspace {
	ws.Status.Conditions = []conditionsv1alpha1.Condition{condition}
	return ws
}

func withPhase(ws *tenancyv1alpha1.Workspace, phase corev1alpha1.LogicalClusterPhaseType) *tenancyv1alpha1.Workspace {
	ws.Status.Phase = phase
	return ws
}

func withURL(ws *tenancyv1alpha1.Workspace, url string) *tenancyv1alpha1.Workspace {
	ws.Spec.URL = url
	return ws
}

func newLogicalCluster(cluster string) *corev1alpha1.LogicalCluster {
	return &corev1alpha1.LogicalCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Annotations: map[string]string{"kcp.io/cluster": cluster}},
	}
}

// TestMigrationDetection verifies that RecentlyMigrated only reports true when a
// logical cluster actually changes shards (a migration), not on first insert or
// repeated upserts to the same shard.
func TestMigrationDetection(t *testing.T) {
	t.Parallel()
	target := New(nil)

	cluster := logicalcluster.Name("34")

	// First observation of the logical cluster is not a migration.
	target.UpsertLogicalCluster("root", newLogicalCluster("34"))
	if target.RecentlyMigrated(cluster) {
		t.Fatal("first upsert must not be considered a migration")
	}

	// Repeated upsert to the same shard is not a migration.
	target.UpsertLogicalCluster("root", newLogicalCluster("34"))
	if target.RecentlyMigrated(cluster) {
		t.Fatal("re-upsert to the same shard must not be considered a migration")
	}

	// Changing shards is a migration.
	target.UpsertLogicalCluster("amber", newLogicalCluster("34"))
	if !target.RecentlyMigrated(cluster) {
		t.Fatal("changing shards must be considered a migration")
	}

	// A different, never-migrated cluster is not affected.
	if target.RecentlyMigrated(logicalcluster.Name("99")) {
		t.Fatal("unrelated cluster must not be considered migrated")
	}
}

// TestMigrationGraceExpiry verifies RecentlyMigrated returns false once the
// grace period elapses, and that the entry is pruned.
func TestMigrationGraceExpiry(t *testing.T) {
	t.Parallel()
	target := New(nil)

	now := time.Now()
	target.now = func() time.Time { return now }
	target.migrationGracePeriod = 30 * time.Second

	cluster := logicalcluster.Name("34")
	target.UpsertLogicalCluster("root", newLogicalCluster("34"))
	target.UpsertLogicalCluster("amber", newLogicalCluster("34"))

	if !target.RecentlyMigrated(cluster) {
		t.Fatal("expected cluster to be recently migrated within the grace period")
	}

	// Advance time past the grace period.
	now = now.Add(31 * time.Second)
	if target.RecentlyMigrated(cluster) {
		t.Fatal("expected cluster to no longer be recently migrated after grace period")
	}

	// The entry should have been pruned lazily.
	_, found := target.migratedAt.Load(cluster)
	if found {
		t.Fatal("expected migratedAt entry to be pruned after grace period")
	}
}

// TestMigrationForceClosesInflightWatches verifies that an in-flight watch
// context is cancelled when its logical cluster changes shards, and that a
// watch for a different cluster is left untouched.
func TestMigrationForceClosesInflightWatches(t *testing.T) {
	t.Parallel()
	target := New(nil)

	cluster := logicalcluster.Name("34")
	target.UpsertLogicalCluster("root", newLogicalCluster("34"))

	// Open an in-flight watch context and make sure it is cancelled on migration.
	ctx, cancel := target.ClusterContext(context.Background(), cluster)
	t.Cleanup(cancel)

	target.UpsertLogicalCluster("amber", newLogicalCluster("34"))

	select {
	case <-ctx.Done():
	case <-time.After(wait.ForeverTestTimeout):
		t.Fatal("expected in-flight watch context to be cancelled on shard change")
	}

	// A watch opened *after* the migration must be live, not stuck in
	// a sticky cancelled state.
	//
	// When a cluster is migrated context manager cancels its context
	// and later deletes it.
	//
	// By getting a context here we validate the context for the
	// migrated cluster is a valid active, context and not the cancelled
	// one that would prevent new connections.
	reconnectCtx, reconnectCancel := target.ClusterContext(context.Background(), cluster)
	t.Cleanup(reconnectCancel)
	select {
	case <-reconnectCtx.Done():
		t.Fatal("expected post-migration watch context to stay open (sticky cancellation regression)")
	case <-time.After(100 * time.Millisecond):
	}

	// A watch context for a different logical cluster must not be cancelled when
	// an unrelated cluster migrates.
	other := logicalcluster.Name("99")
	target.UpsertLogicalCluster("root", newLogicalCluster("99"))
	otherCtx, otherCancel := target.ClusterContext(context.Background(), other)
	t.Cleanup(otherCancel)

	target.UpsertLogicalCluster("amber", newLogicalCluster("34")) // re-migrate 34, not 99
	select {
	case <-otherCtx.Done():
		t.Fatal("expected watch context for unrelated cluster to stay open")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestLookupMountRequiresAcceptableURL(t *testing.T) {
	t.Parallel()
	target := New(nil)

	target.UpsertShard("root", "https://root.io")
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))
	target.UpsertWorkspace("root", newWorkspace("org", "root", "34"))
	target.UpsertLogicalCluster("root", newLogicalCluster("34"))

	ref := tenancyv1alpha1.ObjectReference{Kind: "KubeCluster", Name: "prod-cluster", APIVersion: "proxy.kcp.dev/v1alpha1"}
	for _, insecure := range []string{
		"http://kcp.dev.local/services/custom-url/proxy",
		"https://user:pass@kcp.dev.local/services/custom-url/proxy",
		"https://kcp.dev.local/services/custom-url/proxy?watch=true",
		"kcp.dev.local/services/custom-url/proxy",
	} {
		target.UpsertWorkspace("root", withURL(withPhase(newWorkspaceWithMount("mount", "34", "", ref), "Ready"), insecure))
		if r, found := target.Lookup(logicalcluster.NewPath("root:org:mount")); found {
			t.Errorf("mount with URL %q must not be routable, got %+v", insecure, r)
		}
		if r, found := target.LookupURL(logicalcluster.NewPath("root:org:mount")); found {
			t.Errorf("mount with URL %q must not be routable, got %+v", insecure, r)
		}
	}

	target.UpsertWorkspace("root", withURL(withPhase(newWorkspaceWithMount("mount", "34", "", ref), "Ready"), "https://kcp.dev.local/services/custom-url/proxy"))
	r, found := target.Lookup(logicalcluster.NewPath("root:org:mount"))
	if !found {
		t.Fatal("expected to find the mount")
	}
	if !r.IsMount() {
		t.Fatalf("expected a mount result, got %+v", r)
	}
	if r.URL != "https://kcp.dev.local/services/custom-url/proxy" || r.Shard != "root" {
		t.Fatalf("unexpected result %+v", r)
	}
}

func TestLookupURLRoutesMountsToParentShard(t *testing.T) {
	t.Parallel()
	target := New(nil)

	target.UpsertShard("root", "https://root.io")
	target.UpsertShard("beta", "https://beta.io/")
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))
	target.UpsertWorkspace("root", newWorkspace("org", "root", "34"))
	target.UpsertLogicalCluster("beta", newLogicalCluster("34"))
	target.UpsertWorkspace("beta", withURL(withPhase(newWorkspaceWithMount("mount", "34", "", tenancyv1alpha1.ObjectReference{
		Kind: "KubeCluster", Name: "prod-cluster", APIVersion: "proxy.kcp.dev/v1alpha1",
	}), "Ready"), "https://kcp.dev.local/services/custom-url/proxy"))

	// Mount traffic is not sent to the mount target by the front-proxy. It is sent
	// to the shard hosting the parent workspace, where it is authenticated and
	// audited before the shard's mount proxy forwards it to the target. The shard
	// resolves the mount relative to the parent's logical cluster name.
	r, found := target.LookupURL(logicalcluster.NewPath("root:org:mount"))
	if !found {
		t.Fatal("expected to find a URL for the mount")
	}
	if r.URL != "https://beta.io/clusters/34:mount" {
		t.Fatalf("unexpected url = %v, expected = %v", r.URL, "https://beta.io/clusters/34:mount")
	}
	if r.Shard != "beta" {
		t.Fatalf("unexpected shard = %v, expected = %v", r.Shard, "beta")
	}
	if r.Cluster != "" {
		t.Fatalf("unexpected cluster = %v for a mount", r.Cluster)
	}
}

func TestAncestors(t *testing.T) {
	t.Parallel()
	scenarios := []struct {
		name     string
		build    func(target *State)
		cluster  logicalcluster.Name
		expected []logicalcluster.Name
	}{
		{
			name:     "three levels below root on one shard: parent, grandparent, root",
			build:    upsertTreeOnOneShard,
			cluster:  "three",
			expected: []logicalcluster.Name{"two", "one", "root"},
		},
		{
			name:    "root has no ancestors",
			build:   upsertTreeOnOneShard,
			cluster: "root",
		},
		{
			name:    "a cluster the index does not know has no ancestors",
			build:   upsertTreeOnOneShard,
			cluster: "unknown",
		},
		{
			name:     "parents on other shards are found, workspace events first",
			build:    upsertTreeAcrossShardsWorkspacesFirst,
			cluster:  "three",
			expected: []logicalcluster.Name{"two", "one", "root"},
		},
		{
			name:     "parents on other shards are found, logical cluster events first",
			build:    upsertTreeAcrossShardsLogicalClustersFirst,
			cluster:  "three",
			expected: []logicalcluster.Name{"two", "one", "root"},
		},
		{
			name: "a grandparent whose logical cluster is not known yet ends the walk at the parent",
			build: func(target *State) {
				target.UpsertWorkspace("root", newWorkspace("org", "root", "one"))
				target.UpsertWorkspace("root", newWorkspace("team", "one", "two"))
				target.UpsertWorkspace("root", newWorkspace("project", "two", "three"))
				target.UpsertLogicalCluster("root", newLogicalCluster("root"))
				target.UpsertLogicalCluster("root", newLogicalClusterOwnedBy("two", "one", "team"))
				target.UpsertLogicalCluster("root", newLogicalClusterOwnedBy("three", "two", "project"))
			},
			cluster:  "three",
			expected: []logicalcluster.Name{"two"},
		},
		{
			name: "a child whose parent's logical cluster was deleted has no ancestors",
			build: func(target *State) {
				upsertTreeAcrossShardsWorkspacesFirst(target)
				target.DeleteLogicalCluster("root", newLogicalClusterOwnedBy("two", "one", "team"))
			},
			cluster: "three",
		},
		{
			name: "a deleted logical cluster with its parent on another shard has no ancestors",
			build: func(target *State) {
				upsertTreeAcrossShardsWorkspacesFirst(target)
				target.DeleteLogicalCluster("root", newLogicalClusterOwnedBy("two", "one", "team"))
			},
			cluster: "two",
		},
		{
			name: "a child whose workspace was deleted has no ancestors",
			build: func(target *State) {
				upsertTreeAcrossShardsWorkspacesFirst(target)
				target.DeleteWorkspace("root", newWorkspace("project", "two", "three"))
			},
			cluster: "three",
		},
		{
			name: "two workspaces on different shards claiming the same cluster give it no parent",
			build: func(target *State) {
				target.UpsertWorkspace("root", newWorkspace("org", "root", "one"))
				target.UpsertWorkspace("beta", newWorkspace("org", "other", "one"))
				target.UpsertLogicalCluster("root", newLogicalCluster("root"))
				target.UpsertLogicalCluster("beta", newLogicalCluster("other"))
				target.UpsertLogicalCluster("root", newLogicalCluster("one"))
			},
			cluster: "one",
		},
		{
			name: "a cycle above the cluster ends the walk with no ancestors",
			build: func(target *State) {
				target.UpsertWorkspace("root", newWorkspace("team", "one", "two"))
				target.UpsertWorkspace("root", newWorkspace("project", "two", "three"))
				target.UpsertWorkspace("root", newWorkspace("loop", "two", "one"))
				target.UpsertLogicalCluster("root", newLogicalCluster("one"))
				target.UpsertLogicalCluster("root", newLogicalCluster("two"))
				target.UpsertLogicalCluster("root", newLogicalCluster("three"))
			},
			cluster: "three",
		},
	}

	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			target := New(nil)
			scenario.build(target)

			ancestors := target.Ancestors(scenario.cluster)

			if !slices.Equal(ancestors, scenario.expected) {
				t.Errorf("unexpected ancestors of %q = %v, expected = %v", scenario.cluster, ancestors, scenario.expected)
			}
		})
	}
}

func upsertTreeOnOneShard(target *State) {
	target.UpsertWorkspace("root", newWorkspace("org", "root", "one"))
	target.UpsertWorkspace("root", newWorkspace("team", "one", "two"))
	target.UpsertWorkspace("root", newWorkspace("project", "two", "three"))
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))
	target.UpsertLogicalCluster("root", newLogicalClusterOwnedBy("one", "root", "org"))
	target.UpsertLogicalCluster("root", newLogicalClusterOwnedBy("two", "one", "team"))
	target.UpsertLogicalCluster("root", newLogicalClusterOwnedBy("three", "two", "project"))
}

func upsertTreeAcrossShardsWorkspacesFirst(target *State) {
	upsertWorkspacesAcrossShards(target)
	upsertLogicalClustersAcrossShards(target)
}

func upsertTreeAcrossShardsLogicalClustersFirst(target *State) {
	upsertLogicalClustersAcrossShards(target)
	upsertWorkspacesAcrossShards(target)
}

func upsertWorkspacesAcrossShards(target *State) {
	target.UpsertWorkspace("root", newWorkspace("org", "root", "one"))
	target.UpsertWorkspace("beta", newWorkspace("team", "one", "two"))
	target.UpsertWorkspace("root", newWorkspace("project", "two", "three"))
}

func upsertLogicalClustersAcrossShards(target *State) {
	target.UpsertLogicalCluster("root", newLogicalCluster("root"))
	target.UpsertLogicalCluster("beta", newLogicalClusterOwnedBy("one", "root", "org"))
	target.UpsertLogicalCluster("root", newLogicalClusterOwnedBy("two", "one", "team"))
	target.UpsertLogicalCluster("beta", newLogicalClusterOwnedBy("three", "two", "project"))
}

func newLogicalClusterOwnedBy(cluster, ownerCluster, ownerWorkspace string) *corev1alpha1.LogicalCluster {
	lc := newLogicalCluster(cluster)
	lc.Spec.Owner = &corev1alpha1.LogicalClusterOwner{
		APIVersion: "tenancy.kcp.io/v1alpha1",
		Resource:   "workspaces",
		Name:       ownerWorkspace,
		Cluster:    ownerCluster,
	}
	return lc
}
