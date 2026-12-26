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

package forward

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kcp-dev/virtual-workspace-framework/pkg/hops"
)

// No forwarder may be told to let a client send a header a backend could
// take the caller from, or one a forwarder writes itself.
func Test_validateAllowedHeaders(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		header string
		// reserved are the headers of the forwarder asking.
		reserved []string
		wantErr  bool
	}{
		"safe header": {
			header: "Accept",
		},
		"token of the client": {
			header:  "authorization",
			wantErr: true,
		},
		"impersonation header": {
			header:  "Impersonate-Group",
			wantErr: true,
		},
		"request header": {
			header:  "x-remote-user",
			wantErr: true,
		},
		"request header nobody defined": {
			header:  "X-Remote-Whatever",
			wantErr: true,
		},
		"hop header": {
			header:  hops.Header,
			wantErr: true,
		},
		"header httputil.ReverseProxy sets": {
			header:  "connection",
			wantErr: true,
		},
		"header the forwarder writes": {
			header:   "x-backend-user",
			reserved: []string{"X-Backend-User"},
			wantErr:  true,
		},
		"header under a prefix the forwarder writes": {
			header:   "X-Backend-Extra-Scopes",
			reserved: []string{"X-Backend-Extra-"},
			wantErr:  true,
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			_, err := validateAllowedHeaders([]string{cas.header}, cas.reserved)
			if cas.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}
