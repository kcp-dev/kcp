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

package shared

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"

	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
)

// ValidateLifecycleStatusUpdate validates a LogicalCluster status update sent
// by an initializer or terminator.
//
// listField is the status field holding the lifecycle list, "initializers" or
// "terminators", and id is the entry of the caller. The list must either stay
// as it is or lose exactly the entry of the caller. Besides the list, only the
// conditions may change.
func ValidateLifecycleStatusUpdate(listField, id, name string, obj, old runtime.Object) error {
	previousStatus, previous, err := lifecycleStatus(old, listField)
	if err != nil {
		return apierrors.NewInternalError(fmt.Errorf("error accessing status of old object: %w", err))
	}
	currentStatus, current, err := lifecycleStatus(obj, listField)
	if err != nil {
		return apierrors.NewInternalError(fmt.Errorf("error accessing status of new object: %w", err))
	}

	var errs field.ErrorList
	remaining := slices.DeleteFunc(slices.Clone(previous), func(entry string) bool { return entry == id })
	if !slices.Equal(current, previous) && !slices.Equal(current, remaining) {
		errs = append(errs, field.Invalid(field.NewPath("status", listField), current, fmt.Sprintf("only removing the %q %s is supported", id, strings.TrimSuffix(listField, "s"))))
	}
	if !equality.Semantic.DeepEqual(previousStatus, currentStatus) {
		errs = append(errs, field.Forbidden(field.NewPath("status"), fmt.Sprintf("only %s and conditions may be changed", listField)))
	}
	if len(errs) > 0 {
		return apierrors.NewInvalid(corev1alpha1.Kind("LogicalCluster"), name, errs)
	}
	return nil
}

// lifecycleStatus returns the entries of listField, and the status without
// listField and conditions.
func lifecycleStatus(obj runtime.Object, listField string) (map[string]interface{}, []string, error) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil, nil, fmt.Errorf("unexpected type %T", obj)
	}
	entries, _, err := unstructured.NestedStringSlice(u.Object, "status", listField)
	if err != nil {
		return nil, nil, err
	}
	status, _, err := unstructured.NestedMap(u.Object, "status")
	if err != nil {
		return nil, nil, err
	}
	delete(status, listField)
	delete(status, "conditions")
	return status, entries, nil
}
