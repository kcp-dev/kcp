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

package routing

import (
	"context"
	"net/url"

	"github.com/kcp-dev/logicalcluster/v3"
)

// Index is a resolver for a logical cluster path to the coordinates of
// what serves the path.
type Index interface {
	// Lookup resolves the path in its cache and returns it with true.
	// If not match is found [Result] is empty and false is returned.
	Lookup(path logicalcluster.Path) (Result, bool)
}

// Result is the coordinates of what serves a path.
type Result struct {
	// Cluster is the logical cluster. Empty for a mounted workspace.
	Cluster logicalcluster.Name
	// Shard is the shard serving the cluster.
	Shard string
	// Type is the workspace type of the cluster.
	Type logicalcluster.Path
	// Mount is set instead of Cluster for a mounted workspace.
	Mount *Mount
}

// Mount is a mounted workspace.
type Mount struct {
	// URL is where the API of the mounted workspace is served.
	URL *url.URL
	// Workspace is the path of the mounted workspace.
	Workspace logicalcluster.Path
	// ParentCluster is the logical cluster holding the Workspace object.
	ParentCluster logicalcluster.Name
}

type resultKey struct{}

func withResult(ctx context.Context, result Result) context.Context {
	return context.WithValue(ctx, resultKey{}, result)
}

// ShardFrom returns the shard serving the cluster of the request.
// Empty if the request was routed without an index.
func ShardFrom(ctx context.Context) string {
	result, _ := ctx.Value(resultKey{}).(Result)
	return result.Shard
}

// WorkspaceTypeFrom returns the workspace type of the cluster of the request.
// Empty if the request was routed without an index.
func WorkspaceTypeFrom(ctx context.Context) logicalcluster.Path {
	result, _ := ctx.Value(resultKey{}).(Result)
	return result.Type
}

// MountFrom returns the mounted workspace the request is for,
// nil if it is for a logical cluster.
func MountFrom(ctx context.Context) *Mount {
	result, _ := ctx.Value(resultKey{}).(Result)
	return result.Mount
}
