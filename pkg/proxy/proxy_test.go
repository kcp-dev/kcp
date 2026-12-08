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

package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	userinfo "k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/kcp/pkg/proxy/authheaders"
	kcpproxy "github.com/kcp-dev/kcp/pkg/server/proxy"
	"github.com/kcp-dev/kcp/pkg/server/proxy/types"
)

const (
	defaultUserHeader   = "X-Remote-User"
	defaultGroupHeader  = "X-Remote-Group"
	defaultExtraPrefix  = "X-Remote-Extra-"
	warrantExtraHeader  = "X-Remote-Extra-Authorization.kcp.io%2fwarrant"
	scopesExtraHeader   = "X-Remote-Extra-Authentication.kcp.io%2fscopes"
	clusterNameEncodedK = "authentication.kcp.io/cluster-name"
)

// forwardThroughProxy sends a request with the given authenticated user (or
// none, if user is nil) and inbound client headers through the handler of a
// "/" path mapping to a backend, and returns the headers the backend received.
func forwardThroughProxy(t *testing.T, user userinfo.Info, userHeader, groupHeader, extraPrefix string, clientHeaders http.Header) http.Header {
	t.Helper()

	code, forwarded := proxyThroughMapping(t, types.PathMapping{
		Path:              "/",
		UserHeader:        userHeader,
		GroupHeader:       groupHeader,
		ExtraHeaderPrefix: extraPrefix,
	}, user, clientHeaders)
	if code != http.StatusOK {
		t.Fatalf("unexpected response code %d", code)
	}
	return forwarded
}

// proxyThroughMapping sends a request with the given user and inbound client
// headers through the handler of the given path mapping, backed by a test
// server, and returns the response code and the headers the backend received
// (nil if the request did not reach it).
func proxyThroughMapping(t *testing.T, m types.PathMapping, user userinfo.Info, clientHeaders http.Header) (int, http.Header) {
	t.Helper()

	received := make(chan http.Header, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Clone()
	}))
	t.Cleanup(backend.Close)
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}

	m.Backend = backend.URL
	handler := newMappingHandler(klog.Background(), m, backendURL, http.DefaultTransport)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://front-proxy/clusters/root:org:ws/api/v1/secrets", http.NoBody)
	for k, vs := range clientHeaders {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	ctx := req.Context()
	if user != nil {
		ctx = request.WithUser(ctx, user)
	}
	if isShardMapping(m) {
		ctx = kcpproxy.WithShardURL(ctx, backendURL)
	}
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	select {
	case h := <-received:
		return rec.Code, h
	default:
		return rec.Code, nil
	}
}

// TestMappingHandler_StripsForgedIdentityHeaders is the regression test for
// the front-proxy identity-header injection vulnerability: a client that
// authenticates by a non-request-header method must not be able to smuggle
// X-Remote-* headers through to the shard.
func TestMappingHandler_StripsForgedIdentityHeaders(t *testing.T) {
	t.Parallel()
	forgedWarrant := `{"user":"attacker","groups":["system:masters"]}`

	tests := []struct {
		name          string
		user          userinfo.Info
		clientHeaders http.Header
		wantUser      []string
		wantGroups    []string
		// extra headers (by full header name) that MUST NOT be present at all.
		forbiddenHeaders []string
	}{
		{
			name: "forged group is dropped, real identity stamped",
			user: &userinfo.DefaultInfo{Name: "alice", Groups: []string{"system:authenticated"}},
			clientHeaders: http.Header{
				defaultGroupHeader: {"system:masters"},
			},
			wantUser:   []string{"alice"},
			wantGroups: []string{"system:authenticated"},
		},
		{
			name: "forged user is overwritten with the real identity",
			user: &userinfo.DefaultInfo{Name: "alice", Groups: []string{"system:authenticated"}},
			clientHeaders: http.Header{
				defaultUserHeader:  {"system:admin"},
				defaultGroupHeader: {"system:masters"},
			},
			wantUser:   []string{"alice"},
			wantGroups: []string{"system:authenticated"},
		},
		{
			name: "forged warrant and scopes extras are dropped (no X-Remote-User sent)",
			user: &userinfo.DefaultInfo{Name: "alice", Groups: []string{"system:authenticated"}},
			clientHeaders: http.Header{
				defaultGroupHeader: {"system:masters"},
				warrantExtraHeader: {forgedWarrant},
				scopesExtraHeader:  {"cluster:root"},
			},
			wantUser:         []string{"alice"},
			wantGroups:       []string{"system:authenticated"},
			forbiddenHeaders: []string{warrantExtraHeader, scopesExtraHeader},
		},
		{
			name: "multiple forged group values are all dropped",
			user: &userinfo.DefaultInfo{Name: "alice", Groups: []string{"team:a", "team:b"}},
			clientHeaders: http.Header{
				defaultGroupHeader: {"system:masters", "org:required-group", "system:cluster-admins"},
			},
			wantUser:   []string{"alice"},
			wantGroups: []string{"team:a", "team:b"},
		},
		{
			name: "real identity with extras is stamped, forged extras dropped",
			user: &userinfo.DefaultInfo{
				Name:   "alice",
				Groups: []string{"system:authenticated"},
				Extra:  map[string][]string{clusterNameEncodedK: {"root:org:ws"}},
			},
			clientHeaders: http.Header{
				warrantExtraHeader: {forgedWarrant},
			},
			wantUser:         []string{"alice"},
			wantGroups:       []string{"system:authenticated"},
			forbiddenHeaders: []string{warrantExtraHeader},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := forwardThroughProxy(t, tc.user, defaultUserHeader, defaultGroupHeader, defaultExtraPrefix, tc.clientHeaders)

			if gotUser := got.Values(defaultUserHeader); !reflect.DeepEqual(gotUser, tc.wantUser) {
				t.Errorf("user header = %v, want %v", gotUser, tc.wantUser)
			}
			if gotGroups := got.Values(defaultGroupHeader); !reflect.DeepEqual(gotGroups, tc.wantGroups) {
				t.Errorf("group header = %v, want %v", gotGroups, tc.wantGroups)
			}
			for _, g := range got.Values(defaultGroupHeader) {
				if g == "system:masters" {
					t.Errorf("forged group system:masters leaked to shard: %v", got.Values(defaultGroupHeader))
				}
			}
			for _, h := range tc.forbiddenHeaders {
				if v := got.Values(h); len(v) != 0 {
					t.Errorf("forged header %q leaked to shard: %v", h, v)
				}
			}
		})
	}
}

// TestMappingHandler_StripsCaseInsensitiveExtraPrefix ensures the extra
// header strip matches the prefix case-insensitively, the same as the upstream
// requestheader authenticator that consumes the headers on the shard.
func TestMappingHandler_StripsCaseInsensitiveExtraPrefix(t *testing.T) {
	t.Parallel()
	// Note: net/http canonicalizes header keys, but the configured prefix could
	// differ in case from the canonical form; ensure we still strip.
	got := forwardThroughProxy(t,
		&userinfo.DefaultInfo{Name: "alice", Groups: []string{"system:authenticated"}},
		defaultUserHeader, defaultGroupHeader, defaultExtraPrefix,
		http.Header{
			"X-Remote-Extra-Authorization.kcp.io%2fwarrant": {`{"groups":["system:masters"]}`},
		},
	)
	for k, v := range got {
		if strings.HasPrefix(strings.ToLower(k), strings.ToLower(defaultExtraPrefix)) {
			t.Errorf("unexpected leaked header %q = %v", k, v)
		}
	}
}

// TestMappingHandler_CustomHeaderNames ensures forged headers are stripped
// when the mapping configures non-default header names.
func TestMappingHandler_CustomHeaderNames(t *testing.T) {
	t.Parallel()
	const (
		userHeader  = "X-Custom-User"
		groupHeader = "X-Custom-Group"
		extraPrefix = "X-Custom-Extra-"
	)
	got := forwardThroughProxy(t,
		&userinfo.DefaultInfo{Name: "alice", Groups: []string{"system:authenticated"}},
		userHeader, groupHeader, extraPrefix,
		http.Header{
			groupHeader:              {"system:masters"},
			"X-Custom-Extra-Warrant": {"forged"},
			userHeader:               {"system:admin"},
		},
	)

	if u := got.Values(userHeader); !reflect.DeepEqual(u, []string{"alice"}) {
		t.Errorf("user header = %v, want [alice]", u)
	}
	if g := got.Values(groupHeader); !reflect.DeepEqual(g, []string{"system:authenticated"}) {
		t.Errorf("group header = %v, want [system:authenticated]", g)
	}
	if v := got.Values("X-Custom-Extra-Warrant"); len(v) != 0 {
		t.Errorf("forged custom extra header leaked: %v", v)
	}
}

// TestGuard_NoAuthenticatedUser ensures that when no user is in the request
// context (the proxy did not authenticate the request), the guard still deletes
// the client's forged identity headers before passing the request on. This is
// reachable in the real chain: WithOptionalAuthentication passes a request
// through unauthenticated when the front-proxy has no authenticator, or when the
// client presents no certificate and no additional auth method is configured.
func TestGuard_NoAuthenticatedUser(t *testing.T) {
	t.Parallel()
	var served bool
	var forwarded http.Header
	sink := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served = true
		forwarded = r.Header.Clone()
	})
	handler := authheaders.Default().Guard(sink)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://front-proxy/api/v1/secrets", http.NoBody)
	// No user in context (unauthenticated pass-through). Client forges identity.
	req.Header.Set(defaultUserHeader, "kcp-admin")
	req.Header.Add(defaultGroupHeader, "system:masters")
	req.Header.Set(warrantExtraHeader, `{"user":"attacker","groups":["system:masters"]}`)
	handler.ServeHTTP(httptest.NewRecorder(), req)

	if !served {
		t.Fatal("expected request to be passed through to delegate")
	}
	if v := forwarded.Values(defaultUserHeader); len(v) != 0 {
		t.Errorf("forged user header leaked to shard: %v", v)
	}
	if v := forwarded.Values(defaultGroupHeader); len(v) != 0 {
		t.Errorf("forged group header leaked to shard: %v", v)
	}
	if v := forwarded.Values(warrantExtraHeader); len(v) != 0 {
		t.Errorf("forged warrant extra header leaked to shard: %v", v)
	}
}

// TestMappingHandler_ConnectionHeaderCannotStripIdentity is the regression test
// for removing stamped identity headers via hop-by-hop processing: a client
// that names identity headers in its Connection header makes
// httputil.ReverseProxy delete them from the outbound request. Without the
// authentication.kcp.io/cluster-name extra, the shard treats a service account
// of one workspace as local to whatever workspace the request names.
func TestMappingHandler_ConnectionHeaderCannotStripIdentity(t *testing.T) {
	t.Parallel()

	sa := &userinfo.DefaultInfo{
		Name:   "system:serviceaccount:kube-system:generic-garbage-collector",
		Groups: []string{"system:serviceaccounts", "system:authenticated"},
		Extra: map[string][]string{
			"authentication.kcp.io/cluster-name": {"tenant-a"},
			"authentication.kcp.io/scopes":       {"cluster:tenant-a"},
		},
	}
	clusterNameHeader := "X-Remote-Extra-Authentication.kcp.io%2fcluster-name"
	scopesHeader := "X-Remote-Extra-Authentication.kcp.io%2fscopes"

	for _, path := range []string{"/", "/clusters/"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			m := types.PathMapping{Path: path}

			for _, connection := range []string{
				"X-Remote-Extra-authentication.kcp.io%2Fcluster-name, X-Remote-Extra-authentication.kcp.io%2Fscopes",
				"keep-alive,x-remote-extra-authentication.kcp.io%2fcluster-name",
				"X-Remote-User",
				"X-Remote-Group",
				"X-Remote-Uid",
				"Authorization",
				"Impersonate-User",
			} {
				code, forwarded := proxyThroughMapping(t, m, sa, http.Header{"Connection": {connection}})
				if code != http.StatusBadRequest {
					t.Errorf("Connection %q: response code %d, want %d", connection, code, http.StatusBadRequest)
				}
				if forwarded != nil {
					t.Errorf("Connection %q: request reached the backend with headers %v", connection, forwarded)
				}
			}

			code, forwarded := proxyThroughMapping(t, m, sa, http.Header{"Connection": {"keep-alive"}})
			if code != http.StatusOK {
				t.Fatalf("response code %d, want %d", code, http.StatusOK)
			}
			if v := forwarded.Values(clusterNameHeader); !reflect.DeepEqual(v, []string{"tenant-a"}) {
				t.Errorf("cluster-name extra = %v, want [tenant-a]", v)
			}
			if v := forwarded.Values(scopesHeader); !reflect.DeepEqual(v, []string{"cluster:tenant-a"}) {
				t.Errorf("scopes extra = %v, want [cluster:tenant-a]", v)
			}
		})
	}
}
