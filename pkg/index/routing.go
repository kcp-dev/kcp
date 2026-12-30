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

package index

import (
	"strings"

	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"

	"github.com/kcp-dev/kcp/pkg/mounts"
)

// NewRoutingIndex returns idx as the index a routing.ClusterSegment resolves clusters with.
//
// TODO(ntnn): This is an intermediate wrapper until the index is refactored into the vw-framework.
func NewRoutingIndex(idx Index) routing.Index {
	return routingIndex{index: idx}
}

type routingIndex struct {
	index Index
}

// Lookup resolves a path to its logical cluster or its mount.
// Returns false for everything a client must not learn anything about:
// unknown and unavailable workspaces, system clusters, broken mounts.
func (r routingIndex) Lookup(path logicalcluster.Path) (routing.Result, bool) {
	// System clusters are not reachable through a path.
	if strings.HasPrefix(path.String(), "system:") {
		return routing.Result{}, false
	}

	result, found := r.index.Lookup(path)
	if !found || result.ErrorCode != 0 {
		return routing.Result{}, false
	}

	// Nowhere to forward to.
	if _, found := r.index.BaseURL(result.Shard); !found {
		return routing.Result{}, false
	}

	if !result.IsMount() {
		return routing.Result{
			Cluster: result.Cluster,
			Shard:   result.Shard,
			Type:    result.Type,
		}, true
	}

	return ResolveMount(r.index, path, result)
}

// ResolveMount returns the mount that idx resolved path to.
// Returns false for a mount with a target that is not allowed or an unknown parent.
func ResolveMount(idx Index, path logicalcluster.Path, result Result) (routing.Result, bool) {
	target, err := mounts.ValidateURL(result.URL)
	if err != nil {
		return routing.Result{}, false
	}
	parentPath, _ := path.Split()
	parent, found := idx.Lookup(parentPath)
	if !found || parent.Cluster.Empty() {
		return routing.Result{}, false
	}
	return routing.Result{
		Shard: result.Shard,
		Mount: &routing.Mount{
			URL:           target,
			Workspace:     path,
			ParentCluster: parent.Cluster,
		},
	}, true
}
