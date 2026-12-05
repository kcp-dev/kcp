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

package apireconciler

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/authentication/user"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/klog/v2/ktesting"

	kcpcache "github.com/kcp-dev/apimachinery/v2/pkg/cache"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/apis/v1alpha2/permissionclaims"
	conditionsv1alpha1 "github.com/kcp-dev/sdk/apis/third_party/conditions/apis/conditions/v1alpha1"
	kcpinformers "github.com/kcp-dev/sdk/client/informers/externalversions"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/apidefinition"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/forwardingregistry"

	kcpfeatures "github.com/kcp-dev/kcp/pkg/features"
	"github.com/kcp-dev/kcp/pkg/permissionclaim"
)

type fakeAPIDefinition struct {
	apidefinition.APIDefinition
	schema     *apisv1alpha1.APIResourceSchema
	identities forwardingregistry.IdentityHashesFunc
	labelReqs  labels.Requirements
}

func (d *fakeAPIDefinition) TearDown() {}

var cowboysV1 = schema.GroupVersionResource{Group: "wildwest.dev", Version: "v1", Resource: "cowboys"}

func cowboysSchema(cluster logicalcluster.Name, uid string) *apisv1alpha1.APIResourceSchema {
	return &apisv1alpha1.APIResourceSchema{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "v1.cowboys.wildwest.dev",
			UID:         types.UID(uid),
			Annotations: map[string]string{logicalcluster.AnnotationKey: cluster.String()},
		},
		Spec: apisv1alpha1.APIResourceSchemaSpec{
			Group: "wildwest.dev",
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "cowboys", Singular: "cowboy", Kind: "Cowboy", ListKind: "CowboyList"},
			Scope: "Namespaced",
			Versions: []apisv1alpha1.APIResourceVersion{{
				Name:    "v1",
				Served:  true,
				Storage: true,
			}},
		},
	}
}

func producerExport(cluster logicalcluster.Name, identity string, created time.Time) *apisv1alpha2.APIExport {
	return &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "cowboys",
			CreationTimestamp: metav1.NewTime(created),
			Annotations:       map[string]string{logicalcluster.AnnotationKey: cluster.String()},
		},
		Spec: apisv1alpha2.APIExportSpec{
			Resources: []apisv1alpha2.ResourceSchema{{
				Name:    "cowboys",
				Group:   "wildwest.dev",
				Schema:  "v1.cowboys.wildwest.dev",
				Storage: apisv1alpha2.ResourceSchemaStorage{CRD: &apisv1alpha2.ResourceSchemaStorageCRD{}},
			}},
		},
		Status: apisv1alpha2.APIExportStatus{
			IdentityHash: identity,
			Conditions:   conditionsv1alpha1.Conditions{{Type: apisv1alpha2.APIExportIdentityValid, Status: corev1.ConditionTrue}},
		},
	}
}

func claimingExport() *apisv1alpha2.APIExport {
	return &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "claimer",
			Annotations: map[string]string{logicalcluster.AnnotationKey: "claimingws"},
		},
		Spec: apisv1alpha2.APIExportSpec{
			PermissionClaims: []apisv1alpha2.PermissionClaim{
				// the stored identity hash is ignored when the gate is on and
				// names the producer when it is off.
				{GroupResource: apisv1alpha2.GroupResource{Group: "wildwest.dev", Resource: "cowboys"}, IdentityHash: "id-old", Verbs: []string{"*"}},
				{GroupResource: apisv1alpha2.GroupResource{Group: "", Resource: "configmaps"}, Verbs: []string{"*"}},
			},
		},
		Status: apisv1alpha2.APIExportStatus{IdentityHash: "claimer-id"},
	}
}

func binding(cluster logicalcluster.Name, name, exportPath, exportName string, acceptCowboys bool, boundIdentity string) *apisv1alpha2.APIBinding {
	b := &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{logicalcluster.AnnotationKey: cluster.String()},
		},
		Spec: apisv1alpha2.APIBindingSpec{
			Reference: apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Path: exportPath, Name: exportName}},
		},
	}
	if acceptCowboys {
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
			Schema:   apisv1alpha2.BoundAPIResourceSchema{Name: "v1.cowboys.wildwest.dev", UID: "uid-" + boundIdentity, IdentityHash: boundIdentity},
		}}
	}
	return b
}

type claimTestEnv struct {
	c        *APIReconciler
	factory  kcpinformers.SharedInformerFactory
	grantsTo sets.Set[string] // producer clusters granting claim
}

func newClaimTestEnv(t *testing.T) *claimTestEnv {
	t.Helper()
	env := &claimTestEnv{grantsTo: sets.New[string]()}
	env.factory = kcpinformers.NewSharedInformerFactory(nil, 0)
	exports := env.factory.Apis().V1alpha2().APIExports()
	schemas := env.factory.Apis().V1alpha1().APIResourceSchemas()
	bindings := env.factory.Apis().V1alpha2().APIBindings()

	filter := permissionclaim.NewClaimFilterFromIndexers(bindings.Informer().GetIndexer(), exports.Informer().GetIndexer(),
		func(_ context.Context, producer *apisv1alpha2.APIExport, _ schema.GroupResource, _ string, _ user.Info) (bool, error) {
			return env.grantsTo.Has(logicalcluster.From(producer).String()), nil
		})

	c, err := NewAPIReconciler(nil, schemas, exports, bindings, filter,
		func(s *apisv1alpha1.APIResourceSchema, _ string, identities forwardingregistry.IdentityHashesFunc, reqs labels.Requirements) (apidefinition.APIDefinition, error) {
			return &fakeAPIDefinition{schema: s, identities: identities, labelReqs: reqs}, nil
		},
		func(context.Context, string, logicalcluster.Name, string) (apidefinition.APIDefinition, error) {
			return &fakeAPIDefinition{}, nil
		},
	)
	require.NoError(t, err)
	t.Cleanup(c.queue.ShutDown)
	env.c = c
	return env
}

func (env *claimTestEnv) reconcile(t *testing.T) apidefinition.APIDefinitionSet {
	t.Helper()
	export := claimingExport()
	key := dynamiccontext.APIDomainKey("claimingws/claimer")
	require.NoError(t, env.c.reconcile(context.Background(), export, key))
	env.c.mutex.RLock()
	defer env.c.mutex.RUnlock()
	return env.c.apiSets[key]
}

func wildcardCtx() context.Context {
	ctx := genericapirequest.WithUser(context.Background(), &user.DefaultInfo{Name: "controller"})
	return genericapirequest.WithCluster(ctx, genericapirequest.Cluster{Wildcard: true})
}

// Flips a process-wide feature gate: not parallel.
//
//nolint:paralleltest // flips the process-global IdentityAgnosticPermissionClaims feature gate
func TestReconcileIdentityAgnosticClaim(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultMutableFeatureGate, kcpfeatures.IdentityAgnosticPermissionClaims, true)
	env := newClaimTestEnv(t)
	exportIndexer := env.factory.Apis().V1alpha2().APIExports().Informer().GetIndexer()
	schemaIndexer := env.factory.Apis().V1alpha1().APIResourceSchemas().Informer().GetIndexer()
	bindingIndexer := env.factory.Apis().V1alpha2().APIBindings().Informer().GetIndexer()
	require.NoError(t, exportIndexer.Add(claimingExport()))

	// 1. nobody exports cowboys anywhere: not served; built-in claim served without identity.
	set := env.reconcile(t)
	require.NotContains(t, set, cowboysV1)
	cm, ok := set[schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}]
	require.True(t, ok, "built-in claim must be served")
	require.Nil(t, cm.(apiResourceSchemaApiDefinition).APIDefinition.(*fakeAPIDefinition).identities, "built-in claims carry no identity")

	// 2. a producer exists somewhere, no consumer on this shard: served with the
	// fallback (oldest) producer's schema, serving nothing.
	now := time.Now()
	require.NoError(t, schemaIndexer.Add(cowboysSchema("producerold", "uid-old")))
	require.NoError(t, exportIndexer.Add(producerExport("producerold", "id-old", now.Add(-time.Hour))))
	require.NoError(t, schemaIndexer.Add(cowboysSchema("producernew", "uid-new")))
	require.NoError(t, exportIndexer.Add(producerExport("producernew", "id-new", now)))

	set = env.reconcile(t)
	def, ok := set[cowboysV1]
	require.True(t, ok, "claimed resource must be served on every shard once some producer exports it")
	fake := def.(apiResourceSchemaApiDefinition).APIDefinition.(*fakeAPIDefinition)
	require.Equal(t, types.UID("uid-old"), fake.schema.UID)
	require.NotNil(t, fake.identities)
	require.Empty(t, fake.identities(wildcardCtx()), "no consumer resolves the claim: nothing to serve")

	// 3. a consumer binds the claiming export and the newer producer: the
	// resolved producer's schema wins, and the identity becomes visible once
	// the producer grants claim.
	require.NoError(t, bindingIndexer.Add(binding("consumer", "claimer", "claimingws", "claimer", true, "")))
	require.NoError(t, bindingIndexer.Add(binding("consumer", "cowboys", "producernew", "cowboys", false, "id-new")))

	set = env.reconcile(t)
	fake = set[cowboysV1].(apiResourceSchemaApiDefinition).APIDefinition.(*fakeAPIDefinition)
	require.Equal(t, types.UID("uid-new"), fake.schema.UID)
	require.Empty(t, fake.identities(wildcardCtx()), "producer does not grant claim yet")

	env.grantsTo.Insert("producernew")
	require.Equal(t, []string{"id-new"}, fake.identities(wildcardCtx()))

	// the claim label is computed from the claim without its stored hash, so
	// it agrees with the binding side.
	stripped := claimingExport().Spec.PermissionClaims[0]
	stripped.IdentityHash = ""
	_, wantLabel, err := permissionclaims.ToLabelKeyAndValue("claimingws", "claimer", stripped)
	require.NoError(t, err)
	require.Len(t, fake.labelReqs, 1)
	require.True(t, fake.labelReqs[0].Values().Has(wantLabel))

	perCluster := genericapirequest.WithCluster(genericapirequest.WithUser(context.Background(), &user.DefaultInfo{Name: "controller"}), genericapirequest.Cluster{Name: "consumer"})
	require.Equal(t, []string{"id-new"}, fake.identities(perCluster))
}

// Flips a process-wide feature gate: not parallel.
//
//nolint:paralleltest // flips the process-global IdentityAgnosticPermissionClaims feature gate
func TestReconcileIdentityAgnosticClaimShadowedByExportedResource(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultMutableFeatureGate, kcpfeatures.IdentityAgnosticPermissionClaims, true)
	env := newClaimTestEnv(t)
	exportIndexer := env.factory.Apis().V1alpha2().APIExports().Informer().GetIndexer()
	schemaIndexer := env.factory.Apis().V1alpha1().APIResourceSchemas().Informer().GetIndexer()

	require.NoError(t, schemaIndexer.Add(cowboysSchema("claimingws", "uid-own")))
	require.NoError(t, schemaIndexer.Add(cowboysSchema("producer", "uid-producer")))
	require.NoError(t, exportIndexer.Add(producerExport("producer", "id-producer", time.Now().Add(-time.Hour))))

	export := claimingExport()
	export.Spec.Resources = producerExport("claimingws", "", time.Now()).Spec.Resources
	require.NoError(t, exportIndexer.Add(export))
	key := dynamiccontext.APIDomainKey("claimingws/claimer")
	require.NoError(t, env.c.reconcile(context.Background(), export, key))

	fake := env.c.apiSets[key][cowboysV1].(apiResourceSchemaApiDefinition).APIDefinition.(*fakeAPIDefinition)
	require.Equal(t, types.UID("uid-own"), fake.schema.UID, "exported resources win over claims")
	require.Equal(t, []string{"claimer-id"}, fake.identities(wildcardCtx()))
}

// Flips a process-wide feature gate: not parallel.
//
//nolint:paralleltest // flips the process-global IdentityAgnosticPermissionClaims feature gate
func TestEnqueueClaimersOnProducerAndBindingChanges(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultMutableFeatureGate, kcpfeatures.IdentityAgnosticPermissionClaims, true)
	env := newClaimTestEnv(t)
	logger, _ := ktesting.NewTestContext(t)
	exportIndexer := env.factory.Apis().V1alpha2().APIExports().Informer().GetIndexer()
	bindingIndexer := env.factory.Apis().V1alpha2().APIBindings().Informer().GetIndexer()
	require.NoError(t, exportIndexer.Add(claimingExport()))

	drain := func() sets.Set[string] {
		got := sets.New[string]()
		for env.c.queue.Len() > 0 {
			k, _ := env.c.queue.Get()
			got.Insert(k)
			env.c.queue.Done(k)
			env.c.queue.Forget(k)
		}
		return got
	}
	claimerKey := kcpcache.ToClusterAwareKey("claimingws", "", "claimer")

	// a producer export of the claimed resource appearing queues the claimer.
	producer := producerExport("producer", "id-producer", time.Now())
	require.NoError(t, exportIndexer.Add(producer))
	env.c.enqueueAPIExport(producer, logger)
	require.True(t, drain().Has(claimerKey))

	// a consumer binding that accepts the claim queues the claimer.
	claiming := binding("consumer", "claimer", "claimingws", "claimer", true, "")
	require.NoError(t, bindingIndexer.Add(claiming))
	env.c.enqueueAPIBinding(claiming, logger)
	require.True(t, drain().Has(claimerKey))

	// a binding in the same workspace starting to serve the claimed resource
	// queues the claimer through the consumer's accepted claim.
	serving := binding("consumer", "cowboys", "producer", "cowboys", false, "id-producer")
	require.NoError(t, bindingIndexer.Add(serving))
	env.c.enqueueAPIBinding(serving, logger)
	require.True(t, drain().Has(claimerKey))

	// a binding in another workspace does not.
	other := binding("elsewhere", "cowboys", "producer", "cowboys", false, "id-producer")
	require.NoError(t, bindingIndexer.Add(other))
	env.c.enqueueAPIBinding(other, logger)
	require.False(t, drain().Has(claimerKey))
}

// TestReconcileIdentityHashClaimGateOff covers the default mode: a claim names
// the identity hash of its producer.
//
//nolint:paralleltest // flips the process-global IdentityAgnosticPermissionClaims feature gate
func TestReconcileIdentityHashClaimGateOff(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultMutableFeatureGate, kcpfeatures.IdentityAgnosticPermissionClaims, false)
	env := newClaimTestEnv(t)
	exportIndexer := env.factory.Apis().V1alpha2().APIExports().Informer().GetIndexer()
	schemaIndexer := env.factory.Apis().V1alpha1().APIResourceSchemas().Informer().GetIndexer()
	bindingIndexer := env.factory.Apis().V1alpha2().APIBindings().Informer().GetIndexer()
	require.NoError(t, exportIndexer.Add(claimingExport()))
	env.grantsTo.Insert("producernew")

	// the named producer does not exist yet: not served.
	require.NotContains(t, env.reconcile(t), cowboysV1)

	// a newer producer with another identity, bound by a consumer, is not used.
	require.NoError(t, schemaIndexer.Add(cowboysSchema("producernew", "uid-new")))
	require.NoError(t, exportIndexer.Add(producerExport("producernew", "id-new", time.Now())))
	require.NoError(t, bindingIndexer.Add(binding("consumer", "claimer", "claimingws", "claimer", true, "")))
	require.NoError(t, bindingIndexer.Add(binding("consumer", "cowboys", "producernew", "cowboys", false, "id-new")))
	require.NotContains(t, env.reconcile(t), cowboysV1)

	// the producer named by the hash appears: served under exactly its identity.
	require.NoError(t, schemaIndexer.Add(cowboysSchema("producerold", "uid-old")))
	require.NoError(t, exportIndexer.Add(producerExport("producerold", "id-old", time.Now().Add(-time.Hour))))
	set := env.reconcile(t)
	fake := set[cowboysV1].(apiResourceSchemaApiDefinition).APIDefinition.(*fakeAPIDefinition)
	require.Equal(t, types.UID("uid-old"), fake.schema.UID)
	require.Equal(t, []string{"id-old"}, fake.identities(wildcardCtx()))
	require.Equal(t, []string{"id-old"}, fake.identities(context.Background()), "static identity, no request data needed")

	// the claim label is computed from the claim as stored, hash included.
	_, wantLabel, err := permissionclaims.ToLabelKeyAndValue("claimingws", "claimer", claimingExport().Spec.PermissionClaims[0])
	require.NoError(t, err)
	require.Len(t, fake.labelReqs, 1)
	require.True(t, fake.labelReqs[0].Values().Has(wantLabel))

	// a non-built-in claim without an identity hash is skipped.
	export := claimingExport()
	export.Spec.PermissionClaims[0].IdentityHash = ""
	key := dynamiccontext.APIDomainKey("claimingws/claimer")
	require.NoError(t, env.c.reconcile(context.Background(), export, key))
	require.NotContains(t, env.c.apiSets[key], cowboysV1)
}

// TestEnqueueClaimersGateOff covers the default mode: claimers are found
// through the identity hash they name, and bindings do not enqueue anything.
//
//nolint:paralleltest // flips the process-global IdentityAgnosticPermissionClaims feature gate
func TestEnqueueClaimersGateOff(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultMutableFeatureGate, kcpfeatures.IdentityAgnosticPermissionClaims, false)
	env := newClaimTestEnv(t)
	logger, _ := ktesting.NewTestContext(t)
	exportIndexer := env.factory.Apis().V1alpha2().APIExports().Informer().GetIndexer()
	bindingIndexer := env.factory.Apis().V1alpha2().APIBindings().Informer().GetIndexer()
	require.NoError(t, exportIndexer.Add(claimingExport()))
	claimerKey := kcpcache.ToClusterAwareKey("claimingws", "", "claimer")

	drain := func() sets.Set[string] {
		got := sets.New[string]()
		for env.c.queue.Len() > 0 {
			k, _ := env.c.queue.Get()
			got.Insert(k)
			env.c.queue.Done(k)
			env.c.queue.Forget(k)
		}
		return got
	}

	// a producer with another identity does not queue the claimer.
	other := producerExport("producernew", "id-new", time.Now())
	require.NoError(t, exportIndexer.Add(other))
	env.c.enqueueAPIExport(other, logger)
	require.False(t, drain().Has(claimerKey))

	// the producer with the claimed identity does.
	named := producerExport("producerold", "id-old", time.Now())
	require.NoError(t, exportIndexer.Add(named))
	env.c.enqueueAPIExport(named, logger)
	require.True(t, drain().Has(claimerKey))

	// bindings are irrelevant.
	b := binding("consumer", "claimer", "claimingws", "claimer", true, "")
	require.NoError(t, bindingIndexer.Add(b))
	env.c.enqueueAPIBinding(b, logger)
	require.Zero(t, env.c.queue.Len())
}
