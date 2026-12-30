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

package routing

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKubernetesNameSegment(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		value   string
		wantErr bool
	}{
		"name": {
			value: "my-export",
		},
		"name with dots": {
			value: "sheriffs.wildwest.dev",
		},
		"upper case": {
			value:   "My-Export",
			wantErr: true,
		},
		"colon": {
			value:   "root:org",
			wantErr: true,
		},
		"cluster wildcard": {
			value:   "*",
			wantErr: true,
		},
		"parent": {
			value:   "..",
			wantErr: true,
		},
		"empty": {
			value:   "",
			wantErr: true,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			ctx, err := KubernetesNameSegment()(t.Context(), cas.value)
			if cas.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, t.Context(), ctx, "the context must be left alone")
		})
	}
}
