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
	"testing"

	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

func Test_withParentUID(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		requestUID   types.UID
		wantConflict bool
	}{
		"request without UID is bound to the parent": {},
		"request with the UID of the parent": {
			requestUID: "parent",
		},
		"request with another UID": {
			requestUID:   "other",
			wantConflict: true,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			parent, request := &unstructured.Unstructured{}, &unstructured.Unstructured{}
			parent.SetUID("parent")
			request.SetUID(cas.requestUID)

			bound, err := withParentUID(schema.GroupResource{Resource: "serviceaccounts"}, "name", request, parent)
			if cas.wantConflict {
				require.True(t, apierrors.IsConflict(err), "expected a conflict, got: %v", err)
				return
			}
			require.NoError(t, err)
			boundMeta, err := meta.Accessor(bound)
			require.NoError(t, err)
			require.Equal(t, types.UID("parent"), boundMeta.GetUID())
			require.Equal(t, cas.requestUID, request.GetUID(), "the request of the caller must not be mutated")
		})
	}
}
