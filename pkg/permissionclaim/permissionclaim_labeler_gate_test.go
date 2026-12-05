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
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/apis/v1alpha2/permissionclaims"

	kcpfeatures "github.com/kcp-dev/kcp/pkg/features"
)

// TestLabelsForStoredIdentityHashByGate checks that a hash still stored on an
// accepted claim is part of the label with the gate off, and ignored with the
// gate on, so that the label agrees with the one the APIExport virtual
// workspace computes from the export's claim. Not parallel: it flips the gate.
//
//nolint:paralleltest // flips the process-global IdentityAgnosticPermissionClaims feature gate
func TestLabelsForStoredIdentityHashByGate(t *testing.T) {
	cowboys := schema.GroupResource{Group: "wildwest.dev", Resource: "cowboys"}
	stored := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{Group: cowboys.Group, Resource: cowboys.Resource},
		Verbs:         []string{"*"},
		IdentityHash:  "stale",
	}
	cleared := stored
	cleared.IdentityHash = ""

	export := &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "claimer",
			Annotations: map[string]string{logicalcluster.AnnotationKey: "provider"},
		},
		Spec: apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{stored}},
	}
	binding := &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "claimer",
			Annotations: map[string]string{logicalcluster.AnnotationKey: "consumer"},
		},
		Spec: apisv1alpha2.APIBindingSpec{
			Reference: apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Path: "root:provider", Name: "claimer"}},
			PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{{
				ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
					PermissionClaim: stored,
					Selector:        apisv1alpha2.PermissionClaimSelector{MatchAll: true},
				},
				State: apisv1alpha2.ClaimAccepted,
			}},
		},
	}

	withHashKey, withHashValue, err := permissionclaims.ToLabelKeyAndValue(logicalcluster.From(export), export.Name, stored)
	require.NoError(t, err)
	withoutHashKey, withoutHashValue, err := permissionclaims.ToLabelKeyAndValue(logicalcluster.From(export), export.Name, cleared)
	require.NoError(t, err)
	require.Equal(t, withHashKey, withoutHashKey, "the label key depends on the export only")
	require.NotEqual(t, withHashValue, withoutHashValue, "the hash must influence the legacy label value")

	//nolint:paralleltest // flips the process-global IdentityAgnosticPermissionClaims feature gate
	for name, tc := range map[string]struct {
		gate bool
		want map[string]string
	}{
		"gate off keeps the stored hash in the label": {gate: false, want: map[string]string{withHashKey: withHashValue}},
		"gate on ignores the stored hash":             {gate: true, want: map[string]string{withoutHashKey: withoutHashValue}},
	} {
		t.Run(name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultMutableFeatureGate, kcpfeatures.IdentityAgnosticPermissionClaims, tc.gate)

			l := &Labeler{
				listAPIBindingsAcceptingClaimedGroupResource: func(logicalcluster.Name, schema.GroupResource) ([]*apisv1alpha2.APIBinding, error) {
					return []*apisv1alpha2.APIBinding{binding}, nil
				},
				getAPIBinding: func(logicalcluster.Name, string) (*apisv1alpha2.APIBinding, error) { return binding, nil },
				getAPIExport:  func(logicalcluster.Path, string) (*apisv1alpha2.APIExport, error) { return export, nil },
			}

			got, err := l.LabelsFor(t.Context(), logicalcluster.Name("consumer"), cowboys, "woody", nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
