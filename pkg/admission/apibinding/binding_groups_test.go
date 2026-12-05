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

package apibinding

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kcp-dev/logicalcluster/v3"
)

func TestBindingPathGroups(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		path logicalcluster.Path
		want []string
	}{
		{
			name: "a path with several segments gives one group per prefix, the most specific first",
			path: logicalcluster.NewPath("root:orgs:acme-corp:department"),
			want: []string{
				"system:kcp:binding:path:root:orgs:acme-corp:department",
				"system:kcp:binding:path:root:orgs:acme-corp",
				"system:kcp:binding:path:root:orgs",
				"system:kcp:binding:path:root",
			},
		},
		{
			name: "the root path alone gives exactly one group",
			path: logicalcluster.NewPath("root"),
			want: []string{"system:kcp:binding:path:root"},
		},
		{
			name: "an empty path gives no groups",
			path: logicalcluster.Path{},
			want: nil,
		},
		{
			name: "a path that is not valid gives no groups",
			path: logicalcluster.NewPath("root:Not_Valid"),
			want: nil,
		},
		{
			name: "the wildcard path gives no groups although it counts as valid",
			path: logicalcluster.Wildcard,
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := bindingPathGroups(tt.path)

			require.Equal(t, tt.want, got, "binding groups for path %q", tt.path)
		})
	}
}

func TestBindingGroupsUserHoldsOnlyThePathGroups(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		path       logicalcluster.Path
		wantGroups []string
	}{
		{
			name: "a path with several segments gives a user with no name, no UID, no extra and one group per prefix, the most specific first",
			path: logicalcluster.NewPath("root:orgs:acme-corp:department"),
			wantGroups: []string{
				"system:kcp:binding:path:root:orgs:acme-corp:department",
				"system:kcp:binding:path:root:orgs:acme-corp",
				"system:kcp:binding:path:root:orgs",
				"system:kcp:binding:path:root",
			},
		},
		{
			name:       "the root path alone gives a user with no name, no UID, no extra and exactly one group",
			path:       logicalcluster.NewPath("root"),
			wantGroups: []string{"system:kcp:binding:path:root"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := bindingGroupsUser(tt.path)

			require.True(t, ok, "path %q gives binding groups, so there must be a user", tt.path)
			require.NotNil(t, got, "path %q gives binding groups, so there must be a user", tt.path)
			require.Empty(t, got.GetName(), "the user must have no name, so only a binding to one of its groups can match")
			require.Empty(t, got.GetUID(), "the user must have no UID")
			require.Empty(t, got.GetExtra(), "the user must have no extra, so no scope or other extra applies to the check")
			require.Equal(t, tt.wantGroups, got.GetGroups(), "the user must hold exactly the binding groups of path %q, the most specific first", tt.path)
		})
	}
}

func TestBindingGroupsUserIsAbsentWhenThePathGivesNoGroups(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		path logicalcluster.Path
	}{
		{
			name: "an empty path gives no user",
			path: logicalcluster.Path{},
		},
		{
			name: "a path that is not valid gives no user",
			path: logicalcluster.NewPath("root:Not_Valid"),
		},
		{
			name: "the wildcard path gives no user",
			path: logicalcluster.Wildcard,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := bindingGroupsUser(tt.path)

			require.False(t, ok, "path %q gives no binding groups, so there must be no user", tt.path)
			require.Nil(t, got, "path %q gives no binding groups, so there must be no user", tt.path)
		})
	}
}
