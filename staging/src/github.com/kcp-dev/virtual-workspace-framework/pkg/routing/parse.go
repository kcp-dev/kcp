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
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
)

// Parse parses the cluster segment of a request path.
// Returns false for a missing or malformed segment.
func Parse(segment string) (logicalcluster.Path, bool) {
	path := logicalcluster.NewPath(segment)
	return path, path.IsValid()
}

// Cluster returns path as a request cluster.
// Returns false for a workspace path, which only an index resolves to a logical cluster,
// and for an invalid path.
func Cluster(path logicalcluster.Path) (request.Cluster, bool) {
	if !path.IsValid() {
		return request.Cluster{}, false
	}
	if path == logicalcluster.Wildcard {
		return request.Cluster{Wildcard: true}, true
	}
	name, ok := path.Name()
	if !ok {
		return request.Cluster{}, false
	}
	return request.Cluster{Name: name}, true
}
