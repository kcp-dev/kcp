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
	"errors"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/forwardingregistry"

	"github.com/kcp-dev/kcp/pkg/authorization"
	"github.com/kcp-dev/kcp/pkg/permissionclaim"
	"github.com/kcp-dev/kcp/pkg/virtual/apiexport/controllers/apireconciler"
)

// claimedObjects is a storage wrapper restricting requests to a logical cluster to the objects selected by a permission claim that also grants the verb.
// LIST and WATCH requests are not restricted, these are filtered by their labels (at the time of writing - if that ever changes this needs to be reconsidered).
type claimedObjects struct {
	getAPIExport   func(cluster logicalcluster.Name, name string) (*apisv1alpha2.APIExport, error)
	getAPIBindings func(cluster logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error)
	reserved       func(resource schema.GroupResource) bool
}

var _ forwardingregistry.StorageWrapper = &claimedObjects{}

// Decorate implements forwardingregistry.StorageWrapper.
func (c *claimedObjects) Decorate(resource schema.GroupResource, storage *forwardingregistry.StoreFuncs) {
	delegateGetter := storage.GetterFunc
	storage.GetterFunc = func(ctx context.Context, name string, options *metav1.GetOptions) (runtime.Object, error) {
		obj, err := delegateGetter.Get(ctx, name, options)
		if err != nil {
			return nil, err
		}

		// writes and subresources read the object too, so the verb is not always get
		info, ok := genericapirequest.RequestInfoFrom(ctx)
		if !ok {
			return nil, errors.New("no request info in context")
		}
		provided, err := c.provided(ctx, resource, info.Verb, obj)
		if err != nil {
			return nil, err
		}
		if !provided {
			return nil, apierrors.NewNotFound(resource, name)
		}
		return obj, nil
	}

	delegateCollectionDeleter := storage.CollectionDeleterFunc
	storage.CollectionDeleterFunc = func(ctx context.Context, deleteValidation rest.ValidateObjectFunc, options *metav1.DeleteOptions, listOptions *internalversion.ListOptions) (runtime.Object, error) {
		selectors, err := c.selectors(ctx, resource, "deletecollection")
		if err != nil {
			return nil, err
		}

		// a label selector cannot express the union of selectors
		var deleted *unstructured.UnstructuredList
		for _, selector := range selectors {
			requirements, selectable := selector.Requirements()
			if !selectable {
				continue
			}
			claimOptions := listOptions.DeepCopy()
			if claimOptions.LabelSelector == nil {
				claimOptions.LabelSelector = labels.Everything()
			}
			claimOptions.LabelSelector = claimOptions.LabelSelector.Add(requirements...)

			obj, err := delegateCollectionDeleter.DeleteCollection(ctx, deleteValidation, options, claimOptions)
			if err != nil {
				return nil, err
			}
			list, ok := obj.(*unstructured.UnstructuredList)
			if !ok {
				return nil, fmt.Errorf("expected an UnstructuredList, got %T", obj)
			}
			if deleted != nil {
				list.Items = append(deleted.Items, list.Items...)
			}
			deleted = list
		}
		if deleted == nil {
			return storage.ListFactoryFunc(), nil
		}
		return deleted, nil
	}
}

// provided reports whether obj is provided to the APIExport for verb.
func (c *claimedObjects) provided(ctx context.Context, resource schema.GroupResource, verb string, obj runtime.Object) (bool, error) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return false, fmt.Errorf("expected an Unstructured, got %T", obj)
	}

	// APIBindings to the APIExport are readable without a claim
	if verb == "get" && resource == apisv1alpha2.Resource("apibindings") {
		exportCluster, exportName, err := apiExportFrom(ctx)
		if err != nil {
			return false, err
		}
		if bindsAPIExport(u, exportCluster, exportName) {
			return true, nil
		}
	}

	selectors, err := c.selectors(ctx, resource, verb)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(selectors, func(selector labels.Selector) bool {
		return selector.Matches(labels.Set(u.GetLabels()))
	}), nil
}

// selectors returns the selectors of the permission claims granting verb on resource, or its subresource in the request.
func (c *claimedObjects) selectors(ctx context.Context, resource schema.GroupResource, verb string) ([]labels.Selector, error) {
	cluster, err := genericapirequest.ValidClusterFrom(ctx)
	if err != nil {
		return nil, fmt.Errorf("error getting valid cluster from context: %w", err)
	}
	identityHash := apireconciler.IdentityHashFrom(ctx)
	if identityHash == "" && !c.reserved(resource) {
		// without an identity the claims of every identity would grant the request
		return nil, fmt.Errorf("%s is served without an identity but is not a reserved API", resource)
	}
	exportCluster, exportName, err := apiExportFrom(ctx)
	if err != nil {
		return nil, err
	}
	export, err := c.getAPIExport(exportCluster, exportName)
	if err != nil {
		return nil, fmt.Errorf("error getting APIExport: %w", err)
	}
	bindings, err := c.getAPIBindings(cluster.Name)
	if err != nil {
		return nil, fmt.Errorf("error getting APIBindings: %w", err)
	}

	attr := authorizer.AttributesRecord{
		Verb:            verb,
		APIGroup:        resource.Group,
		Resource:        resource.Resource,
		ResourceRequest: true,
	}
	if info, ok := genericapirequest.RequestInfoFrom(ctx); ok {
		attr.Subresource = info.Subresource
	}

	claimed := authorization.APIExportSelectors(export, authorization.APIBindingsForExport(bindings, exportCluster.String(), exportName), attr, identityHash)
	selectors := make([]labels.Selector, 0, len(claimed))
	for _, selector := range claimed {
		selectors = append(selectors, permissionclaim.AsSelector(selector))
	}
	return selectors, nil
}

// bindsAPIExport reports whether u is an APIBinding to the APIExport.
func bindsAPIExport(u *unstructured.Unstructured, exportCluster logicalcluster.Name, exportName string) bool {
	path, _, _ := unstructured.NestedString(u.Object, "spec", "reference", "export", "path")
	name, _, _ := unstructured.NestedString(u.Object, "spec", "reference", "export", "name")
	cluster, _, _ := unstructured.NestedString(u.Object, "status", "apiExportClusterName")

	binding := &apisv1alpha2.APIBinding{
		Spec: apisv1alpha2.APIBindingSpec{
			Reference: apisv1alpha2.BindingReference{
				Export: &apisv1alpha2.ExportBindingReference{
					Path: path,
					Name: name,
				},
			},
		},
		Status: apisv1alpha2.APIBindingStatus{APIExportClusterName: cluster},
	}
	return len(authorization.APIBindingsForExport([]*apisv1alpha2.APIBinding{binding}, exportCluster.String(), exportName)) > 0
}

// apiExportFrom returns the APIExport of the API domain in ctx.
func apiExportFrom(ctx context.Context) (logicalcluster.Name, string, error) {
	cluster, name, found := strings.Cut(string(dynamiccontext.APIDomainKeyFrom(ctx)), "/")
	if !found {
		return "", "", errors.New("invalid API domain key")
	}
	return logicalcluster.Name(cluster), name, nil
}

func isWildcard(ctx context.Context) bool {
	cluster := genericapirequest.ClusterFrom(ctx)
	return cluster != nil && cluster.Wildcard
}
