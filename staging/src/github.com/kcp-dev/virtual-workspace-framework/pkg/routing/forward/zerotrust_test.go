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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/user"
)

// The backend must get the credentials of the client as they are
// and no word from the forwarder about who the caller is.
func TestNewZeroTrust(t *testing.T) {
	t.Parallel()

	expected := with(forwarded(), clientImpersonation(), http.Header{
		"Authorization": {"Bearer token"},
	})

	cases := map[string]user.Info{
		"request without a user": nil,
		"request with a user":    alice(),
	}

	for title, caller := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			recorder := &backend{}
			fwd, err := NewZeroTrust(ZeroTrustOptions{
				Options: options(recorder),
			})
			require.NoError(t, err)

			rec := httptest.NewRecorder()
			fwd.ServeHTTP(rec, inbound(t, caller, spoofed()))

			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, expected, recorder.header(t))
		})
	}
}
