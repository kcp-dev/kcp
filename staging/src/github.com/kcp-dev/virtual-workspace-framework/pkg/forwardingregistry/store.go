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

package forwardingregistry

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	dynamicextension "github.com/kcp-dev/virtual-workspace-framework/pkg/client/dynamic"
)

// StoreFuncs holds proto-functions that can be mutated by successive actors to wrap behavior.
// Ultimately you can pick and choose which functions to expose in the end, depending on how much
// of REST storage you need.
type StoreFuncs struct {
	FactoryFunc
	ListFactoryFunc
	DestroyerFunc

	GetterFunc
	CreaterFunc
	NamedCreaterFunc
	GracefulDeleterFunc
	CollectionDeleterFunc
	ListerFunc
	UpdaterFunc
	WatcherFunc

	TableConvertorFunc
	CategoriesProviderFunc
	ResetFieldsStrategyFunc
}

type Strategy interface {
	rest.RESTCreateStrategy
	rest.ResetFieldsStrategy
}

type DynamicClusterClientFunc func(ctx context.Context) (kcpdynamic.ClusterInterface, error)

func DefaultDynamicDelegatedStoreFuncs(
	factory FactoryFunc,
	listFactory ListFactoryFunc,
	destroyerFunc DestroyerFunc,
	strategy Strategy,
	tableConvertor rest.TableConvertor,
	resource schema.GroupVersionResource,
	apiExportIdentityHash string,
	categories []string,
	dynamicClusterClientFunc DynamicClusterClientFunc,
	subResources []string,
	patchConflictRetryBackoff wait.Backoff,
	stopWatchesCh <-chan struct{},
) *StoreFuncs {
	client := clientGetter(dynamicClusterClientFunc, strategy.NamespaceScoped(), resource, apiExportIdentityHash)
	listerWatcher := listerWatcherGetter(dynamicClusterClientFunc, strategy.NamespaceScoped(), resource, apiExportIdentityHash)
	s := &StoreFuncs{}
	s.FactoryFunc = factory
	s.ListFactoryFunc = listFactory
	s.DestroyerFunc = destroyerFunc
	s.GetterFunc = func(ctx context.Context, name string, options *metav1.GetOptions) (runtime.Object, error) {
		delegate, err := client(ctx)
		if err != nil {
			return nil, err
		}

		return delegate.Get(ctx, name, *options, subResources...)
	}
	s.CreaterFunc = func(ctx context.Context, obj runtime.Object, createValidation rest.ValidateObjectFunc, options *metav1.CreateOptions) (runtime.Object, error) {
		unstructuredObj, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return nil, fmt.Errorf("not an Unstructured: %T", obj)
		}

		if err := createValidation(ctx, obj); err != nil {
			return nil, err
		}

		delegate, err := client(ctx)
		if err != nil {
			return nil, err
		}

		return delegate.Create(ctx, unstructuredObj, *options, subResources...)
	}
	s.NamedCreaterFunc = func(ctx context.Context, name string, obj runtime.Object, createValidation rest.ValidateObjectFunc, options *metav1.CreateOptions) (runtime.Object, error) {
		unstructuredObj, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return nil, fmt.Errorf("not an Unstructured: %T", obj)
		}

		if err := createValidation(ctx, obj); err != nil {
			return nil, err
		}

		delegate, err := client(ctx)
		if err != nil {
			return nil, err
		}

		unstructuredObj = unstructuredObj.DeepCopy()
		unstructuredObj.SetName(name)

		return delegate.Create(ctx, unstructuredObj, *options, subResources...)
	}
	s.GracefulDeleterFunc = func(ctx context.Context, name string, deleteValidation rest.ValidateObjectFunc, options *metav1.DeleteOptions) (runtime.Object, bool, error) {
		delegate, err := client(ctx)
		if err != nil {
			return nil, false, err
		}

		preDeleteObj, err := delegate.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, false, err
		}

		err = deleteValidation(ctx, preDeleteObj)
		if err != nil {
			return nil, false, err
		}

		// Validate the UID before proceeding.
		options, err = deleteOptionsFor(resource.GroupResource(), name, options, preDeleteObj.GetUID())
		if err != nil {
			return nil, false, err
		}

		deleter, err := dynamicextension.NewDeleterWithResults(delegate)
		if err != nil {
			return nil, false, err
		}

		obj, status, err := deleter.DeleteWithResult(ctx, name, *options, subResources...)
		if err != nil {
			return nil, false, err
		}

		deletedImmediately := status != http.StatusAccepted

		if obj.GetObjectKind().GroupVersionKind() == metav1.Unversioned.WithKind("Status") {
			// The DELETE request made to the downstream API server can either return the full object,
			// or a Status object, depending on some options and immediate deletion.
			// In the later case, the default encoder does not have the Status kind GVK registered,
			// and fails to serialize it to the response, when it's provided as an unstructured,
			// so we do the conversion upfront.
			status := &metav1.Status{}
			err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.UnstructuredContent(), status)
			return status, deletedImmediately, err
		}

		return obj, deletedImmediately, nil
	}
	s.CollectionDeleterFunc = func(ctx context.Context, deleteValidation rest.ValidateObjectFunc, options *metav1.DeleteOptions, listOptions *metainternalversion.ListOptions) (runtime.Object, error) {
		delegate, err := client(ctx)
		if err != nil {
			return nil, err
		}

		deleter, err := dynamicextension.NewDeleterWithResults(delegate)
		if err != nil {
			return nil, err
		}

		var v1ListOptions metav1.ListOptions
		err = metainternalversion.Convert_internalversion_ListOptions_To_v1_ListOptions(listOptions, &v1ListOptions, nil)
		if err != nil {
			return nil, err
		}

		return deleter.DeleteCollectionWithResult(ctx, *options, v1ListOptions)
	}
	s.ListerFunc = func(ctx context.Context, options *metainternalversion.ListOptions) (runtime.Object, error) {
		var v1ListOptions metav1.ListOptions
		if err := metainternalversion.Convert_internalversion_ListOptions_To_v1_ListOptions(options, &v1ListOptions, nil); err != nil {
			return nil, err
		}

		delegate, err := listerWatcher(ctx)
		if err != nil {
			return nil, err
		}

		list, err := delegate.List(ctx, v1ListOptions)
		if apierrors.IsNotFound(err) {
			// The resource (identity) is not served on this shard - e.g. a
			// resource claimed from another APIExport that has no binding on this
			// shard. There is nothing to list here; return an empty list instead
			// of a 404 so wildcard consumers aggregating across shards/endpoints
			// are not wedged by a shard that simply holds none of these objects.
			return listFactory(), nil
		}
		return list, err
	}
	s.UpdaterFunc = func(ctx context.Context, name string, objInfo rest.UpdatedObjectInfo, createValidation rest.ValidateObjectFunc, updateValidation rest.ValidateObjectUpdateFunc, forceAllowCreate bool, options *metav1.UpdateOptions) (runtime.Object, bool, error) {
		delegate, err := client(ctx)
		if err != nil {
			return nil, false, err
		}

		requestInfo, _ := genericapirequest.RequestInfoFrom(ctx)

		doUpdate := func() (*unstructured.Unstructured, error) {
			needToCreate := false
			oldObj, err := s.Get(ctx, name, &metav1.GetOptions{})
			if err != nil {
				// Continue on 404 when forceAllowCreate is enabled,
				// or for PATCH requests, so server-side apply requests
				// for non-existent objects can still be processed.
				if !apierrors.IsNotFound(err) ||
					!forceAllowCreate &&
						(requestInfo == nil || requestInfo.Verb != "patch") {
					return nil, err
				}

				// This needs to be the zero value of the object and not nil. This matches the normal rest/storage
				// flows. Additionally, if oldObj were nil, the call the objInfo.UpdatedObject below would return an
				// error because one of the transformers wouldn't be able to extract metadata for oldObj.
				oldObj = &unstructured.Unstructured{}
				needToCreate = true
			}

			// The following call returns a 404 error for non server-side apply
			// requests, i.e., for json, merge and strategic-merge PATCH requests,
			// as it's not possible to construct the updated object out of the patch
			// alone, when the object does not already exist.
			// For server-side apply, the computed object is used as the body of the
			// PUT request below, to create the object from the apply patch.
			obj, err := objInfo.UpdatedObject(ctx, oldObj)
			if err != nil {
				return nil, err
			}

			unstructuredObj, ok := obj.(*unstructured.Unstructured)
			if !ok {
				return nil, fmt.Errorf("not an Unstructured: %T", obj)
			}

			if needToCreate {
				// The object does not currently exist.
				// We switch to calling a create operation on the forwarding registry.
				// This enables support for server-side apply requests, to create non-existent objects.
				//
				// Before creating the object, we want to run the admission chain (including the authorization)
				// to make sure that we're allowed to create objects.
				if err := createValidation(ctx, obj); err != nil {
					return nil, err
				}

				return delegate.Create(ctx, unstructuredObj, updateToCreateOptions(options), subResources...)
			}

			if err := updateValidation(ctx, obj, oldObj); err != nil {
				return nil, err
			}

			// Validate the UID before proceeding.
			unstructuredObj, err = withUIDOf(resource.GroupResource(), name, unstructuredObj, oldObj)
			if err != nil {
				return nil, err
			}

			return delegate.Update(ctx, unstructuredObj, *options, subResources...)
		}

		if requestInfo != nil && requestInfo.Verb == "patch" {
			var result *unstructured.Unstructured
			err := retry.RetryOnConflict(patchConflictRetryBackoff, func() error {
				var err error
				result, err = doUpdate()
				return err
			})
			return result, false, err
		}

		result, err := doUpdate()
		return result, false, err
	}

	s.WatcherFunc = func(ctx context.Context, options *metainternalversion.ListOptions) (watch.Interface, error) {
		var v1ListOptions metav1.ListOptions
		if err := metainternalversion.Convert_internalversion_ListOptions_To_v1_ListOptions(options, &v1ListOptions, nil); err != nil {
			return nil, err
		}
		delegate, err := listerWatcher(ctx)
		if err != nil {
			return nil, err
		}

		watchCtx, cancelFn := context.WithCancel(ctx)
		go func() {
			select {
			case <-stopWatchesCh:
				cancelFn()
			case <-ctx.Done():
				return
			}
		}()

		w, err := delegate.Watch(watchCtx, v1ListOptions)
		if apierrors.IsNotFound(err) {
			if ptr.Deref(v1ListOptions.SendInitialEvents, false) {
				// A WatchList client treats the stream as its initial list and
				// waits for the server to close that list with an
				// "initial-events-end" bookmark before it considers its store
				// synced. An empty watch sends no such bookmark, and never
				// errors either, so there is nothing to make the client relist:
				// it waits forever. Surface the NotFound instead, which the
				// client retries, picking the resource up once this shard
				// serves it.
				return nil, err
			}
			// See ListerFunc: the resource is not served on this shard. Return a
			// watch that yields no events and stays open until the (request- or
			// stop-bounded) context is done, instead of surfacing a 404. Objects
			// that later appear on this shard are picked up on the next relist.
			return newEmptyWatch(watchCtx), nil
		}
		return w, err
	}
	s.TableConvertorFunc = tableConvertor.ConvertToTable
	s.CategoriesProviderFunc = func() []string {
		return categories
	}
	s.ResetFieldsStrategyFunc = strategy.GetResetFields
	return s
}

func clientGetter(dynamicClusterClientFunc DynamicClusterClientFunc, namespaceScoped bool, resource schema.GroupVersionResource, apiExportIdentityHash string) func(ctx context.Context) (dynamic.ResourceInterface, error) {
	return func(ctx context.Context) (dynamic.ResourceInterface, error) {
		cluster, err := genericapirequest.ValidClusterFrom(ctx)
		if err != nil {
			return nil, apiErrorBadRequest(err)
		}

		gvr := resource
		clusterName := cluster.Name
		if apiExportIdentityHash != "" {
			gvr.Resource += ":" + apiExportIdentityHash
		}

		dynamicClusterClient, err := dynamicClusterClientFunc(ctx)
		if err != nil {
			return nil, fmt.Errorf("error generating dynamic client: %w", err)
		}

		if namespaceScoped {
			if namespace, ok := genericapirequest.NamespaceFrom(ctx); ok {
				return dynamicClusterClient.Cluster(clusterName.Path()).Resource(gvr).Namespace(namespace), nil
			} else {
				return nil, apiErrorBadRequest(fmt.Errorf("there should be a Namespace context in a request for a namespaced resource: %s", gvr.String()))
			}
		} else {
			return dynamicClusterClient.Cluster(clusterName.Path()).Resource(gvr), nil
		}
	}
}

type listerWatcher interface {
	List(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error)
	Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error)
}

func listerWatcherGetter(dynamicClusterClientFunc DynamicClusterClientFunc, namespaceScoped bool, resource schema.GroupVersionResource, apiExportIdentityHash string) func(ctx context.Context) (listerWatcher, error) {
	return func(ctx context.Context) (listerWatcher, error) {
		cluster, err := genericapirequest.ValidClusterFrom(ctx)
		if err != nil {
			return nil, apiErrorBadRequest(err)
		}
		gvr := resource
		if apiExportIdentityHash != "" {
			gvr.Resource += ":" + apiExportIdentityHash
		}
		namespace, namespaceSet := genericapirequest.NamespaceFrom(ctx)

		dynamicClusterClient, err := dynamicClusterClientFunc(ctx)
		if err != nil {
			return nil, fmt.Errorf("error generating dynamic client: %w", err)
		}

		switch {
		case cluster.Wildcard:
			if namespaceScoped && namespaceSet && namespace != metav1.NamespaceAll {
				return nil, apiErrorBadRequest(fmt.Errorf("cross-cluster LIST and WATCH are required to be cross-namespace, not scoped to namespace %s", namespace))
			}
			return dynamicClusterClient.Resource(gvr), nil
		default:
			if namespaceScoped {
				if !namespaceSet {
					return nil, apiErrorBadRequest(fmt.Errorf("there should be a Namespace context in a request for a namespaced resource: %s", gvr.String()))
				}
				return dynamicClusterClient.Cluster(cluster.Name.Path()).Resource(gvr).Namespace(namespace), nil
			}
			return dynamicClusterClient.Cluster(cluster.Name.Path()).Resource(gvr), nil
		}
	}
}

// emptyWatch is a watch.Interface that produces no events and closes when its
// context is done. It is returned when a forwarded resource is not served on the
// local shard, so wildcard consumers see an empty (but open) watch instead of a
// 404.
type emptyWatch struct {
	ch   chan watch.Event
	once sync.Once
}

func newEmptyWatch(ctx context.Context) *emptyWatch {
	w := &emptyWatch{ch: make(chan watch.Event)}
	go func() {
		<-ctx.Done()
		w.Stop()
	}()
	return w
}

func (w *emptyWatch) Stop() { w.once.Do(func() { close(w.ch) }) }

func (w *emptyWatch) ResultChan() <-chan watch.Event { return w.ch }

// updateToCreateOptions creates a CreateOptions with the same field values as the provided PatchOptions.
func updateToCreateOptions(uo *metav1.UpdateOptions) metav1.CreateOptions {
	co := metav1.CreateOptions{
		DryRun:          uo.DryRun,
		FieldManager:    uo.FieldManager,
		FieldValidation: uo.FieldValidation,
	}
	co.TypeMeta.SetGroupVersionKind(metav1.SchemeGroupVersion.WithKind("CreateOptions"))
	return co
}

// apiErrorBadRequest returns a apierrors.StatusError with a BadRequest reason.
func apiErrorBadRequest(err error) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusBadRequest,
		Message: err.Error(),
	}}
}

// deleteOptionsFor returns options that only delete the object with uid.
func deleteOptionsFor(resource schema.GroupResource, name string, options *metav1.DeleteOptions, uid types.UID) (*metav1.DeleteOptions, error) {
	if options.Preconditions != nil && options.Preconditions.UID != nil && *options.Preconditions.UID != uid {
		return nil, apierrors.NewConflict(resource, name, fmt.Errorf("the UID in the precondition (%s) does not match the UID of the object (%s)", *options.Preconditions.UID, uid))
	}
	bound := options.DeepCopy()
	if bound.Preconditions == nil {
		bound.Preconditions = &metav1.Preconditions{}
	}
	bound.Preconditions.UID = &uid
	return bound, nil
}

// withUIDOf returns obj with the UID of existing, so an update only applies to that object.
func withUIDOf(resource schema.GroupResource, name string, obj *unstructured.Unstructured, existing runtime.Object) (*unstructured.Unstructured, error) {
	existingMeta, err := meta.Accessor(existing)
	if err != nil {
		return nil, fmt.Errorf("reading the metadata of the existing object: %w", err)
	}
	if uid := obj.GetUID(); uid != "" && uid != existingMeta.GetUID() {
		return nil, apierrors.NewConflict(resource, name, fmt.Errorf("the UID in the object (%s) does not match the UID of the existing object (%s)", uid, existingMeta.GetUID()))
	}
	bound := obj.DeepCopy()
	bound.SetUID(existingMeta.GetUID())
	return bound, nil
}
