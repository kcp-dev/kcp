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

package authorizer

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/tools/cache"
	featuregatetesting "k8s.io/component-base/featuregate/testing"

	kcpcache "github.com/kcp-dev/apimachinery/v2/pkg/cache"
	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/sdk/apis/apis"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	conditionsv1alpha1 "github.com/kcp-dev/sdk/apis/third_party/conditions/apis/conditions/v1alpha1"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"

	kcpfeatures "github.com/kcp-dev/kcp/pkg/features"
	"github.com/kcp-dev/kcp/pkg/indexers"
	"github.com/kcp-dev/kcp/pkg/permissionclaim"
)

const (
	mppClaimingCluster = "claimingws"
	mppClaimingExport  = "fooExport"
	mppIdentityA       = "aaaa"
	mppIdentityB       = "bbbb"
)

var (
	mppConsumerA = logicalcluster.Name("consumera")
	mppConsumerB = logicalcluster.Name("consumerb")
	mppProducerA = logicalcluster.Name("producera")
	mppProducerB = logicalcluster.Name("producerb")
	mppImpostor  = logicalcluster.Name("impostor")
)

func mppClaimingAPIExport() *apisv1alpha2.APIExport {
	return &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{
			Name:        mppClaimingExport,
			Annotations: map[string]string{logicalcluster.AnnotationKey: mppClaimingCluster},
		},
		Spec: apisv1alpha2.APIExportSpec{
			PermissionClaims: []apisv1alpha2.PermissionClaim{
				{GroupResource: apisv1alpha2.GroupResource{Group: "", Resource: "configmaps"}, Verbs: []string{"*"}},
				{GroupResource: apisv1alpha2.GroupResource{Group: "apis.kcp.io", Resource: "apibindings"}, Verbs: []string{"*"}},
				// a stored identity hash is ignored with the gate on.
				{GroupResource: apisv1alpha2.GroupResource{Group: "wildwest.dev", Resource: "cowboys"}, IdentityHash: "stale-hash", Verbs: []string{"*"}},
			},
		},
	}
}

func mppBinding(cluster logicalcluster.Name, name, exportPath, exportName string, claim bool, boundIdentity string) *apisv1alpha2.APIBinding {
	b := &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{logicalcluster.AnnotationKey: cluster.String()},
		},
		Spec: apisv1alpha2.APIBindingSpec{
			Reference: apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Path: exportPath, Name: exportName}},
		},
	}
	if claim {
		b.Spec.PermissionClaims = []apisv1alpha2.AcceptablePermissionClaim{{
			ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
				PermissionClaim: apisv1alpha2.PermissionClaim{
					GroupResource: apisv1alpha2.GroupResource{Group: "wildwest.dev", Resource: "cowboys"},
					Verbs:         []string{"*"},
				},
				Selector: apisv1alpha2.PermissionClaimSelector{MatchAll: true},
			},
			State: apisv1alpha2.ClaimAccepted,
		}}
	}
	if boundIdentity != "" {
		b.Status.BoundResources = []apisv1alpha2.BoundAPIResource{{
			Group:    "wildwest.dev",
			Resource: "cowboys",
			Schema:   apisv1alpha2.BoundAPIResourceSchema{Name: "cowboys.wildwest.dev", UID: "uid-" + boundIdentity, IdentityHash: boundIdentity},
		}}
	}
	return b
}

func mppProducer(cluster logicalcluster.Name, identity string, valid bool, mpp bool) *apisv1alpha2.APIExport {
	status := corev1.ConditionFalse
	if valid {
		status = corev1.ConditionTrue
	}
	e := &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "cowboys",
			Annotations: map[string]string{logicalcluster.AnnotationKey: cluster.String()},
		},
		Status: apisv1alpha2.APIExportStatus{
			IdentityHash: identity,
			Conditions:   conditionsv1alpha1.Conditions{{Type: apisv1alpha2.APIExportIdentityValid, Status: status}},
		},
	}
	if mpp {
		e.Spec.MaximalPermissionPolicy = &apisv1alpha2.MaximalPermissionPolicy{Local: &apisv1alpha2.LocalAPIExportPolicy{}}
	}
	return e
}

// fakeRBAC answers both the producer `claim` checks and the maximal
// permission policy checks, per producer cluster, and records every check.
type fakeRBAC struct {
	claimGrants map[logicalcluster.Name]sets.Set[string] // "resource[/sub]"
	mppAllows   map[logicalcluster.Name]bool

	mu     sync.Mutex
	claims []authorizer.Attributes
	mpps   []logicalcluster.Name
}

func (f *fakeRBAC) claimAuthorizer(cluster logicalcluster.Name) (authorizer.Authorizer, error) {
	return authorizer.AuthorizerFunc(func(_ context.Context, attr authorizer.Attributes) (authorizer.Decision, string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.claims = append(f.claims, attr)
		res := attr.GetResource()
		if attr.GetSubresource() != "" {
			res += "/" + attr.GetSubresource()
		}
		if attr.GetVerb() == permissionclaim.ClaimVerb && f.claimGrants[cluster].Has(res) {
			return authorizer.DecisionAllow, "", nil
		}
		return authorizer.DecisionNoOpinion, "no claim grant", nil
	}), nil
}

func (f *fakeRBAC) mppAuthorizer(cluster logicalcluster.Name) (authorizer.Authorizer, error) {
	return authorizer.AuthorizerFunc(func(_ context.Context, attr authorizer.Attributes) (authorizer.Decision, string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.mpps = append(f.mpps, cluster)
		if attr.GetVerb() == permissionclaim.ClaimVerb {
			panic("claim verb must not reach the maximal permission policy check")
		}
		if f.mppAllows[cluster] {
			return authorizer.DecisionAllow, "", nil
		}
		return authorizer.DecisionNoOpinion, "access denied", nil
	}), nil
}

func newMPPTestFilter(t *testing.T, rbac *fakeRBAC) *permissionclaim.ClaimFilter {
	t.Helper()

	bindingIndexer := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{})
	exportIndexer := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{})
	filter := permissionclaim.NewClaimFilterFromIndexers(bindingIndexer, exportIndexer, permissionclaim.NewProducerAllowsFromAuthorizers(rbac.claimAuthorizer))

	for _, b := range []*apisv1alpha2.APIBinding{
		mppBinding(mppConsumerA, "claiming", mppClaimingCluster, mppClaimingExport, true, ""),
		mppBinding(mppConsumerA, "cowboys", "root:producera", "cowboys", false, mppIdentityA),
		mppBinding(mppConsumerB, "claiming", mppClaimingCluster, mppClaimingExport, true, ""),
		mppBinding(mppConsumerB, "cowboys", "root:producerb", "cowboys", false, mppIdentityB),
	} {
		require.NoError(t, bindingIndexer.Add(b))
	}
	for _, e := range []*apisv1alpha2.APIExport{
		mppProducer(mppProducerA, mppIdentityA, true, true),
		mppProducer(mppProducerB, mppIdentityB, true, true),
		// impostor reusing identity A without a valid identity: never counts.
		mppProducer(mppImpostor, mppIdentityA, false, true),
	} {
		require.NoError(t, exportIndexer.Add(e))
	}
	// sanity: the filter's index is there.
	_, err := exportIndexer.ByIndex(indexers.APIExportByIdentity, mppIdentityA)
	require.NoError(t, err)
	return filter
}

// TestMaximalPermissionPolicyAuthorizerIdentityAgnostic covers the
// IdentityAgnosticPermissionClaims mode. It flips a process-wide feature gate,
// so it must not run in parallel with other top-level tests.
//
//nolint:paralleltest // flips the process-global IdentityAgnosticPermissionClaims feature gate
func TestMaximalPermissionPolicyAuthorizerIdentityAgnostic(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultMutableFeatureGate, kcpfeatures.IdentityAgnosticPermissionClaims, true)

	cowboysGet := func(sub string) *authorizer.AttributesRecord {
		return &authorizer.AttributesRecord{
			User:            &user.DefaultInfo{Name: "controller"},
			Verb:            "get",
			APIGroup:        "wildwest.dev",
			Resource:        "cowboys",
			Subresource:     sub,
			ResourceRequest: true,
		}
	}

	for _, tc := range []struct {
		name         string
		attr         authorizer.Attributes
		apidomainKey string
		cluster      genericapirequest.Cluster
		claimGrants  map[logicalcluster.Name]sets.Set[string]
		mppAllows    map[logicalcluster.Name]bool

		expectedErr      string
		expectedDecision authorizer.Decision
		expectedReason   string
		expectNoClaimSAR bool
		expectedMPPs     []logicalcluster.Name
	}{
		{
			name:             "invalid domain key",
			attr:             &authorizer.AttributesRecord{User: &user.DefaultInfo{}},
			apidomainKey:     "",
			expectedDecision: authorizer.DecisionNoOpinion,
			expectedErr:      "invalid API domain key",
			expectNoClaimSAR: true,
		},
		{
			name:             "unclaimed resource",
			attr:             &authorizer.AttributesRecord{User: &user.DefaultInfo{}, APIGroup: "other.dev", Resource: "others"},
			cluster:          genericapirequest.Cluster{Name: mppConsumerA},
			expectedDecision: authorizer.DecisionAllow,
			expectedReason:   `unclaimed resource in API export: "fooExport", workspace :"claimingws"`,
			expectNoClaimSAR: true,
		},
		{
			name:             "built-in claim is unaffected, no claim check",
			attr:             &authorizer.AttributesRecord{User: &user.DefaultInfo{}, Verb: "get", Resource: "configmaps", ResourceRequest: true},
			cluster:          genericapirequest.Cluster{Name: mppConsumerA},
			expectedDecision: authorizer.DecisionAllow,
			expectedReason:   `unclaimable resource, built-in or apis.kcp.io claim in API export: "fooExport", workspace :"claimingws"`,
			expectNoClaimSAR: true,
		},
		{
			name:             "apis.kcp.io claim is unaffected, no claim check",
			attr:             &authorizer.AttributesRecord{User: &user.DefaultInfo{}, Verb: "get", APIGroup: "apis.kcp.io", Resource: "apibindings", ResourceRequest: true},
			cluster:          genericapirequest.Cluster{Wildcard: true},
			expectedDecision: authorizer.DecisionAllow,
			expectedReason:   `unclaimable resource, built-in or apis.kcp.io claim in API export: "fooExport", workspace :"claimingws"`,
			expectNoClaimSAR: true,
		},
		{
			name:             "per-cluster: producer does not grant claim -> deny",
			attr:             cowboysGet(""),
			cluster:          genericapirequest.Cluster{Name: mppConsumerA},
			claimGrants:      map[logicalcluster.Name]sets.Set[string]{mppProducerB: sets.New("cowboys"), mppImpostor: sets.New("cowboys")},
			mppAllows:        map[logicalcluster.Name]bool{mppProducerA: true, mppProducerB: true},
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   `no producer of claimed resource "cowboys.wildwest.dev" grants verb "claim" for cowboys.wildwest.dev to the user`,
		},
		{
			name:             "per-cluster: no binding serves the resource -> deny",
			attr:             cowboysGet(""),
			cluster:          genericapirequest.Cluster{Name: "nobodyhome"},
			claimGrants:      map[logicalcluster.Name]sets.Set[string]{mppProducerA: sets.New("cowboys")},
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   `no APIBinding providing claimed resource "cowboys.wildwest.dev" found in workspace "nobodyhome"`,
			expectNoClaimSAR: true,
		},
		{
			name:             "per-cluster: producer grants claim, maximal permission policy allows",
			attr:             cowboysGet(""),
			cluster:          genericapirequest.Cluster{Name: mppConsumerA},
			claimGrants:      map[logicalcluster.Name]sets.Set[string]{mppProducerA: sets.New("cowboys")},
			mppAllows:        map[logicalcluster.Name]bool{mppProducerA: true},
			expectedDecision: authorizer.DecisionAllow,
			expectedReason:   "all claimed API exports granted access",
			expectedMPPs:     []logicalcluster.Name{mppProducerA},
		},
		{
			name:             "per-cluster: producer grants claim, maximal permission policy denies",
			attr:             cowboysGet(""),
			cluster:          genericapirequest.Cluster{Name: mppConsumerA},
			claimGrants:      map[logicalcluster.Name]sets.Set[string]{mppProducerA: sets.New("cowboys")},
			expectedDecision: authorizer.DecisionNoOpinion,
			expectedReason:   `API export: "cowboys", workspace: "producera" RBAC decision: access denied`,
			expectedMPPs:     []logicalcluster.Name{mppProducerA},
		},
		{
			name:             "per-cluster: status needs its own claim grant",
			attr:             cowboysGet("status"),
			cluster:          genericapirequest.Cluster{Name: mppConsumerA},
			claimGrants:      map[logicalcluster.Name]sets.Set[string]{mppProducerA: sets.New("cowboys")},
			mppAllows:        map[logicalcluster.Name]bool{mppProducerA: true},
			expectedDecision: authorizer.DecisionDeny,
			expectedReason:   `no producer of claimed resource "cowboys.wildwest.dev" grants verb "claim" for cowboys/status.wildwest.dev to the user`,
		},
		{
			name:             "per-cluster: status granted explicitly",
			attr:             cowboysGet("status"),
			cluster:          genericapirequest.Cluster{Name: mppConsumerA},
			claimGrants:      map[logicalcluster.Name]sets.Set[string]{mppProducerA: sets.New("cowboys/status")},
			mppAllows:        map[logicalcluster.Name]bool{mppProducerA: true},
			expectedDecision: authorizer.DecisionAllow,
			expectedReason:   "all claimed API exports granted access",
			expectedMPPs:     []logicalcluster.Name{mppProducerA},
		},
		{
			// producer B's policy would deny: it must not be consulted because B
			// does not grant claim, so its identity is filtered out.
			name:             "wildcard: two producers, one grants -> allow, policy of the granting one only",
			attr:             cowboysGet(""),
			cluster:          genericapirequest.Cluster{Wildcard: true},
			claimGrants:      map[logicalcluster.Name]sets.Set[string]{mppProducerA: sets.New("cowboys")},
			mppAllows:        map[logicalcluster.Name]bool{mppProducerA: true},
			expectedDecision: authorizer.DecisionAllow,
			expectedReason:   "all claimed API exports granted access",
			expectedMPPs:     []logicalcluster.Name{mppProducerA},
		},
		{
			name:             "wildcard: empty filtered set -> allow, serving nothing",
			attr:             cowboysGet(""),
			cluster:          genericapirequest.Cluster{Wildcard: true},
			expectedDecision: authorizer.DecisionAllow,
			expectedReason:   `no producer of claimed resource "cowboys.wildwest.dev" grants "claim" on this shard, serving nothing`,
		},
		{
			name:             "wildcard: both grant, all policies must allow",
			attr:             cowboysGet(""),
			cluster:          genericapirequest.Cluster{Wildcard: true},
			claimGrants:      map[logicalcluster.Name]sets.Set[string]{mppProducerA: sets.New("cowboys"), mppProducerB: sets.New("cowboys")},
			mppAllows:        map[logicalcluster.Name]bool{mppProducerA: true},
			expectedDecision: authorizer.DecisionNoOpinion,
			expectedReason:   `API export: "cowboys", workspace: "producerb" RBAC decision: access denied`,
			expectedMPPs:     []logicalcluster.Name{mppProducerA, mppProducerB},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rbac := &fakeRBAC{claimGrants: tc.claimGrants, mppAllows: tc.mppAllows}
			filter := newMPPTestFilter(t, rbac)

			apidomainKey := tc.apidomainKey
			if apidomainKey == "" && tc.expectedErr == "" {
				apidomainKey = mppClaimingCluster + "/" + mppClaimingExport
			}
			ctx := dynamiccontext.WithAPIDomainKey(context.Background(), dynamiccontext.APIDomainKey(apidomainKey))
			ctx = genericapirequest.WithCluster(ctx, tc.cluster)

			auth := &maximalPermissionAuthorizer{
				getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
					require.Equal(t, mppClaimingCluster, clusterName)
					require.Equal(t, mppClaimingExport, apiExportName)
					return mppClaimingAPIExport(), nil
				},
				newDeepSARAuthorizer: rbac.mppAuthorizer,
				claimFilter:          filter,
				isBuiltIn:            func(gr apis.GroupResource) bool { return gr.GetGroup() == "" },
			}
			dec, reason, err := auth.Authorize(ctx, tc.attr)
			errString := ""
			if err != nil {
				errString = err.Error()
			}
			require.Equal(t, tc.expectedErr, errString)
			require.Equal(t, tc.expectedDecision, dec)
			require.Equal(t, tc.expectedReason, reason)

			if tc.expectNoClaimSAR {
				require.Empty(t, rbac.claims, "no claim check expected")
			}
			for _, attr := range rbac.claims {
				require.Equal(t, permissionclaim.ClaimVerb, attr.GetVerb())
				require.Equal(t, "apis.kcp.io:binding:controller", attr.GetUser().GetName())
				require.Equal(t, "wildwest.dev", attr.GetAPIGroup())
				require.Equal(t, "cowboys", attr.GetResource())
				require.Equal(t, tc.attr.GetSubresource(), attr.GetSubresource())
				require.Empty(t, attr.GetName())
				require.True(t, attr.IsResourceRequest())
			}
			require.ElementsMatch(t, tc.expectedMPPs, rbac.mpps)
		})
	}
}
