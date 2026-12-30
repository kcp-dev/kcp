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

package apidefinition

import (
	"context"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/endpoints/handlers"
	"k8s.io/apiserver/pkg/registry/rest"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
)

// APIDefinition provides access to all the information needed to serve a given API resource.
type APIDefinition interface {
	// GetAPIResourceSchema returns the API schema this definition serves.
	GetAPIResourceSchema() *apisv1alpha1.APIResourceSchema

	// GetClusterName provides the name of the logical cluster where the resource specification comes from.
	GetClusterName() logicalcluster.Name

	// GetStorage provides the REST storage used to serve the resource.
	GetStorage() rest.Storage

	// GetSubResourceStorage provides the REST storage required to serve the given sub-resource.
	GetSubResourceStorage(subresource string) rest.Storage

	// GetRequestScope provides the handlers.RequestScope required to serve the resource.
	GetRequestScope() *handlers.RequestScope

	// GetSubResourceRequestScope provides the handlers.RequestScope required to serve the given sub-resource.
	GetSubResourceRequestScope(subresource string) *handlers.RequestScope

	// TearDown shuts down long-running connections.
	TearDown()
}

// RequestContexter is an optional interface of an APIDefinition.
// The context it returns is the one admission and storage serve the request with,
// so values of the definition a request was dispatched to stay fixed for the request.
// The request is authorized again with that context before it is served.
type RequestContexter interface {
	WithRequestContext(ctx context.Context) context.Context
}

type dispatchAuthorizationKey struct{}

// WithDispatchAuthorization marks the context of the authorization of a request for the definition it was dispatched to.
func WithDispatchAuthorization(ctx context.Context) context.Context {
	return context.WithValue(ctx, dispatchAuthorizationKey{}, true)
}

// IsDispatchAuthorization reports whether a request is authorized for the definition it was dispatched to.
// Its attributes passed the authorizer before the dispatch.
// That does not hold for any other authorization while the request is served, e.g. of a create by an update or a patch.
func IsDispatchAuthorization(ctx context.Context) bool {
	marked, _ := ctx.Value(dispatchAuthorizationKey{}).(bool)
	return marked
}

// APIDefinitionSet contains the APIDefinition objects for the APIs of an API domain.
type APIDefinitionSet map[schema.GroupVersionResource]APIDefinition

// APIDefinitionSetGetter provides access to the API definitions of a API domain, based on the API domain key.
type APIDefinitionSetGetter interface {
	GetAPIDefinitionSet(ctx context.Context, key dynamiccontext.APIDomainKey) (apis APIDefinitionSet, apisExist bool, err error)
}
