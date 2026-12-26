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
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A request must only be forwarded to a URL a backend can be reached at,
// with the query this server and those in front of it read.
func TestOptions_target(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		// target and targetErr are what the Target function returns.
		target    *url.URL
		targetErr error
		// expected is the URL a request is forwarded to, none if empty.
		expected string
	}{
		"https URL with host and path": {
			target:   &url.URL{Scheme: "https", Host: "backend.example.io", Path: "/apis/v1"},
			expected: "https://backend.example.io/apis/v1",
		},
		"well-formed query is kept as it is": {
			target:   &url.URL{Scheme: "https", Host: "backend.example.io", Path: "/apis/v1", RawQuery: "watch=true&resourceVersion=5"},
			expected: "https://backend.example.io/apis/v1?watch=true&resourceVersion=5",
		},
		// A backend that splits on ';' would read a parameter this server did not.
		"parameters Go does not parse are dropped": {
			target:   &url.URL{Scheme: "https", Host: "backend.example.io", Path: "/apis/v1", RawQuery: "limit=5;watch=true&resourceVersion=5"},
			expected: "https://backend.example.io/apis/v1?resourceVersion=5",
		},
		"target fails": {
			targetErr: errors.New("shard is gone"),
		},
		"no target and no error": {},
		"not https": {
			target: &url.URL{Scheme: "http", Host: "backend.example.io", Path: "/apis/v1"},
		},
		"no scheme": {
			target: &url.URL{Host: "backend.example.io", Path: "/apis/v1"},
		},
		"no host": {
			target: &url.URL{Scheme: "https", Path: "/apis/v1"},
		},
		"no path": {
			target: &url.URL{Scheme: "https", Host: "backend.example.io"},
		},
		// What a URL joined onto a base without a path looks like.
		"path that is not absolute": {
			target: &url.URL{Scheme: "https", Host: "backend.example.io", Path: "clusters/abc/apis/v1"},
		},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			opts := Options{
				Target: func(*http.Request) (*url.URL, error) {
					return cas.target, cas.targetErr
				},
			}

			target, err := opts.target(inbound(t, alice(), nil))
			if cas.expected == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, cas.expected, target.String())
		})
	}
}
