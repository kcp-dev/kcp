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

package context

import (
	"bytes"
	"context"
)

type applyRequestContextKeyType struct{}

// ApplyRequest carries what the generic patch handler does not hand to the
// storage of a server-side apply request, so that the storage can forward the
// request as an apply patch. It belongs to a single request.
type ApplyRequest struct {
	// Body is the apply configuration as sent by the client. It is complete once
	// the patch handler has read the request, i.e. before the storage is called.
	Body bytes.Buffer
	// Force is the force option of the request.
	Force *bool

	// BeforeAdmission and AfterAdmission are the content of the applied object
	// around the last run of the mutating admission.
	BeforeAdmission, AfterAdmission map[string]interface{}
}

// WithApplyRequest adds a server-side apply request to the context.
func WithApplyRequest(ctx context.Context, req *ApplyRequest) context.Context {
	return context.WithValue(ctx, applyRequestContextKeyType{}, req)
}

// ApplyRequestFrom returns the server-side apply request from the context, or
// nil if the request is not a server-side apply.
func ApplyRequestFrom(ctx context.Context) *ApplyRequest {
	req, _ := ctx.Value(applyRequestContextKeyType{}).(*ApplyRequest)
	return req
}
