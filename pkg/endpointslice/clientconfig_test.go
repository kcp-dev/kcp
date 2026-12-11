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

package endpointslice

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/rest"

	"github.com/kcp-dev/kcp/pkg/authorization/bootstrap"
)

// endpoint is a server at the URL an endpoint slice advertises. It asks for a
// client certificate the way an apiserver does, without verifying it, and
// records what it was sent.
type endpoint struct {
	*httptest.Server
	seen *http.Request
}

func newEndpoint(t *testing.T) *endpoint {
	t.Helper()

	e := &endpoint{}
	e.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		e.seen = r.Clone(r.Context())
	}))
	e.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
	e.StartTLS()
	t.Cleanup(e.Close)
	return e
}

// caFile writes the endpoint's serving certificate where a CA bundle is read from.
func (e *endpoint) caFile(t *testing.T) string {
	t.Helper()

	file := filepath.Join(t.TempDir(), "ca.crt")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: e.Certificate().Raw})
	require.NoError(t, os.WriteFile(file, data, 0o600))
	return file
}

func (e *endpoint) get(t *testing.T, c *rest.Config) {
	t.Helper()

	cfg := rest.CopyConfig(c)
	cfg.Host = e.URL
	transport, err := rest.TransportFor(cfg)
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, e.URL+"/clusters/abc/apis/widgets.example.dev/v1/widgets", http.NoBody)
	require.NoError(t, err)
	resp, err := (&http.Client{Transport: transport}).Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
}

// What matters is what arrives: every endpoint, kcp's or a provider's, sees
// the same client, and nothing in it can be replayed.
func TestClientPresentsACertificateAndNoCredential(t *testing.T) {
	t.Parallel()

	e := newEndpoint(t)
	c, _, err := NewClientConfig(ClientOptions{CAFile: e.caFile(t)})
	require.NoError(t, err)

	e.get(t, c)

	require.Empty(t, e.seen.Header.Get("Authorization"), "no bearer token leaves for an endpoint")
	require.Empty(t, c.BearerToken)
	require.Empty(t, c.BearerTokenFile)
	require.Len(t, e.seen.TLS.PeerCertificates, 1, "the shard is known by its client certificate")
	cert := e.seen.TLS.PeerCertificates[0]
	require.Equal(t, ForwarderUserName, cert.Subject.CommonName)
	require.Equal(t, []string{bootstrap.SystemKcpVirtualResourceForwarderGroup}, cert.Subject.Organization)
}

// The server that presents the certificate knows it when it comes back, as
// the forwarder and as nothing more.
func TestClientAuthenticator(t *testing.T) {
	t.Parallel()

	e := newEndpoint(t)
	c, own, err := NewClientConfig(ClientOptions{CAFile: e.caFile(t)})
	require.NoError(t, err)
	other, _, err := NewClientConfig(ClientOptions{CAFile: e.caFile(t)})
	require.NoError(t, err)

	e.get(t, c)
	resp, ok, err := own.AuthenticateRequest(e.seen)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, ForwarderUserName, resp.User.GetName())
	require.ElementsMatch(t, []string{bootstrap.SystemKcpVirtualResourceForwarderGroup, user.AllAuthenticated}, resp.User.GetGroups())

	// Another shard's generated certificate names the same user, and is not this one.
	e.get(t, other)
	_, ok, err = own.AuthenticateRequest(e.seen)
	require.NoError(t, err)
	require.False(t, ok, "a certificate of the same name that this process did not make")

	_, ok, err = own.AuthenticateRequest(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
	require.NoError(t, err)
	require.False(t, ok, "no certificate at all")
}

// kcp's own virtual workspaces are verified against what kcp is told signs
// them, next to whatever verifies a provider's endpoint.
func TestClientTrustsOwnCAs(t *testing.T) {
	t.Parallel()

	own := newEndpoint(t)
	ownCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: own.Certificate().Raw})

	// What verifies providers' endpoints here does not sign the virtual workspace.
	unrelated, err := generateForwarderCertificate()
	require.NoError(t, err)
	providerCAFile := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(providerCAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: unrelated.Certificate[0]}), 0o600))

	c, _, err := NewClientConfig(ClientOptions{CAFile: providerCAFile, OwnCAFiles: []string{""}, OwnCAData: [][]byte{ownCA}})
	require.NoError(t, err)
	own.get(t, c)

	// Without it, the endpoint is nobody the shard knows.
	c, _, err = NewClientConfig(ClientOptions{CAFile: providerCAFile})
	require.NoError(t, err)
	cfg := rest.CopyConfig(c)
	cfg.Host = own.URL
	transport, err := rest.TransportFor(cfg)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, own.URL, http.NoBody)
	require.NoError(t, err)
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err == nil {
		require.NoError(t, resp.Body.Close())
	}
	require.Error(t, err)
}

// A configured certificate is read at every handshake, so it can be rotated.
func TestClientPresentsTheConfiguredCertificate(t *testing.T) {
	t.Parallel()

	e := newEndpoint(t)
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	write := func() []byte {
		cert, err := generateForwarderCertificate()
		require.NoError(t, err)
		key, err := x509MarshalKey(cert)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600))
		require.NoError(t, os.WriteFile(keyFile, key, 0o600))
		return cert.Certificate[0]
	}

	first := write()
	c, own, err := NewClientConfig(ClientOptions{CertFile: certFile, KeyFile: keyFile, CAFile: e.caFile(t)})
	require.NoError(t, err)
	require.Nil(t, own, "a configured certificate is recognized by the CA that issued it")
	e.get(t, c)
	require.Equal(t, first, e.seen.TLS.PeerCertificates[0].Raw)

	second := write()
	c.Transport.(*http.Transport).CloseIdleConnections()
	e.get(t, c)
	require.Equal(t, second, e.seen.TLS.PeerCertificates[0].Raw)

	_, _, err = NewClientConfig(ClientOptions{CertFile: filepath.Join(dir, "missing.crt"), KeyFile: keyFile})
	require.Error(t, err)
}

func x509MarshalKey(cert *tls.Certificate) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}
