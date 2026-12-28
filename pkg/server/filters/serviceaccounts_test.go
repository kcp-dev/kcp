/*
Copyright 2025 The kcp Authors.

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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/require"
)

// serviceAccountToken returns a signed token with the claims.
// The filter does not verify the signature, so any key does.
func serviceAccountToken(t *testing.T, claims map[string]any) string {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, nil)
	require.NoError(t, err)
	token, err := jwt.Signed(signer).Claims(claims).Serialize()
	require.NoError(t, err)
	return token
}

// The claim of a token nobody verified yet must not decide more than which
// logical cluster a request without one is for.
func TestWithInClusterServiceAccountRequestRewrite(t *testing.T) {
	t.Parallel()

	bound := func(clusterName string) map[string]any {
		return map[string]any{"kubernetes.io": map[string]any{"clusterName": clusterName}}
	}

	tests := []struct {
		name string
		// claims are the claims of the token, no token if nil.
		claims   map[string]any
		path     string
		wantPath string
	}{
		{
			name:     "bound token",
			claims:   bound("abc"),
			path:     "/api/v1/secrets",
			wantPath: "/clusters/abc/api/v1/secrets",
		},
		{
			name:     "legacy token",
			claims:   map[string]any{"kubernetes.io/serviceaccount/clusterName": "abc"},
			path:     "/api/v1/secrets",
			wantPath: "/clusters/abc/api/v1/secrets",
		},
		{
			name:     "system cluster",
			claims:   bound("system:admin"),
			path:     "/api/v1/secrets",
			wantPath: "/clusters/system:admin/api/v1/secrets",
		},
		{
			name:     "request that names a cluster",
			claims:   bound("abc"),
			path:     "/clusters/def/api/v1/secrets",
			wantPath: "/clusters/def/api/v1/secrets",
		},
		{
			name:     "no token",
			path:     "/api/v1/secrets",
			wantPath: "/api/v1/secrets",
		},
		{
			name:     "token without the claim",
			claims:   map[string]any{"sub": "system:serviceaccount:default:default"},
			path:     "/api/v1/secrets",
			wantPath: "/api/v1/secrets",
		},
		{
			// Was /clusters/api/v1/secrets: the cluster "api".
			name:     "empty claim",
			claims:   bound(""),
			path:     "/api/v1/secrets",
			wantPath: "/api/v1/secrets",
		},
		{
			name:     "claim with a slash",
			claims:   bound("abc/api/v1/namespaces/kube-system"),
			path:     "/api/v1/secrets",
			wantPath: "/api/v1/secrets",
		},
		{
			// Was /services/admin/api/v1/secrets.
			name:     "claim that leaves the clusters",
			claims:   bound("../services/admin"),
			path:     "/api/v1/secrets",
			wantPath: "/api/v1/secrets",
		},
		{
			// A name starting with system: is taken for a logical cluster name
			// whatever follows, so only the check of the path rejects these.
			name:     "system claim that leaves the clusters",
			claims:   bound("system:../services/admin"),
			path:     "/api/v1/secrets",
			wantPath: "/api/v1/secrets",
		},
		{
			name:     "system claim with a slash",
			claims:   bound("system:admin/api/v1/namespaces/kube-system"),
			path:     "/api/v1/secrets",
			wantPath: "/api/v1/secrets",
		},
		{
			name:     "cluster wildcard",
			claims:   bound("*"),
			path:     "/api/v1/secrets",
			wantPath: "/api/v1/secrets",
		},
		{
			name:     "workspace path",
			claims:   bound("root:org"),
			path:     "/api/v1/secrets",
			wantPath: "/api/v1/secrets",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var gotPath, gotRequestURI string
			handler := WithInClusterServiceAccountRequestRewrite(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
				gotPath = req.URL.Path
				gotRequestURI = req.RequestURI
			}))

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, http.NoBody)
			if tc.claims != nil {
				req.Header.Set("Authorization", "Bearer "+serviceAccountToken(t, tc.claims))
			}
			handler.ServeHTTP(httptest.NewRecorder(), req)

			require.Equal(t, tc.wantPath, gotPath)
			require.Equal(t, tc.wantPath, gotRequestURI)
		})
	}
}
