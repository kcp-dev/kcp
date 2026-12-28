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

package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	apitest "github.com/kcp-dev/sdk/apis/test"
)

func TestWorkspaceTypeCELValidation(t *testing.T) {
	t.Parallel()

	const rule = `[{"apiGroups":[""],"resources":["configmaps"],"verbs":["get"]}]`
	testCases := []struct {
		name     string
		current  string
		wantErrs []string
	}{
		{
			name:    "nothing is set",
			current: `{"spec":{}}`,
		},
		{
			name:    "initializer and terminator disabled",
			current: `{"spec":{"initializer":false,"terminator":false}}`,
		},
		{
			name:    "permissions without initializer or terminator",
			current: `{"spec":{"initializerPermissions":` + rule + `,"terminatorPermissions":` + rule + `}}`,
		},
		{
			name:    "initializer with permissions",
			current: `{"spec":{"initializer":true,"initializerPermissions":` + rule + `}}`,
		},
		{
			name:    "terminator with permissions",
			current: `{"spec":{"terminator":true,"terminatorPermissions":` + rule + `}}`,
		},
		{
			name:    "initializer without permissions",
			current: `{"spec":{"initializer":true}}`,
			wantErrs: []string{
				"spec: Invalid value: initializerPermissions must be set when initializer is true",
			},
		},
		{
			name:    "initializer with empty permissions",
			current: `{"spec":{"initializer":true,"initializerPermissions":[]}}`,
			wantErrs: []string{
				"spec: Invalid value: initializerPermissions must be set when initializer is true",
			},
		},
		{
			name:    "initializer with the permissions of the terminator only",
			current: `{"spec":{"initializer":true,"terminatorPermissions":` + rule + `}}`,
			wantErrs: []string{
				"spec: Invalid value: initializerPermissions must be set when initializer is true",
			},
		},
		{
			name:    "terminator without permissions",
			current: `{"spec":{"terminator":true}}`,
			wantErrs: []string{
				"spec: Invalid value: terminatorPermissions must be set when terminator is true",
			},
		},
		{
			name:    "terminator with empty permissions",
			current: `{"spec":{"terminator":true,"terminatorPermissions":[]}}`,
			wantErrs: []string{
				"spec: Invalid value: terminatorPermissions must be set when terminator is true",
			},
		},
		{
			name:    "initializer and terminator without permissions",
			current: `{"spec":{"initializer":true,"terminator":true}}`,
			wantErrs: []string{
				"spec: Invalid value: initializerPermissions must be set when initializer is true",
				"spec: Invalid value: terminatorPermissions must be set when terminator is true",
			},
		},
	}

	validator, err := apitest.VersionValidatorFromFile(t, "../../../../../../../../config/crds/tenancy.kcp.io_workspacetypes.yaml", "v1alpha1")
	require.NoError(t, err)

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var current interface{}
			require.NoError(t, yaml.Unmarshal([]byte(tc.current), &current))

			errs := validator(current, nil)
			got := make([]string, 0, len(errs))
			for _, err := range errs {
				got = append(got, err.Error())
			}
			require.ElementsMatch(t, tc.wantErrs, got)
		})
	}
}
