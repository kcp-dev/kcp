/*
Copyright 2022 The kcp Authors.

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

package permissionclaimlabel

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	kcpcache "github.com/kcp-dev/apimachinery/v2/pkg/cache"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	apisv1alpha2listers "github.com/kcp-dev/sdk/client/listers/apis/v1alpha2"
)

func TestClaimSetKeys(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		claim apisv1alpha2.PermissionClaim
		key   string
	}{
		"core gr": {
			claim: apisv1alpha2.PermissionClaim{
				GroupResource: apisv1alpha2.GroupResource{
					Group:    "",
					Resource: "configmaps",
				},
				IdentityHash: "",
			},
			key: "configmaps//",
		},
		"non-core built-in gr": {
			claim: apisv1alpha2.PermissionClaim{
				GroupResource: apisv1alpha2.GroupResource{
					Group:    "rbac.authorization.k8s.io",
					Resource: "roles",
				},
				IdentityHash: "",
			},
			key: "roles/rbac.authorization.k8s.io/",
		},
		"3rd party gr + hash": {
			claim: apisv1alpha2.PermissionClaim{
				GroupResource: apisv1alpha2.GroupResource{
					Group:    "apis.kcp.io",
					Resource: "apibindings",
				},
				IdentityHash: "hash",
			},
			key: "apibindings/apis.kcp.io/hash",
		},
	}

	for testName, tc := range tests {
		t.Run(testName, func(t *testing.T) {
			t.Parallel()
			encoded := setKeyForClaim(tc.claim)
			require.Equal(t, tc.key, encoded)

			decoded := claimFromSetKey(tc.key)
			require.Empty(t, cmp.Diff(tc.claim, decoded))
		})
	}
}

func TestSelectorChangeDetection(t *testing.T) {
	t.Parallel()
	baseClaim := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{
			Group:    "",
			Resource: "secrets",
		},
		IdentityHash: "test-hash",
	}
	key := setKeyForClaim(baseClaim)

	tests := map[string]struct {
		acceptedSelector apisv1alpha2.PermissionClaimSelector
		appliedSelector  apisv1alpha2.PermissionClaimSelector
		shouldDetect     bool
	}{
		"matchAll to matchLabels should be detected": {
			acceptedSelector: apisv1alpha2.PermissionClaimSelector{
				MatchAll: false,
				LabelSelector: metav1.LabelSelector{
					MatchLabels: map[string]string{
						"foo": "bar",
					},
				},
			},
			appliedSelector: apisv1alpha2.PermissionClaimSelector{
				MatchAll: true,
			},
			shouldDetect: true,
		},
		"same selector should not be detected": {
			acceptedSelector: apisv1alpha2.PermissionClaimSelector{
				MatchAll: false,
				LabelSelector: metav1.LabelSelector{
					MatchLabels: map[string]string{
						"foo": "bar",
					},
				},
			},
			appliedSelector: apisv1alpha2.PermissionClaimSelector{
				MatchAll: false,
				LabelSelector: metav1.LabelSelector{
					MatchLabels: map[string]string{
						"foo": "bar",
					},
				},
			},
			shouldDetect: false,
		},
	}

	for testName, tc := range tests {
		t.Run(testName, func(t *testing.T) {
			t.Parallel()
			expectedClaims := sets.New(key)
			acceptedClaims := sets.New(key)
			appliedClaims := sets.New(key)
			acceptedClaimsMap := map[string]apisv1alpha2.ScopedPermissionClaim{
				key: {
					PermissionClaim: baseClaim,
					Selector:        tc.acceptedSelector,
				},
			}
			appliedClaimsMap := map[string]apisv1alpha2.ScopedPermissionClaim{
				key: {
					PermissionClaim: baseClaim,
					Selector:        tc.appliedSelector,
				},
			}

			selectorChanges := detectSelectorChanges(
				expectedClaims, acceptedClaims, appliedClaims,
				acceptedClaimsMap, appliedClaimsMap,
				klog.Background(),
			)

			if tc.shouldDetect {
				require.True(t, selectorChanges.Has(key), "Expected selector change to be detected")
			} else {
				require.False(t, selectorChanges.Has(key), "Expected no selector change to be detected")
			}
		})
	}
}

func TestDetectClaimMismatches(t *testing.T) {
	t.Parallel()
	baseClaim := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{
			Group:    "",
			Resource: "secrets",
		},
		IdentityHash: "test-hash",
		Verbs:        []string{"get", "list", "watch"},
	}
	key := setKeyForClaim(baseClaim)

	tests := map[string]struct {
		acceptedVerbs          []string
		exportedVerbs          []string
		acceptedSelector       apisv1alpha2.PermissionClaimSelector
		defaultSelector        *apisv1alpha2.PermissionClaimSelector
		expectVerbMismatch     bool
		expectSelectorMismatch bool
	}{
		"same verbs, no default selector - no mismatch": {
			acceptedVerbs:          []string{"get", "list", "watch"},
			exportedVerbs:          []string{"get", "list", "watch"},
			acceptedSelector:       apisv1alpha2.PermissionClaimSelector{MatchAll: true},
			defaultSelector:        nil,
			expectVerbMismatch:     false,
			expectSelectorMismatch: false,
		},
		"different verbs - verb mismatch": {
			acceptedVerbs:          []string{"get", "list"},
			exportedVerbs:          []string{"get", "list", "watch"},
			acceptedSelector:       apisv1alpha2.PermissionClaimSelector{MatchAll: true},
			defaultSelector:        nil,
			expectVerbMismatch:     true,
			expectSelectorMismatch: false,
		},
		"wildcard accepted - no verb mismatch": {
			acceptedVerbs:          []string{"*"},
			exportedVerbs:          []string{"get", "list", "watch"},
			acceptedSelector:       apisv1alpha2.PermissionClaimSelector{MatchAll: true},
			defaultSelector:        nil,
			expectVerbMismatch:     false,
			expectSelectorMismatch: false,
		},
		"wildcard exported - no verb mismatch": {
			acceptedVerbs:          []string{"get", "list"},
			exportedVerbs:          []string{"*"},
			acceptedSelector:       apisv1alpha2.PermissionClaimSelector{MatchAll: true},
			defaultSelector:        nil,
			expectVerbMismatch:     false,
			expectSelectorMismatch: false,
		},
		"selector differs from defaultSelector - selector mismatch": {
			acceptedVerbs: []string{"get", "list", "watch"},
			exportedVerbs: []string{"get", "list", "watch"},
			acceptedSelector: apisv1alpha2.PermissionClaimSelector{
				MatchAll: false,
				LabelSelector: metav1.LabelSelector{
					MatchLabels: map[string]string{"foo": "bar"},
				},
			},
			defaultSelector: &apisv1alpha2.PermissionClaimSelector{
				MatchAll: true,
			},
			expectVerbMismatch:     false,
			expectSelectorMismatch: true,
		},
		"selector matches defaultSelector - no mismatch": {
			acceptedVerbs: []string{"get", "list", "watch"},
			exportedVerbs: []string{"get", "list", "watch"},
			acceptedSelector: apisv1alpha2.PermissionClaimSelector{
				MatchAll: true,
			},
			defaultSelector: &apisv1alpha2.PermissionClaimSelector{
				MatchAll: true,
			},
			expectVerbMismatch:     false,
			expectSelectorMismatch: false,
		},
		"both verb and selector mismatch": {
			acceptedVerbs: []string{"get"},
			exportedVerbs: []string{"get", "list", "watch"},
			acceptedSelector: apisv1alpha2.PermissionClaimSelector{
				MatchAll: false,
				LabelSelector: metav1.LabelSelector{
					MatchLabels: map[string]string{"foo": "bar"},
				},
			},
			defaultSelector: &apisv1alpha2.PermissionClaimSelector{
				MatchAll: true,
			},
			expectVerbMismatch:     true,
			expectSelectorMismatch: true,
		},
	}

	for testName, tc := range tests {
		t.Run(testName, func(t *testing.T) {
			t.Parallel()
			expectedClaims := sets.New(key)

			acceptedClaim := baseClaim
			acceptedClaim.Verbs = tc.acceptedVerbs
			acceptedClaimsMap := map[string]apisv1alpha2.ScopedPermissionClaim{
				key: {
					PermissionClaim: acceptedClaim,
					Selector:        tc.acceptedSelector,
				},
			}

			exportedClaim := baseClaim
			exportedClaim.Verbs = tc.exportedVerbs
			exportedClaim.DefaultSelector = tc.defaultSelector
			exportedClaimsMap := map[string]apisv1alpha2.PermissionClaim{
				key: exportedClaim,
			}

			mismatches := detectClaimMismatches(
				expectedClaims,
				acceptedClaimsMap,
				exportedClaimsMap,
				klog.Background(),
			)

			if tc.expectVerbMismatch || tc.expectSelectorMismatch {
				require.Len(t, mismatches, 1, "Expected exactly one mismatch")
				require.Equal(t, tc.expectVerbMismatch, mismatches[0].verbMismatch, "Verb mismatch expectation mismatch")
				require.Equal(t, tc.expectSelectorMismatch, mismatches[0].selectorMismatch, "Selector mismatch expectation mismatch")
			} else {
				require.Empty(t, mismatches, "Expected no mismatches")
			}
		})
	}
}

func TestClaimedResourceServed(t *testing.T) {
	t.Parallel()

	consumer := logicalcluster.Name("consumer")
	newBinding := func(name string, bound ...apisv1alpha2.BoundAPIResource) *apisv1alpha2.APIBinding {
		return &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Annotations: map[string]string{logicalcluster.AnnotationKey: consumer.String()},
			},
			Status: apisv1alpha2.APIBindingStatus{BoundResources: bound},
		}
	}
	cowboys := apisv1alpha2.BoundAPIResource{Group: "wildwest.dev", Resource: "cowboys"}

	tests := map[string]struct {
		claim    apisv1alpha2.PermissionClaim
		bindings []*apisv1alpha2.APIBinding
		want     bool
	}{
		"built-in resources are always served": {
			claim: apisv1alpha2.PermissionClaim{GroupResource: apisv1alpha2.GroupResource{Resource: "secrets"}},
			want:  true,
		},
		"identity claim served through a binding in the workspace": {
			claim:    apisv1alpha2.PermissionClaim{GroupResource: apisv1alpha2.GroupResource{Group: "wildwest.dev", Resource: "cowboys"}, IdentityHash: "abc"},
			bindings: []*apisv1alpha2.APIBinding{newBinding("other"), newBinding("wildwest", cowboys)},
			want:     true,
		},
		"identity claim with no binding serving it": {
			claim:    apisv1alpha2.PermissionClaim{GroupResource: apisv1alpha2.GroupResource{Group: "wildwest.dev", Resource: "cowboys"}, IdentityHash: "abc"},
			bindings: []*apisv1alpha2.APIBinding{newBinding("other"), newBinding("sheriffs", apisv1alpha2.BoundAPIResource{Group: "wildwest.dev", Resource: "sheriffs"})},
			want:     false,
		},
		"binding in another workspace does not count": {
			claim: apisv1alpha2.PermissionClaim{GroupResource: apisv1alpha2.GroupResource{Group: "wildwest.dev", Resource: "cowboys"}, IdentityHash: "abc"},
			bindings: []*apisv1alpha2.APIBinding{func() *apisv1alpha2.APIBinding {
				b := newBinding("wildwest", cowboys)
				b.Annotations[logicalcluster.AnnotationKey] = "elsewhere"
				return b
			}()},
			want: false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			indexer := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{kcpcache.ClusterIndexName: kcpcache.ClusterIndexFunc})
			for _, b := range tc.bindings {
				require.NoError(t, indexer.Add(b))
			}
			c := &controller{apiBindingsLister: apisv1alpha2listers.NewAPIBindingClusterLister(indexer)}
			require.Equal(t, tc.want, c.claimedResourceServed(consumer, tc.claim))
		})
	}
}

func TestDetectReadChanges(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		applied, allowed []string
		changed          bool
	}{
		"unchanged":                   {applied: []string{"list", "watch"}, allowed: []string{"list", "watch"}},
		"wildcard to list and watch":  {applied: []string{"*"}, allowed: []string{"list", "watch"}},
		"verb which does not read":    {applied: []string{"list", "watch"}, allowed: []string{"create", "list", "watch"}},
		"watch removed":               {applied: []string{"list", "watch"}, allowed: []string{"list"}, changed: true},
		"list added":                  {applied: []string{"watch"}, allowed: []string{"list", "watch"}, changed: true},
		"wildcard to create":          {applied: []string{"*"}, allowed: []string{"create"}, changed: true},
		"claim which was not applied": {allowed: []string{"list"}},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			claims := func(verbs []string) map[string]apisv1alpha2.ScopedPermissionClaim {
				if verbs == nil {
					return nil
				}
				return map[string]apisv1alpha2.ScopedPermissionClaim{"claim": {PermissionClaim: apisv1alpha2.PermissionClaim{Verbs: verbs}}}
			}
			require.Equal(t, cas.changed, detectReadChanges(claims(cas.allowed), claims(cas.applied)).Has("claim"))
		})
	}
}
