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

package authorization

import (
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
)

func TestAPIBindingForExport(t *testing.T) {
	t.Parallel()

	binding := func(name, exportPath, exportName, statusCluster string) *apisv1alpha2.APIBinding {
		return &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: apisv1alpha2.APIBindingSpec{
				Reference: apisv1alpha2.BindingReference{
					Export: &apisv1alpha2.ExportBindingReference{
						Path: exportPath,
						Name: exportName,
					},
				},
			},
			Status: apisv1alpha2.APIBindingStatus{APIExportClusterName: statusCluster},
		}
	}

	cases := map[string]struct {
		bindings []*apisv1alpha2.APIBinding
		expected string
	}{
		"no bindings": {},
		"bound binding is matched by the resolved cluster": {
			bindings: []*apisv1alpha2.APIBinding{
				binding("other", "root:provider", "widgets", "elsewhere"),
				binding("bound", "root:provider", "widgets", "provider"),
			},
			expected: "bound",
		},
		"initializing binding without a resolved cluster is matched by its spec path": {
			bindings: []*apisv1alpha2.APIBinding{binding("initializing", "provider", "widgets", "")},
			expected: "initializing",
		},
		// Locks in that the spec path is only a fallback: once resolved, the status decides.
		"binding resolved to another cluster is not matched by its spec path": {
			bindings: []*apisv1alpha2.APIBinding{binding("resolved", "provider", "widgets", "elsewhere")},
		},
		"initializing binding with another spec path is not matched": {
			bindings: []*apisv1alpha2.APIBinding{binding("initializing", "root:provider", "widgets", "")},
		},
		"binding of another export in the same cluster is not matched": {
			bindings: []*apisv1alpha2.APIBinding{binding("gadgets", "root:provider", "gadgets", "provider")},
		},
		"nil binding and binding without an export reference are skipped": {
			bindings: []*apisv1alpha2.APIBinding{
				nil,
				{ObjectMeta: metav1.ObjectMeta{Name: "unreferenced"}, Status: apisv1alpha2.APIBindingStatus{APIExportClusterName: "provider"}},
				binding("bound", "root:provider", "widgets", "provider"),
			},
			expected: "bound",
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			found := APIBindingForExport(cas.bindings, "provider", "widgets")

			if cas.expected == "" {
				require.Nil(t, found)
				return
			}
			require.NotNil(t, found)
			require.Equal(t, cas.expected, found.Name)
		})
	}
}
