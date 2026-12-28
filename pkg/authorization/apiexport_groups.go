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
	"strings"

	"github.com/kcp-dev/logicalcluster/v3"

	"github.com/kcp-dev/kcp/pkg/authorization/bootstrap"
)

// APIExportGroup returns the synthetic group that the apiexport virtual workspace
// injects when it has authorized a request of the owner of the APIExport name
// in the logical cluster cluster.
func APIExportGroup(cluster logicalcluster.Name, name string) string {
	return bootstrap.SystemKcpAPIExportGroupPrefix + cluster.String() + ":" + name
}

// IsAPIExportGroup returns true if the group is a synthetic group
// injected by the apiexport virtual workspace.
func IsAPIExportGroup(group string) bool {
	return strings.HasPrefix(group, bootstrap.SystemKcpAPIExportGroupPrefix)
}

// apiExportGroup is the APIExport a synthetic group of the apiexport virtual workspace names.
type apiExportGroup struct {
	cluster logicalcluster.Name
	name    string
}

// apiExportGroups returns the APIExports named by the synthetic groups of the
// apiexport virtual workspace in groups.
// The bool is false if none of the groups is such a group.
// A group that names no APIExport is left out.
func apiExportGroups(groups []string) ([]apiExportGroup, bool) {
	var (
		named []apiExportGroup
		found bool
	)
	for _, group := range groups {
		rest, ok := strings.CutPrefix(group, bootstrap.SystemKcpAPIExportGroupPrefix)
		if !ok {
			continue
		}
		found = true

		// neither a logical cluster name nor the name of an APIExport contains a colon
		cluster, name, ok := strings.Cut(rest, ":")
		if !ok || cluster == "" || name == "" || strings.Contains(name, ":") {
			continue
		}
		named = append(named, apiExportGroup{
			cluster: logicalcluster.Name(cluster),
			name:    name,
		})
	}
	return named, found
}
