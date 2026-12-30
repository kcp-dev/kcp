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

package virtualresources

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	cachev1alpha1 "github.com/kcp-dev/sdk/apis/cache/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/reconciler/cache/apiexportreference"
	"github.com/kcp-dev/kcp/pkg/reconciler/cache/clustercachedresources"
	"github.com/kcp-dev/kcp/pkg/reconciler/cache/replication"
	"github.com/kcp-dev/kcp/pkg/reconciler/dynamicrestmapper"
)

const (
	providerCluster = logicalcluster.Name("provider-cluster")
	exportName      = "edges.example.com"
	exportUID       = types.UID("11111111-1111-1111-1111-111111111111")
)

// export is the APIExport as the shard serving it sees it.
func export(cluster logicalcluster.Name, name string, uid types.UID) *apisv1alpha2.APIExport {
	return &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			UID:         uid,
			Annotations: map[string]string{logicalcluster.AnnotationKey: cluster.String()},
		},
	}
}

// ownerReference is what the apiexportreference controller puts on the
// ClusterCachedResources it creates for an APIExport.
func ownerReference(name string, uid types.UID) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: apisv1alpha2.SchemeGroupVersion.String(),
		Kind:       "APIExport",
		Name:       name,
		UID:        uid,
	}
}

func cachedResource(name, referencedBy, referencedKind, group, version, resource string, names ...string) *cachev1alpha1.ClusterCachedResource {
	return &cachev1alpha1.ClusterCachedResource{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Annotations: map[string]string{
				apiexportreference.AnnotationReferencedBy:     referencedBy,
				clustercachedresources.AnnotationResourceKind: referencedKind,
			},
			OwnerReferences: []metav1.OwnerReference{ownerReference(exportName, exportUID)},
		},
		Spec: cachev1alpha1.ClusterCachedResourceSpec{
			GroupVersionResource: cachev1alpha1.GroupVersionResource{
				Group:    group,
				Version:  version,
				Resource: resource,
			},
			Names: names,
		},
	}
}

func serverWithCachedResources(crs ...*cachev1alpha1.ClusterCachedResource) *Server {
	return &Server{
		// Deliberately empty: it stands for the shard the APIExport is NOT on,
		// which is the whole point. Any resolution that reaches it fails.
		drm: dynamicrestmapper.NewDynamicRESTMapper(),
		listClusterCachedResources: func(logicalcluster.Name) ([]*cachev1alpha1.ClusterCachedResource, error) {
			return crs, nil
		},
	}
}

func reference(group, kind, name string) corev1.TypedLocalObjectReference {
	return corev1.TypedLocalObjectReference{APIGroup: ptr.To(group), Kind: kind, Name: name}
}

// The APIExport's own shard resolved the reference and recorded the result, so a
// shard that does not serve that logical cluster can still route the request.
// Before this, the RESTMapper lookup below was the only path and a cross-shard
// binding whose reference names a CRD failed with "no matches for kind".
func TestResolveReferenceGVRFromCachedResourceWithoutARESTMapping(t *testing.T) {
	t.Parallel()

	s := serverWithCachedResources(cachedResource(
		"apiexport-dataplaneendpointslices-abc", exportName, "DataPlaneEndpointSlice",
		"dataplane.example.com", "v1alpha1", "dataplaneendpointslices", exportName,
	))

	gvr, err := s.resolveReferenceGVR(export(providerCluster, exportName, exportUID),
		reference("dataplane.example.com", "DataPlaneEndpointSlice", exportName))
	require.NoError(t, err, "the reference must resolve without a RESTMapping for a foreign cluster")
	require.Equal(t, schema.GroupVersionResource{
		Group:    "dataplane.example.com",
		Version:  "v1alpha1",
		Resource: "dataplaneendpointslices",
	}, gvr)
}

// The object as it exists on a running installation today, annotations and spec
// copied verbatim. Nothing has to be rewritten for the lookup to work: the
// clustercachedresources controller already records the kind, so an existing
// ClusterCachedResource is enough.
func TestResolveReferenceGVRMatchesAnExistingClusterCachedResource(t *testing.T) {
	t.Parallel()

	live := &cachev1alpha1.ClusterCachedResource{
		ObjectMeta: metav1.ObjectMeta{
			Name: "apiexport-dataplaneendpointslices-s6j45qxx",
			Annotations: map[string]string{
				"cache.kcp.io/referenced-by":  "edges.providers.railgrid.ai",
				"cache.kcp.io/resource-kind":  "DataPlaneEndpointSlice",
				"cache.kcp.io/resource-scope": "Cluster",
				"kcp.io/cluster":              "cztw2bfo7ogneqbn",
				"kcp.io/path":                 "root:railgrid:providers:edges",
			},
			OwnerReferences: []metav1.OwnerReference{ownerReference("edges.providers.railgrid.ai", exportUID)},
		},
		Spec: cachev1alpha1.ClusterCachedResourceSpec{
			GroupVersionResource: cachev1alpha1.GroupVersionResource{
				Group:    "dataplane.railgrid.ai",
				Version:  "v1alpha1",
				Resource: "dataplaneendpointslices",
			},
			Names: []string{"edges.providers.railgrid.ai"},
		},
	}

	gvr, err := serverWithCachedResources(live).resolveReferenceGVR(
		export(logicalcluster.Name("cztw2bfo7ogneqbn"), "edges.providers.railgrid.ai", exportUID),
		reference("dataplane.railgrid.ai", "DataPlaneEndpointSlice", "edges.providers.railgrid.ai"))
	require.NoError(t, err)
	require.Equal(t, schema.GroupVersionResource{
		Group:    "dataplane.railgrid.ai",
		Version:  "v1alpha1",
		Resource: "dataplaneendpointslices",
	}, gvr)
}

// Matching is on all of export, kind, group and name: a near miss must not
// silently route a request to the wrong resource, it must fall through.
func TestResolveReferenceGVRIgnoresCachedResourcesThatDoNotMatch(t *testing.T) {
	t.Parallel()

	match := reference("dataplane.example.com", "DataPlaneEndpointSlice", exportName)
	for name, cr := range map[string]*cachev1alpha1.ClusterCachedResource{
		"another APIExport's reference": cachedResource("a", "other.example.com", "DataPlaneEndpointSlice",
			"dataplane.example.com", "v1alpha1", "dataplaneendpointslices", exportName),
		"another kind in the same group": cachedResource("b", exportName, "SomethingElse",
			"dataplane.example.com", "v1alpha1", "somethingelses", exportName),
		"another group": cachedResource("c", exportName, "DataPlaneEndpointSlice",
			"other.example.com", "v1alpha1", "dataplaneendpointslices", exportName),
		"another object of the right kind": cachedResource("d", exportName, "DataPlaneEndpointSlice",
			"dataplane.example.com", "v1alpha1", "dataplaneendpointslices", "a-different-slice"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := serverWithCachedResources(cr).resolveReferenceGVR(export(providerCluster, exportName, exportUID), match)
			require.Error(t, err, "a non-matching cached resource must not be used")
			require.True(t, meta.IsNoMatchError(err), "want the RESTMapper's no-match error, got %v", err)
		})
	}
}

// Annotations and spec are writable by anyone who may write ClusterCachedResources
// in the provider's workspace. An object that matches in every field but is not
// owned by the APIExport must not decide what its reference resolves to.
func TestResolveReferenceGVRIgnoresCachedResourcesTheAPIExportDoesNotOwn(t *testing.T) {
	t.Parallel()

	lookAlike := func(owners ...metav1.OwnerReference) *cachev1alpha1.ClusterCachedResource {
		cr := cachedResource("look-alike", exportName, "DataPlaneEndpointSlice",
			"dataplane.example.com", "v1", "secrets", exportName)
		cr.OwnerReferences = owners
		return cr
	}
	otherKind := ownerReference(exportName, exportUID)
	otherKind.Kind = "APIBinding"
	otherVersion := ownerReference(exportName, exportUID)
	otherVersion.APIVersion = "apis.kcp.io/v1alpha1"

	match := reference("dataplane.example.com", "DataPlaneEndpointSlice", exportName)
	for name, cr := range map[string]*cachev1alpha1.ClusterCachedResource{
		"no owner":                          lookAlike(),
		"owned by another APIExport":        lookAlike(ownerReference("other.example.com", exportUID)),
		"an earlier APIExport of that name": lookAlike(ownerReference(exportName, "22222222-2222-2222-2222-222222222222")),
		"an owner without a UID":            lookAlike(ownerReference(exportName, "")),
		"an owner of another kind":          lookAlike(otherKind),
		"an owner of another API version":   lookAlike(otherVersion),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := serverWithCachedResources(cr).resolveReferenceGVR(export(providerCluster, exportName, exportUID), match)
			require.Error(t, err, "a cached resource the APIExport does not own must not be used")
			require.True(t, meta.IsNoMatchError(err), "want the RESTMapper's no-match error, got %v", err)
		})
	}

	t.Run("an APIExport without a UID owns nothing", func(t *testing.T) {
		t.Parallel()
		_, err := serverWithCachedResources(lookAlike(ownerReference(exportName, ""))).
			resolveReferenceGVR(export(providerCluster, exportName, ""), match)
		require.True(t, meta.IsNoMatchError(err), "want the RESTMapper's no-match error, got %v", err)
	})
}

// On a shard that does not serve the APIExport both objects are replicas. The
// replica of the APIExport has a UID of its own and carries the original in an
// annotation, and that original is what the owner reference names.
func TestResolveReferenceGVROwnedByAReplicatedAPIExport(t *testing.T) {
	t.Parallel()

	replica := export(providerCluster, exportName, "99999999-9999-9999-9999-999999999999")
	replica.Annotations[replication.AnnotationKeyOriginalResourceUID] = string(exportUID)

	owned := cachedResource("apiexport-dataplaneendpointslices-abc", exportName, "DataPlaneEndpointSlice",
		"dataplane.example.com", "v1alpha1", "dataplaneendpointslices", exportName)
	match := reference("dataplane.example.com", "DataPlaneEndpointSlice", exportName)

	gvr, err := serverWithCachedResources(owned).resolveReferenceGVR(replica, match)
	require.NoError(t, err)
	require.Equal(t, "dataplaneendpointslices", gvr.Resource)

	// The replica's own UID is not the owner's.
	byReplicaUID := owned.DeepCopy()
	byReplicaUID.OwnerReferences = []metav1.OwnerReference{ownerReference(exportName, replica.UID)}
	_, err = serverWithCachedResources(byReplicaUID).resolveReferenceGVR(replica, match)
	require.True(t, meta.IsNoMatchError(err), "want the RESTMapper's no-match error, got %v", err)
}

// With nothing recorded yet, the RESTMapper is still consulted, so a reference
// to a type this shard does know about keeps working.
func TestResolveReferenceGVRFallsBackToTheRESTMapper(t *testing.T) {
	t.Parallel()

	s := serverWithCachedResources()
	_, err := s.resolveReferenceGVR(export(providerCluster, exportName, exportUID),
		reference("dataplane.example.com", "DataPlaneEndpointSlice", exportName))
	require.Error(t, err)
	require.True(t, meta.IsNoMatchError(err), "want the RESTMapper's no-match error, got %v", err)
}

// A listing failure is reported rather than quietly treated as "nothing cached",
// which would turn a transient informer problem into a wrong answer.
func TestResolveReferenceGVRPropagatesListErrors(t *testing.T) {
	t.Parallel()

	boom := errors.New("informer not synced")
	s := &Server{
		drm: dynamicrestmapper.NewDynamicRESTMapper(),
		listClusterCachedResources: func(logicalcluster.Name) ([]*cachev1alpha1.ClusterCachedResource, error) {
			return nil, boom
		},
	}
	_, err := s.resolveReferenceGVR(export(providerCluster, exportName, exportUID),
		reference("dataplane.example.com", "DataPlaneEndpointSlice", exportName))
	require.ErrorIs(t, err, boom)
}
