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
	"errors"
	"fmt"

	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
)

// ClusterOptions configures a ClusterSegment.
type ClusterOptions struct {
	// Index resolves workspace paths to logical clusters.
	// Without it only logical cluster names are accepted.
	Index Index

	// AllowWildcard admits requests for the cluster wildcard `*`.
	AllowWildcard bool

	// AllowMounts admits requests for a mounted workspace.
	// The handler then gets a mount, see MountFrom, and no cluster.
	AllowMounts bool
}

// ClusterSegment returns the Segment for the cluster of a request.
// It parses, normalizes and resolves the cluster, so a handler
// only works with the logical cluster in the request context.
func ClusterSegment(opts ClusterOptions) Segment {
	return func(ctx context.Context, segment string) (context.Context, error) {
		path, ok := Parse(segment)
		if !ok {
			return nil, fmt.Errorf("cluster %q is malformed", segment)
		}

		if path == logicalcluster.Wildcard {
			if !opts.AllowWildcard {
				return nil, errors.New("the cluster wildcard is not allowed")
			}
			return request.WithCluster(ctx, request.Cluster{Wildcard: true}), nil
		}

		if opts.Index == nil {
			cluster, ok := Cluster(path)
			if !ok {
				return nil, fmt.Errorf("workspace path %q cannot be resolved without an index", path)
			}
			return request.WithCluster(ctx, cluster), nil
		}

		result, ok := opts.Index.Lookup(path)
		if !ok {
			return nil, fmt.Errorf("cluster %q is not in the index", path)
		}
		if result.Mount != nil {
			if !opts.AllowMounts {
				return nil, fmt.Errorf("%q is a mounted workspace, which is not allowed", path)
			}
			result.Cluster = ""
			return withResult(ctx, result), nil
		}

		// An index must not hand out a path as a logical cluster.
		cluster, ok := Cluster(result.Cluster.Path())
		if !ok || cluster.Wildcard {
			return nil, fmt.Errorf("the index resolved %q to %q, which is not a logical cluster name", path, result.Cluster)
		}

		return request.WithCluster(withResult(ctx, result), cluster), nil
	}
}
