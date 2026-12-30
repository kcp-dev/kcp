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

package authfixtures

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/xrstf/mockoidc"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"github.com/kcp-dev/logicalcluster/v3"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptestingserver "github.com/kcp-dev/sdk/testing/server"
	"github.com/kcp-dev/sdk/testing/third_party/library-go/crypto"
)

func StartMockOIDC(t *testing.T, server kcptestingserver.RunningServer) (*mockoidc.MockOIDC, *crypto.CA) {
	// start a mock OIDC server that will listen on a random port
	// (only for discovery and keyset handling, no actual login workflows)
	caDir := server.CADirectory()
	caUniqueNameSuffix := fmt.Sprintf("%s-%s", t.Name(), utilrand.String(8))
	caCertFile := filepath.Join(caDir, "mockoidc-ca-"+caUniqueNameSuffix+".crt")
	caKeyFile := filepath.Join(caDir, "mockoidc-ca-"+caUniqueNameSuffix+".key")

	ca, _, err := crypto.EnsureCA(caCertFile, caKeyFile, "", "mockoidc-ca", 1)
	require.NoError(t, err)

	caPool := x509.NewCertPool()
	caPool.AddCert(ca.Config.Certs[0])

	cert, err := ca.MakeServerCert(sets.New("localhost"), 30, func(c *x509.Certificate) error {
		c.IPAddresses = []net.IP{
			net.ParseIP("127.0.0.1"),
		}
		return nil
	})
	require.NoError(t, err)

	tlsCert := tls.Certificate{
		Certificate: [][]byte{},
		PrivateKey:  cert.Key,
	}

	for _, c := range cert.Certs {
		tlsCert.Certificate = append(tlsCert.Certificate, c.Raw)
	}

	tlsConfig := &tls.Config{
		RootCAs:      caPool,
		ServerName:   "localhost",
		Certificates: []tls.Certificate{tlsCert},
	}

	m, err := mockoidc.RunTLS(tlsConfig)
	require.NoError(t, err)

	// Since most tests run in parallel, the main test will end sooner than the subtests and so
	// if we'd use `defer m.Shutdown()`, that defer would run before the subtests are even executed.
	// t.Cleanup() is a bit more picky and to avoid repetitive closures, this function sets up the
	// necessary shutdown code already.
	t.Cleanup(func() {
		require.NoError(t, m.Shutdown())
		os.Remove(caCertFile)
		os.Remove(caKeyFile)
	})

	return m, ca
}

func MockJWTAuthenticator(t *testing.T, m *mockoidc.MockOIDC, ca *crypto.CA, userPrefix, groupPrefix string) tenancyv1alpha1.JWTAuthenticator {
	cfg := m.Config()

	caCert, _, err := ca.Config.GetPEMBytes()
	require.NoError(t, err)

	return tenancyv1alpha1.JWTAuthenticator{
		Issuer: tenancyv1alpha1.Issuer{
			URL:                  cfg.Issuer,
			Audiences:            []string{cfg.ClientID},
			CertificateAuthority: string(caCert),
		},
		ClaimMappings: tenancyv1alpha1.ClaimMappings{
			Username: tenancyv1alpha1.PrefixedClaimOrExpression{
				Claim:  "email",
				Prefix: ptr.To(userPrefix),
			},
			Groups: tenancyv1alpha1.PrefixedClaimOrExpression{
				Claim:  "groups",
				Prefix: ptr.To(groupPrefix),
			},
		},
	}
}

// KcpAudience is the API audience of the e2e servers.
const KcpAudience = "https://kcp.default.svc"

var tokenLock sync.Mutex

func CreateOIDCToken(t *testing.T, mock *mockoidc.MockOIDC, subject, email string, groups []string) string {
	return CreateOIDCTokenWithExpiry(t, mock, subject, email, groups, mockoidc.NowFunc().Add(mock.Config().AccessTTL))
}

// CreateOIDCTokenWithExpiry creates a token signed by mock that expires at expiresAt.
func CreateOIDCTokenWithExpiry(t *testing.T, mock *mockoidc.MockOIDC, subject, email string, groups []string, expiresAt time.Time) string {
	// To access kcp, a token needs to have both the kcp audience and match the audience configured
	// in the WorkspaceAuthConfig object.
	return createOIDCToken(t, mock, subject, email, groups, []string{mock.Config().ClientID, KcpAudience}, expiresAt)
}

// CreateOIDCTokenWithAudiences creates a token signed by mock for exactly the given audiences.
func CreateOIDCTokenWithAudiences(t *testing.T, mock *mockoidc.MockOIDC, subject, email string, groups, audiences []string) string {
	return createOIDCToken(t, mock, subject, email, groups, audiences, mockoidc.NowFunc().Add(mock.Config().AccessTTL))
}

func createOIDCToken(t *testing.T, mock *mockoidc.MockOIDC, subject, email string, groups, audiences []string, expiresAt time.Time) string {
	var (
		cfg                 = mock.Config()
		issuedAt            = expiresAt.Add(-cfg.AccessTTL)
		scope               = "openid groups email"
		nonce               = "noften"
		codeChallenge       = "nothing-to-see-here"
		codeChallengeMethod = cfg.CodeChallengeMethodsSupported[0]
	)

	// NewSession() is not concurrency safe, but we want to allow parallel tests.
	tokenLock.Lock()
	defer tokenLock.Unlock()

	session, err := mock.SessionStore.NewSession(scope, nonce, &mockoidc.MockUser{
		Subject: subject,
		Email:   email,
		Groups:  groups,
	}, codeChallenge, codeChallengeMethod)
	require.NoError(t, err)

	// session.IDToken does not allow to customize the audience claim, so we have to build it by hand.
	claims, err := session.User.Claims(session.Scopes, &mockoidc.IDTokenClaims{
		RegisteredClaims: &jwt.RegisteredClaims{
			Audience:  audiences,
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			ID:        session.SessionID,
			IssuedAt:  jwt.NewNumericDate(issuedAt),
			Issuer:    cfg.Issuer,
			NotBefore: jwt.NewNumericDate(issuedAt),
			Subject:   session.User.ID(),
		},
		Nonce: nonce,
	})
	require.NoError(t, err)

	token, err := mock.Keypair.SignJWT(claims)
	require.NoError(t, err)

	return token
}

func CreateWorkspaceOIDCAuthentication(t *testing.T, ctx context.Context, client kcpclientset.ClusterInterface, workspace logicalcluster.Path, mock *mockoidc.MockOIDC, ca *crypto.CA, extraMapping []tenancyv1alpha1.ExtraMapping) string {
	name := fmt.Sprintf("mockoidc-%d", rand.Int())

	jwtAuth := MockJWTAuthenticator(t, mock, ca, "oidc:", "oidc:")
	if len(extraMapping) > 0 {
		jwtAuth.ClaimMappings.Extra = extraMapping
	}

	// setup a new workspace auth config that uses mockoidc's server
	authConfig := &tenancyv1alpha1.WorkspaceAuthenticationConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: tenancyv1alpha1.WorkspaceAuthenticationConfigurationSpec{
			JWT: []tenancyv1alpha1.JWTAuthenticator{jwtAuth},
		},
	}

	t.Logf("Creating WorkspaceAuthenticationConfguration %s...", name)
	_, err := client.Cluster(workspace).TenancyV1alpha1().WorkspaceAuthenticationConfigurations().Create(ctx, authConfig, metav1.CreateOptions{})
	require.NoError(t, err)

	return name
}
