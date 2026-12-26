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
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/user"
)

// The backend must be asked to impersonate the user the forwarder decided on,
// never one the client names.
func TestNewImpersonating(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		// impersonate is the User option, the user of the request if nil.
		impersonate func(*http.Request) (*user.DefaultInfo, error)
		expected    http.Header
	}{
		"user of the request": {
			expected: with(forwarded(), aliceImpersonated()),
		},
		"user the forwarder is told to impersonate instead": {
			impersonate: func(*http.Request) (*user.DefaultInfo, error) {
				return &user.DefaultInfo{
					Name:   "owner",
					Groups: []string{"owners"},
				}, nil
			},
			expected: with(forwarded(), http.Header{
				"Impersonate-User":  {"owner"},
				"Impersonate-Group": {"owners"},
			}),
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			recorder := &backend{}
			fwd, err := NewImpersonating(ImpersonatingOptions{
				Options: options(recorder),
				User:    cas.impersonate,
			})
			require.NoError(t, err)

			rec := httptest.NewRecorder()
			fwd.ServeHTTP(rec, inbound(t, alice(), spoofed()))

			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, cas.expected, recorder.header(t))
		})
	}
}

// A forwarder that vouches for the caller must not forward a request it has
// no caller for: the backend would see the identity of the transport.
// A caller without a name is none: a backend takes the impersonation of one for none.
func Test_impersonating_ServeHTTP(t *testing.T) {
	t.Parallel()

	nameless := &user.DefaultInfo{Groups: []string{"system:masters"}}

	cases := map[string]struct {
		// user is the user of the request, none if nil.
		user user.Info
		// impersonate is the User option, the user of the request if nil.
		impersonate func(*http.Request) (*user.DefaultInfo, error)
	}{
		"no user": {},
		"user without a name": {
			user: nameless,
		},
		"no user to impersonate instead": {
			user: alice(),
			impersonate: func(*http.Request) (*user.DefaultInfo, error) {
				return nil, nil //nolint:nilnil // what a careless User does
			},
		},
		"user to impersonate instead has no name": {
			user: alice(),
			impersonate: func(*http.Request) (*user.DefaultInfo, error) {
				return nameless, nil
			},
		},
		"user to impersonate instead is refused": {
			user: alice(),
			impersonate: func(*http.Request) (*user.DefaultInfo, error) {
				return nil, errors.New("owner of workspace secret-project is in system:masters")
			},
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			recorder := &backend{}
			fwd, err := NewImpersonating(ImpersonatingOptions{
				Options: options(recorder),
				User:    cas.impersonate,
			})
			require.NoError(t, err)

			rec := httptest.NewRecorder()
			fwd.ServeHTTP(rec, inbound(t, cas.user, spoofed()))

			assert.Equal(t, http.StatusForbidden, rec.Code)
			assert.Nil(t, recorder.got, "the request must not reach the backend")
			assert.NotContains(t, rec.Body.String(), "secret-project", "the answer must not carry the reason")
		})
	}
}
