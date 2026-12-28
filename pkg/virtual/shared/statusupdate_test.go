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
	"testing"

	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestValidateLifecycleStatusUpdate(t *testing.T) {
	t.Parallel()

	for _, listField := range []string{"initializers", "terminators"} {
		otherList := map[string]string{"initializers": "terminators", "terminators": "initializers"}[listField]

		object := func(entries []interface{}, extra map[string]interface{}) *unstructured.Unstructured {
			status := map[string]interface{}{"phase": "Initializing", "URL": "https://a", otherList: []interface{}{"x"}}
			if entries != nil {
				status[listField] = entries
			}
			for k, v := range extra {
				status[k] = v
			}
			return &unstructured.Unstructured{Object: map[string]interface{}{"status": status}}
		}
		list := func(entries ...interface{}) []interface{} { return entries }

		tests := map[string]struct {
			old, new []interface{}
			extra    map[string]interface{}
			wantErr  bool
		}{
			"unchanged":              {old: list("a", "b"), new: list("a", "b")},
			"conditions only":        {old: list("a", "b"), new: list("a", "b"), extra: map[string]interface{}{"conditions": list(map[string]interface{}{"type": "Foo"})}},
			"own removed":            {old: list("a", "b", "c"), new: list("b", "c")},
			"last removed":           {old: list("a"), new: list()},
			"last removed, no field": {old: list("a"), new: nil},
			"other removed":          {old: list("a", "b"), new: list("a"), wantErr: true},
			"all removed":            {old: list("a", "b"), new: list(), wantErr: true},
			"added":                  {old: list("a"), new: list("a", "b"), wantErr: true},
			"replaced":               {old: list("a"), new: list("b"), wantErr: true},
			"replaced and removed":   {old: list("a", "b"), new: list("c"), wantErr: true},
			"repeated":               {old: list("a", "b", "c"), new: list("b", "b"), wantErr: true},
			"reordered":              {old: list("a", "b"), new: list("b", "a"), wantErr: true},
			"phase changed":          {old: list("a"), new: list("a"), extra: map[string]interface{}{"phase": "Ready"}, wantErr: true},
			"URL changed":            {old: list("a"), new: list(), extra: map[string]interface{}{"URL": "https://b"}, wantErr: true},
			"other list changed":     {old: list("a"), new: list("a"), extra: map[string]interface{}{otherList: list()}, wantErr: true},
		}
		for name, tt := range tests {
			t.Run(listField+"/"+name, func(t *testing.T) {
				t.Parallel()
				err := ValidateLifecycleStatusUpdate(listField, "a", "cluster", object(tt.new, tt.extra), object(tt.old, nil))
				if tt.wantErr {
					require.True(t, apierrors.IsInvalid(err), "expected invalid, got %v", err)
					return
				}
				require.NoError(t, err)
			})
		}
	}
}
