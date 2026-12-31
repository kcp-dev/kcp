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

package forwardingregistry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiextensions-apiserver/pkg/apiserver"
	"k8s.io/apiextensions-apiserver/pkg/crdserverscheme"
	"k8s.io/apiextensions-apiserver/pkg/registry/customresource"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/yaml"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/warning"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	kubetesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpfakedynamic "github.com/kcp-dev/client-go/third_party/k8s.io/client-go/dynamic/fake"
	kcptesting "github.com/kcp-dev/client-go/third_party/k8s.io/client-go/testing"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
)

func applyTestObject(labels map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "example.dev/v1",
		"kind":       "Foo",
		"metadata":   map[string]interface{}{"name": "foo", "labels": labels},
	}}
}

var testGVR = schema.GroupVersionResource{Group: "example.dev", Version: "v1", Resource: "foos"}

func newApplyRequest(body string) *dynamiccontext.ApplyRequest {
	req := &dynamiccontext.ApplyRequest{}
	req.Body.WriteString(body)
	return req
}

func decodeTestConfig(t *testing.T, apply *dynamiccontext.ApplyRequest) map[string]interface{} {
	t.Helper()
	config, err := decodeApplyConfig(apply.Body.Bytes())
	require.NoError(t, err)
	return config
}

func TestDecodeApplyConfig(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"empty":     "",
		"null":      "null",
		"comment":   "# comment\n",
		"no object": "[]",
		"malformed": "{",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := decodeApplyConfig([]byte(body))
			require.True(t, apierrors.IsBadRequest(err), "got: %v", err)
		})
	}

	got, err := decodeApplyConfig([]byte("spec:\n  big: 9007199254740993\n"))
	require.NoError(t, err)
	require.Equal(t, map[string]interface{}{"spec": map[string]interface{}{"big": int64(9007199254740993)}}, got)
}

type warningRecorder []string

func (r *warningRecorder) AddWarning(_, text string) { *r = append(*r, text) }

func TestApplyForwarderCheckStrictDecoding(t *testing.T) {
	t.Parallel()

	const duplicates = `{"status":{"a":1,"a":2,"b":1,"b":2}}`
	for name, tc := range map[string]struct {
		body, validation string
		wantErr          bool
		wantWarnings     int
	}{
		"strict":             {body: duplicates, validation: metav1.FieldValidationStrict, wantErr: true},
		"strict, no problem": {body: `{"status":{"a":1}}`, validation: metav1.FieldValidationStrict},
		"warn":               {body: duplicates, validation: metav1.FieldValidationWarn, wantWarnings: 2},
		"default":            {body: duplicates, wantWarnings: 2},
		"ignore":             {body: duplicates, validation: metav1.FieldValidationIgnore},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var warnings warningRecorder
			forwarder := &applyForwarder{apply: newApplyRequest(tc.body), options: &metav1.UpdateOptions{FieldValidation: tc.validation}}
			err := forwarder.checkStrictDecoding(warning.WithWarningRecorder(t.Context(), &warnings))
			require.Equal(t, tc.wantErr, apierrors.IsBadRequest(err), "got: %v", err)
			require.Len(t, warnings, tc.wantWarnings)
			for _, text := range warnings {
				_, err := utilnet.NewWarningHeader(299, "-", text)
				require.NoError(t, err, "the warning cannot be sent to the client")
			}
		})
	}
}

func TestOverlayChanges(t *testing.T) {
	t.Parallel()

	before := applyTestObject(map[string]interface{}{"mine": "1", "other": "1", "removed": "1"}).Object
	after := applyTestObject(map[string]interface{}{"mine": "1", "other": "1", "selector": "1"}).Object

	for name, tc := range map[string]struct {
		dst, want map[string]interface{}
	}{
		"adds only what changed": {
			dst:  map[string]interface{}{"metadata": map[string]interface{}{"labels": map[string]interface{}{"mine": "1"}}},
			want: map[string]interface{}{"metadata": map[string]interface{}{"labels": map[string]interface{}{"mine": "1", "selector": "1"}}},
		},
		"creates missing parents": {
			dst:  map[string]interface{}{"metadata": nil},
			want: map[string]interface{}{"metadata": map[string]interface{}{"labels": map[string]interface{}{"selector": "1"}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			overlayChanges(tc.dst, before, after)
			require.Equal(t, tc.want, tc.dst)
		})
	}
}

func TestApplyForwarderPreconditions(t *testing.T) {
	t.Parallel()

	obj := applyTestObject(nil)
	obj.SetResourceVersion("5")
	obj.SetUID("uid")

	for name, tc := range map[string]struct {
		body    string
		wantErr func(error) bool
	}{
		"no metadata":               {body: `{"kind":"Foo"}`},
		"null metadata":             {body: `{"metadata":null}`},
		"empty values":              {body: `{"metadata":{"resourceVersion":"","uid":null}}`},
		"same values":               {body: `{"metadata":{"resourceVersion":"5","uid":"uid"}}`},
		"other resourceVersion":     {body: `{"metadata":{"resourceVersion":"6"}}`, wantErr: apierrors.IsConflict},
		"other uid":                 {body: `{"metadata":{"uid":"other"}}`, wantErr: apierrors.IsConflict},
		"numeric resourceVersion":   {body: `{"metadata":{"resourceVersion":5}}`, wantErr: apierrors.IsBadRequest},
		"malformed resourceVersion": {body: `{"metadata":{"resourceVersion":{}}}`, wantErr: apierrors.IsBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			forwarder := &applyForwarder{resource: testGVR.GroupResource(), config: decodeTestConfig(t, newApplyRequest(tc.body))}
			err := forwarder.checkPreconditions("foo", obj)
			if tc.wantErr != nil {
				require.True(t, tc.wantErr(err), "got: %v", err)
				require.False(t, isRetriableApplyConflict(err))
				return
			}
			require.NoError(t, err)

			config := forwarder.config
			require.NoError(t, bindToObject(config, obj))
			require.Equal(t, map[string]interface{}{"resourceVersion": "5", "uid": "uid"}, config["metadata"])
		})
	}

	err := bindToObject(map[string]interface{}{"metadata": "foo"}, obj)
	require.True(t, apierrors.IsBadRequest(err), "got: %v", err)
}

// A client can bind its request to the object it has read, even if the ownership
// left by an interrupted create has to be converted first.
func TestApplyForwarderPreconditionsWithAdoption(t *testing.T) {
	t.Parallel()

	live := applyTestObject(nil)
	live.SetResourceVersion("5")
	live.SetUID("uid")
	live.SetManagedFields([]metav1.ManagedFieldsEntry{{
		Manager: applyCreateManager("applier"), Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "example.dev/v1",
		FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(`{"f:spec":{}}`),
	}})
	var forwarded []byte
	delegate := fake.NewSimpleDynamicClient(runtime.NewScheme())
	delegate.PrependReactor("patch", "foos", func(action kubetesting.Action) (bool, runtime.Object, error) {
		patch := action.(kubetesting.PatchAction)
		if patch.GetPatchType() == types.JSONPatchType {
			live = live.DeepCopy()
			live.SetResourceVersion("6")
		} else {
			forwarded = patch.GetPatch()
		}
		return true, live, nil
	})
	apply := newApplyRequest(`{"metadata":{"resourceVersion":"5"}}`)
	forwarder := &applyForwarder{
		resource: testGVR.GroupResource(),
		delegate: delegate.Resource(testGVR),
		getter: GetterFunc(func(context.Context, string, *metav1.GetOptions) (runtime.Object, error) {
			return live, nil
		}),
		apply:   apply,
		config:  decodeTestConfig(t, apply),
		options: &metav1.UpdateOptions{FieldManager: "applier"},
	}
	_, err := forwarder.update(t.Context(), "foo", rest.DefaultUpdatedObjectInfo(applyTestObject(nil)), nil,
		func(context.Context, runtime.Object, runtime.Object) error { return nil })
	require.NoError(t, err)
	require.JSONEq(t, `{"metadata":{"resourceVersion":"6","uid":"uid"}}`, string(forwarded))
}

func TestCreateForApply(t *testing.T) {
	t.Parallel()

	const manager = "applier"
	fields := metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:mine":{}}}}`)
	applyEntry := metav1.ManagedFieldsEntry{Manager: manager, Operation: metav1.ManagedFieldsOperationApply, APIVersion: "example.dev/v1", FieldsType: "FieldsV1", FieldsV1: fields}
	createEntry := applyEntry
	createEntry.Manager = applyCreateManager(manager)
	createEntry.Operation = metav1.ManagedFieldsOperationUpdate

	conflict := apierrors.NewConflict(testGVR.GroupResource(), "foo", errors.New("changed"))

	for name, tc := range map[string]struct {
		dryRun      []string
		patchErrors []error
		wantPatches int
		wantManager string
	}{
		"converts the ownership":                       {wantPatches: 1, wantManager: manager},
		"does not write after a dry run":               {dryRun: []string{metav1.DryRunAll}, wantManager: manager},
		"retries when the object changed":              {patchErrors: []error{conflict, conflict}, wantPatches: 3, wantManager: manager},
		"succeeds with a recoverable state on failure": {patchErrors: []error{errors.New("boom")}, wantPatches: 1, wantManager: createEntry.Manager},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var live *unstructured.Unstructured
			var patches int
			client := fake.NewSimpleDynamicClient(runtime.NewScheme())
			client.PrependReactor("create", "foos", func(action kubetesting.Action) (bool, runtime.Object, error) {
				live = action.(kubetesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
				live.SetResourceVersion("1")
				live.SetManagedFields([]metav1.ManagedFieldsEntry{createEntry})
				return true, live.DeepCopy(), nil
			})
			getter := GetterFunc(func(context.Context, string, *metav1.GetOptions) (runtime.Object, error) {
				return live.DeepCopy(), nil
			})
			client.PrependReactor("patch", "foos", func(action kubetesting.Action) (bool, runtime.Object, error) {
				patches++
				if patches <= len(tc.patchErrors) {
					return true, nil, tc.patchErrors[patches-1]
				}
				var ops []struct {
					Path  string
					Value json.RawMessage
				}
				if err := json.Unmarshal(action.(kubetesting.PatchAction).GetPatch(), &ops); err != nil {
					return true, nil, err
				}
				var managedFields []metav1.ManagedFieldsEntry
				if err := json.Unmarshal(ops[0].Value, &managedFields); err != nil {
					return true, nil, err
				}
				live.SetManagedFields(managedFields)
				return true, live.DeepCopy(), nil
			})
			var delegate dynamic.ResourceInterface = client.Resource(testGVR)

			computed := applyTestObject(map[string]interface{}{"mine": "1"})
			computed.SetManagedFields([]metav1.ManagedFieldsEntry{applyEntry})
			got, err := createForApply(t.Context(), delegate, getter, computed, &metav1.UpdateOptions{FieldManager: manager, DryRun: tc.dryRun})
			require.NoError(t, err)
			require.Equal(t, tc.wantPatches, patches)
			require.Len(t, got.GetManagedFields(), 1)
			require.Equal(t, tc.wantManager, got.GetManagedFields()[0].Manager)

			if len(tc.dryRun) > 0 {
				return
			}
			// Whatever happened, the next apply ends up with the proper owner.
			got, err = adoptApplyCreate(t.Context(), delegate, live, manager)
			require.NoError(t, err)
			require.Len(t, got.GetManagedFields(), 1)
			require.Equal(t, manager, got.GetManagedFields()[0].Manager)
			require.Equal(t, metav1.ManagedFieldsOperationApply, got.GetManagedFields()[0].Operation)

			// Other managers do not adopt it.
			require.False(t, needsApplyAdoption(got, "other"))
		})
	}
}

// The client must not get, nor modify, an object that it has not created and that
// is hidden from it.
func TestCreateForApplyDoesNotFollowOtherObjects(t *testing.T) {
	t.Parallel()

	const manager = "applier"
	other := applyTestObject(map[string]interface{}{"owner": "other"})
	other.SetUID("other")
	other.SetManagedFields([]metav1.ManagedFieldsEntry{{
		Manager: applyCreateManager(manager), Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "example.dev/v1",
		FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:owner":{}}}}`),
	}})

	for name, get := range map[string]GetterFunc{
		"hidden": func(_ context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
			return nil, apierrors.NewNotFound(testGVR.GroupResource(), name)
		},
		"replaced": func(context.Context, string, *metav1.GetOptions) (runtime.Object, error) {
			return other.DeepCopy(), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := fake.NewSimpleDynamicClient(runtime.NewScheme())
			client.PrependReactor("create", "foos", func(action kubetesting.Action) (bool, runtime.Object, error) {
				created := action.(kubetesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
				created.SetUID("created")
				return true, created, nil
			})
			client.PrependReactor("get", "foos", func(kubetesting.Action) (bool, runtime.Object, error) {
				return true, other.DeepCopy(), nil
			})
			patches := 0
			client.PrependReactor("patch", "foos", func(kubetesting.Action) (bool, runtime.Object, error) {
				patches++
				return true, nil, apierrors.NewConflict(testGVR.GroupResource(), "foo", errors.New("changed"))
			})

			got, err := createForApply(t.Context(), client.Resource(testGVR), get, applyTestObject(map[string]interface{}{"mine": "1"}), &metav1.UpdateOptions{FieldManager: manager})
			require.NoError(t, err)
			require.Equal(t, types.UID("created"), got.GetUID())
			require.Equal(t, map[string]string{"mine": "1"}, got.GetLabels())
			require.Equal(t, 1, patches)
		})
	}
}

func TestApplyForwarderForward(t *testing.T) {
	t.Parallel()

	delegate := fake.NewSimpleDynamicClient(runtime.NewScheme())
	var got kubetesting.PatchActionImpl
	delegate.PrependReactor("patch", "foos", func(action kubetesting.Action) (bool, runtime.Object, error) {
		got = action.(kubetesting.PatchActionImpl)
		return true, applyTestObject(nil), nil
	})
	req := newApplyRequest(`{"apiVersion":"example.dev/v1","kind":"Foo"}`)
	req.Force = ptr.To(true)
	// What admission adds must reach the delegate for subresources as well.
	req.BeforeAdmission = applyTestObject(nil).Object
	req.AfterAdmission = applyTestObject(map[string]interface{}{"selector": "1"}).Object
	forwarder := &applyForwarder{
		subResources: []string{"status"},
		delegate:     delegate.Resource(testGVR),
		apply:        req,
		config:       decodeTestConfig(t, req),
		options:      &metav1.UpdateOptions{FieldManager: "applier", FieldValidation: "Strict"},
	}
	body, err := forwarder.encode(nil)
	require.NoError(t, err)
	_, err = forwarder.forward(t.Context(), "foo", body, []string{metav1.DryRunAll})
	require.NoError(t, err)
	require.Equal(t, types.ApplyPatchType, got.GetPatchType())
	require.Equal(t, "status", got.GetSubresource())
	require.JSONEq(t, `{"apiVersion":"example.dev/v1","kind":"Foo","metadata":{"labels":{"selector":"1"}}}`, string(got.GetPatch()))
	require.Equal(t, metav1.PatchOptions{FieldManager: "applier", Force: ptr.To(true), DryRun: []string{metav1.DryRunAll}, FieldValidation: "Strict"}, got.PatchOptions)
}

func TestApplyForwarderSchemaless(t *testing.T) {
	t.Parallel()

	invalid := errors.New("invalid")
	for name, tc := range map[string]struct {
		dryRun        []string
		validationErr error
		wantDryRuns   []bool
	}{
		"persists after validating the dry run": {wantDryRuns: []bool{true, false}},
		"does not persist an invalid result":    {validationErr: invalid, wantDryRuns: []bool{true}},
		"does not persist a dry run":            {dryRun: []string{metav1.DryRunAll}, wantDryRuns: []bool{true}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			current := applyTestObject(nil)
			current.SetResourceVersion("5")
			current.SetUID("uid")

			var dryRuns []bool
			delegate := fake.NewSimpleDynamicClient(runtime.NewScheme())
			delegate.PrependReactor("patch", "foos", func(action kubetesting.Action) (bool, runtime.Object, error) {
				patch := action.(kubetesting.PatchActionImpl)
				got := &unstructured.Unstructured{}
				if err := json.Unmarshal(patch.GetPatch(), &got.Object); err != nil {
					return true, nil, err
				}
				if got.GetResourceVersion() != "5" || got.GetUID() != "uid" {
					return true, nil, fmt.Errorf("not bound to the validated object: %v", got.Object)
				}
				dryRuns = append(dryRuns, len(patch.PatchOptions.DryRun) > 0)
				return true, applyTestObject(map[string]interface{}{"from": "delegate"}), nil
			})

			apply := newApplyRequest(`{"apiVersion":"example.dev/v1","kind":"Foo","metadata":null}`)
			forwarder := &applyForwarder{
				storeOptions: storeOptions{schemaless: true},
				subResources: []string{"status"},
				delegate:     delegate.Resource(testGVR),
				getter: GetterFunc(func(context.Context, string, *metav1.GetOptions) (runtime.Object, error) {
					return current, nil
				}),
				// Must not lead to an unbound request.
				apply:   apply,
				config:  decodeTestConfig(t, apply),
				options: &metav1.UpdateOptions{FieldManager: "applier", DryRun: tc.dryRun},
			}
			_, err := forwarder.update(t.Context(), "foo", nil, nil, func(_ context.Context, obj, old runtime.Object) error {
				require.Equal(t, "delegate", obj.(*unstructured.Unstructured).GetLabels()["from"])
				require.Equal(t, current, old)
				return tc.validationErr
			})
			require.ErrorIs(t, err, tc.validationErr)
			require.Equal(t, tc.wantDryRuns, dryRuns)
		})
	}
}

func TestApplyForwarderCreateAlreadyExists(t *testing.T) {
	t.Parallel()

	notFound := apierrors.NewNotFound(testGVR.GroupResource(), "foo")
	for name, tc := range map[string]struct {
		hidden    bool
		wantVerbs []string
	}{
		"applies to an object that was created concurrently": {wantVerbs: []string{"create", "patch", "patch"}},
		"does not touch a hidden object":                     {hidden: true, wantVerbs: []string{"create"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			live := applyTestObject(nil)
			live.SetResourceVersion("5")
			live.SetUID("uid")
			delegate := fake.NewSimpleDynamicClient(runtime.NewScheme())
			delegate.PrependReactor("create", "foos", func(kubetesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewAlreadyExists(testGVR.GroupResource(), "foo")
			})
			var forwarded []byte
			delegate.PrependReactor("patch", "foos", func(action kubetesting.Action) (bool, runtime.Object, error) {
				forwarded = action.(kubetesting.PatchAction).GetPatch()
				return true, live, nil
			})
			gets := 0
			apply := newApplyRequest(`{"spec":{}}`)
			forwarder := &applyForwarder{
				resource: testGVR.GroupResource(),
				delegate: delegate.Resource(testGVR),
				getter: GetterFunc(func(context.Context, string, *metav1.GetOptions) (runtime.Object, error) {
					gets++
					if gets == 1 || tc.hidden {
						return nil, notFound
					}
					return live, nil
				}),
				apply:   apply,
				config:  decodeTestConfig(t, apply),
				options: &metav1.UpdateOptions{FieldManager: "applier"},
			}
			// The changes of the admission of the create must not be part of the apply that follows.
			admitted := false
			objInfo := rest.DefaultUpdatedObjectInfo(applyTestObject(nil), func(_ context.Context, obj, _ runtime.Object) (runtime.Object, error) {
				if !admitted {
					admitted = true
					apply.BeforeAdmission = applyTestObject(nil).Object
					apply.AfterAdmission = applyTestObject(map[string]interface{}{"create": "1"}).Object
				}
				return obj, nil
			})
			updateValidated := false
			_, err := forwarder.update(t.Context(), "foo", objInfo,
				func(context.Context, runtime.Object) error { return nil },
				func(context.Context, runtime.Object, runtime.Object) error { updateValidated = true; return nil })

			verbs := make([]string, 0, len(delegate.Actions()))
			for _, action := range delegate.Actions() {
				verbs = append(verbs, action.GetVerb())
			}
			require.Equal(t, tc.wantVerbs, verbs)
			require.Equal(t, !tc.hidden, updateValidated)
			if tc.hidden {
				require.True(t, apierrors.IsAlreadyExists(err), "got: %v", err)
				return
			}
			require.NoError(t, err)
			require.JSONEq(t, `{"metadata":{"resourceVersion":"5","uid":"uid"},"spec":{}}`, string(forwarded))
		})
	}
}

func TestEscapeForYAML(t *testing.T) {
	t.Parallel()

	for r := rune(0); r <= 0x10000; r++ {
		if r >= 0xd800 && r <= 0xdfff {
			continue // surrogates are no characters
		}
		want := map[string]interface{}{"value": "a" + string(r) + "b"}
		doc, err := json.Marshal(want)
		require.NoError(t, err)
		var got map[string]interface{}
		require.NoError(t, yaml.Unmarshal(escapeForYAML(doc), &got), "%U", r)
		require.Equal(t, want, got, "%U", r)
	}
}

// Stores that hide objects have to validate what the delegate would store.
func TestApplyForwarderValidatesFilteredResult(t *testing.T) {
	t.Parallel()

	invalid := errors.New("invalid")
	for name, tc := range map[string]struct {
		unfiltered   bool
		dryRun       []string
		excluded     bool
		wantRequests [][]string
	}{
		"valid":             {wantRequests: [][]string{{metav1.DryRunAll}, nil}},
		"valid, dry run":    {dryRun: []string{metav1.DryRunAll}, wantRequests: [][]string{{metav1.DryRunAll}}},
		"excluded":          {excluded: true, wantRequests: [][]string{{metav1.DryRunAll}}},
		"excluded, dry run": {excluded: true, dryRun: []string{metav1.DryRunAll}, wantRequests: [][]string{{metav1.DryRunAll}}},
		"unfiltered":        {unfiltered: true, wantRequests: [][]string{nil}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			live := applyTestObject(nil)
			live.SetUID("uid")
			var requests [][]string
			bodies := sets.New[string]()
			delegate := fake.NewSimpleDynamicClient(runtime.NewScheme())
			delegate.PrependReactor("patch", "foos", func(action kubetesting.Action) (bool, runtime.Object, error) {
				bodies.Insert(string(action.(kubetesting.PatchAction).GetPatch()))
				requests = append(requests, action.(kubetesting.PatchActionImpl).PatchOptions.DryRun)
				result := live.DeepCopy()
				if tc.excluded {
					result.SetLabels(map[string]string{"excluded": "1"})
				}
				return true, result, nil
			})
			apply := newApplyRequest(`{"status":{}}`)
			forwarder := &applyForwarder{
				storeOptions: storeOptions{unfiltered: tc.unfiltered},
				resource:     testGVR.GroupResource(),
				delegate:     delegate.Resource(testGVR),
				getter:       GetterFunc(func(context.Context, string, *metav1.GetOptions) (runtime.Object, error) { return live, nil }),
				apply:        apply,
				config:       decodeTestConfig(t, apply),
				options:      &metav1.UpdateOptions{FieldManager: "applier", DryRun: tc.dryRun},
			}
			validated := 0
			_, err := forwarder.update(t.Context(), "foo", rest.DefaultUpdatedObjectInfo(applyTestObject(map[string]interface{}{"computed": "1"})), nil,
				func(_ context.Context, obj, _ runtime.Object) error {
					validated++
					_, computed := obj.(*unstructured.Unstructured).GetLabels()["computed"]
					require.Equal(t, tc.unfiltered, computed, "validated the wrong object")
					if _, excluded := obj.(*unstructured.Unstructured).GetLabels()["excluded"]; excluded {
						return invalid
					}
					return nil
				})
			if tc.excluded {
				require.ErrorIs(t, err, invalid)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantRequests, requests)
			require.Equal(t, 1, validated)
			require.Len(t, bodies, 1)
		})
	}
}

// Which one of the YAML keys 1 and "1" wins is random every time they are decoded.
// The request that is persisted must be the one that has been validated anyway.
func TestApplyForwarderPersistsValidatedRequest(t *testing.T) {
	t.Parallel()

	for range 100 {
		var bodies []string
		delegate := fake.NewSimpleDynamicClient(runtime.NewScheme())
		delegate.PrependReactor("patch", "foos", func(action kubetesting.Action) (bool, runtime.Object, error) {
			bodies = append(bodies, string(action.(kubetesting.PatchAction).GetPatch()))
			return true, applyTestObject(nil), nil
		})
		apply := newApplyRequest(`{"metadata":{"labels":{1: dev, "1": prod}}}`)
		forwarder := &applyForwarder{
			delegate: delegate.Resource(testGVR),
			apply:    apply,
			config:   decodeTestConfig(t, apply),
			options:  &metav1.UpdateOptions{FieldManager: "applier"},
		}
		_, err := forwarder.forwardValidated(t.Context(), "foo", applyTestObject(nil), func(context.Context, runtime.Object, runtime.Object) error { return nil })
		require.NoError(t, err)
		require.Len(t, bodies, 2)
		require.Equal(t, bodies[0], bodies[1])
	}
}

func TestIsRetriableApplyConflict(t *testing.T) {
	t.Parallel()

	require.True(t, isRetriableApplyConflict(apierrors.NewConflict(testGVR.GroupResource(), "foo", errors.New("changed"))))
	require.False(t, isRetriableApplyConflict(apierrors.NewApplyConflict([]metav1.StatusCause{{Type: metav1.CauseTypeFieldManagerConflict}}, "owned")))
	require.False(t, isRetriableApplyConflict(preconditionError{apierrors.NewConflict(testGVR.GroupResource(), "foo", errors.New("mismatch"))}))
	require.False(t, isRetriableApplyConflict(apierrors.NewBadRequest("foo")))
	require.False(t, isRetriableApplyConflict(nil))
}

func TestUpdaterCreatesForApply(t *testing.T) {
	t.Parallel()

	forbidden := apierrors.NewForbidden(testGVR.GroupResource(), "foo", errors.New("no create"))
	for name, tc := range map[string]struct {
		wrapper          StorageWrapper
		createValidation error
		wantVerbs        []string
	}{
		"applies directly if no object is hidden": {
			wantVerbs: []string{"get", "patch"},
		},
		"creates if objects can be hidden": {
			wrapper:   StorageWrapperFunc(func(schema.GroupResource, *StoreFuncs) {}),
			wantVerbs: []string{"get", "create", "patch"},
		},
		"does not apply if the create is rejected": {
			createValidation: forbidden,
			wantVerbs:        []string{"get"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := kcpfakedynamic.NewSimpleDynamicClient(runtime.NewScheme())
			var patchTypes []types.PatchType
			client.PrependReactor("patch", "foos", func(action kcptesting.Action) (bool, runtime.Object, error) {
				patchTypes = append(patchTypes, action.(kcptesting.PatchAction).GetPatchType())
				return true, applyTestObject(nil), nil
			})
			storage := newApplyTestStorage(t, client, tc.wrapper)
			computed := applyTestObject(nil)
			computed.SetNamespace("default")
			_, _, err := storage.Update(applyTestContext(t), "foo", rest.DefaultUpdatedObjectInfo(computed),
				func(context.Context, runtime.Object) error { return tc.createValidation },
				func(context.Context, runtime.Object, runtime.Object) error { return nil },
				true, &metav1.UpdateOptions{FieldManager: "applier"})
			if tc.createValidation != nil {
				require.ErrorIs(t, err, tc.createValidation)
			} else {
				require.NoError(t, err)
			}

			verbs := make([]string, 0, len(client.Actions()))
			for _, action := range client.Actions() {
				verbs = append(verbs, action.GetVerb())
			}
			require.Equal(t, tc.wantVerbs, verbs)
			if tc.wrapper == nil && tc.createValidation == nil {
				require.Equal(t, []types.PatchType{types.ApplyPatchType}, patchTypes)
			}
		})
	}
}

// Attempts must not influence each other: neither through what an earlier one
// added to the apply configuration, nor through the changes of its admission.
func TestApplyForwarderAttemptsAreIndependent(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		// admission is what the mutating admission adds in each attempt.
		admission []string
		want      []string
	}{
		"admission runs again": {
			admission: []string{"first", "second"},
			want: []string{
				`{"metadata":{"labels":{"first":"1","mine":"1"},"resourceVersion":"1","uid":"uid"}}`,
				`{"metadata":{"labels":{"mine":"1","second":"1"},"resourceVersion":"2","uid":"uid"}}`,
			},
		},
		"admission does not run again": {
			admission: []string{"first", ""},
			want: []string{
				`{"metadata":{"labels":{"first":"1","mine":"1"},"resourceVersion":"1","uid":"uid"}}`,
				`{"metadata":{"labels":{"mine":"1"},"resourceVersion":"2","uid":"uid"}}`,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var bodies []string
			delegate := fake.NewSimpleDynamicClient(runtime.NewScheme())
			delegate.PrependReactor("patch", "foos", func(action kubetesting.Action) (bool, runtime.Object, error) {
				bodies = append(bodies, string(action.(kubetesting.PatchAction).GetPatch()))
				return true, nil, apierrors.NewConflict(testGVR.GroupResource(), "foo", errors.New("changed"))
			})
			attempt := 0
			apply := newApplyRequest(`{"metadata":{"labels":{"mine":"1"}}}`)
			forwarder := &applyForwarder{
				resource: testGVR.GroupResource(),
				delegate: delegate.Resource(testGVR),
				getter: GetterFunc(func(context.Context, string, *metav1.GetOptions) (runtime.Object, error) {
					attempt++
					live := applyTestObject(nil)
					live.SetUID("uid")
					live.SetResourceVersion(strconv.Itoa(attempt))
					return live, nil
				}),
				apply:   apply,
				config:  decodeTestConfig(t, apply),
				options: &metav1.UpdateOptions{FieldManager: "applier"},
			}
			objInfo := rest.DefaultUpdatedObjectInfo(applyTestObject(nil), func(_ context.Context, obj, _ runtime.Object) (runtime.Object, error) {
				if added := tc.admission[attempt-1]; added != "" {
					apply.BeforeAdmission = applyTestObject(nil).Object
					apply.AfterAdmission = applyTestObject(map[string]interface{}{added: "1"}).Object
				}
				return obj, nil
			})
			for range tc.want {
				_, err := forwarder.update(t.Context(), "foo", objInfo, nil, nil)
				require.True(t, isRetriableApplyConflict(err), "got: %v", err)
			}
			require.Len(t, bodies, len(tc.want))
			for i, want := range tc.want {
				require.JSONEq(t, want, bodies[i])
			}
		})
	}
}

// Creating an object requires the computed object, which is not available if the
// virtual workspace does not know the schema.
func TestApplyForwarderSchemalessDoesNotCreate(t *testing.T) {
	t.Parallel()

	delegate := fake.NewSimpleDynamicClient(runtime.NewScheme())
	forwarder := &applyForwarder{
		storeOptions: storeOptions{schemaless: true},
		resource:     testGVR.GroupResource(),
		delegate:     delegate.Resource(testGVR),
		getter: GetterFunc(func(context.Context, string, *metav1.GetOptions) (runtime.Object, error) {
			return nil, apierrors.NewNotFound(testGVR.GroupResource(), "foo")
		}),
		apply:   newApplyRequest(""),
		options: &metav1.UpdateOptions{FieldManager: "applier"},
	}
	_, err := forwarder.update(t.Context(), "foo", rest.DefaultUpdatedObjectInfo(applyTestObject(nil)),
		func(context.Context, runtime.Object) error { return nil }, nil)
	require.True(t, apierrors.IsNotFound(err), "got: %v", err)
	require.Empty(t, delegate.Actions())
}

// Neither a resourceVersion nor a UID of the client ever matches an object that
// does not exist, so there is no point in trying again.
func TestUpdaterDoesNotRetryPreconditionsOfMissingObject(t *testing.T) {
	t.Parallel()

	forbidden := apierrors.NewForbidden(testGVR.GroupResource(), "foo", errors.New("no create"))
	uidMismatch := apierrors.NewConflict(testGVR.GroupResource(), "foo", errors.New("uid mismatch"))
	for name, tc := range map[string]struct {
		computeErr       error
		createValidation error
		wantErr          func(error) bool
	}{
		"resourceVersion":     {wantErr: apierrors.IsConflict},
		"uid":                 {computeErr: uidMismatch, wantErr: apierrors.IsConflict},
		"authorization first": {createValidation: forbidden, wantErr: apierrors.IsForbidden},
	} {
		for storeName, wrapper := range map[string]StorageWrapper{
			"unfiltered": nil,
			"filtered":   StorageWrapperFunc(func(schema.GroupResource, *StoreFuncs) {}),
		} {
			t.Run(name+", "+storeName, func(t *testing.T) {
				t.Parallel()

				client := kcpfakedynamic.NewSimpleDynamicClient(runtime.NewScheme())
				storage := newApplyTestStorage(t, client, wrapper)
				computed := applyTestObject(nil)
				computed.SetNamespace("default")
				computed.SetResourceVersion("5")
				objInfo := rest.DefaultUpdatedObjectInfo(computed, func(_ context.Context, obj, _ runtime.Object) (runtime.Object, error) {
					return obj, tc.computeErr
				})
				_, _, err := storage.Update(applyTestContext(t), "foo", objInfo,
					func(context.Context, runtime.Object) error { return tc.createValidation }, nil,
					true, &metav1.UpdateOptions{FieldManager: "applier"})
				require.True(t, tc.wantErr(err), "got: %v", err)
				status, ok := err.(apierrors.APIStatus) //nolint:errorlint // The apiserver does not unwrap errors either.
				require.True(t, ok, "the client would get an internal error: %T", err)
				require.NotZero(t, status.Status().Code)
				require.Len(t, client.Actions(), 1, "only the lookup of the object is expected")
			})
		}
	}
}

// Conflicts with concurrent writes are resolved by applying to the latest object.
func TestUpdaterRetriesApplyConflicts(t *testing.T) {
	t.Parallel()

	client := kcpfakedynamic.NewSimpleDynamicClient(runtime.NewScheme())
	version := 0
	client.PrependReactor("get", "foos", func(kcptesting.Action) (bool, runtime.Object, error) {
		version++
		live := applyTestObject(nil)
		live.SetUID("uid")
		live.SetResourceVersion(strconv.Itoa(version))
		return true, live, nil
	})
	var forwarded []string
	client.PrependReactor("patch", "foos", func(action kcptesting.Action) (bool, runtime.Object, error) {
		forwarded = append(forwarded, string(action.(kcptesting.PatchAction).GetPatch()))
		if version < 3 {
			return true, nil, apierrors.NewConflict(testGVR.GroupResource(), "foo", errors.New("changed"))
		}
		return true, applyTestObject(map[string]interface{}{"from": "delegate"}), nil
	})
	storage := newApplyTestStorage(t, client, nil)
	got, _, err := storage.Update(applyTestContext(t), "foo", rest.DefaultUpdatedObjectInfo(applyTestObject(nil)), nil,
		func(context.Context, runtime.Object, runtime.Object) error { return nil },
		true, &metav1.UpdateOptions{FieldManager: "applier"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"from": "delegate"}, got.(*unstructured.Unstructured).GetLabels())
	require.Len(t, forwarded, 3)
	require.Contains(t, forwarded[2], `"resourceVersion":"3"`)
}

func newApplyTestStorage(t *testing.T, client kcpdynamic.ClusterInterface, wrapper StorageWrapper) *StoreFuncs {
	t.Helper()
	typer := apiserver.UnstructuredObjectTyper{Delegate: runtime.NewScheme(), UnstructuredTyper: crdserverscheme.NewUnstructuredObjectTyper()}
	kind := testGVR.GroupVersion().WithKind("Foo")
	strategy := customresource.NewStrategy(typer, true, kind, ValidatePathSegmentName, nil, nil, nil, nil, nil, nil)
	storage, _, _ := NewStorage(t.Context(), testGVR, "", kind, testGVR.GroupVersion().WithKind("FooList"), strategy, nil, rest.NewDefaultTableConvertor(testGVR.GroupResource()), nil,
		func(context.Context) (kcpdynamic.ClusterInterface, error) { return client, nil }, nil, wrapper, WithApplyForwarding())
	return storage
}

func applyTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx := genericapirequest.WithNamespace(t.Context(), "default")
	ctx = genericapirequest.WithCluster(ctx, genericapirequest.Cluster{Name: "test"})
	ctx = genericapirequest.WithRequestInfo(ctx, &genericapirequest.RequestInfo{Verb: "patch"})
	return dynamiccontext.WithApplyRequest(ctx, newApplyRequest(`{"apiVersion":"example.dev/v1","kind":"Foo","metadata":{"name":"foo"}}`))
}
