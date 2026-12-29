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

package apiserver

import (
	"context"
	"io"
	"net/http"
	"strings"

	metainternalversionscheme "k8s.io/apimachinery/pkg/apis/meta/internalversion/scheme"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/admission"

	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
)

// withApplyRequest makes the body and the force option of server-side apply
// requests available to the storage through the request context. The body is
// recorded while the patch handler reads it, hence subject to its size limit.
func withApplyRequest(req *http.Request) *http.Request {
	contentType, _, _ := strings.Cut(req.Header.Get("Content-Type"), ";")
	if types.PatchType(contentType) != types.ApplyYAMLPatchType || req.Body == nil {
		return req
	}

	options := &metav1.PatchOptions{}
	if err := metainternalversionscheme.ParameterCodec.DecodeParameters(req.URL.Query(), metav1.SchemeGroupVersion, options); err != nil {
		// The patch handler rejects the request with the same error.
		return req
	}

	apply := &dynamiccontext.ApplyRequest{Force: options.Force}
	req = req.WithContext(dynamiccontext.WithApplyRequest(req.Context(), apply))
	req.Body = &recordingBody{Reader: io.TeeReader(req.Body, &apply.Body), Closer: req.Body}
	return req
}

type recordingBody struct {
	io.Reader
	io.Closer
}

// applyRecordingAdmission records what the mutating admission changes on objects
// of server-side apply requests.
type applyRecordingAdmission struct {
	admission.Interface
}

var _ admission.MutationInterface = applyRecordingAdmission{}
var _ admission.ValidationInterface = applyRecordingAdmission{}

func (a applyRecordingAdmission) Admit(ctx context.Context, attrs admission.Attributes, o admission.ObjectInterfaces) error {
	mutator, ok := a.Interface.(admission.MutationInterface)
	if !ok {
		return nil
	}
	apply := dynamiccontext.ApplyRequestFrom(ctx)
	obj, isUnstructured := attrs.GetObject().(runtime.Unstructured)
	if apply == nil || !isUnstructured {
		return mutator.Admit(ctx, attrs, o)
	}

	apply.BeforeAdmission = runtime.DeepCopyJSON(obj.UnstructuredContent())
	if err := mutator.Admit(ctx, attrs, o); err != nil {
		return err
	}
	apply.AfterAdmission = runtime.DeepCopyJSON(obj.UnstructuredContent())
	return nil
}

func (a applyRecordingAdmission) Validate(ctx context.Context, attrs admission.Attributes, o admission.ObjectInterfaces) error {
	if validator, ok := a.Interface.(admission.ValidationInterface); ok {
		return validator.Validate(ctx, attrs, o)
	}
	return nil
}
