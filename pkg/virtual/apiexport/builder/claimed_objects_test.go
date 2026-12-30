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

package builder

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/apis/v1alpha2/permissionclaims"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/forwardingregistry"

	"github.com/kcp-dev/kcp/pkg/reservedapis"
)

var (
	matchAll      = apisv1alpha2.PermissionClaimSelector{MatchAll: true}
	matchReadable = apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"readable": "yes"}}}
)

// reservedAPIs returns the classification of the APIs kcp reserves.
func reservedAPIs(t *testing.T) func(schema.GroupResource) bool {
	t.Helper()
	classifier, err := reservedapis.New()
	require.NoError(t, err)
	return classifier.Reserved
}

func testClaim(resource schema.GroupResource, verbs ...string) apisv1alpha2.PermissionClaim {
	return apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{Group: resource.Group, Resource: resource.Resource},
		Verbs:         verbs,
	}
}

func testBinding(name string, selector apisv1alpha2.PermissionClaimSelector, claims ...apisv1alpha2.PermissionClaim) *apisv1alpha2.APIBinding {
	binding := &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       apisv1alpha2.APIBindingSpec{Reference: apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Name: "export"}}},
		Status:     apisv1alpha2.APIBindingStatus{APIExportClusterName: "provider"},
	}
	for _, claim := range claims {
		binding.Spec.PermissionClaims = append(binding.Spec.PermissionClaims, apisv1alpha2.AcceptablePermissionClaim{
			ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{PermissionClaim: claim, Selector: selector},
			State:                 apisv1alpha2.ClaimAccepted,
		})
	}
	return binding
}

// testStorage returns the storage of a claimed resource on top of objects.
func testStorage(t *testing.T, resource schema.GroupResource, bindings []*apisv1alpha2.APIBinding, objects []*unstructured.Unstructured) *forwardingregistry.StoreFuncs {
	t.Helper()

	matching := func(options *internalversion.ListOptions) *unstructured.UnstructuredList {
		list := &unstructured.UnstructuredList{}
		for _, object := range objects {
			if options.LabelSelector.Matches(labels.Set(object.GetLabels())) {
				list.Items = append(list.Items, *object)
			}
		}
		return list
	}
	storage := &forwardingregistry.StoreFuncs{
		ListFactoryFunc: func() runtime.Object { return &unstructured.UnstructuredList{} },
		GetterFunc: func(_ context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
			for _, object := range objects {
				if object.GetName() == name {
					return object, nil
				}
			}
			return nil, apierrors.NewNotFound(resource, name)
		},
		ListerFunc: func(_ context.Context, options *internalversion.ListOptions) (runtime.Object, error) {
			return matching(options), nil
		},
		CollectionDeleterFunc: func(_ context.Context, _ rest.ValidateObjectFunc, _ *metav1.DeleteOptions, options *internalversion.ListOptions) (runtime.Object, error) {
			deleted := matching(options)
			objects = slices.DeleteFunc(slices.Clone(objects), func(object *unstructured.Unstructured) bool {
				return options.LabelSelector.Matches(labels.Set(object.GetLabels()))
			})
			return deleted, nil
		},
		WatcherFunc: func(_ context.Context, options *internalversion.ListOptions) (watch.Interface, error) {
			watcher := watch.NewFakeWithChanSize(len(objects), false)
			for _, item := range matching(options).Items {
				watcher.Add(&item)
			}
			watcher.Stop()
			return watcher, nil
		},
	}

	claimKey, claimValue, err := permissionclaims.ToLabelKeyAndValue("provider", "export", testClaim(resource))
	require.NoError(t, err)
	claimed, _ := labels.SelectorFromSet(labels.Set{claimKey: claimValue}).Requirements()
	readable, err := readableRequirements(claimed)
	require.NoError(t, err)

	wrappers := &forwardingregistry.StorageWrappers{
		forwardingregistry.WithLabelSelector(readable.forRequest),
		&claimedObjects{
			reserved: reservedAPIs(t),
			getAPIExport: func(logicalcluster.Name, string) (*apisv1alpha2.APIExport, error) {
				return &apisv1alpha2.APIExport{Spec: apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{
					testClaim(resource, "*"),
					testClaim(schema.GroupResource{Group: resource.Group, Resource: resource.Resource + "/token"}, "*"),
				}}}, nil
			},
			getAPIBindings: func(cluster logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error) {
				if cluster != "consumer" {
					return nil, nil
				}
				return bindings, nil
			},
		},
	}
	wrappers.Decorate(resource, storage)
	return storage
}

// testObject returns an object carrying the claim label, and the labels denying to list and watch it if denied is set.
func testObject(t *testing.T, resource schema.GroupResource, name string, readable, denied bool) *unstructured.Unstructured {
	t.Helper()

	key, value, err := permissionclaims.ToLabelKeyAndValue("provider", "export", testClaim(resource))
	require.NoError(t, err)
	objectLabels := map[string]string{key: value}
	if readable {
		objectLabels["readable"] = "yes"
	}
	if denied {
		objectLabels[permissionclaims.ToNoListLabelKey(key)] = permissionclaims.ClaimDeniedLabelValue
		objectLabels[permissionclaims.ToNoWatchLabelKey(key)] = permissionclaims.ClaimDeniedLabelValue
	}
	u := &unstructured.Unstructured{Object: map[string]any{"data": map[string]any{"password": "hunter2"}}}
	u.SetName(name)
	u.SetLabels(objectLabels)
	u.SetAnnotations(map[string]string{logicalcluster.AnnotationKey: "consumer"})
	return u
}

func testContext(t *testing.T, cluster genericapirequest.Cluster, verb, subresource string) context.Context {
	t.Helper()
	ctx := genericapirequest.WithCluster(t.Context(), cluster)
	ctx = genericapirequest.WithRequestInfo(ctx, &genericapirequest.RequestInfo{Verb: verb, Subresource: subresource})
	return dynamiccontext.WithAPIDomainKey(ctx, "provider/export")
}

func itemNames(t *testing.T, obj runtime.Object) []string {
	t.Helper()
	list, ok := obj.(*unstructured.UnstructuredList)
	require.True(t, ok, "unexpected type %T", obj)
	names := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		names = append(names, item.GetName())
	}
	return names
}

func watchedNames(ctx context.Context, t *testing.T, storage *forwardingregistry.StoreFuncs) []string {
	t.Helper()
	watcher, err := storage.Watch(ctx, &internalversion.ListOptions{})
	require.NoError(t, err)
	var names []string
	for event := range watcher.ResultChan() {
		u, ok := event.Object.(*unstructured.Unstructured)
		require.True(t, ok, "unexpected type %T", event.Object)
		names = append(names, u.GetName())
	}
	return names
}

// TestClaimedObjects validates that an object needs a single claim both granting the verb and selecting it.
func TestClaimedObjects(t *testing.T) {
	t.Parallel()

	secrets := schema.GroupResource{Resource: "secrets"}
	token := schema.GroupResource{Resource: "secrets/token"}
	createAll := testBinding("create-all", matchAll, testClaim(secrets, "create"))
	useSelected := testBinding("use-selected", matchReadable, testClaim(secrets, "get", "list", "watch", "update", "patch", "deletecollection"), testClaim(token, "create"))
	consumer := genericapirequest.Cluster{Name: "consumer"}
	wildcard := genericapirequest.Cluster{Wildcard: true}

	for order, bindings := range map[string][]*apisv1alpha2.APIBinding{
		"create first": {createAll, useSelected},
		"create last":  {useSelected, createAll},
	} {
		// labels denying the read are missing on objects labeled before a claim was revoked
		for state, denied := range map[string]bool{"up to date labels": true, "stale labels": false} {
			t.Run(order+", "+state, func(t *testing.T) {
				t.Parallel()

				objects := []*unstructured.Unstructured{
					testObject(t, secrets, "selected", true, false),
					testObject(t, secrets, "unselected", false, denied),
				}
				storage := testStorage(t, secrets, bindings, objects)

				for _, request := range [][2]string{{"get", ""}, {"update", ""}, {"patch", ""}, {"get", "status"}, {"create", "token"}} {
					ctx := testContext(t, consumer, request[0], request[1])
					_, err := storage.Get(ctx, "selected", &metav1.GetOptions{})
					require.NoError(t, err, "%v of the selected object", request)
					_, err = storage.Get(ctx, "unselected", &metav1.GetOptions{})
					require.True(t, apierrors.IsNotFound(err), "%v of the unselected object: %v", request, err)
				}

				// lists and watches rely on the labels
				if denied {
					for _, cluster := range []genericapirequest.Cluster{consumer, wildcard} {
						list, err := storage.List(testContext(t, cluster, "list", ""), &internalversion.ListOptions{})
						require.NoError(t, err)
						require.Equal(t, []string{"selected"}, itemNames(t, list), "list, wildcard %v", cluster.Wildcard)
						require.Equal(t, []string{"selected"}, watchedNames(testContext(t, cluster, "watch", ""), t, storage), "watch, wildcard %v", cluster.Wildcard)
					}
				}

				// a wildcard request names no logical cluster whose APIBindings could grant it
				_, err := storage.Get(testContext(t, wildcard, "get", ""), "selected", &metav1.GetOptions{})
				require.True(t, apierrors.IsNotFound(err), "wildcard get: %v", err)
				deleted, err := storage.DeleteCollection(testContext(t, wildcard, "deletecollection", ""), nil, &metav1.DeleteOptions{}, &internalversion.ListOptions{})
				require.NoError(t, err)
				require.Empty(t, itemNames(t, deleted), "wildcard deletecollection")

				deleted, err = storage.DeleteCollection(testContext(t, consumer, "deletecollection", ""), nil, &metav1.DeleteOptions{}, &internalversion.ListOptions{})
				require.NoError(t, err)
				require.Equal(t, []string{"selected"}, itemNames(t, deleted))
			})
		}
	}
}

func TestClaimedObjects_severalSelectors(t *testing.T) {
	t.Parallel()

	secrets := schema.GroupResource{Resource: "secrets"}
	verbs := testClaim(secrets, "get", "deletecollection")
	matchOther := apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"other": "yes"}}}
	readableBinding, otherBinding := testBinding("a", matchReadable, verbs), testBinding("b", matchOther, verbs)
	withOther := func(object *unstructured.Unstructured) *unstructured.Unstructured {
		object.SetLabels(labels.Merge(object.GetLabels(), labels.Set{"other": "yes"}))
		return object
	}
	consumer := genericapirequest.Cluster{Name: "consumer"}

	cases := map[string]struct {
		bindings []*apisv1alpha2.APIBinding
		expected []string
	}{
		"both bindings":           {bindings: []*apisv1alpha2.APIBinding{readableBinding, otherBinding}, expected: []string{"readable", "other", "both"}},
		"both bindings, reversed": {bindings: []*apisv1alpha2.APIBinding{otherBinding, readableBinding}, expected: []string{"readable", "other", "both"}},
		// the labels of the objects still are those of both bindings
		"one binding is gone": {bindings: []*apisv1alpha2.APIBinding{otherBinding}, expected: []string{"other", "both"}},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			objects := []*unstructured.Unstructured{
				testObject(t, secrets, "readable", true, false),
				withOther(testObject(t, secrets, "other", false, false)),
				withOther(testObject(t, secrets, "both", true, false)),
				testObject(t, secrets, "neither", false, true),
			}
			storage := testStorage(t, secrets, cas.bindings, objects)

			var got []string
			for _, object := range objects {
				_, err := storage.Get(testContext(t, consumer, "get", ""), object.GetName(), &metav1.GetOptions{})
				if err == nil {
					got = append(got, object.GetName())
					continue
				}
				require.True(t, apierrors.IsNotFound(err), "get of %s: %v", object.GetName(), err)
			}
			require.Equal(t, cas.expected, got, "get")

			deleted, err := storage.DeleteCollection(testContext(t, consumer, "deletecollection", ""), nil, &metav1.DeleteOptions{}, &internalversion.ListOptions{})
			require.NoError(t, err)
			require.ElementsMatch(t, cas.expected, itemNames(t, deleted), "deletecollection")
		})
	}
}

// TestClaimedObjects_notReservedWithoutIdentity validates that an API which is not reserved is not provided without the identity it is stored with.
func TestClaimedObjects_notReservedWithoutIdentity(t *testing.T) {
	t.Parallel()

	cowboys := schema.GroupResource{Group: "wildwest.dev", Resource: "cowboys"}
	objects := []*unstructured.Unstructured{testObject(t, cowboys, "readable", true, false)}
	storage := testStorage(t, cowboys, []*apisv1alpha2.APIBinding{testBinding("a", matchAll, testClaim(cowboys, "get", "deletecollection"))}, objects)
	consumer := genericapirequest.Cluster{Name: "consumer"}

	_, err := storage.Get(testContext(t, consumer, "get", ""), "readable", &metav1.GetOptions{})
	require.ErrorContains(t, err, "not a reserved API", "get")
	_, err = storage.DeleteCollection(testContext(t, consumer, "deletecollection", ""), nil, &metav1.DeleteOptions{}, &internalversion.ListOptions{})
	require.ErrorContains(t, err, "not a reserved API", "deletecollection")
}

func TestClaimedObjects_apiBindings(t *testing.T) {
	t.Parallel()

	apiBindings := apisv1alpha2.Resource("apibindings")
	own := testObject(t, apiBindings, "own", false, false)
	require.NoError(t, unstructured.SetNestedField(own.Object, "export", "spec", "reference", "export", "name"))
	require.NoError(t, unstructured.SetNestedField(own.Object, "provider", "status", "apiExportClusterName"))
	unrelated := testObject(t, apiBindings, "unrelated", false, true)
	storage := testStorage(t, apiBindings, []*apisv1alpha2.APIBinding{testBinding("own", matchAll, testClaim(apiBindings, "create"))}, []*unstructured.Unstructured{own, unrelated})
	consumer := genericapirequest.Cluster{Name: "consumer"}

	_, err := storage.Get(testContext(t, consumer, "get", ""), "own", &metav1.GetOptions{})
	require.NoError(t, err, "APIBinding to the APIExport must stay readable")
	_, err = storage.Get(testContext(t, consumer, "update", ""), "own", &metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "APIBinding to the APIExport must not be writable without a claim")
	_, err = storage.Get(testContext(t, consumer, "get", ""), "unrelated", &metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "create-only claim must not disclose unrelated APIBindings")

	list, err := storage.List(testContext(t, consumer, "list", ""), &internalversion.ListOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"own"}, itemNames(t, list))
}
