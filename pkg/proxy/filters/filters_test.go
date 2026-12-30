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

package filters

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"

	"github.com/kcp-dev/kcp/pkg/authentication"
)

func TestWithOptionalAuthenticationUntrimmedIdentity(t *testing.T) {
	t.Parallel()

	testcases := map[string]struct {
		user     user.DefaultInfo
		expected int
	}{
		"valid identity": {
			user.DefaultInfo{
				Name:   "alice",
				Groups: []string{"Domain Users"},
			},
			http.StatusOK,
		},
		"untrimmed group": {
			user.DefaultInfo{
				Name:   "alice",
				Groups: []string{" team-a"},
			},
			http.StatusUnauthorized,
		},
		"untrimmed name": {
			user.DefaultInfo{
				Name: "\talice",
			},
			http.StatusUnauthorized,
		},
	}

	for name, tc := range testcases {
		auth := authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
			return &authenticator.Response{User: &tc.user}, true, nil
		})
		ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
		failed := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })

		t.Run("global/"+name, func(t *testing.T) {
			t.Parallel()

			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
			WithOptionalAuthentication(ok, failed, auth, true).ServeHTTP(rec, req)
			require.Equal(t, tc.expected, rec.Code)
		})
		t.Run("workspace/"+name, func(t *testing.T) {
			t.Parallel()

			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(authentication.WithWorkspaceAuthenticator(t.Context(), auth), http.MethodGet, "/", http.NoBody)
			WithOptionalAuthentication(ok, failed, nil, false).ServeHTTP(rec, req)
			require.Equal(t, tc.expected, rec.Code)
		})
	}
}
