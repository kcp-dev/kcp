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

	"github.com/kcp-dev/virtual-workspace-framework/pkg/hops"
)

// The backend must be told who the forwarder authenticated,
// and nothing of what the client claims about itself.
func TestNewRequestHeader(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		opts     RequestHeaderOptions
		allowed  []string
		user     user.Info
		expected http.Header
	}{
		"nothing allowed": {
			user:     alice(),
			expected: with(forwarded(), aliceInRequestHeaders()),
		},
		"safe headers allowed": {
			allowed: SafeAllowedHeaders(),
			user:    alice(),
			expected: with(forwarded(), aliceInRequestHeaders(), http.Header{
				"Accept":     {"application/json"},
				"User-Agent": {"kubectl"},
			}),
		},
		"anonymous user": {
			user: &user.DefaultInfo{
				Name:   user.Anonymous,
				Groups: []string{user.AllUnauthenticated},
			},
			expected: with(forwarded(), http.Header{
				"X-Remote-User":  {user.Anonymous},
				"X-Remote-Group": {user.AllUnauthenticated},
			}),
		},
		"backend that reads the caller from other headers": {
			opts: RequestHeaderOptions{
				UserHeader:        "X-Backend-User",
				GroupHeader:       "X-Backend-Group",
				ExtraHeaderPrefix: "X-Backend-Extra-",
			},
			user: alice(),
			expected: with(forwarded(), http.Header{
				"X-Backend-User":  {"alice"},
				"X-Backend-Group": {"team-a", "team-b"},
				"X-Backend-Extra-Authentication.kcp.io%2fscopes": {"cluster:abc"},
			}),
		},
		// What a front-proxy does: the shard decides whether alice may be bob.
		"impersonation the client asks for is passed on": {
			opts: RequestHeaderOptions{
				PassImpersonation: true,
			},
			user:     alice(),
			expected: with(forwarded(), aliceInRequestHeaders(), clientImpersonation()),
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			recorder := &backend{}
			cas.opts.Options = options(recorder, cas.allowed...)
			fwd, err := NewRequestHeader(cas.opts)
			require.NoError(t, err)

			rec := httptest.NewRecorder()
			fwd.ServeHTTP(rec, inbound(t, cas.user, spoofed()))

			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, cas.expected, recorder.header(t))
		})
	}
}

// The headers a request header forwarder is told to write are its own as well,
// and each must be told apart from the others and from what else a forwarder writes.
func TestNewRequestHeader_HeaderNames(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		opts    RequestHeaderOptions
		allowed []string
	}{
		"user header of the backend allowed": {
			opts:    RequestHeaderOptions{UserHeader: "X-Backend-User"},
			allowed: []string{"x-backend-user"},
		},
		"user header that is an impersonation header": {
			opts: RequestHeaderOptions{UserHeader: "Impersonate-User"},
		},
		"user header that is the hop header": {
			opts: RequestHeaderOptions{UserHeader: hops.Header},
		},
		"user header that is the token of the client": {
			opts: RequestHeaderOptions{UserHeader: "Authorization"},
		},
		"group header that is the user header": {
			opts: RequestHeaderOptions{
				UserHeader:  "X-Backend-User",
				GroupHeader: "x-backend-user",
			},
		},
		"extra prefix that covers the group header": {
			opts: RequestHeaderOptions{
				GroupHeader:       "X-Backend-Group",
				ExtraHeaderPrefix: "X-Backend-",
			},
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			cas.opts.Options = options(&backend{}, cas.allowed...)
			_, err := NewRequestHeader(cas.opts)
			require.Error(t, err)
		})
	}
}

// A forwarder that vouches for the caller must not forward a request it has
// no caller for: the backend would see the identity of the transport.
// A caller without a name is none: a backend ignores the headers of one.
func Test_requestHeader_ServeHTTP(t *testing.T) {
	t.Parallel()

	// cases are the users of the request, none if nil.
	cases := map[string]user.Info{
		"no user":             nil,
		"user without a name": &user.DefaultInfo{Groups: []string{"system:masters"}},
	}

	for title, caller := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			recorder := &backend{}
			fwd, err := NewRequestHeader(RequestHeaderOptions{Options: options(recorder)})
			require.NoError(t, err)

			rec := httptest.NewRecorder()
			fwd.ServeHTTP(rec, inbound(t, caller, spoofed()))

			assert.Equal(t, http.StatusForbidden, rec.Code)
			assert.Nil(t, recorder.got, "the request must not reach the backend")
		})
	}
}
