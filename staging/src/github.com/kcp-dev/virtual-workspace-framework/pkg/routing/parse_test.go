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
	"testing"

	"github.com/stretchr/testify/assert"

	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
)

func TestParse(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		segment string
		valid   bool
	}{
		"empty": {
			segment: "",
			valid:   false,
		},
		"cluster wildcard": {
			segment: "*",
			valid:   true,
		},
		"name": {
			segment: "abc",
			valid:   true,
		},
		"system name": {
			segment: "system:admin",
			valid:   true,
		},
		"path": {
			segment: "root:org",
			valid:   true,
		},
		"path below a name": {
			segment: "abc:child",
			valid:   true,
		},
		"invalid characters": {
			segment: "Bad!",
			valid:   false,
		},
		"invalid system name": {
			segment: "system:Bad!",
			valid:   false,
		},
		"cluster wildcard in a workspace path": {
			segment: "root:*",
			valid:   false,
		},
		"slash": {
			segment: "root/org",
			valid:   false,
		},
		"trailing separator": {
			segment: "root:",
			valid:   false,
		},
		"leading separator": {
			segment: ":root",
			valid:   false,
		},
		"surrounding whitespace": {
			segment: " abc ",
			valid:   false,
		},
		"dot": {
			segment: ".",
			valid:   false,
		},
		"parent": {
			segment: "..",
			valid:   false,
		},
		"parent of a name": {
			segment: "abc:..",
			valid:   false,
		},
		"self of a name": {
			segment: "abc:.",
			valid:   false,
		},
		"parent inside a path": {
			segment: "root:org:..:other",
			valid:   false,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			_, valid := Parse(cas.segment)
			assert.Equal(t, cas.valid, valid)
		})
	}
}

func TestCluster(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		segment  string
		expected request.Cluster
		ok       bool
	}{
		"cluster wildcard": {
			segment:  "*",
			expected: request.Cluster{Wildcard: true},
			ok:       true,
		},
		"name": {
			segment:  "abc",
			expected: request.Cluster{Name: "abc"},
			ok:       true,
		},
		"system name": {
			segment:  "system:admin",
			expected: request.Cluster{Name: "system:admin"},
			ok:       true,
		},
		"workspace path": {
			segment: "root:org",
		},
		"invalid characters": {
			segment: "Bad!",
		},
		"empty": {
			segment: "",
		},
		// logicalcluster.Path.Name accepts it without validating.
		"parent": {
			segment: "..",
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			cluster, ok := Cluster(logicalcluster.NewPath(cas.segment))
			assert.Equal(t, cas.ok, ok)
			assert.Equal(t, cas.expected, cluster)
		})
	}
}
