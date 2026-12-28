/*
Copyright 2022 The kcp Authors.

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
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/endpoints/request"
)

func TestProcessResourceIdentity(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		path             string
		expectError      bool
		expectedPath     string
		expectedResource string
		expectedIdentity string
	}{
		"/api - not a resource request": {
			path:         "/api",
			expectedPath: "/api",
		},
		"/apis - not a resource request": {
			path:         "/apis",
			expectedPath: "/apis",
		},
		"legacy - without identity - list all": {
			path:             "/api/v1/pods",
			expectedPath:     "/api/v1/pods",
			expectedResource: "pods",
		},
		"legacy - with identity - list all": {
			path:             "/api/v1/pods:abcd1234",
			expectedPath:     "/api/v1/pods",
			expectedResource: "pods",
			expectedIdentity: "abcd1234",
		},
		"legacy - without identity - list namespace": {
			path:             "/api/v1/namespaces/default/pods",
			expectedPath:     "/api/v1/namespaces/default/pods",
			expectedResource: "pods",
		},
		"legacy - with identity - list namespace": {
			path:             "/api/v1/namespaces/default/pods:abcd1234",
			expectedPath:     "/api/v1/namespaces/default/pods",
			expectedResource: "pods",
			expectedIdentity: "abcd1234",
		},
		"legacy - without identity - single pod": {
			path:             "/api/v1/namespaces/default/pods/foo",
			expectedPath:     "/api/v1/namespaces/default/pods/foo",
			expectedResource: "pods",
		},
		"legacy - with identity - single pod": {
			path:             "/api/v1/namespaces/default/pods:abcd1234/foo",
			expectedPath:     "/api/v1/namespaces/default/pods/foo",
			expectedResource: "pods",
			expectedIdentity: "abcd1234",
		},
		"apis - without identity - list all": {
			path:             "/apis/somegroup.io/v1/pods",
			expectedPath:     "/apis/somegroup.io/v1/pods",
			expectedResource: "pods",
		},
		"apis - with identity - list all": {
			path:             "/apis/somegroup.io/v1/pods:abcd1234",
			expectedPath:     "/apis/somegroup.io/v1/pods",
			expectedResource: "pods",
			expectedIdentity: "abcd1234",
		},
		"apis - without identity - list namespace": {
			path:             "/apis/somegroup.io/v1/namespaces/default/pods",
			expectedPath:     "/apis/somegroup.io/v1/namespaces/default/pods",
			expectedResource: "pods",
		},
		"apis - with identity - list namespace": {
			path:             "/apis/somegroup.io/v1/namespaces/default/pods:abcd1234",
			expectedPath:     "/apis/somegroup.io/v1/namespaces/default/pods",
			expectedResource: "pods",
			expectedIdentity: "abcd1234",
		},
		"apis - without identity - single pod": {
			path:             "/apis/somegroup.io/v1/namespaces/default/pods/foo",
			expectedPath:     "/apis/somegroup.io/v1/namespaces/default/pods/foo",
			expectedResource: "pods",
		},
		"apis - with identity - single pod": {
			path:             "/apis/somegroup.io/v1/namespaces/default/pods:abcd1234/foo",
			expectedPath:     "/apis/somegroup.io/v1/namespaces/default/pods/foo",
			expectedResource: "pods",
			expectedIdentity: "abcd1234",
		},
		"apis - with identity - subresource": {
			path:             "/apis/somegroup.io/v1/pods:abcd1234/foo/status",
			expectedPath:     "/apis/somegroup.io/v1/pods/foo/status",
			expectedResource: "pods",
			expectedIdentity: "abcd1234",
		},
		"apis - with identity - namespace and name equal to the resource segment": {
			path:             "/apis/somegroup.io/v1/namespaces/pods:abcd1234/pods:abcd1234/pods:abcd1234",
			expectedPath:     "/apis/somegroup.io/v1/namespaces/pods:abcd1234/pods/pods:abcd1234",
			expectedResource: "pods",
			expectedIdentity: "abcd1234",
		},
		"apis - with identity - trailing slash": {
			path:             "/apis/somegroup.io/v1/pods:abcd1234/",
			expectedPath:     "/apis/somegroup.io/v1/pods/",
			expectedResource: "pods",
			expectedIdentity: "abcd1234",
		},
		"apis - with identity - escaped separator": {
			path:             "/apis/somegroup.io/v1/pods%3Aabcd1234/foo",
			expectedPath:     "/apis/somegroup.io/v1/pods/foo",
			expectedResource: "pods",
			expectedIdentity: "abcd1234",
		},
		"apis - without identity - name with colon": {
			path:             "/apis/somegroup.io/v1/pods/system:foo",
			expectedPath:     "/apis/somegroup.io/v1/pods/system:foo",
			expectedResource: "pods",
		},
		"apis - empty identity": {
			path:        "/apis/somegroup.io/v1/pods:/foo",
			expectError: true,
		},
		"apis - empty resource": {
			path:        "/apis/somegroup.io/v1/:abcd1234/foo",
			expectError: true,
		},
		"apis - more than one identity": {
			path:        "/apis/somegroup.io/v1/pods:abcd1234:abcd1234/foo",
			expectError: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			u, err := url.Parse(test.path)
			require.NoError(t, err, "error parsing path %q to URL", test.path)

			req := &http.Request{
				URL:    u,
				Method: http.MethodGet,
			}

			requestInfoFactory := &request.RequestInfoFactory{
				APIPrefixes:          sets.NewString("api", "apis"),
				GrouplessAPIPrefixes: sets.NewString("api"),
			}

			updated, err := processResourceIdentity(req, requestInfoFactory)
			if test.expectError {
				require.Errorf(t, err, "expected error")
				return
			}

			require.NoError(t, err, "unexpected error")

			// Authorizers decide on the request info of the updated request.
			requestInfo, err := requestInfoFactory.NewRequestInfo(updated)
			require.NoError(t, err, "error creating requestInfo")

			require.Equal(t, test.expectedPath, updated.URL.Path, "unexpected req.URL.Path")
			require.Equal(t, test.expectedPath, updated.URL.EscapedPath(), "unexpected escaped path")
			require.Equal(t, test.expectedResource, requestInfo.Resource, "unexpected requestInfo.Resource")
			require.Equal(t, test.expectedIdentity, IdentityFromContext(updated.Context()), "unexpected identity")
			require.Equal(t, test.path, req.URL.EscapedPath(), "the incoming request must not be mutated")
		})
	}
}

func TestWithBoundResourceIdentity(t *testing.T) {
	t.Parallel()

	bound := schema.GroupResource{Group: "somegroup.io", Resource: "pods"}
	isBound := func(cluster *request.Cluster, gr schema.GroupResource, identity string) (bool, error) {
		return cluster.Name == "consumer" && gr == bound && identity == "abcd1234", nil
	}

	tests := map[string]struct {
		cluster      *request.Cluster
		resource     string
		identity     string
		expectedCode int
	}{
		"no identity": {
			cluster:      &request.Cluster{Name: "other"},
			resource:     "services",
			expectedCode: http.StatusOK,
		},
		"identity of the bound resource": {
			cluster:      &request.Cluster{Name: "consumer"},
			resource:     "pods",
			identity:     "abcd1234",
			expectedCode: http.StatusOK,
		},
		"identity of another resource": {
			cluster:      &request.Cluster{Name: "consumer"},
			resource:     "services",
			identity:     "abcd1234",
			expectedCode: http.StatusNotFound,
		},
		"unknown identity": {
			cluster:      &request.Cluster{Name: "consumer"},
			resource:     "pods",
			identity:     "other",
			expectedCode: http.StatusNotFound,
		},
		"identity bound in another cluster": {
			cluster:      &request.Cluster{Name: "other"},
			resource:     "pods",
			identity:     "abcd1234",
			expectedCode: http.StatusNotFound,
		},
		"no cluster": {
			resource:     "pods",
			identity:     "abcd1234",
			expectedCode: http.StatusNotFound,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := request.WithRequestInfo(t.Context(), &request.RequestInfo{
				IsResourceRequest: true,
				APIGroup:          "somegroup.io",
				APIVersion:        "v1",
				Resource:          test.resource,
			})
			if test.cluster != nil {
				ctx = request.WithCluster(ctx, *test.cluster)
			}
			if test.identity != "" {
				ctx = WithIdentity(ctx, test.identity)
			}

			handler := WithBoundResourceIdentity(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}), isBound)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequestWithContext(ctx, http.MethodGet, "/apis/somegroup.io/v1/"+test.resource, http.NoBody))

			require.Equal(t, test.expectedCode, recorder.Code, "unexpected status code")
		})
	}
}
