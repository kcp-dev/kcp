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
	"context"
	"errors"
	"strings"

	"github.com/kcp-dev/logicalcluster/v3"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
)

// Request describes a request to the APIExport virtual workspace.
type Request struct {
	// ExportCluster and ExportName name the APIExport the request is served for.
	ExportCluster logicalcluster.Name
	ExportName    string
	// DispatchedTo is the API definition the request was dispatched to.
	DispatchedTo Dispatch
	// Dispatched is false before the request was dispatched to an API.
	Dispatched bool
}

// RequestFrom returns what the context tells about a request to the APIExport virtual workspace.
func RequestFrom(ctx context.Context) (Request, error) {
	cluster, name, found := strings.Cut(string(dynamiccontext.APIDomainKeyFrom(ctx)), "/")
	if !found {
		return Request{}, errors.New("invalid API domain key")
	}
	dispatch, dispatched := DispatchFrom(ctx)
	return Request{
		ExportCluster: logicalcluster.Name(cluster),
		ExportName:    name,
		DispatchedTo:  dispatch,
		Dispatched:    dispatched,
	}, nil
}

// Dispatch describes the API definition a request was dispatched to.
type Dispatch struct {
	// IdentityHash is the identity the request is forwarded with, empty for reserved APIs.
	IdentityHash string
	// Claimed reports whether the API is served through a permission claim of the APIExport.
	Claimed bool
	// ClaimedIdentityHash is the identity of that permission claim.
	ClaimedIdentityHash string
}

type dispatchKey struct{}

// WithDispatch adds the API definition the request was dispatched to the context.
func WithDispatch(ctx context.Context, dispatch Dispatch) context.Context {
	return context.WithValue(ctx, dispatchKey{}, dispatch)
}

// DispatchFrom returns the API definition the request was dispatched to.
// The bool is false before the request was dispatched to an API.
func DispatchFrom(ctx context.Context) (Dispatch, bool) {
	dispatch, ok := ctx.Value(dispatchKey{}).(Dispatch)
	return dispatch, ok
}
