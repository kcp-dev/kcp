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

package authentication

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
)

func TestRejectUntrimmedIdentity(t *testing.T) {
	t.Parallel()

	testcases := map[string]struct {
		user     user.DefaultInfo
		admitted bool
	}{
		"plain identity": {
			user.DefaultInfo{
				Name:   "alice",
				Groups: []string{"developers"},
			},
			true,
		},
		"interior space": {
			user.DefaultInfo{
				Name:   "Alice Smith",
				Groups: []string{"Domain Users"},
			},
			true,
		},
		"interior tab": {
			user.DefaultInfo{
				Name:   "alice",
				Groups: []string{"a\tb"},
			},
			true,
		},
		"non-ASCII": {
			user.DefaultInfo{
				Name:   "ålice",
				Groups: []string{"entwicklungsgruppe-ü"},
			},
			true,
		},
		"username leading space": {
			user.DefaultInfo{
				Name: " group",
			},
			false,
		},
		"username leading tab": {
			user.DefaultInfo{
				Name: "\tgroup",
			},
			false,
		},
		"username trailing space": {
			user.DefaultInfo{
				Name: "alice ",
			},
			false,
		},
		"username trailing tab": {
			user.DefaultInfo{
				Name: "alice\t",
			},
			false,
		},
		"group leading space": {
			user.DefaultInfo{
				Name:   "alice",
				Groups: []string{" team-a"},
			},
			false,
		},
		"group leading tab": {
			user.DefaultInfo{
				Name:   "alice",
				Groups: []string{"\tteam-a"},
			},
			false,
		},
		"group trailing space": {
			user.DefaultInfo{
				Name:   "alice",
				Groups: []string{"developers "},
			},
			false,
		},
		"group mixed whitespace": {
			user.DefaultInfo{
				Name:   "alice",
				Groups: []string{" \t team-a"},
			},
			false,
		},
		"untrimmed group after valid": {
			user.DefaultInfo{
				Name:   "alice",
				Groups: []string{"developers", " team-a"},
			},
			false,
		},
		"UID leading space": {
			user.DefaultInfo{
				Name: "alice",
				UID:  " 1",
			},
			false,
		},
		"extra value leading space": {
			user.DefaultInfo{
				Name:  "alice",
				Extra: map[string][]string{"k": {"v", " v"}}},
			false,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			delegate := &staticAuthenticator{response: &authenticator.Response{User: &tc.user}, authenticated: true}
			resp, ok, err := RejectUntrimmedIdentity(delegate).AuthenticateRequest(&http.Request{})

			require.Equal(t, tc.admitted, ok)
			if tc.admitted {
				require.NoError(t, err)
				require.Equal(t, &tc.user, resp.User, "an admitted identity must not be changed")
				return
			}
			require.Error(t, err)
			require.Nil(t, resp)
		})
	}
}

func TestWrapWithSecurityFiltersRejectsUntrimmedGroup(t *testing.T) {
	t.Parallel()

	delegate := &staticAuthenticator{
		response: &authenticator.Response{
			User: &user.DefaultInfo{
				Name:   "alice",
				Groups: []string{" team-a"},
			},
		},
		authenticated: true,
	}
	_, ok, err := wrapWithSecurityFilters(delegate).AuthenticateRequest(&http.Request{})
	require.Error(t, err)
	require.False(t, ok)
}
