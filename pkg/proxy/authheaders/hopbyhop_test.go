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

package authheaders

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"testing"

	userinfo "k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
)

func TestProtectedHeaderNamedInConnection(t *testing.T) {
	t.Parallel()

	tests := []struct {
		connection []string
		want       string
	}{
		{connection: nil},
		{connection: []string{"keep-alive"}},
		{connection: []string{"close"}},
		{connection: []string{"Upgrade"}},
		{connection: []string{"keep-alive, Upgrade, X-Custom"}},
		{connection: []string{"X-Remote-Extra-authentication.kcp.io%2Fcluster-name"}, want: "X-Remote-Extra-authentication.kcp.io%2Fcluster-name"},
		{connection: []string{"keep-alive,  x-remote-extra-foo "}, want: "x-remote-extra-foo"},
		{connection: []string{"keep-alive", "X-REMOTE-USER"}, want: "X-REMOTE-USER"},
		{connection: []string{"x-remote-group"}, want: "x-remote-group"},
		{connection: []string{"X-Remote-Uid"}, want: "X-Remote-Uid"},
		{connection: []string{"authorization"}, want: "authorization"},
		{connection: []string{"Impersonate-Extra-Foo"}, want: "Impersonate-Extra-Foo"},
	}
	for _, tc := range tests {
		h := http.Header{}
		for _, v := range tc.connection {
			h.Add("Connection", v)
		}
		got, ok := Default().protectedHeaderNamedInConnection(h)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("Connection %q: got (%q, %v), want %q", tc.connection, got, ok, tc.want)
		}
	}
}

// TestRoundTripper_SurvivesHopByHopRemoval proves that identity stamped
// by the transport reaches the backend even when the client names the identity
// headers in its Connection header, for both a Director-based and a
// Rewrite-based httputil.ReverseProxy. It does not depend on any request
// filtering in front of the proxy.
func TestRoundTripper_SurvivesHopByHopRemoval(t *testing.T) {
	t.Parallel()

	received := make(chan http.Header, 2)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Clone()
	}))
	t.Cleanup(backend.Close)
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}

	transport := Default().RoundTripper(http.DefaultTransport)
	directorProxy := httputil.NewSingleHostReverseProxy(backendURL)
	directorProxy.Transport = transport
	rewriteProxy := &httputil.ReverseProxy{
		Rewrite:   func(pr *httputil.ProxyRequest) { pr.SetURL(backendURL) },
		Transport: transport,
	}

	sa := &userinfo.DefaultInfo{
		Name:   "system:serviceaccount:kube-system:generic-garbage-collector",
		Groups: []string{"system:authenticated"},
		Extra: map[string][]string{
			"authentication.kcp.io/cluster-name": {"tenant-a"},
		},
	}
	clusterNameHeader := "X-Remote-Extra-Authentication.kcp.io%2fcluster-name"

	for name, proxy := range map[string]*httputil.ReverseProxy{"director": directorProxy, "rewrite": rewriteProxy} {
		req := httptest.NewRequestWithContext(request.WithUser(t.Context(), sa), http.MethodGet, "https://front-proxy/api", http.NoBody)
		req.Header.Set("Connection", "X-Remote-Extra-authentication.kcp.io%2Fcluster-name, X-Remote-User")
		// Forged identity headers that must be replaced.
		req.Header.Set(DefaultUserHeader, "system:admin")
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: response code %d", name, rec.Code)
		}
		got := <-received
		if v := got.Values(DefaultUserHeader); !reflect.DeepEqual(v, []string{sa.Name}) {
			t.Errorf("%s: user header = %v, want [%s]", name, v, sa.Name)
		}
		if v := got.Values(clusterNameHeader); !reflect.DeepEqual(v, []string{"tenant-a"}) {
			t.Errorf("%s: cluster-name extra = %v, want [tenant-a]", name, v)
		}
		if req.Header.Get(DefaultUserHeader) != "system:admin" {
			t.Errorf("%s: the round tripper modified the inbound request", name)
		}
	}
}
