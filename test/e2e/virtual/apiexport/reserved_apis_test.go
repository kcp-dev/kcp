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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"

	rootphase0 "github.com/kcp-dev/kcp/config/root-phase0"
	"github.com/kcp-dev/kcp/pkg/admission/helpers"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// TestAPIExportReservedAPIs verifies that an APIExport cannot own a built-in API or a system CRD.
func TestAPIExportReservedAPIs(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, providerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithName("provider"), kcptesting.WithRootShard())

	kubeClient, err := kcpkubernetesclientset.NewForConfig(rest.CopyConfig(cfg))
	require.NoError(t, err)
	framework.AdmitWorkspaceAccess(t.Context(), t, kubeClient, orgPath, []string{"provider-admin"}, nil, false)
	framework.AdmitWorkspaceAccess(t.Context(), t, kubeClient, providerPath, []string{"provider-admin"}, nil, true)

	providerCfg := server.ClientCAUserConfig(t, rest.CopyConfig(cfg), "provider-admin")
	providerClient, err := kcpclientset.NewForConfig(providerCfg)
	require.NoError(t, err)

	newSchema := func(group, plural, kind string) *apisv1alpha1.APIResourceSchema {
		name := "v1." + plural + "." + group
		if group == "" {
			name = "v1." + plural + ".core"
		}
		return &apisv1alpha1.APIResourceSchema{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
				// *.k8s.io groups are otherwise rejected for the missing approval
				Annotations: map[string]string{apiextensionsv1.KubeAPIApprovedAnnotation: "unapproved, experimental-only"},
			},
			Spec: apisv1alpha1.APIResourceSchemaSpec{
				Group: group,
				Names: apiextensionsv1.CustomResourceDefinitionNames{
					Plural:   plural,
					Singular: strings.ToLower(kind),
					Kind:     kind,
					ListKind: kind + "List",
				},
				Scope: apiextensionsv1.ClusterScoped,
				Versions: []apisv1alpha1.APIResourceVersion{
					{
						Name:    "v1",
						Served:  true,
						Storage: true,
						Schema:  runtime.RawExtension{Raw: []byte(`{"type":"object"}`)},
					},
				},
			},
		}
	}
	newExport := func(name string, schemas ...*apisv1alpha1.APIResourceSchema) *apisv1alpha2.APIExport {
		export := &apisv1alpha2.APIExport{ObjectMeta: metav1.ObjectMeta{Name: name}}
		for _, sch := range schemas {
			export.Spec.Resources = append(export.Spec.Resources, apisv1alpha2.ResourceSchema{
				Group:  sch.Spec.Group,
				Name:   sch.Spec.Names.Plural,
				Schema: sch.Name,
				Storage: apisv1alpha2.ResourceSchemaStorage{
					CRD: &apisv1alpha2.ResourceSchemaStorageCRD{},
				},
			})
		}
		return export
	}
	requireReserved := func(t *testing.T, err error, msgAndArgs ...any) {
		t.Helper()
		require.True(t, apierrors.IsForbidden(err), "expected Forbidden, got: %v", err)
		require.Contains(t, err.Error(), "is served by kcp itself", msgAndArgs...)
	}

	t.Logf("Publishing and binding a custom resource in %q", providerPath)
	widgets := newSchema("reserved.e2e.kcp.io", "widgets", "Widget")
	require.NoError(t, apply(t, providerPath, providerCfg, widgets, newExport("widgets", widgets)))
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := providerClient.Cluster(providerPath).ApisV1alpha2().APIBindings().Create(t.Context(), &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "widgets"},
			Spec: apisv1alpha2.APIBindingSpec{
				Reference: apisv1alpha2.BindingReference{
					Export: &apisv1alpha2.ExportBindingReference{
						Path: providerPath.String(),
						Name: "widgets",
					},
				},
			},
		}, metav1.CreateOptions{})
		return err == nil || apierrors.IsAlreadyExists(err), fmt.Sprintf("error creating APIBinding: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	widgetsGVR := schema.GroupVersionResource{Group: "reserved.e2e.kcp.io", Version: "v1", Resource: "widgets"}
	providerDynamic, err := kcpdynamic.NewForConfig(providerCfg)
	require.NoError(t, err)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := providerDynamic.Cluster(providerPath).Resource(widgetsGVR).Create(t.Context(), &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "reserved.e2e.kcp.io/v1",
				"kind":       "Widget",
				"metadata":   map[string]any{"name": "widget"},
			},
		}, metav1.CreateOptions{})
		return err == nil || apierrors.IsAlreadyExists(err), fmt.Sprintf("error creating Widget: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	vwCfg := rest.CopyConfig(providerCfg)
	vwCfg.Host = vwURL(t, providerClient, cfg, providerPath, "widgets", providerWorkspace, providerPath)
	vwDynamic, err := kcpdynamic.NewForConfig(vwCfg)
	require.NoError(t, err)

	t.Run("Verify that every API served without an APIBinding cannot be published", func(t *testing.T) {
		t.Parallel()

		bindings, err := providerClient.Cluster(providerPath).ApisV1alpha2().APIBindings().List(t.Context(), metav1.ListOptions{})
		require.NoError(t, err)
		bound := sets.New[schema.GroupResource]()
		for _, binding := range bindings.Items {
			for _, resource := range binding.Status.BoundResources {
				bound.Insert(schema.GroupResource{Group: resource.Group, Resource: resource.Resource})
			}
		}

		_, resourceLists, err := kubeClient.Cluster(providerPath).Discovery().ServerGroupsAndResources()
		require.NoError(t, err)
		reserved := sets.New[schema.GroupResource]()
		for _, resourceList := range resourceLists {
			gv, err := schema.ParseGroupVersion(resourceList.GroupVersion)
			require.NoError(t, err)
			for _, resource := range resourceList.APIResources {
				gr := schema.GroupResource{Group: gv.Group, Resource: resource.Name}
				if strings.Contains(resource.Name, "/") || bound.Has(gr) || reserved.Has(gr) {
					continue
				}
				reserved.Insert(gr)

				// a group kcp keeps to root is refused by its group, before the API is looked at
				requireRefused := requireReserved
				if helpers.IsRootOnlyGroup(gr.Group) {
					requireRefused = func(t *testing.T, err error, msgAndArgs ...any) {
						t.Helper()
						require.True(t, apierrors.IsForbidden(err), "expected Forbidden, got: %v", err)
						require.Contains(t, err.Error(), "is a reserved group", msgAndArgs...)
					}
				}

				sch := newSchema(gr.Group, gr.Resource, resource.Kind)
				_, err = providerClient.Cluster(providerPath).ApisV1alpha1().APIResourceSchemas().Create(t.Context(), sch, metav1.CreateOptions{})
				requireRefused(t, err, "APIResourceSchema for %s", gr)
				_, err = providerClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), newExport(gr.Resource, sch), metav1.CreateOptions{})
				requireRefused(t, err, "APIExport for %s", gr)
			}
		}

		assert.Contains(t, reserved, schema.GroupResource{Resource: "secrets"}, "discovery must cover the built-in APIs")
		assert.Contains(t, reserved, schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"}, "discovery must cover the CRD management API")
		assert.Contains(t, reserved, schema.GroupResource{Group: "apis.kcp.io", Resource: "apiexports"}, "discovery must cover the system CRDs")
	})

	t.Run("Verify that an existing APIExport cannot take over a reserved API", func(t *testing.T) {
		t.Parallel()

		secrets := newSchema("", "secrets", "Secret")

		t.Log("Updating the v1alpha2 APIExport")
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			export, err := providerClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), "widgets", metav1.GetOptions{})
			require.NoError(t, err)
			export.Spec.Resources = append(export.Spec.Resources, newExport("", secrets).Spec.Resources...)
			_, err = providerClient.Cluster(providerPath).ApisV1alpha2().APIExports().Update(t.Context(), export, metav1.UpdateOptions{})
			if apierrors.IsConflict(err) {
				return false, err.Error()
			}
			requireReserved(t, err)
			return true, ""
		}, wait.ForeverTestTimeout, 100*time.Millisecond)

		t.Log("Updating the v1alpha1 APIExport")
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			export, err := providerClient.Cluster(providerPath).ApisV1alpha1().APIExports().Get(t.Context(), "widgets", metav1.GetOptions{})
			require.NoError(t, err)
			export.Spec.LatestResourceSchemas = append(export.Spec.LatestResourceSchemas, secrets.Name)
			_, err = providerClient.Cluster(providerPath).ApisV1alpha1().APIExports().Update(t.Context(), export, metav1.UpdateOptions{})
			if apierrors.IsConflict(err) {
				return false, err.Error()
			}
			requireReserved(t, err)
			return true, ""
		}, wait.ForeverTestTimeout, 100*time.Millisecond)

		// v1alpha1 carries the resources it cannot represent in an annotation
		carried := `[{"group":"","name":"secrets","schema":"` + secrets.Name + `","storage":{"crd":{}}}]`

		t.Log("Creating a v1alpha2 APIExport with the annotation carrying resources for v1alpha1")
		annotated := newExport("annotated")
		annotated.Annotations = map[string]string{apisv1alpha2.ResourceSchemasAnnotation: carried}
		_, err := providerClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), annotated, metav1.CreateOptions{})
		require.True(t, apierrors.IsForbidden(err), "expected Forbidden, got: %v", err)
		require.Contains(t, err.Error(), apisv1alpha2.ResourceSchemasAnnotation)

		t.Log("Creating a v1alpha1 APIExport with that annotation")
		_, err = providerClient.Cluster(providerPath).ApisV1alpha1().APIExports().Create(t.Context(), &apisv1alpha1.APIExport{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "annotated",
				Annotations: map[string]string{apisv1alpha2.ResourceSchemasAnnotation: carried},
			},
		}, metav1.CreateOptions{})
		requireReserved(t, err)

		t.Log("Updating the v1alpha1 APIExport with that annotation")
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			export, err := providerClient.Cluster(providerPath).ApisV1alpha1().APIExports().Get(t.Context(), "widgets", metav1.GetOptions{})
			require.NoError(t, err)
			if export.Annotations == nil {
				export.Annotations = map[string]string{}
			}
			export.Annotations[apisv1alpha2.ResourceSchemasAnnotation] = carried
			_, err = providerClient.Cluster(providerPath).ApisV1alpha1().APIExports().Update(t.Context(), export, metav1.UpdateOptions{})
			if apierrors.IsConflict(err) {
				return false, err.Error()
			}
			requireReserved(t, err)
			return true, ""
		}, wait.ForeverTestTimeout, 100*time.Millisecond)

		t.Log("Server-side applying the APIResourceSchema and the APIExport")
		requireReserved(t, apply(t, providerPath, providerCfg, secrets))
		requireReserved(t, apply(t, providerPath, providerCfg, newExport("widgets", widgets, secrets)))
	})

	t.Run("Verify that write access to root does not allow publishing what kcp bootstraps there", func(t *testing.T) {
		t.Parallel()

		bootstrapExports, err := rootphase0.APIExports()
		require.NoError(t, err)
		var cacheExport *apisv1alpha2.APIExport
		for _, export := range bootstrapExports {
			if export.Name == "cache.kcp.io" {
				cacheExport = export
			}
		}
		require.NotNil(t, cacheExport, "kcp no longer bootstraps the cache.kcp.io APIExport")

		rootAdminClient, err := kcpclientset.NewForConfig(rest.CopyConfig(cfg))
		require.NoError(t, err)
		dryRun := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}

		t.Log("Creating a differently named APIExport from the bootstrap resources")
		renamed := cacheExport.DeepCopy()
		renamed.Name = "review-owned-cache"
		_, err = rootAdminClient.Cluster(core.RootCluster.Path()).ApisV1alpha2().APIExports().Create(t.Context(), renamed, dryRun)
		requireReserved(t, err)

		t.Log("Creating the bootstrap APIExport without being kcp")
		_, err = rootAdminClient.Cluster(core.RootCluster.Path()).ApisV1alpha2().APIExports().Create(t.Context(), cacheExport.DeepCopy(), dryRun)
		requireReserved(t, err)

		t.Log("Creating the bootstrap APIResourceSchemas without being kcp")
		for _, resource := range cacheExport.Spec.Resources {
			sch := newSchema(resource.Group, resource.Name, "Any")
			sch.Name = resource.Schema
			_, err = rootAdminClient.Cluster(core.RootCluster.Path()).ApisV1alpha1().APIResourceSchemas().Create(t.Context(), sch, dryRun)
			requireReserved(t, err, "APIResourceSchema %s", sch.Name)
		}
	})

	t.Run("Test the custom resource through the virtual workspace", func(t *testing.T) {
		t.Parallel()

		kcptestinghelpers.Eventually(t, func() (bool, string) {
			list, err := vwDynamic.Cluster(logicalcluster.Wildcard).Resource(widgetsGVR).List(t.Context(), metav1.ListOptions{})
			if err != nil {
				return false, err.Error()
			}
			return len(list.Items) == 1, fmt.Sprintf("expected one Widget, got %d", len(list.Items))
		}, wait.ForeverTestTimeout, 100*time.Millisecond)
	})

	t.Run("Verify that the virtual workspace does not serve reserved APIs", func(t *testing.T) {
		t.Parallel()

		for _, gvr := range []schema.GroupVersionResource{
			{Version: "v1", Resource: "secrets"},
			{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"},
			{Group: "apis.kcp.io", Version: "v1alpha2", Resource: "apiexports"},
		} {
			_, err := vwDynamic.Cluster(logicalcluster.Wildcard).Resource(gvr).List(t.Context(), metav1.ListOptions{})
			assert.True(t, apierrors.IsNotFound(err), "wildcard list of %s: expected NotFound, got: %v", gvr, err)
			_, err = vwDynamic.Cluster(logicalcluster.Wildcard).Resource(gvr).Watch(t.Context(), metav1.ListOptions{})
			assert.True(t, apierrors.IsNotFound(err), "wildcard watch of %s: expected NotFound, got: %v", gvr, err)
			_, err = vwDynamic.Cluster(logicalcluster.NewPath(providerWorkspace.Spec.Cluster)).Resource(gvr).Get(t.Context(), "any", metav1.GetOptions{})
			assert.True(t, apierrors.IsForbidden(err), "get of %s: expected Forbidden, got: %v", gvr, err)
		}
	})

	t.Run("Verify that reserved APIs are not served under an APIExport identity", func(t *testing.T) {
		t.Parallel()

		var identity string
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			export, err := providerClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), "widgets", metav1.GetOptions{})
			require.NoError(t, err)
			identity = export.Status.IdentityHash
			return identity != "", "waiting for the APIExport identity"
		}, wait.ForeverTestTimeout, 100*time.Millisecond)

		shardDynamic, err := kcpdynamic.NewForConfig(server.RootShardSystemMasterBaseConfig(t))
		require.NoError(t, err)

		for _, gvr := range []schema.GroupVersionResource{
			{Version: "v1", Resource: "secrets"},
			{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
			{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"},
			{Group: "apis.kcp.io", Version: "v1alpha2", Resource: "apiexports"},
		} {
			_, err := shardDynamic.Cluster(logicalcluster.Wildcard).Resource(gvr).List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err, "wildcard list of %s without identity", gvr)

			gvr.Resource += ":" + identity
			_, err = shardDynamic.Cluster(logicalcluster.Wildcard).Resource(gvr).List(t.Context(), metav1.ListOptions{})
			assert.True(t, apierrors.IsNotFound(err), "wildcard list of %s: expected NotFound, got: %v", gvr, err)
			_, err = shardDynamic.Cluster(logicalcluster.Wildcard).Resource(gvr).Watch(t.Context(), metav1.ListOptions{})
			assert.True(t, apierrors.IsNotFound(err), "wildcard watch of %s: expected NotFound, got: %v", gvr, err)
			_, err = shardDynamic.Cluster(core.RootCluster.Path()).Resource(gvr).List(t.Context(), metav1.ListOptions{})
			assert.True(t, apierrors.IsNotFound(err), "list of %s in root: expected NotFound, got: %v", gvr, err)
		}

		t.Log("The custom resource stays served under its identity")
		gvr := widgetsGVR
		gvr.Resource += ":" + identity
		list, err := shardDynamic.Cluster(logicalcluster.Wildcard).Resource(gvr).List(t.Context(), metav1.ListOptions{})
		if assert.NoError(t, err) {
			assert.Len(t, list.Items, 1)
		}
	})
}

// TestAPIExportClaimedReservedAPI claims a system CRD through the APIExport kcp bootstraps for it in root
// and verifies that the claim selector is applied.
func TestAPIExportClaimedReservedAPI(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)
	kcpClient, err := kcpclientset.NewForConfig(rest.CopyConfig(cfg))
	require.NoError(t, err)
	kubeClient, err := kcpkubernetesclientset.NewForConfig(rest.CopyConfig(cfg))
	require.NoError(t, err)
	dynamicClient, err := kcpdynamic.NewForConfig(rest.CopyConfig(cfg))
	require.NoError(t, err)

	rootExport, err := kcpClient.Cluster(core.RootCluster.Path()).ApisV1alpha2().APIExports().Get(t.Context(), "cache.kcp.io", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		t.Skip("kcp does not bootstrap the cache.kcp.io APIExport without the CacheAPIs feature gate")
	}
	require.NoError(t, err)
	require.NotEmpty(t, rootExport.Status.IdentityHash)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	claimerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithName("claimer"))
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath, kcptesting.WithName("consumer"))
	consumerCluster := logicalcluster.Name(consumerWorkspace.Spec.Cluster)

	framework.AdmitWorkspaceAccess(t.Context(), t, kubeClient, orgPath, []string{"claimer-admin"}, nil, false)
	framework.AdmitWorkspaceAccess(t.Context(), t, kubeClient, claimerPath, []string{"claimer-admin"}, nil, true)
	claimerCfg := server.ClientCAUserConfig(t, rest.CopyConfig(cfg), "claimer-admin")
	claimerClient, err := kcpclientset.NewForConfig(claimerCfg)
	require.NoError(t, err)

	cachedGVR := schema.GroupVersionResource{Group: "cache.kcp.io", Version: "v1alpha1", Resource: "clustercachedresources"}
	claim := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{Group: cachedGVR.Group, Resource: cachedGVR.Resource},
		IdentityHash:  rootExport.Status.IdentityHash,
		Verbs:         []string{"get", "list", "watch"},
	}
	claimedLabels := map[string]string{"reserved.e2e.example.io/claimed": "true"}

	t.Logf("Creating APIExport %s|claimer claiming %s and binding %s to it", claimerPath, cachedGVR.GroupResource(), consumerPath)
	_, err = claimerClient.Cluster(claimerPath).ApisV1alpha2().APIExports().Create(t.Context(), &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "claimer"},
		Spec:       apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{claim}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kcpClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Create(t.Context(), &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "claimer"},
			Spec: apisv1alpha2.APIBindingSpec{
				Reference: apisv1alpha2.BindingReference{
					Export: &apisv1alpha2.ExportBindingReference{
						Path: claimerPath.String(),
						Name: "claimer",
					},
				},
				PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{
					{
						ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
							PermissionClaim: claim,
							Selector: apisv1alpha2.PermissionClaimSelector{
								LabelSelector: metav1.LabelSelector{MatchLabels: claimedLabels},
							},
						},
						State: apisv1alpha2.ClaimAccepted,
					},
				},
			},
		}, metav1.CreateOptions{})
		return err == nil || apierrors.IsAlreadyExists(err), fmt.Sprintf("error creating APIBinding: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	t.Logf("Creating a claimed and an unclaimed ClusterCachedResource in %s", consumerPath)
	for name, marker := range map[string]struct {
		resource string
		labels   map[string]string
	}{
		"claimed-marker":   {"clusterroles", claimedLabels},
		"unclaimed-marker": {"clusterrolebindings", nil},
	} {
		obj := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": cachedGVR.GroupVersion().String(),
				"kind":       "ClusterCachedResource",
				"spec":       map[string]any{"group": "rbac.authorization.k8s.io", "version": "v1", "resource": marker.resource},
			},
		}
		obj.SetName(name)
		obj.SetLabels(marker.labels)
		_, err := dynamicClient.Cluster(consumerPath).Resource(cachedGVR).Create(t.Context(), obj, metav1.CreateOptions{})
		require.NoError(t, err, "failed to create %s", name)
	}

	claimerDynamic, err := kcpdynamic.NewForConfig(claimerCfg)
	require.NoError(t, err)
	_, err = claimerDynamic.Cluster(consumerCluster.Path()).Resource(cachedGVR).Get(t.Context(), "claimed-marker", metav1.GetOptions{})
	require.True(t, apierrors.IsForbidden(err), "direct read by the claimer: expected Forbidden, got: %v", err)

	vwCfg := rest.CopyConfig(claimerCfg)
	vwCfg.Host = vwURL(t, claimerClient, cfg, claimerPath, "claimer", consumerWorkspace, consumerPath)
	vwDynamic, err := kcpdynamic.NewForConfig(vwCfg)
	require.NoError(t, err)
	// listed returns the objects served to the claimer in all logical clusters, as cluster|name.
	listed := func() ([]string, error) {
		list, err := vwDynamic.Cluster(logicalcluster.Wildcard).Resource(cachedGVR).List(t.Context(), metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(list.Items))
		for _, item := range list.Items {
			names = append(names, logicalcluster.From(&item).String()+"|"+item.GetName())
		}
		return names, nil
	}

	t.Log("Verifying the claimer sees the claimed ClusterCachedResource only")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		names, err := listed()
		if err != nil {
			return false, err.Error()
		}
		return len(names) > 0, "nothing served yet"
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	names, err := listed()
	require.NoError(t, err)
	require.Equal(t, []string{consumerCluster.String() + "|claimed-marker"}, names, "only the object the claim was accepted for may be served")

	t.Log("Verifying a rejected claim serves nothing")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		binding, err := kcpClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Get(t.Context(), "claimer", metav1.GetOptions{})
		require.NoError(t, err)
		binding.Spec.PermissionClaims[0].State = apisv1alpha2.ClaimRejected
		_, err = kcpClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Update(t.Context(), binding, metav1.UpdateOptions{})
		return err == nil, fmt.Sprintf("error rejecting the claim: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		names, err := listed()
		if err != nil {
			return false, err.Error()
		}
		return len(names) == 0, fmt.Sprintf("still served: %v", names)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
}
