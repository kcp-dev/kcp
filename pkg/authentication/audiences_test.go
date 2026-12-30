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
	"crypto/tls"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/xrstf/mockoidc"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/utils/ptr"

	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
)

func TestBuildAuthenticatorAudiences(t *testing.T) {
	t.Parallel()

	// Only provides a certificate for 127.0.0.1.
	certServer := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(certServer.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certServer.Certificate().Raw})

	mock, err := mockoidc.RunTLS(&tls.Config{Certificates: certServer.TLS.Certificates})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mock.Shutdown() })
	// KeyID caches its result without locking, and the subtests sign in parallel.
	_, err = mock.Keypair.KeyID()
	require.NoError(t, err)

	wac := &tenancyv1alpha1.WorkspaceAuthenticationConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
		Spec: tenancyv1alpha1.WorkspaceAuthenticationConfigurationSpec{
			JWT: []tenancyv1alpha1.JWTAuthenticator{{
				Issuer: tenancyv1alpha1.Issuer{
					URL:                  mock.Issuer(),
					CertificateAuthority: string(ca),
					Audiences:            []string{"workspace-1", "workspace-2"},
					AudienceMatchPolicy:  tenancyv1alpha1.AudienceMatchPolicyMatchAny,
				},
				ClaimMappings: tenancyv1alpha1.ClaimMappings{
					Username: tenancyv1alpha1.PrefixedClaimOrExpression{Claim: "sub", Prefix: ptr.To("")},
				},
			}},
		},
	}

	base := authenticator.Audiences{"global-1", "global-2"}
	build := func(t *testing.T, required authenticator.Audiences) authenticator.Request {
		t.Helper()
		state, err := buildAuthenticator(t.Context(), base, required, wac)
		require.NoError(t, err)
		require.NoError(t, waitForAuthenticatorInit(t.Context(), state.authenticator, wac))
		return state.authenticator
	}
	enforced := build(t, base)
	// The flag is unset, so the audiences are only a default and not required.
	unenforced := build(t, nil)

	testcases := map[string]struct {
		audience   any
		enforced   bool
		unenforced bool
	}{
		"workspace string only": {
			audience:   "workspace-1",
			enforced:   false,
			unenforced: true,
		},
		"workspace list only": {
			audience:   []string{"workspace-1"},
			enforced:   false,
			unenforced: true,
		},
		"all workspace audiences only": {
			audience:   []string{"workspace-1", "workspace-2"},
			enforced:   false,
			unenforced: true,
		},
		"global string only": {
			audience:   "global-1",
			enforced:   false,
			unenforced: false,
		},
		"global list only": {
			audience:   []string{"global-1", "global-2"},
			enforced:   false,
			unenforced: false,
		},
		"unrelated": {
			audience:   []string{"other"},
			enforced:   false,
			unenforced: false,
		},
		"one of each": {
			audience:   []string{"workspace-1", "global-1"},
			enforced:   true,
			unenforced: true,
		},
		"second of each": {
			audience:   []string{"global-2", "workspace-2"},
			enforced:   true,
			unenforced: true,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			now := mockoidc.NowFunc()
			token, err := mock.Keypair.SignJWT(jwt.MapClaims{
				"iss": mock.Issuer(),
				"sub": "alice",
				"aud": tc.audience,
				"iat": now.Unix(),
				"exp": now.Add(time.Hour).Unix(),
			})
			require.NoError(t, err)

			req := httptest.NewRequestWithContext(authenticator.WithAudiences(t.Context(), base), http.MethodGet, "/", http.NoBody)
			req.Header.Set("Authorization", "Bearer "+token)

			_, ok, err := enforced.AuthenticateRequest(req.Clone(req.Context()))
			require.Equal(t, tc.enforced, ok, "with required audiences: %v", err)
			_, ok, err = unenforced.AuthenticateRequest(req.Clone(req.Context()))
			require.Equal(t, tc.unenforced, ok, "without required audiences: %v", err)
		})
	}
}
