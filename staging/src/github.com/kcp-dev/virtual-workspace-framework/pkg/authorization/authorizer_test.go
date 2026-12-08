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

package authorization

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/filters/impersonation"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/virtual-workspace-framework/framework"
	virtualcontext "github.com/kcp-dev/virtual-workspace-framework/pkg/context"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/rootapiserver"
)

// domainOwnerVirtualWorkspace authorizes like the real virtual workspaces do:
// by what the request path resolved to, here the API domain key, and without
// looking at the verb. A user may do anything in the API domain they own.
type domainOwnerVirtualWorkspace struct {
	framework.VirtualWorkspace
	owners map[dynamiccontext.APIDomainKey]string
}

func (v *domainOwnerVirtualWorkspace) Authorize(ctx context.Context, attrs authorizer.Attributes) (authorizer.Decision, string, error) {
	if v.owners[dynamiccontext.APIDomainKeyFrom(ctx)] == attrs.GetUser().GetName() {
		return authorizer.DecisionAllow, "", nil
	}
	return authorizer.DecisionNoOpinion, "", nil
}

func TestVirtualWorkspaceAuthorizer(t *testing.T) {
	t.Parallel()

	a := NewVirtualWorkspaceAuthorizer(func() []rootapiserver.NamedVirtualWorkspace {
		return []rootapiserver.NamedVirtualWorkspace{{
			Name: "test",
			VirtualWorkspace: &domainOwnerVirtualWorkspace{owners: map[dynamiccontext.APIDomainKey]string{
				"alice-ws/export": "alice",
			}},
		}}
	})

	ctx := virtualcontext.WithVirtualWorkspaceName(context.Background(), "test")
	ctx = dynamiccontext.WithAPIDomainKey(ctx, "alice-ws/export")
	alice := &user.DefaultInfo{Name: "alice"}

	for verb, want := range map[string]authorizer.Decision{
		"get":  authorizer.DecisionAllow,
		"list": authorizer.DecisionAllow,
		"*":    authorizer.DecisionAllow,

		"impersonate":                   authorizer.DecisionDeny,
		"impersonate:user-info":         authorizer.DecisionDeny,
		"impersonate:serviceaccount":    authorizer.DecisionDeny,
		"impersonate-on:user-info:list": authorizer.DecisionDeny,
	} {
		got, _, err := a.Authorize(ctx, authorizer.AttributesRecord{User: alice, Verb: verb})
		require.NoError(t, err, "verb %q", verb)
		require.Equal(t, want, got, "verb %q", verb)
	}

	got, _, err := a.Authorize(context.Background(), authorizer.AttributesRecord{User: alice, Verb: "get"})
	require.NoError(t, err)
	require.Equal(t, authorizer.DecisionNoOpinion, got, "request not resolved to a virtual workspace")
}

// TestImpersonationThroughVirtualWorkspace runs the apiserver's impersonation
// filter in front of the virtual workspace authorizer, as the root apiserver's
// handler chain does.
//
// The filter caches a successful impersonation under a key built from the
// requestor, the impersonated user and the request attributes. The path prefix
// naming the virtual workspace and its API domain is stripped before the filter
// runs, so that key is the same for every API domain. If impersonation was
// allowed in one of them, the cached decision would be served in all others.
func TestImpersonationThroughVirtualWorkspace(t *testing.T) {
	t.Parallel()

	a := NewVirtualWorkspaceAuthorizer(func() []rootapiserver.NamedVirtualWorkspace {
		return []rootapiserver.NamedVirtualWorkspace{{
			Name: "test",
			VirtualWorkspace: &domainOwnerVirtualWorkspace{owners: map[dynamiccontext.APIDomainKey]string{
				"alice-ws/export": "alice",
				"bob-ws/export":   "bob",
			}},
		}}
	})

	s := runtime.NewScheme()
	metav1.AddToGroupVersion(s, metav1.SchemeGroupVersion)

	var servedAs user.Info
	h := impersonation.WithConstrainedImpersonation(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		servedAs, _ = request.UserFrom(req.Context())
	}), a, serializer.NewCodecFactory(s))

	do := func(apiDomainKey dynamiccontext.APIDomainKey, cluster request.Cluster, impersonate string) int {
		t.Helper()
		servedAs = nil

		const path = "/apis/wildwest.dev/v1alpha1/cowboys"
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
		if impersonate != "" {
			req.Header.Set(authenticationv1.ImpersonateUserHeader, impersonate)
		}

		ctx := request.WithUser(req.Context(), &user.DefaultInfo{Name: "alice", Groups: []string{user.AllAuthenticated}})
		ctx = request.WithRequestInfo(ctx, &request.RequestInfo{
			IsResourceRequest: true,
			Path:              path,
			Verb:              "list",
			APIGroup:          "wildwest.dev",
			APIVersion:        "v1alpha1",
			Resource:          "cowboys",
		})
		ctx = request.WithCluster(ctx, cluster)
		ctx = virtualcontext.WithVirtualWorkspaceName(ctx, "test")
		ctx = dynamiccontext.WithAPIDomainKey(ctx, apiDomainKey)

		w := httptest.NewRecorder()
		h.ServeHTTP(w, req.WithContext(ctx))
		return w.Code
	}

	for name, cluster := range map[string]request.Cluster{
		"wildcard": {Wildcard: true},
		"cluster":  {Name: "consumer"},
	} {
		// Without impersonation the filter is a no-op.
		require.Equal(t, http.StatusOK, do("alice-ws/export", cluster, ""), name)
		require.Equal(t, "alice", servedAs.GetName(), name)

		// alice may do anything in her own API domain, but not impersonate.
		require.Equal(t, http.StatusForbidden, do("alice-ws/export", cluster, "bob"), name)
		require.Nil(t, servedAs, name)

		// And so there is nothing cached that could let her in as bob elsewhere.
		require.Equal(t, http.StatusForbidden, do("bob-ws/export", cluster, "bob"), name)
		require.Nil(t, servedAs, name)
	}
}
