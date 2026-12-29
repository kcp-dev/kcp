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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/warning"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/csaupgrade"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/logicalcluster/v3"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
)

// StoreOption configures the delegating store.
type StoreOption func(*storeOptions)

type storeOptions struct {
	forwardApply bool
	// schemaless is set if the virtual workspace does not know the schema of the
	// resource, and hence cannot compute the result of an apply. It is only used
	// together with forwardApply.
	schemaless bool
	// unfiltered is set if the store does not hide any object of the delegate. Then
	// objects can be created by applying to them, and the result of the delegate does
	// not have to be validated.
	unfiltered bool
}

// withUnfilteredStore tells the store that it does not hide any object of the
// delegate, so that server-side apply requests can be forwarded directly.
func withUnfilteredStore() StoreOption {
	return func(o *storeOptions) { o.unfiltered = true }
}

// WithApplyForwarding makes the store forward server-side apply requests as apply
// patches, instead of as updates with the result computed in the virtual
// workspace. Otherwise the fields that the request changes are recorded as owned
// through Update, and are never pruned once the applier stops sending them.
//
// Mutating admission still sees the object computed in the virtual workspace. Only
// use this if the virtual workspace knows the schema of the resource, and use
// WithSchemalessApplyForwarding otherwise.
//
// If the store hides objects, i.e. has a StorageWrapper, the update validation gets
// the result of a dry run against the delegate. Without one it gets the computed
// object, which can differ from what the delegate stores. Do not rely on it to
// enforce restrictions then.
//
// Mutating admission of the virtual workspace should only add or change fields
// in maps, such as labels. Removed fields are not removed from the object, and a
// changed list is applied as a whole, so that the applier owns all of its items.
//
// NewStorage does not apply this option to the scale subresource.
func WithApplyForwarding() StoreOption {
	return func(o *storeOptions) { o.forwardApply = true }
}

// WithSchemalessApplyForwarding is like WithApplyForwarding, but for virtual
// workspaces that do not know the schema of the resource. The result for existing
// objects is not computed in the virtual workspace. The update validation always
// gets the result of a dry run against the delegate, and mutating admission of the
// virtual workspace does not run for these requests.
//
// Applying to an object that does not exist fails with a not found error, as
// creating it requires the computed object.
func WithSchemalessApplyForwarding() StoreOption {
	return func(o *storeOptions) {
		o.forwardApply = true
		o.schemaless = true
	}
}

// applyForwarder serves a single server-side apply request by forwarding it to
// the delegate as an apply patch.
type applyForwarder struct {
	storeOptions

	resource     schema.GroupResource
	subResources []string
	delegate     dynamic.ResourceInterface
	// getter only returns the objects that the store does not hide.
	getter rest.Getter
	apply  *dynamiccontext.ApplyRequest
	// config is the decoded body of the request. It is decoded only once, as the
	// result can differ each time: YAML allows both 1 and "1" as keys, and which one
	// ends up in the JSON object is random. It must not be modified, as it is shared
	// by all attempts.
	config  map[string]interface{}
	options *metav1.UpdateOptions
}

// update applies the request to the object with the given name. It creates the
// object if it does not exist, except for subresources and if the virtual workspace
// does not know the schema. It returns a conflict if the object changes meanwhile.
func (f *applyForwarder) update(ctx context.Context, name string, objInfo rest.UpdatedObjectInfo, createValidation rest.ValidateObjectFunc, updateValidation rest.ValidateObjectUpdateFunc) (*unstructured.Unstructured, error) {
	f.resetAdmission()
	obj, err := f.getter.Get(ctx, name, &metav1.GetOptions{})
	if apierrors.IsNotFound(err) && len(f.subResources) == 0 && !f.schemaless {
		created, createErr := f.create(ctx, name, objInfo, createValidation)
		if !apierrors.IsAlreadyExists(createErr) {
			return created, createErr
		}
		f.resetAdmission()
		// Apply to the object if it was created concurrently, like any server-side
		// apply does, but not if the store hides it.
		obj, err = f.getter.Get(ctx, name, &metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil, createErr
		}
	}
	if err != nil {
		return nil, err
	}
	current, err := toUnstructured(obj)
	if err != nil {
		return nil, err
	}

	if err := f.checkPreconditions(name, current); err != nil {
		return nil, err
	}

	// This is a write before the request is validated, but it only corrects who owns
	// the fields. The computation below needs it, as the applier would otherwise
	// conflict with itself.
	if len(f.subResources) == 0 && len(f.options.DryRun) == 0 {
		current, err = adoptApplyCreate(ctx, f.delegate, current, f.options.FieldManager)
		if err != nil {
			return nil, err
		}
	}

	if f.schemaless {
		if err := f.checkStrictDecoding(ctx); err != nil {
			return nil, err
		}
		return f.forwardValidated(ctx, name, current, updateValidation)
	}

	// This also runs the mutating admission. Its changes are recorded in f.apply, and
	// are part of what is forwarded, even if the computed object itself is not used.
	computed, err := objInfo.UpdatedObject(ctx, current)
	if err != nil {
		return nil, err
	}
	if !f.unfiltered {
		// The validation decides whether the object still matches the filter, so it has
		// to see what the delegate stores. The computed object can differ from that.
		return f.forwardValidated(ctx, name, current, updateValidation)
	}
	if err := updateValidation(ctx, computed, current); err != nil {
		return nil, err
	}
	body, err := f.encode(current)
	if err != nil {
		return nil, err
	}
	return f.forward(ctx, name, body, f.options.DryRun)
}

// forwardValidated sends the apply configuration of the request to the delegate,
// but only persists it if the result of a dry run passes the validation.
func (f *applyForwarder) forwardValidated(ctx context.Context, name string, current *unstructured.Unstructured, updateValidation rest.ValidateObjectUpdateFunc) (*unstructured.Unstructured, error) {
	// The body that is persisted must be the very same that has been validated.
	body, err := f.encode(current)
	if err != nil {
		return nil, err
	}
	result, err := f.forward(ctx, name, body, []string{metav1.DryRunAll})
	if err != nil {
		return nil, err
	}
	if err := updateValidation(ctx, result, current); err != nil {
		return nil, err
	}
	if len(f.options.DryRun) > 0 {
		return result, nil
	}
	return f.forward(ctx, name, body, nil)
}

// isRetriableApplyConflict returns whether the request conflicted with a
// concurrent write, and not with the preconditions of the client or the fields
// owned by another manager.
func isRetriableApplyConflict(err error) bool {
	if _, ok := errors.AsType[preconditionError](err); ok {
		return false
	}
	return apierrors.IsConflict(err) && !apierrors.HasStatusCause(err, metav1.CauseTypeFieldManagerConflict)
}

func (f *applyForwarder) create(ctx context.Context, name string, objInfo rest.UpdatedObjectInfo, createValidation rest.ValidateObjectFunc) (*unstructured.Unstructured, error) {
	// The transformers need the zero value of the object, and not nil.
	obj, err := objInfo.UpdatedObject(ctx, &unstructured.Unstructured{})
	if statusErr, ok := errors.AsType[*apierrors.StatusError](err); ok && apierrors.IsConflict(statusErr) {
		// Nothing has been written yet, so this is not about a concurrent write. The patch
		// handler returns it if the client requests a UID.
		return nil, preconditionError{statusErr}
	}
	if err != nil {
		return nil, err
	}
	computed, err := toUnstructured(obj)
	if err != nil {
		return nil, err
	}
	// This includes the authorization to create the object.
	if err := createValidation(ctx, computed); err != nil {
		return nil, err
	}
	if resourceVersion := computed.GetResourceVersion(); resourceVersion != "" {
		return nil, preconditionError{apierrors.NewConflict(f.resource, name, fmt.Errorf("the requested resourceVersion %s does not match, no existing object was found", resourceVersion))}
	}

	if f.unfiltered {
		// If the object gets created concurrently, this applies to that object, like
		// any server-side apply does.
		body, err := f.encode(nil)
		if err != nil {
			return nil, err
		}
		return f.forward(ctx, name, body, f.options.DryRun)
	}
	return createForApply(ctx, f.delegate, f.getter, computed, f.options)
}

// resetAdmission forgets the changes of an earlier run of the mutating admission,
// so that they are not forwarded if it does not run again.
func (f *applyForwarder) resetAdmission() {
	f.apply.BeforeAdmission, f.apply.AfterAdmission = nil, nil
}

// encode returns the apply configuration to send to the delegate. The delegate
// rejects it if validated is set and is not the current object anymore.
func (f *applyForwarder) encode(validated *unstructured.Unstructured) ([]byte, error) {
	config := runtime.DeepCopyJSON(f.config)
	// This applies to subresources as well.
	overlayChanges(config, f.apply.BeforeAdmission, f.apply.AfterAdmission)
	if validated != nil {
		if err := bindToObject(config, validated); err != nil {
			return nil, err
		}
	}
	body, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	return escapeForYAML(body), nil
}

// forward sends an encoded apply configuration to the delegate.
func (f *applyForwarder) forward(ctx context.Context, name string, body []byte, dryRun []string) (*unstructured.Unstructured, error) {
	return f.delegate.Patch(ctx, name, types.ApplyPatchType, body, metav1.PatchOptions{
		DryRun:          dryRun,
		Force:           f.apply.Force,
		FieldManager:    f.options.FieldManager,
		FieldValidation: f.options.FieldValidation,
	}, f.subResources...)
}

// escapeForYAML escapes the characters in a JSON document that are valid in JSON,
// but that YAML does not allow or treats as line breaks. The delegate decodes
// apply configurations as YAML.
func escapeForYAML(doc []byte) []byte {
	escaped := make([]byte, 0, len(doc))
	for _, r := range string(doc) {
		if r >= 0x7f && r <= 0x9f || r == 0xfeff || r == 0xfffe || r == 0xffff {
			escaped = fmt.Appendf(escaped, "\\u%04x", r)
		} else {
			escaped = utf8.AppendRune(escaped, r)
		}
	}
	return escaped
}

// decodeApplyConfig decodes the body of a server-side apply request.
func decodeApplyConfig(body []byte) (map[string]interface{}, error) {
	var config map[string]interface{}
	if err := yaml.Unmarshal(body, &config); err != nil {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("error decoding patch: %v", err))
	}
	if config == nil {
		return nil, apierrors.NewBadRequest("error decoding patch: the apply configuration is empty")
	}
	return config, nil
}

// checkStrictDecoding handles duplicate fields according to the field validation
// of the request. The delegate cannot do it, as decoding drops the duplicates.
func (f *applyForwarder) checkStrictDecoding(ctx context.Context) error {
	if f.options.FieldValidation == metav1.FieldValidationIgnore {
		return nil
	}
	var config map[string]interface{}
	err := yaml.UnmarshalStrict(f.apply.Body.Bytes(), &config)
	if err == nil {
		return nil
	}
	if f.options.FieldValidation == metav1.FieldValidationStrict {
		return apierrors.NewBadRequest(fmt.Sprintf("error strict decoding patch: %v", err))
	}
	// Warnings with line breaks are dropped, so add one for each duplicate field, like
	// addStrictDecodingWarnings of the patch handler in k8s.io/apiserver does.
	message := err.Error()
	if _, details, found := strings.Cut(message, "yaml: unmarshal errors:\n"); found {
		message = details
	}
	for line := range strings.SplitSeq(message, "\n") {
		warning.AddWarning(ctx, "", strings.TrimSpace(line))
	}
	return nil
}

// preconditionError is a conflict with what the client bound its request to.
type preconditionError struct {
	*apierrors.StatusError
}

// checkPreconditions returns a conflict if the client bound the request to
// something else than obj.
func (f *applyForwarder) checkPreconditions(name string, obj *unstructured.Unstructured) error {
	metadata, _ := f.config["metadata"].(map[string]interface{})
	for _, precondition := range []struct{ field, current string }{
		{field: "uid", current: string(obj.GetUID())},
		{field: "resourceVersion", current: obj.GetResourceVersion()},
	} {
		value, found := metadata[precondition.field]
		if !found || value == nil {
			continue
		}
		requested, ok := value.(string)
		if !ok {
			return apierrors.NewBadRequest(fmt.Sprintf("error decoding patch: metadata.%s must be a string", precondition.field))
		}
		if requested != "" && requested != precondition.current {
			return preconditionError{apierrors.NewConflict(f.resource, name, fmt.Errorf("the requested %s %s does not match %s", precondition.field, requested, precondition.current))}
		}
	}
	return nil
}

// bindToObject makes the delegate reject the apply configuration if obj is not
// the current object anymore. The resourceVersion covers changes. It is ignored
// if the object is gone, in which case the UID prevents that the object is
// created without the validation for creates.
func bindToObject(config map[string]interface{}, obj *unstructured.Unstructured) error {
	metadata, ok := config["metadata"].(map[string]interface{})
	if !ok {
		if config["metadata"] != nil {
			return apierrors.NewBadRequest("error decoding patch: metadata must be an object")
		}
		metadata = map[string]interface{}{}
		config["metadata"] = metadata
	}
	metadata["resourceVersion"] = obj.GetResourceVersion()
	metadata["uid"] = string(obj.GetUID())
	return nil
}

func toUnstructured(obj runtime.Object) (*unstructured.Unstructured, error) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil, fmt.Errorf("not an Unstructured: %T", obj)
	}
	return u, nil
}

// overlayChanges sets the values in dst that were added or changed between before
// and after. Removed values are ignored, as an apply configuration can only express
// that the applier does not own them.
func overlayChanges(dst, before, after map[string]interface{}) {
	for k, newValue := range after {
		oldValue, existed := before[k]
		if existed && apiequality.Semantic.DeepEqual(oldValue, newValue) {
			continue
		}
		newMap, isMap := newValue.(map[string]interface{})
		if !isMap {
			dst[k] = runtime.DeepCopyJSONValue(newValue)
			continue
		}
		oldMap, _ := oldValue.(map[string]interface{})
		dstMap, ok := dst[k].(map[string]interface{})
		if !ok {
			dstMap = map[string]interface{}{}
			dst[k] = dstMap
		}
		overlayChanges(dstMap, oldMap, newMap)
	}
}

// applyCreateManager is the field manager for creating an object on behalf of a
// server-side apply by the given manager. The entry it leaves is converted right
// after the create. The distinct name allows to tell it from updates made by the
// manager itself, and hence to catch up if that conversion did not happen.
func applyCreateManager(manager string) string {
	sum := sha256.Sum256([]byte(manager))
	return "kcp-vw-apply-" + hex.EncodeToString(sum[:16])
}

// createForApply creates the object computed from a server-side apply request, for
// stores that hide objects.
//
// This has to be a create, because an apply would modify an already existing
// object, even if the virtual workspace hides it. A create is always recorded as
// Update, and a following apply would only add a second owner, so the ownership is
// converted explicitly.
func createForApply(ctx context.Context, delegate dynamic.ResourceInterface, getter rest.Getter, computed *unstructured.Unstructured, options *metav1.UpdateOptions) (*unstructured.Unstructured, error) {
	manager := options.FieldManager
	createOptions := updateToCreateOptions(options)
	createOptions.FieldManager = applyCreateManager(manager)

	created, err := delegate.Create(ctx, computed, createOptions)
	if err != nil {
		return nil, err
	}

	// Nothing else can have written the object yet, so that the ownership computed
	// in the virtual workspace is accurate.
	// It must not be nil even if it is empty, as that would keep the current one.
	managedFields := append([]metav1.ManagedFieldsEntry{}, computed.GetManagedFields()...)
	if len(options.DryRun) > 0 {
		created.SetManagedFields(managedFields)
		return created, nil
	}

	result, err := patchManagedFields(ctx, delegate, created, manager, managedFields)
	if apierrors.IsConflict(err) {
		err = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			// The object can be hidden or replaced by now, so do not bypass the filter.
			obj, getErr := getter.Get(ctx, created.GetName(), &metav1.GetOptions{})
			if getErr != nil {
				return getErr
			}
			current, convertErr := toUnstructured(obj)
			if convertErr != nil {
				return convertErr
			}
			if current.GetUID() != created.GetUID() {
				return fmt.Errorf("the object has been replaced, its UID is %s instead of %s", current.GetUID(), created.GetUID())
			}
			var adoptErr error
			result, adoptErr = adoptApplyCreate(ctx, delegate, current, manager)
			return adoptErr
		})
	}
	if err != nil {
		// The object has been created. The next apply of the manager through the virtual
		// workspace converts the ownership. Do not add a warning for the client, as the
		// response may already have been sent.
		klog.FromContext(ctx).Error(err, "Failed to convert the field ownership of an object created through server-side apply", "cluster", logicalcluster.From(created), "object", klog.KObj(created), "fieldManager", manager)
		return created, nil
	}
	return result, nil
}

// adoptApplyCreate converts the ownership left by createForApply, if any, to the
// apply of the given manager.
//
// If the manager has already applied with another API version since, the ownership
// left by the create is dropped instead: fields that are only listed there stay on
// the object, but are not owned by the manager until it applies them again.
func adoptApplyCreate(ctx context.Context, delegate dynamic.ResourceInterface, obj *unstructured.Unstructured, manager string) (*unstructured.Unstructured, error) {
	if !needsApplyAdoption(obj, manager) {
		return obj, nil
	}
	upgraded := obj.DeepCopy()
	if err := csaupgrade.UpgradeManagedFields(upgraded, sets.New(applyCreateManager(manager)), manager); err != nil {
		return nil, fmt.Errorf("failed to convert the field ownership of the create to field manager %q: %w", manager, err)
	}
	// Do not wrap API errors, as the client would get an internal error instead.
	return patchManagedFields(ctx, delegate, obj, manager, upgraded.GetManagedFields())
}

func needsApplyAdoption(obj *unstructured.Unstructured, manager string) bool {
	createManager := applyCreateManager(manager)
	for _, entry := range obj.GetManagedFields() {
		if entry.Manager == createManager && entry.Operation == metav1.ManagedFieldsOperationUpdate && entry.Subresource == "" {
			return true
		}
	}
	return false
}

// patchManagedFields replaces the managedFields of obj, unless it has changed.
func patchManagedFields(ctx context.Context, delegate dynamic.ResourceInterface, obj *unstructured.Unstructured, manager string, managedFields []metav1.ManagedFieldsEntry) (*unstructured.Unstructured, error) {
	patch, err := json.Marshal([]map[string]interface{}{
		{"op": "replace", "path": "/metadata/managedFields", "value": managedFields},
		{"op": "replace", "path": "/metadata/resourceVersion", "value": obj.GetResourceVersion()},
	})
	if err != nil {
		return nil, err
	}
	return delegate.Patch(ctx, obj.GetName(), types.JSONPatchType, patch, metav1.PatchOptions{FieldManager: applyCreateManager(manager)})
}
