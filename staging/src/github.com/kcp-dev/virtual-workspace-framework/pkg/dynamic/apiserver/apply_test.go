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
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/audit"
	"k8s.io/apiserver/pkg/authorization/authorizerfactory"
	apirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/apiserver/pkg/util/compatibility"
	"k8s.io/utils/ptr"

	"github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/apidefinition"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
)

func TestWithApplyRequest(t *testing.T) {
	t.Parallel()

	const body = "kind: Foo\n"
	for name, tc := range map[string]struct {
		contentType, query string
		want               bool
		wantForce          *bool
	}{
		"apply":                         {contentType: "application/apply-patch+yaml", want: true},
		"apply with parameters, forced": {contentType: "application/apply-patch+yaml; charset=utf-8", query: "?force=true", want: true, wantForce: ptr.To(true)},
		"apply, not forced":             {contentType: "application/apply-patch+yaml", query: "?force=false", want: true, wantForce: ptr.To(false)},
		"merge patch":                   {contentType: "application/merge-patch+json"},
		"no content type":               {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			original := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/foo"+tc.query, strings.NewReader(body))
			original.Header.Set("Content-Type", tc.contentType)

			req := withApplyRequest(original)
			got, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, body, string(got), "the patch handler must still get the body")

			apply := dynamiccontext.ApplyRequestFrom(req.Context())
			if !tc.want {
				require.Nil(t, apply)
				return
			}
			require.NotNil(t, apply)
			require.Equal(t, body, apply.Body.String())
			require.Equal(t, tc.wantForce, apply.Force)
		})
	}
}

type fakeAdmission struct {
	*admission.Handler
	admitErr, validateErr error
}

func (f fakeAdmission) Admit(_ context.Context, a admission.Attributes, _ admission.ObjectInterfaces) error {
	if f.admitErr != nil {
		return f.admitErr
	}
	a.GetObject().(*unstructured.Unstructured).SetLabels(map[string]string{"added": "1"})
	return nil
}

func (f fakeAdmission) Validate(context.Context, admission.Attributes, admission.ObjectInterfaces) error {
	return f.validateErr
}

func TestApplyRecordingAdmission(t *testing.T) {
	t.Parallel()

	newObject := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{"metadata": map[string]interface{}{"name": "foo"}}}
	}
	attributes := func(obj *unstructured.Unstructured) admission.Attributes {
		return admission.NewAttributesRecord(obj, nil, schema.GroupVersionKind{}, "", "foo", schema.GroupVersionResource{}, "", admission.Update, nil, false, nil)
	}
	mutated := newObject()
	mutated.SetLabels(map[string]string{"added": "1"})
	handler := admission.NewHandler(admission.Update)
	failure := errors.New("failure")

	t.Run("records the changes", func(t *testing.T) {
		t.Parallel()
		apply := &dynamiccontext.ApplyRequest{}
		obj := newObject()
		require.NoError(t, applyRecordingAdmission{fakeAdmission{Handler: handler}}.Admit(dynamiccontext.WithApplyRequest(t.Context(), apply), attributes(obj), nil))
		require.Equal(t, mutated, obj)
		require.Equal(t, newObject().Object, apply.BeforeAdmission)
		require.Equal(t, mutated.Object, apply.AfterAdmission)
	})
	t.Run("still mutates other requests", func(t *testing.T) {
		t.Parallel()
		obj := newObject()
		require.NoError(t, applyRecordingAdmission{fakeAdmission{Handler: handler}}.Admit(t.Context(), attributes(obj), nil))
		require.Equal(t, mutated, obj)
	})
	t.Run("returns errors", func(t *testing.T) {
		t.Parallel()
		a := applyRecordingAdmission{fakeAdmission{Handler: handler, admitErr: failure, validateErr: failure}}
		ctx := dynamiccontext.WithApplyRequest(t.Context(), &dynamiccontext.ApplyRequest{})
		require.ErrorIs(t, a.Admit(ctx, attributes(newObject()), nil), failure)
		require.ErrorIs(t, a.Validate(ctx, attributes(newObject()), nil), failure)
	})
	t.Run("tolerates admission that neither mutates nor validates", func(t *testing.T) {
		t.Parallel()
		a := applyRecordingAdmission{handler}
		require.NoError(t, a.Admit(t.Context(), attributes(newObject()), nil))
		require.NoError(t, a.Validate(t.Context(), attributes(newObject()), nil))
	})
}

// applyStorage records the apply request that the handler hands to the storage.
type applyStorage struct {
	live *unstructured.Unstructured
	got  *dynamiccontext.ApplyRequest
}

func (s *applyStorage) New() runtime.Object { return &unstructured.Unstructured{} }
func (s *applyStorage) Destroy()            {}

func (s *applyStorage) Get(context.Context, string, *metav1.GetOptions) (runtime.Object, error) {
	return s.live, nil
}

func (s *applyStorage) GetResetFields() map[fieldpath.APIVersion]*fieldpath.Set { return nil }

func (s *applyStorage) Update(ctx context.Context, _ string, objInfo rest.UpdatedObjectInfo, _ rest.ValidateObjectFunc, _ rest.ValidateObjectUpdateFunc, _ bool, _ *metav1.UpdateOptions) (runtime.Object, bool, error) {
	s.got = dynamiccontext.ApplyRequestFrom(ctx)
	obj, err := objInfo.UpdatedObject(ctx, s.live)
	return obj, false, err
}

// The storage has to get the request as sent by the client, together with what the
// mutating admission changes.
func TestResourceHandlerHandsApplyToStorage(t *testing.T) {
	t.Parallel()

	const (
		applyBody = "apiVersion: stable.example.com/v1beta1\nkind: Example\nmetadata:\n  name: foo\n"
		mergeBody = `{"metadata":{"annotations":{"foo":"bar"}}}`
	)
	for name, tc := range map[string]struct {
		patchType types.PatchType
		body      string
		want      bool
	}{
		"apply":       {patchType: types.ApplyYAMLPatchType, body: applyBody, want: true},
		"merge patch": {patchType: types.MergePatchType, body: mergeBody},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			gvr := schema.GroupVersionResource{Group: "stable.example.com", Version: "v1beta1", Resource: "examples"}
			storage := &applyStorage{live: &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "stable.example.com/v1beta1", "kind": "Example",
				"metadata": map[string]interface{}{"name": "foo", "uid": "uid", "resourceVersion": "5"},
			}}}

			config := genericapiserver.NewConfig(codecs)
			config.ExternalAddress = "localhost:443"
			config.EffectiveVersion = compatibility.DefaultBuildEffectiveVersion()
			config.Authorization.Authorizer = authorizerfactory.NewAlwaysAllowAuthorizer()
			resourceSchema := exampleAPIResourceSchema()
			resourceSchema.Spec.Versions[0].Subresources = apiextensionsv1.CustomResourceSubresources{}
			require.NoError(t, resourceSchema.Spec.Versions[0].SetSchema(&apiextensionsv1.JSONSchemaProps{Type: "object"}))
			definition, err := CreateServingInfoFor(config.Complete(nil), resourceSchema, gvr.Version,
				func(schema.GroupVersionResource, schema.GroupVersionKind, schema.GroupVersionKind, runtime.ObjectTyper, rest.TableConvertor, bool, apiservervalidation.SchemaValidator, map[string]apiservervalidation.SchemaValidator, *structuralschema.Structural) (rest.Storage, map[string]rest.Storage) {
					return storage, nil
				})
			require.NoError(t, err)
			apis := mockedAPISetRetriever(apidefinition.APIDefinitionSet{gvr: definition})
			handler, err := newResourceHandler(apis, nil, nil, nil, http.NotFoundHandler(), fakeAdmission{Handler: admission.NewHandler(admission.Update)}, nil, 0, 0, 0, nil)
			require.NoError(t, err)

			const path = "/apis/stable.example.com/v1beta1/examples/foo"
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, path+"?fieldManager=applier", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", string(tc.patchType))
			ctx := dynamiccontext.WithAPIDomainKey(req.Context(), "domain")
			ctx = audit.WithAuditContext(ctx)
			ctx = apirequest.WithRequestInfo(ctx, &apirequest.RequestInfo{
				Verb: "patch", APIGroup: gvr.Group, APIVersion: gvr.Version, Resource: gvr.Resource, Name: "foo", Path: path, IsResourceRequest: true,
			})
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req.WithContext(ctx))

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.Contains(t, recorder.Body.String(), `"added":"1"`, "the mutating admission must run")
			if !tc.want {
				require.Nil(t, storage.got)
				return
			}
			require.NotNil(t, storage.got)
			require.Equal(t, tc.body, storage.got.Body.String())
			require.NotContains(t, storage.got.BeforeAdmission["metadata"], "labels")
			require.Equal(t, map[string]interface{}{"added": "1"}, storage.got.AfterAdmission["metadata"].(map[string]interface{})["labels"])
		})
	}
}
