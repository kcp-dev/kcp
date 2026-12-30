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
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"
)

// A caller must not be able to tell a workspace it may not use from one that
// does not exist: its 403 must be the answer of the routing to the second.
// A caller that may use the workspace keeps the answer that says what it lacks.
func TestWithUniformEntryRefusal(t *testing.T) {
	t.Parallel()

	// What the routing answers for a workspace that does not exist.
	uniform := httptest.NewRecorder()
	routing.Forbidden().ServeHTTP(uniform, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/namespaces", http.NoBody))

	// alice may enter the workspace abc, bob may not.
	// carol is only authorized for the request, as a virtual workspace forwards it.
	alice := &user.DefaultInfo{Name: "alice"}
	bob := &user.DefaultInfo{Name: "bob"}
	carol := &user.DefaultInfo{Name: "carol"}
	serviceAccountOf := func(cluster string) user.Info {
		return &user.DefaultInfo{
			Name:  "system:serviceaccount:default:controller",
			Extra: map[string][]string{serviceaccount.ClusterNameKey: {cluster}},
		}
	}

	// denied answers like the authorization or an admission plugin does.
	denied := func(w http.ResponseWriter, req *http.Request) {
		caller, _ := request.UserFrom(req.Context())
		attributes := authorizer.AttributesRecord{User: caller, Verb: "list", Resource: "namespaces", ResourceRequest: true}
		responsewriters.Forbidden(attributes, w, req, "RBAC: access denied", errorCodecs)
	}
	served := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("served"))
	}

	tests := []struct {
		name string
		// cluster is the cluster of the request, none if nil.
		cluster    *request.Cluster
		user       user.Info
		handler    http.HandlerFunc
		wantStatus int
		// wantBody is in the body of the answer, the answer is the one of the routing if empty.
		wantBody string
		// wantAsked is whether the authorizer is asked for the access to the workspace.
		wantAsked bool
	}{
		{
			name:       "caller without access to the workspace",
			cluster:    &request.Cluster{Name: "abc"},
			user:       bob,
			handler:    denied,
			wantStatus: http.StatusForbidden,
			wantAsked:  true,
		},
		{
			name:       "caller with access to the workspace",
			cluster:    &request.Cluster{Name: "abc"},
			user:       alice,
			handler:    denied,
			wantStatus: http.StatusForbidden,
			wantBody:   `namespaces is forbidden: User \"alice\" cannot list resource \"namespaces\" in API group \"\" at the cluster scope: RBAC: access denied`,
			wantAsked:  true,
		},
		{
			name:       "caller authorized for the request but not for the access to the workspace",
			cluster:    &request.Cluster{Name: "abc"},
			user:       carol,
			handler:    denied,
			wantStatus: http.StatusForbidden,
			wantBody:   `User \"carol\" cannot list resource \"namespaces\"`,
			wantAsked:  true,
		},
		{
			name:       "service account of the workspace",
			cluster:    &request.Cluster{Name: "abc"},
			user:       serviceAccountOf("abc"),
			handler:    denied,
			wantStatus: http.StatusForbidden,
			wantBody:   `cannot list resource \"namespaces\"`,
		},
		{
			name:       "service account of another workspace",
			cluster:    &request.Cluster{Name: "abc"},
			user:       serviceAccountOf("def"),
			handler:    denied,
			wantStatus: http.StatusForbidden,
			wantAsked:  true,
		},
		{
			name:       "no caller",
			cluster:    &request.Cluster{Name: "abc"},
			handler:    denied,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "request that is not for a workspace",
			cluster:    &request.Cluster{},
			user:       bob,
			handler:    denied,
			wantStatus: http.StatusForbidden,
			wantBody:   `User \"bob\" cannot list resource \"namespaces\"`,
		},
		{
			name:       "request for the cluster wildcard",
			cluster:    &request.Cluster{Wildcard: true},
			user:       bob,
			handler:    denied,
			wantStatus: http.StatusForbidden,
			wantBody:   `User \"bob\" cannot list resource \"namespaces\"`,
		},
		{
			name:       "answer that is not a 403",
			cluster:    &request.Cluster{Name: "abc"},
			user:       bob,
			handler:    served,
			wantStatus: http.StatusOK,
			wantBody:   "served",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			asked := false
			access := authorizer.AuthorizerFunc(func(_ context.Context, attributes authorizer.Attributes) (authorizer.Decision, string, error) {
				asked = true
				if attributes.GetVerb() == "access" && attributes.GetPath() == "/" && attributes.GetUser().GetName() == "alice" {
					return authorizer.DecisionAllow, "", nil
				}
				if attributes.GetVerb() == "list" && attributes.GetResource() == "namespaces" && attributes.GetUser().GetName() == "carol" {
					return authorizer.DecisionAllow, "", nil
				}
				return authorizer.DecisionNoOpinion, "", nil
			})

			ctx := request.WithRequestInfo(t.Context(), &request.RequestInfo{
				IsResourceRequest: true,
				Verb:              "list",
				APIVersion:        "v1",
				Resource:          "namespaces",
				Path:              "/api/v1/namespaces",
			})
			if tc.cluster != nil {
				ctx = request.WithCluster(ctx, *tc.cluster)
			}
			if tc.user != nil {
				ctx = request.WithUser(ctx, tc.user)
			}
			rec := httptest.NewRecorder()
			WithUniformEntryRefusal(tc.handler, access).ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/namespaces", http.NoBody))

			require.Equal(t, tc.wantStatus, rec.Code)
			require.Equal(t, tc.wantAsked, asked)
			if tc.wantBody == "" {
				require.Equal(t, uniform.Body.String(), rec.Body.String())
				require.Equal(t, uniform.Header(), rec.Header())
				return
			}
			require.Contains(t, rec.Body.String(), tc.wantBody)
		})
	}
}
