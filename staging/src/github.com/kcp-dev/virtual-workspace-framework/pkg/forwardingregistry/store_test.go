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
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

func TestUpdateToCreateOptions(t *testing.T) {
	t.Parallel()
	updateOptions := reflect.TypeOf(metav1.UpdateOptions{})
	numField := updateOptions.NumField()
	require.Equalf(t, 4, numField, "UpdateOptions is expected to have 4 fields")

	fields := make([]string, numField)
	for i := range numField {
		fields[i] = updateOptions.Field(i).Name
	}

	// Assert the UpdateOptions struct fields set has not changed
	expectedFields := []string{
		"TypeMeta",
		"DryRun",
		"FieldManager",
		"FieldValidation",
	}
	require.ElementsMatchf(t, expectedFields, fields, "UpdateOptions struct fields have changed")

	// Assert the CreateOptions fields match that of the UpdateOptions
	uo := &metav1.UpdateOptions{
		DryRun: []string{
			"All",
		},
		FieldManager:    "manager",
		FieldValidation: "Strict",
	}
	co := updateToCreateOptions(uo)

	expectedCreateOptions := metav1.CreateOptions{
		TypeMeta: metav1.TypeMeta{
			Kind:       "CreateOptions",
			APIVersion: "meta.k8s.io/v1",
		},
		DryRun: []string{
			"All",
		},
		FieldManager:    "manager",
		FieldValidation: "Strict",
	}
	require.Equalf(t, expectedCreateOptions, co, "CreateOptions should have the same fields as the UpdateOptions")
}

func Test_deleteOptionsFor(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		precondition *types.UID
		wantConflict bool
	}{
		"no precondition is bound to the object": {},
		"precondition for the object": {
			precondition: ptr.To[types.UID]("existing"),
		},
		"precondition for another object": {
			precondition: ptr.To[types.UID]("other"),
			wantConflict: true,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			options := &metav1.DeleteOptions{}
			if cas.precondition != nil {
				options.Preconditions = &metav1.Preconditions{UID: cas.precondition}
			}

			bound, err := deleteOptionsFor(schema.GroupResource{Resource: "configmaps"}, "name", options, "existing")
			if cas.wantConflict {
				require.True(t, apierrors.IsConflict(err), "expected a conflict, got: %v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, ptr.To[types.UID]("existing"), bound.Preconditions.UID)
		})
	}
}

func Test_withUIDOf(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		uid          types.UID
		wantConflict bool
	}{
		"object without UID is bound to the existing object": {},
		"object with the UID of the existing object": {
			uid: "existing",
		},
		"object with another UID": {
			uid:          "other",
			wantConflict: true,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			existing, obj := &unstructured.Unstructured{}, &unstructured.Unstructured{}
			existing.SetUID("existing")
			obj.SetUID(cas.uid)

			bound, err := withUIDOf(schema.GroupResource{Resource: "configmaps"}, "name", obj, existing)
			if cas.wantConflict {
				require.True(t, apierrors.IsConflict(err), "expected a conflict, got: %v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, types.UID("existing"), bound.GetUID())
			require.Equal(t, cas.uid, obj.GetUID(), "the object of the caller must not be mutated")
		})
	}
}
