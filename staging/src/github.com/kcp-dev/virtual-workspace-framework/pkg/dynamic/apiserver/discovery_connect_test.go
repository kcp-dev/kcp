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

package apiserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/endpoints/handlers"
	apirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"

	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
)

// connecter is a minimal streaming subresource storage, in the shape pods/exec has.
type connecter struct {
	methods []string
}

func (c *connecter) New() runtime.Object { return nil }
func (c *connecter) Destroy()            {}
func (c *connecter) Connect(ctx context.Context, id string, options runtime.Object, r rest.Responder) (http.Handler, error) {
	return nil, nil
}
func (c *connecter) NewConnectOptions() (runtime.Object, bool, string) { return nil, false, "" }
func (c *connecter) ConnectMethods() []string                          { return c.methods }

var _ rest.Connecter = (*connecter)(nil)

// TestSupportedSubResourceVerbsForConnecter pins the rule that a streaming subresource is
// authorized under the verb derived from its HTTP method, not under a literal
// "connect". kubectl exec POSTs to pods/exec and therefore needs "create" on it.
func TestSupportedSubResourceVerbsForConnecter(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		methods []string
		want    metav1.Verbs
	}{
		"exec-shaped, GET and POST": {
			methods: []string{"GET", "POST"},
			want:    metav1.Verbs{"create", "get"},
		},
		"portforward-shaped, POST only": {
			methods: []string{"POST"},
			want:    metav1.Verbs{"create"},
		},
		"lowercase methods are still recognised": {
			methods: []string{"get"},
			want:    metav1.Verbs{"get"},
		},
		"a method with no verb equivalent is dropped rather than guessed": {
			methods: []string{"GET", "OPTIONS"},
			want:    metav1.Verbs{"get"},
		},
		"duplicate methods collapse": {
			methods: []string{"GET", "GET"},
			want:    metav1.Verbs{"get"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, supportedSubResourceVerbs(&connecter{methods: tc.methods}))
		})
	}
}

// namedCreater is a sub-resource storage in the shape serviceaccounts/token has: it
// is created against a named parent, so it is a rest.NamedCreater and not a
// rest.Creater.
type namedCreater struct {
	base
}

func (c *namedCreater) Create(ctx context.Context, name string, obj runtime.Object, createValidation rest.ValidateObjectFunc, options *metav1.CreateOptions) (runtime.Object, error) {
	return nil, nil
}

var _ rest.NamedCreater = (*namedCreater)(nil)

// TestSupportedSubResourceVerbs checks that discovery reports the verbs
// serveSubResource dispatches, and only those.
func TestSupportedSubResourceVerbs(t *testing.T) {
	t.Parallel()

	require.Equal(t, metav1.Verbs{"create"}, supportedSubResourceVerbs(&namedCreater{}),
		"a sub-resource that is created against a named parent supports create")
	require.Equal(t, metav1.Verbs{"get"}, supportedSubResourceVerbs(&struct {
		*base
		*getter
	}{}))
	require.Empty(t, supportedSubResourceVerbs(&struct {
		*base
		*lister
	}{}), "list is not served on a sub-resource, so it is not reported")
}

func subResourceDefinition(stores map[string]rest.Storage, scopes map[string]*handlers.RequestScope) *mockedAPIDefinition {
	return &mockedAPIDefinition{
		apiResourceSchema: &apisv1alpha1.APIResourceSchema{
			Spec: apisv1alpha1.APIResourceSchemaSpec{
				Group: "",
				Versions: []apisv1alpha1.APIResourceVersion{{
					Name: "v1",
					Subresources: apiextensionsv1.CustomResourceSubresources{
						Status: &apiextensionsv1.CustomResourceSubresourceStatus{},
					},
				}},
				Scope: apiextensionsv1.NamespaceScoped,
				Names: apiextensionsv1.CustomResourceDefinitionNames{
					Plural:   "serviceaccounts",
					Singular: "serviceaccount",
					Kind:     "ServiceAccount",
					ListKind: "ServiceAccountList",
				},
			},
		},
		store: &struct {
			*base
			*getter
		}{},
		subresourcesStores: stores,
		subresourceScopes:  scopes,
	}
}

// TestVersionDiscoveryListsServedSubResources checks the discovery document
// against the storage map: a sub-resource is listed if and only if it has storage,
// under the kind its request scope was built with, with the verbs it can be
// reached by.
func TestVersionDiscoveryListsServedSubResources(t *testing.T) {
	t.Parallel()

	tokenRequest := schema.GroupVersionKind{Group: "authentication.k8s.io", Version: "v1", Kind: "TokenRequest"}
	scale := schema.GroupVersionKind{Group: "autoscaling", Version: "v1", Kind: "Scale"}

	// The schema declares status, and no storage was built for it.
	apiDef := subResourceDefinition(
		map[string]rest.Storage{
			"token": &namedCreater{},
			"scale": &struct {
				*base
				*getter
			}{},
			"exec": &connecter{methods: []string{"GET", "POST"}},
		},
		map[string]*handlers.RequestScope{
			"token": {Kind: tokenRequest},
			"scale": {Kind: scale},
			"exec":  {Kind: schema.GroupVersionKind{Version: "v1", Kind: "ServiceAccount"}},
		},
	)

	handler := &versionDiscoveryHandler{
		apiSetRetriever: mockedAPISetRetriever{
			schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}: apiDef,
		},
		delegate: http.NotFoundHandler(),
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1", http.NoBody)
	req.Header.Set("Accept", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var list metav1.APIResourceList
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	require.Len(t, list.APIResources, 4)
	require.Empty(t, cmp.Diff([]metav1.APIResource{
		{Name: "serviceaccounts/exec", Namespaced: true, Kind: "ServiceAccount", Verbs: []string{"create", "get"}},
		{Name: "serviceaccounts/scale", Namespaced: true, Group: "autoscaling", Version: "v1", Kind: "Scale", Verbs: []string{"get"}},
		{Name: "serviceaccounts/token", Namespaced: true, Group: "authentication.k8s.io", Version: "v1", Kind: "TokenRequest", Verbs: []string{"create"}},
	}, list.APIResources[1:]))
}

// TestServeSubResourceConnecter checks that a Connecter is reached by the HTTP
// methods it declares and by no other.
func TestServeSubResourceConnecter(t *testing.T) {
	t.Parallel()

	apiDef := subResourceDefinition(
		map[string]rest.Storage{"exec": &connecter{methods: []string{"POST"}}},
		map[string]*handlers.RequestScope{"exec": {}},
	)

	for name, tc := range map[string]struct {
		method, verb string
		wantServed   bool
	}{
		"a declared method is served":                   {method: http.MethodPost, verb: "create", wantServed: true},
		"a method the storage does not declare is not":  {method: http.MethodGet, verb: "get"},
		"nor is one that has a case in the verb switch": {method: http.MethodPut, verb: "update"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(t.Context(), tc.method, "/api/v1/namespaces/default/serviceaccounts/sa/exec", http.NoBody)
			w := httptest.NewRecorder()
			served := (&resourceHandler{}).serveSubResource(w, req, &apirequest.RequestInfo{
				APIVersion:  "v1",
				Resource:    "serviceaccounts",
				Subresource: "exec",
				Verb:        tc.verb,
			}, apiDef, nil)

			if tc.wantServed {
				require.NotNil(t, served)
				return
			}
			require.Nil(t, served)
			require.Equal(t, http.StatusMethodNotAllowed, w.Code)
		})
	}
}
