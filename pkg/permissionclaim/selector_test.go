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

package permissionclaim

import (
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
)

func TestIntersect(t *testing.T) {
	t.Parallel()

	matchLabels := func(set map[string]string) apisv1alpha2.PermissionClaimSelector {
		return apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: set}}
	}
	all := apisv1alpha2.PermissionClaimSelector{MatchAll: true}
	hasTier := apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "tier", Operator: metav1.LabelSelectorOpExists}},
	}}

	cases := map[string]struct {
		a, b     apisv1alpha2.PermissionClaimSelector
		selected []labels.Set
		others   []labels.Set
	}{
		"both match all": {
			a:        all,
			b:        all,
			selected: []labels.Set{nil, {"env": "prod"}},
		},
		"one matches all": {
			a:        all,
			b:        matchLabels(map[string]string{"env": "prod"}),
			selected: []labels.Set{{"env": "prod"}},
			others:   []labels.Set{nil, {"env": "test"}},
		},
		"an empty selector matches all": {
			a:        matchLabels(nil),
			b:        matchLabels(map[string]string{"env": "prod"}),
			selected: []labels.Set{{"env": "prod"}},
			others:   []labels.Set{nil, {"env": "test"}},
		},
		"different labels": {
			a:        matchLabels(map[string]string{"env": "prod"}),
			b:        matchLabels(map[string]string{"team": "a"}),
			selected: []labels.Set{{"env": "prod", "team": "a"}},
			others:   []labels.Set{{"env": "prod"}, {"team": "a"}},
		},
		"contradicting labels": {
			a:      matchLabels(map[string]string{"env": "prod"}),
			b:      matchLabels(map[string]string{"env": "test"}),
			others: []labels.Set{nil, {"env": "prod"}, {"env": "test"}},
		},
		"labels and expressions": {
			a:        matchLabels(map[string]string{"env": "prod"}),
			b:        hasTier,
			selected: []labels.Set{{"env": "prod", "tier": "x"}},
			others:   []labels.Set{{"env": "prod"}, {"tier": "x"}},
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			for _, selector := range []apisv1alpha2.PermissionClaimSelector{Intersect(cas.a, cas.b), Intersect(cas.b, cas.a)} {
				for _, set := range cas.selected {
					require.True(t, AsSelector(selector).Matches(set), "%v must be selected", set)
				}
				for _, set := range cas.others {
					require.False(t, AsSelector(selector).Matches(set), "%v must not be selected", set)
				}
			}
		})
	}
}
