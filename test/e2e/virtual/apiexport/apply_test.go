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

package apiexport

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/restmapper"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"

	"github.com/kcp-dev/kcp/config/helpers"
	wildwestv1alpha1 "github.com/kcp-dev/kcp/test/e2e/fixtures/wildwest/apis/wildwest/v1alpha1"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestAPIExportVirtualWorkspaceServerSideApplyPruning verifies that server-side
// apply through the APIExport virtual workspace keeps apply semantics: granular
// fields that the applier stops sending are removed from the object, just like
// they are when talking to the workspace directly.
//
// Regression test for https://github.com/kcp-dev/kcp/issues/4554.
func TestAPIExportVirtualWorkspaceServerSideApplyPruning(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)

	kcpClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	dynamicClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerCluster := logicalcluster.Name(consumerWorkspace.Spec.Cluster).Path()

	setUpServiceProvider(t, dynamicClient, kcpClient, false, providerPath, cfg, nil)
	bindConsumerToProvider(t, consumerPath, providerPath, kcpClient, cfg)

	gvr := wildwestv1alpha1.SchemeGroupVersion.WithResource("cowboys")
	direct := dynamicClient.Cluster(consumerCluster).Resource(gvr).Namespace("default")
	viaVW := vwCowboysClient(t, cfg, kcpClient, consumerWorkspace, providerPath, "today-cowboys", gvr)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := viaVW.List(t.Context(), metav1.ListOptions{})
		require.NoError(c, err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "the virtual workspace does not serve cowboys")

	const manager = "applier"
	for name, tc := range map[string]struct {
		objName string
		// seed, if set, first applies the configuration without the droppable fields,
		// so that create adds them to an already existing object.
		seed         dynamic.ResourceInterface
		create, omit dynamic.ResourceInterface
	}{
		"control: created and applied directly":                                    {objName: "direct-direct", create: direct, omit: direct},
		"created through the virtual workspace":                                    {objName: "vw-vw", create: viaVW, omit: viaVW},
		"created directly, applied through the virtual workspace":                  {objName: "direct-vw", create: direct, omit: viaVW},
		"created through the virtual workspace, applied directly":                  {objName: "vw-direct", create: viaVW, omit: direct},
		"created directly, fields added and omitted through the virtual workspace": {objName: "direct-vw-vw", seed: direct, create: viaVW, omit: viaVW},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if tc.seed != nil {
				_, err := tc.seed.Apply(t.Context(), tc.objName, applyCowboy(tc.objName, false), metav1.ApplyOptions{FieldManager: manager, Force: true})
				require.NoError(t, err)
			}

			_, err := tc.create.Apply(t.Context(), tc.objName, applyCowboy(tc.objName, true), metav1.ApplyOptions{FieldManager: manager, Force: true})
			require.NoError(t, err)

			created, err := direct.Get(t.Context(), tc.objName, metav1.GetOptions{})
			require.NoError(t, err)
			t.Logf("after the first apply:\n%s", describeManagedFields(created))

			_, err = tc.omit.Apply(t.Context(), tc.objName, applyCowboy(tc.objName, false), metav1.ApplyOptions{FieldManager: manager, Force: true})
			require.NoError(t, err)

			got, err := direct.Get(t.Context(), tc.objName, metav1.GetOptions{})
			require.NoError(t, err)
			t.Logf("after the second apply:\n%s", describeManagedFields(got))

			requirePruned(t, got)
			for _, mf := range got.GetManagedFields() {
				if mf.Manager == manager {
					require.Equal(t, metav1.ManagedFieldsOperationApply, mf.Operation, "applier must only own fields through Apply")
				}
			}
		})
	}
}

// applyCowboy returns an apply configuration, optionally including the granular
// fields that are expected to be pruned once they are omitted.
func applyCowboy(name string, full bool) *unstructured.Unstructured {
	labels := map[string]interface{}{"keep": "true"}
	annotations := map[string]interface{}{"keep": "true"}
	obj := map[string]interface{}{
		"apiVersion": wildwestv1alpha1.SchemeGroupVersion.String(),
		"kind":       "Cowboy",
		"metadata": map[string]interface{}{
			"name":        name,
			"namespace":   "default",
			"labels":      labels,
			"annotations": annotations,
		},
	}
	if full {
		labels["drop"] = "true"
		annotations["drop"] = "true"
		obj["spec"] = map[string]interface{}{"intent": "drop"}
	}
	return &unstructured.Unstructured{Object: obj}
}

func requirePruned(t *testing.T, obj *unstructured.Unstructured) {
	t.Helper()

	require.Equal(t, "true", obj.GetLabels()["keep"])
	require.Equal(t, "true", obj.GetAnnotations()["keep"])
	intent, found, err := unstructured.NestedString(obj.Object, "spec", "intent")
	require.NoError(t, err)

	var leftover []string
	if _, ok := obj.GetLabels()["drop"]; ok {
		leftover = append(leftover, "metadata.labels[drop]")
	}
	if _, ok := obj.GetAnnotations()["drop"]; ok {
		leftover = append(leftover, "metadata.annotations[drop]")
	}
	if found {
		leftover = append(leftover, "spec.intent="+intent)
	}
	require.Empty(t, leftover, "fields omitted from the apply configuration were not pruned")
}

func describeManagedFields(obj *unstructured.Unstructured) string {
	var sb strings.Builder
	for _, mf := range obj.GetManagedFields() {
		fields := ""
		if mf.FieldsV1 != nil {
			fields = mf.FieldsV1.GetRawString()
		}
		fmt.Fprintf(&sb, "  %s %s %q: %s\n", mf.Manager, mf.Operation, mf.Subresource, fields)
	}
	return sb.String()
}

// TestAPIExportVirtualWorkspaceServerSideApply verifies server-side apply
// through the APIExport virtual workspace beyond pruning.
func TestAPIExportVirtualWorkspaceServerSideApply(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)

	kcpClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	dynamicClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerCluster := logicalcluster.Name(consumerWorkspace.Spec.Cluster).Path()

	// An export with the status and scale subresources, that claims a part of the configmaps and namespaces.
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(kcpClient.Cluster(providerPath).Discovery()))
	require.NoError(t, helpers.CreateResourceFromFS(t.Context(), dynamicClient.Cluster(providerPath), mapper, nil, "apiresourceschema_cowboys_scale.yaml", testFiles))
	claims := []apisv1alpha2.PermissionClaim{
		{GroupResource: apisv1alpha2.GroupResource{Resource: "configmaps"}, Verbs: []string{"*"}},
		{GroupResource: apisv1alpha2.GroupResource{Resource: "namespaces"}, Verbs: []string{"*"}},
	}
	selector := apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"selected": "true"}}}
	configMapSelector := *selector.DeepCopy()
	configMapSelector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "1", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"prod"}}}
	namespaceSelector := *selector.DeepCopy()
	namespaceSelector.MatchExpressions = []metav1.LabelSelectorRequirement{
		{Key: "tier", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"prod"}},
		{Key: "region", Operator: metav1.LabelSelectorOpExists},
	}
	const exportName = "scale-cowboys"
	_, err = kcpClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: exportName},
		Spec: apisv1alpha2.APIExportSpec{
			Resources: []apisv1alpha2.ResourceSchema{{
				Name:    "cowboys",
				Group:   "scale.wildwest.dev",
				Schema:  "today.cowboys.scale.wildwest.dev",
				Storage: apisv1alpha2.ResourceSchemaStorage{CRD: &apisv1alpha2.ResourceSchemaStorageCRD{}},
			}},
			PermissionClaims: claims,
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kcpClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Create(t.Context(), &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{Name: exportName},
			Spec: apisv1alpha2.APIBindingSpec{
				Reference: apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Path: providerPath.String(), Name: exportName}},
				PermissionClaims: permissionClaimsToAcceptable(claims,
					selectorForResource("", "configmaps", "", configMapSelector), selectorForResource("", "namespaces", "", namespaceSelector)),
			},
		}, metav1.CreateOptions{})
		return err == nil, fmt.Sprintf("error creating APIBinding: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return kcpClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), exportName, metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsApplied), "claims have not been applied")

	cowboysGVR := schema.GroupVersionResource{Group: "scale.wildwest.dev", Version: "v1alpha1", Resource: "cowboys"}
	configMapsGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	direct := dynamicClient.Cluster(consumerCluster).Resource(cowboysGVR).Namespace("default")
	viaVW := vwCowboysClient(t, cfg, kcpClient, consumerWorkspace, providerPath, exportName, cowboysGVR)
	directCMs := dynamicClient.Cluster(consumerCluster).Resource(configMapsGVR).Namespace("default")
	viaVWCMs := vwCowboysClient(t, cfg, kcpClient, consumerWorkspace, providerPath, exportName, configMapsGVR)

	kcptestinghelpers.Eventually(t, func() (bool, string) {
		if _, err := viaVW.List(t.Context(), metav1.ListOptions{}); err != nil {
			return false, err.Error()
		}
		if _, err := direct.List(t.Context(), metav1.ListOptions{}); err != nil {
			return false, err.Error()
		}
		_, err := viaVWCMs.List(t.Context(), metav1.ListOptions{})
		return err == nil, fmt.Sprintf("%v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	const manager = "applier"
	force := metav1.ApplyOptions{FieldManager: manager, Force: true}
	cowboy := func(name string, fields map[string]interface{}) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": cowboysGVR.GroupVersion().String(), "kind": "Cowboy"}}
		for k, v := range fields {
			obj.Object[k] = v
		}
		obj.SetName(name)
		obj.SetNamespace("default")
		return obj
	}
	configMap := func(name string, labels map[string]string, data map[string]interface{}) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap"}}
		if data != nil {
			obj.Object["data"] = data
		}
		obj.SetName(name)
		obj.SetNamespace("default")
		obj.SetLabels(labels)
		return obj
	}

	t.Run("status", func(t *testing.T) {
		t.Parallel()
		_, err := viaVW.ApplyStatus(t.Context(), "missing", cowboy("missing", map[string]interface{}{"status": map[string]interface{}{"result": "x"}}), force)
		require.True(t, apierrors.IsNotFound(err), "got: %v", err)

		_, err = viaVW.Apply(t.Context(), "status", cowboy("status", map[string]interface{}{"spec": map[string]interface{}{"intent": "keep"}}), force)
		require.NoError(t, err)
		_, err = viaVW.ApplyStatus(t.Context(), "status", cowboy("status", map[string]interface{}{"status": map[string]interface{}{"result": "drop", "replicas": int64(1)}}), force)
		require.NoError(t, err)
		_, err = viaVW.ApplyStatus(t.Context(), "status", cowboy("status", map[string]interface{}{"status": map[string]interface{}{"replicas": int64(1)}}), force)
		require.NoError(t, err)

		got, err := direct.Get(t.Context(), "status", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, map[string]interface{}{"replicas": int64(1)}, got.Object["status"])
		require.Equal(t, map[string]interface{}{"intent": "keep"}, got.Object["spec"])
		requireOnlyApplied(t, got, manager)
	})

	t.Run("scale", func(t *testing.T) {
		t.Parallel()
		_, err := direct.Apply(t.Context(), "scale", cowboy("scale", map[string]interface{}{"spec": map[string]interface{}{"replicas": int64(1)}}), metav1.ApplyOptions{FieldManager: "creator"})
		require.NoError(t, err)
		scale := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "autoscaling/v1", "kind": "Scale",
			"metadata": map[string]interface{}{"name": "scale", "namespace": "default"},
			"spec":     map[string]interface{}{"replicas": int64(4)},
		}}
		_, err = viaVW.Apply(t.Context(), "scale", scale, metav1.ApplyOptions{FieldManager: manager}, "scale")
		require.True(t, apierrors.IsConflict(err), "expected a conflict with the creator, got: %v", err)
		_, err = viaVW.Apply(t.Context(), "scale", scale, force, "scale")
		require.NoError(t, err)

		got, err := direct.Get(t.Context(), "scale", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, map[string]interface{}{"replicas": int64(4)}, got.Object["spec"])

		// The scale is stored as an update, so the applier even conflicts with itself.
		scale.Object["spec"] = map[string]interface{}{"replicas": int64(5)}
		_, err = viaVW.Apply(t.Context(), "scale", scale, metav1.ApplyOptions{FieldManager: manager}, "scale")
		require.True(t, apierrors.IsConflict(err), "expected a conflict of the applier with itself, got: %v", err)
	})

	t.Run("dry run", func(t *testing.T) {
		t.Parallel()
		dryRun := force
		dryRun.DryRun = []string{metav1.DryRunAll}
		spec := map[string]interface{}{"spec": map[string]interface{}{"intent": "x"}}
		got, err := viaVW.Apply(t.Context(), "dry-run", cowboy("dry-run", spec), dryRun)
		require.NoError(t, err)
		requireOnlyApplied(t, got, manager)
		_, err = direct.Get(t.Context(), "dry-run", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "a dry run must not create the object, got: %v", err)

		created, err := viaVW.Apply(t.Context(), "dry-run", cowboy("dry-run", nil), force)
		require.NoError(t, err)
		_, err = viaVW.Apply(t.Context(), "dry-run", cowboy("dry-run", spec), dryRun)
		require.NoError(t, err)
		got, err = direct.Get(t.Context(), "dry-run", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, created.GetResourceVersion(), got.GetResourceVersion(), "a dry run must not change the object")
	})

	t.Run("conflicts", func(t *testing.T) {
		t.Parallel()
		body := func(intent string) *unstructured.Unstructured {
			return cowboy("conflicts", map[string]interface{}{"spec": map[string]interface{}{"intent": intent}})
		}
		_, err := viaVW.Apply(t.Context(), "conflicts", body("first"), metav1.ApplyOptions{FieldManager: "first"})
		require.NoError(t, err)
		_, err = viaVW.Apply(t.Context(), "conflicts", body("second"), metav1.ApplyOptions{FieldManager: "second"})
		require.True(t, apierrors.IsConflict(err), "got: %v", err)
		got, err := viaVW.Apply(t.Context(), "conflicts", body("second"), metav1.ApplyOptions{FieldManager: "second", Force: true})
		require.NoError(t, err)
		requireOnlyApplied(t, got, "second")

		stale := body("stale")
		stale.SetResourceVersion("1")
		_, err = viaVW.Apply(t.Context(), "conflicts", stale, metav1.ApplyOptions{FieldManager: "second", Force: true})
		require.True(t, apierrors.IsConflict(err), "the resourceVersion of the client must be honored, got: %v", err)
	})

	t.Run("unchanged apply does not write", func(t *testing.T) {
		t.Parallel()
		for name, client := range map[string]dynamic.ResourceInterface{"noop-direct": direct, "noop-vw": viaVW} {
			body := cowboy(name, map[string]interface{}{"spec": map[string]interface{}{"intent": "x"}})
			versions := make([]string, 0, 4)
			for range cap(versions) {
				got, err := client.Apply(t.Context(), name, body, force)
				require.NoError(t, err)
				versions = append(versions, got.GetResourceVersion())
			}
			// The first apply after the create may still write, with and without the virtual workspace.
			require.Equal(t, versions[1], versions[2], "%s: %v", name, versions)
			require.Equal(t, versions[1], versions[3], "%s: %v", name, versions)
		}
	})

	t.Run("create is a single write", func(t *testing.T) {
		t.Parallel()
		watcher, err := direct.Watch(t.Context(), metav1.ListOptions{FieldSelector: "metadata.name=single-write"})
		require.NoError(t, err)
		defer watcher.Stop()
		created, err := viaVW.Apply(t.Context(), "single-write", cowboy("single-write", map[string]interface{}{"spec": map[string]interface{}{"intent": "x"}}), metav1.ApplyOptions{FieldManager: manager})
		require.NoError(t, err)
		select {
		case event := <-watcher.ResultChan():
			require.Equal(t, watch.Added, event.Type)
			added, ok := event.Object.(*unstructured.Unstructured)
			require.True(t, ok, "got: %T", event.Object)
			require.Equal(t, created.GetResourceVersion(), added.GetResourceVersion())
			requireOnlyApplied(t, added, manager)
		case <-time.After(wait.ForeverTestTimeout):
			require.Fail(t, "no event for the created object")
		}
	})

	t.Run("create needs the create verb", func(t *testing.T) {
		t.Parallel()
		_, err := viaVW.Apply(t.Context(), "existing", cowboy("existing", nil), force)
		require.NoError(t, err)

		kubeClient, err := kcpkubernetesclientset.NewForConfig(cfg)
		require.NoError(t, err)
		framework.AdmitWorkspaceAccess(t.Context(), t, kubeClient, providerPath, []string{"user-1"}, nil, false)
		cr, crb := createClusterRoleAndBindings("apply-without-create", "user-1", "User", []string{"get", "patch"}, apisv1alpha2.SchemeGroupVersion.Group, "apiexports/content", exportName)
		_, err = kubeClient.Cluster(providerPath).RbacV1().ClusterRoles().Create(t.Context(), cr, metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = kubeClient.Cluster(providerPath).RbacV1().ClusterRoleBindings().Create(t.Context(), crb, metav1.CreateOptions{})
		require.NoError(t, err)

		slice, err := kcpClient.Cluster(providerPath).ApisV1alpha1().APIExportEndpointSlices().Get(t.Context(), exportName, metav1.GetOptions{})
		require.NoError(t, err)
		userCfg := framework.StaticTokenUserConfig("user-1", cfg)
		var found bool
		userCfg.Host, found, err = framework.VirtualWorkspaceURL(t.Context(), cfg, consumerWorkspace, framework.ExportVirtualWorkspaceURLs(slice))
		require.NoError(t, err)
		require.True(t, found)
		userClient, err := kcpdynamic.NewForConfig(userCfg)
		require.NoError(t, err)
		asUser := userClient.Cluster(consumerCluster).Resource(cowboysGVR).Namespace("default")

		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := asUser.Apply(t.Context(), "existing", cowboy("existing", map[string]interface{}{"spec": map[string]interface{}{"intent": "x"}}), metav1.ApplyOptions{FieldManager: "user"})
			return err == nil, fmt.Sprintf("the user cannot patch: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)

		_, err = asUser.Apply(t.Context(), "not-created", cowboy("not-created", nil), metav1.ApplyOptions{FieldManager: "user"})
		require.True(t, apierrors.IsForbidden(err), "got: %v", err)
		_, err = direct.Get(t.Context(), "not-created", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "got: %v", err)
	})

	t.Run("claim selector", func(t *testing.T) {
		t.Parallel()
		selected := map[string]string{"selected": "true"}
		_, err := viaVWCMs.Apply(t.Context(), "selected", configMap("selected", selected, map[string]interface{}{"keep": "1", "drop": "1"}), force)
		require.NoError(t, err)
		// The applier stops sending the label that keeps the object in the claim.
		_, err = viaVWCMs.Apply(t.Context(), "selected", configMap("selected", nil, map[string]interface{}{"keep": "1"}), force)
		require.NoError(t, err)
		got, err := directCMs.Get(t.Context(), "selected", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "true", got.GetLabels()["selected"], "the object must not leave the claim")
		require.Equal(t, map[string]interface{}{"keep": "1"}, got.Object["data"])

		// Never sending the label works as well.
		_, err = viaVWCMs.Apply(t.Context(), "defaulted", configMap("defaulted", nil, map[string]interface{}{"drop": "1"}), force)
		require.NoError(t, err)
		_, err = viaVWCMs.Apply(t.Context(), "defaulted", configMap("defaulted", nil, map[string]interface{}{"keep": "1"}), force)
		require.NoError(t, err)
		got, err = directCMs.Get(t.Context(), "defaulted", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "true", got.GetLabels()["selected"])
		require.Equal(t, map[string]interface{}{"keep": "1"}, got.Object["data"])

		// A dry run neither creates the object nor leaves the internal field manager.
		dryRun := force
		dryRun.DryRun = []string{metav1.DryRunAll}
		got, err = viaVWCMs.Apply(t.Context(), "dry-run", configMap("dry-run", nil, map[string]interface{}{"keep": "1"}), dryRun)
		require.NoError(t, err)
		requireOnlyApplied(t, got, manager)
		_, err = directCMs.Get(t.Context(), "dry-run", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "got: %v", err)

		// The internal field manager is also gone if the applier does not own any field.
		got, err = viaVWCMs.Apply(t.Context(), "empty", configMap("empty", nil, nil), force)
		require.NoError(t, err)
		require.Equal(t, "true", got.GetLabels()["selected"])
		require.NotContains(t, describeManagedFields(got), "kcp-vw-apply-")

		// Objects outside of the claim are not modified.
		_, err = directCMs.Create(t.Context(), configMap("hidden", nil, map[string]interface{}{"owner": "consumer"}), metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = viaVWCMs.Apply(t.Context(), "hidden", configMap("hidden", selected, map[string]interface{}{"owner": "provider"}), force)
		require.True(t, apierrors.IsAlreadyExists(err), "got: %v", err)
		got, err = directCMs.Get(t.Context(), "hidden", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, map[string]interface{}{"owner": "consumer"}, got.Object["data"])
	})

	for resource, tc := range map[string]struct {
		direct, viaVW dynamic.ResourceInterface
		object        *unstructured.Unstructured
	}{
		"exported": {direct: direct, viaVW: viaVW, object: cowboy("bound", nil)},
		"claimed":  {direct: directCMs, viaVW: viaVWCMs, object: configMap("bound", nil, nil)},
	} {
		t.Run("preconditions on a missing object of "+resource+" resources", func(t *testing.T) {
			t.Parallel()
			withResourceVersion, withUID := tc.object.DeepCopy(), tc.object.DeepCopy()
			withResourceVersion.SetResourceVersion("1")
			withUID.SetUID("other")
			for _, body := range []*unstructured.Unstructured{withResourceVersion, withUID} {
				_, err := tc.viaVW.Apply(t.Context(), "bound", body, force)
				require.True(t, apierrors.IsConflict(err), "got: %v", err)
				_, err = tc.direct.Get(t.Context(), "bound", metav1.GetOptions{})
				require.True(t, apierrors.IsNotFound(err), "got: %v", err)
			}
		})
	}

	t.Run("claim selector with the status subresource", func(t *testing.T) {
		t.Parallel()
		// The status of namespaces allows to change labels, so an applier that owns the
		// label of the selector there must not remove it by omitting it.
		namespacesGVR := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
		directNamespaces := dynamicClient.Cluster(consumerCluster).Resource(namespacesGVR)
		viaVWNamespaces := vwClusterClient(t, cfg, kcpClient, consumerWorkspace, providerPath, exportName).Cluster(consumerCluster).Resource(namespacesGVR)
		namespace := func(labels map[string]string) *unstructured.Unstructured {
			obj := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "Namespace"}}
			obj.SetName("apply-status")
			obj.SetLabels(labels)
			return obj
		}
		_, err := directNamespaces.Create(t.Context(), namespace(nil), metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = directNamespaces.ApplyStatus(t.Context(), "apply-status", namespace(map[string]string{"selected": "true", "region": "eu"}), force)
		require.NoError(t, err)
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := viaVWNamespaces.Get(t.Context(), "apply-status", metav1.GetOptions{})
			return err == nil, fmt.Sprintf("%v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)

		_, err = viaVWNamespaces.ApplyStatus(t.Context(), "apply-status", namespace(map[string]string{"region": "eu"}), force)
		require.NoError(t, err, "the applier keeps the label that the claim requires")
		got, err := directNamespaces.Get(t.Context(), "apply-status", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "true", got.GetLabels()["selected"], "the object must not leave the claim")

		// The same goes for changing a label that the applier owns there to an excluded value.
		_, err = viaVWNamespaces.ApplyStatus(t.Context(), "apply-status", namespace(map[string]string{"region": "eu", "tier": "dev"}), force)
		require.NoError(t, err)
		_, err = viaVWNamespaces.ApplyStatus(t.Context(), "apply-status", namespace(map[string]string{"region": "eu", "tier": "prod"}), force)
		assert.True(t, apierrors.IsForbidden(err), "got: %v", err)
		got, err = directNamespaces.Get(t.Context(), "apply-status", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "dev", got.GetLabels()["tier"], "the object must not leave the claim")
	})

	t.Run("claim selector with colliding YAML keys", func(t *testing.T) {
		t.Parallel()
		// Which one of the values is used is random, but the excluded one must never be stored.
		body := `{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "colliding", "labels": {1: dev, "1": prod}}, "data": {"attempt": "%d"}}`
		for i := range 100 {
			_, err := viaVWCMs.Patch(t.Context(), "colliding", types.ApplyPatchType, fmt.Appendf(nil, body, i), metav1.PatchOptions{FieldManager: manager})
			if err != nil {
				require.True(t, apierrors.IsForbidden(err), "got: %v", err)
				continue
			}
			got, err := directCMs.Get(t.Context(), "colliding", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, "dev", got.GetLabels()["1"])
		}
	})

	t.Run("control characters", func(t *testing.T) {
		t.Parallel()
		// These are not allowed, or have a special meaning, in YAML documents unless escaped.
		want := map[string]interface{}{"value": "a\u007fb\u0085c\u009fd\ufeffe\u2028f\U0001F600g"}
		body := `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"control"},"data":{"value":"a\u007fb\u0085c\u009fd\ufeffe\u2028f😀g"}}`
		for range 2 {
			_, err := viaVWCMs.Patch(t.Context(), "control", types.ApplyPatchType, []byte(body), metav1.PatchOptions{FieldManager: manager})
			require.NoError(t, err)
			got, err := directCMs.Get(t.Context(), "control", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, want, got.Object["data"])
		}
	})

	t.Run("interrupted create", func(t *testing.T) {
		t.Parallel()
		// The state left if the ownership was not converted after the create.
		sum := sha256.Sum256([]byte(manager))
		internalManager := "kcp-vw-apply-" + hex.EncodeToString(sum[:16])
		full := configMap("interrupted", map[string]string{"selected": "true"}, map[string]interface{}{"drop": "1", "keep": "1"})
		_, err := directCMs.Create(t.Context(), full, metav1.CreateOptions{FieldManager: internalManager})
		require.NoError(t, err)

		// No force: the applier must not conflict with itself.
		var got *unstructured.Unstructured
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			// The object is hidden until it is labeled for the claim.
			got, err = viaVWCMs.Apply(t.Context(), "interrupted", configMap("interrupted", nil, map[string]interface{}{"keep": "2"}), metav1.ApplyOptions{FieldManager: manager})
			if kcptestinghelpers.TolerateOrFail(t, err, apierrors.IsAlreadyExists) {
				return false, err.Error()
			}
			return true, ""
		}, wait.ForeverTestTimeout, 100*time.Millisecond)
		require.Equal(t, map[string]interface{}{"keep": "2"}, got.Object["data"])
		requireOnlyApplied(t, got, manager)
	})

	t.Run("cleanup of objects applied before the fix", func(t *testing.T) {
		t.Parallel()
		// Follows docs/content/concepts/apis/exporting-apis.md.
		stale := cowboy("stale", map[string]interface{}{"spec": map[string]interface{}{"intent": "drop", "replicas": int64(1)}})
		_, err := direct.Create(t.Context(), stale, metav1.CreateOptions{FieldManager: manager})
		require.NoError(t, err)
		desired := cowboy("stale", map[string]interface{}{"spec": map[string]interface{}{"replicas": int64(1)}})
		got, err := viaVW.Apply(t.Context(), "stale", desired, force)
		require.NoError(t, err)
		require.Contains(t, got.Object["spec"], "intent", "fields owned through Update must not be pruned")

		var managedFields []metav1.ManagedFieldsEntry
		for _, mf := range got.GetManagedFields() {
			if mf.Manager == manager && mf.Subresource == "" {
				if mf.Operation == metav1.ManagedFieldsOperationApply {
					continue
				}
				mf.Operation = metav1.ManagedFieldsOperationApply
			}
			managedFields = append(managedFields, mf)
		}
		patch, err := json.Marshal([]map[string]interface{}{
			{"op": "replace", "path": "/metadata/resourceVersion", "value": got.GetResourceVersion()},
			{"op": "replace", "path": "/metadata/managedFields", "value": managedFields},
		})
		require.NoError(t, err)
		_, err = viaVW.Patch(t.Context(), "stale", types.JSONPatchType, patch, metav1.PatchOptions{})
		require.NoError(t, err)

		got, err = viaVW.Apply(t.Context(), "stale", desired, force)
		require.NoError(t, err)
		require.Equal(t, map[string]interface{}{"replicas": int64(1)}, got.Object["spec"])
		requireOnlyApplied(t, got, manager)
	})

	for resource, tc := range map[string]struct {
		direct, viaVW dynamic.ResourceInterface
		object        func(name string) *unstructured.Unstructured
	}{
		"exported": {direct: direct, viaVW: viaVW, object: func(name string) *unstructured.Unstructured { return cowboy(name, nil) }},
		"claimed":  {direct: directCMs, viaVW: viaVWCMs, object: func(name string) *unstructured.Unstructured { return configMap(name, nil, nil) }},
	} {
		t.Run("concurrent creates of "+resource+" resources", func(t *testing.T) {
			t.Parallel()
			// Whoever creates the object, everybody ends up owning what they applied.
			for i := range 10 {
				name := fmt.Sprintf("concurrent-create-%d", i)
				var wg sync.WaitGroup
				for _, field := range []string{"a", "b", "c", "d"} {
					wg.Go(func() {
						obj := tc.object(name)
						obj.SetAnnotations(map[string]string{field: "x"})
						_, err := tc.viaVW.Apply(t.Context(), name, obj, metav1.ApplyOptions{FieldManager: field})
						assert.NoError(t, err)
					})
				}
				wg.Wait()
				got, err := tc.direct.Get(t.Context(), name, metav1.GetOptions{})
				require.NoError(t, err)
				for _, field := range []string{"a", "b", "c", "d"} {
					require.Equal(t, "x", got.GetAnnotations()[field])
					requireOnlyApplied(t, got, field)
				}
			}
		})
	}

	for resource, tc := range map[string]struct {
		direct, viaVW dynamic.ResourceInterface
		full, reduced func(name string) *unstructured.Unstructured
		field         []string
	}{
		"exported": {
			direct: direct, viaVW: viaVW, field: []string{"spec", "intent"},
			full: func(name string) *unstructured.Unstructured {
				return cowboy(name, map[string]interface{}{"spec": map[string]interface{}{"intent": "drop"}})
			},
			reduced: func(name string) *unstructured.Unstructured { return cowboy(name, nil) },
		},
		"claimed": {
			direct: directCMs, viaVW: viaVWCMs, field: []string{"data", "drop"},
			full: func(name string) *unstructured.Unstructured {
				return configMap(name, nil, map[string]interface{}{"drop": "1", "keep": "1"})
			},
			reduced: func(name string) *unstructured.Unstructured {
				return configMap(name, nil, map[string]interface{}{"keep": "1"})
			},
		},
	} {
		t.Run("concurrent writers of "+resource+" resources", func(t *testing.T) {
			t.Parallel()
			var wg sync.WaitGroup
			for i := range 20 {
				wg.Go(func() {
					name := fmt.Sprintf("concurrent-%d", i)
					stop := make(chan struct{})
					var writer sync.WaitGroup
					writer.Go(func() {
						// Race the conversion of the ownership that follows the create of claimed resources.
						for n := 0; ; n++ {
							stopped := false
							select {
							case <-stop:
								stopped = true
							case <-time.After(2 * time.Millisecond):
							}
							patch := fmt.Sprintf(`{"metadata":{"annotations":{"writer":"%d"}}}`, n)
							_, err := tc.direct.Patch(t.Context(), name, types.MergePatchType, []byte(patch), metav1.PatchOptions{FieldManager: "writer"})
							if stopped {
								// The object exists by now, so the writer must be able to change it.
								if err != nil {
									t.Errorf("the writer cannot patch %s: %v", name, err)
								}
								return
							}
						}
					})
					_, err := tc.viaVW.Apply(t.Context(), name, tc.full(name), force)
					close(stop)
					writer.Wait()
					if err != nil {
						t.Errorf("error creating %s: %v", name, err)
						return
					}
					_, err = tc.viaVW.Apply(t.Context(), name, tc.reduced(name), force)
					if err != nil {
						t.Errorf("error applying %s: %v", name, err)
						return
					}
					got, err := tc.direct.Get(t.Context(), name, metav1.GetOptions{})
					if assert.NoError(t, err) {
						_, found, _ := unstructured.NestedString(got.Object, tc.field...)
						assert.False(t, found, "%v was not pruned:\n%s", tc.field, describeManagedFields(got))
					}
				})
			}
			wg.Wait()
		})
	}
}

// requireOnlyApplied requires that manager owns fields through Apply only, and
// that no internal field manager is left.
func requireOnlyApplied(t *testing.T, obj *unstructured.Unstructured, manager string) {
	t.Helper()
	found := false
	for _, mf := range obj.GetManagedFields() {
		require.False(t, strings.HasPrefix(mf.Manager, "kcp-vw-apply-"), "internal field manager left:\n%s", describeManagedFields(obj))
		if mf.Manager == manager {
			found = true
			require.Equal(t, metav1.ManagedFieldsOperationApply, mf.Operation, "%s", describeManagedFields(obj))
		}
	}
	require.True(t, found, "%s owns nothing:\n%s", manager, describeManagedFields(obj))
}
