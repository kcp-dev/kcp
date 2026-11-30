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

package bootstrap

import "testing"

func TestHasReservedGroupPrefix(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		group string
		want  bool
	}{
		"initializer group":       {SystemKcpInitializerGroupPrefix + "root:org:tenant", true},
		"terminator group":        {SystemKcpTerminatorGroupPrefix + "root:org:tenant", true},
		"bare initializer prefix": {SystemKcpInitializerGroupPrefix, true},
		"system:kcp:admin":        {SystemKcpAdminGroup, false},
		"metrics-reader":          {SystemKcpMetricsReader, false},
		"logical-cluster-admin":   {SystemLogicalClusterAdmin, false},
		"ordinary user group":     {"team-a-users", false},
		"empty":                   {"", false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := HasReservedGroupPrefix(tc.group); got != tc.want {
				t.Errorf("HasReservedGroupPrefix(%q) = %v, want %v", tc.group, got, tc.want)
			}
		})
	}
}
