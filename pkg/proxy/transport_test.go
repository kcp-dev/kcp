/*
Copyright 2027 The kcp Authors.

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
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/util/wait"
)

// testCA is a certificate authority that issues the certificates of a backend
// and of the front-proxy.
type testCA struct {
	cert   *x509.Certificate
	key    *ecdsa.PrivateKey
	pem    []byte
	serial int64
}

func newTestCA(t *testing.T, name string) *testCA {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return &testCA{
		cert:   cert,
		key:    key,
		pem:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		serial: 1,
	}
}

// issue returns a certificate and key in PEM for name, for the given usage.
func (ca *testCA) issue(t *testing.T, name string, usage x509.ExtKeyUsage) (certPEM, keyPEM []byte) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ca.serial++
	template := &x509.Certificate{
		SerialNumber: big.NewInt(ca.serial),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	if usage == x509.ExtKeyUsageServerAuth {
		template.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// newTestBackend starts a backend with a serving certificate of serverCA that
// requires a client certificate of clientCA and answers with the common name
// of the client certificate. It closes every connection after one request, so
// that each request shows the client certificate of a new handshake.
func newTestBackend(t *testing.T, serverCA, clientCA *testCA) *httptest.Server {
	t.Helper()

	certPEM, keyPEM := serverCA.issue(t, "backend", x509.ExtKeyUsageServerAuth)
	serving, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(clientCA.cert)

	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.TLS.PeerCertificates[0].Subject.CommonName)
	}))
	backend.TLS = &tls.Config{
		Certificates: []tls.Certificate{serving},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientCAs,
	}
	backend.Config.SetKeepAlivesEnabled(false)
	backend.StartTLS()
	t.Cleanup(backend.Close)

	return backend
}

// getClientName returns the answer of the backend: the common name of the client
// certificate it was presented.
func getClientName(ctx context.Context, rt http.RoundTripper, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return "", err
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

func writeTestFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()

	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

func TestNewTransport(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t, "backend CA")
	backend := newTestBackend(t, ca, ca)

	dir := t.TempDir()
	certPEM, keyPEM := ca.issue(t, "front-proxy", x509.ExtKeyUsageClientAuth)
	rt, err := NewTransport(writeTestFile(t, dir, "tls.crt", certPEM), writeTestFile(t, dir, "tls.key", keyPEM), writeTestFile(t, dir, "ca.crt", ca.pem))
	require.NoError(t, err)

	name, err := getClientName(t.Context(), rt, backend.URL)
	require.NoError(t, err)
	require.Equal(t, "front-proxy", name)

	// A backend is only trusted with a serving certificate of the CA file.
	other := newTestBackend(t, newTestCA(t, "other CA"), ca)
	_, err = getClientName(t.Context(), rt, other.URL)
	require.ErrorAs(t, err, new(x509.UnknownAuthorityError))
}

func TestNewTransportRefusesBrokenFiles(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t, "backend CA")
	certPEM, keyPEM := ca.issue(t, "front-proxy", x509.ExtKeyUsageClientAuth)
	_, otherKeyPEM := ca.issue(t, "other", x509.ExtKeyUsageClientAuth)

	dir := t.TempDir()
	caFile := writeTestFile(t, dir, "ca.crt", ca.pem)
	certFile := writeTestFile(t, dir, "tls.crt", certPEM)
	keyFile := writeTestFile(t, dir, "tls.key", keyPEM)
	otherKeyFile := writeTestFile(t, dir, "other.key", otherKeyPEM)
	noCertsFile := writeTestFile(t, dir, "no-certs.crt", []byte("no certificates"))
	missingFile := filepath.Join(dir, "missing")

	for name, tc := range map[string]struct {
		clientCert, clientKey, ca string
		wantErr                   string
	}{
		"no CA file":                 {clientCert: certFile, clientKey: keyFile, wantErr: "no backend server CA file"},
		"missing CA file":            {clientCert: certFile, clientKey: keyFile, ca: missingFile, wantErr: "failed to load CA file"},
		"CA file without certs":      {clientCert: certFile, clientKey: keyFile, ca: noCertsFile, wantErr: "failed to load CA file"},
		"no client certificate":      {ca: caFile, wantErr: "failed to load client certificate"},
		"missing client certificate": {clientCert: missingFile, clientKey: keyFile, ca: caFile, wantErr: "failed to load client certificate"},
		"missing client key":         {clientCert: certFile, clientKey: missingFile, ca: caFile, wantErr: "failed to load client certificate"},
		"key of another certificate": {clientCert: certFile, clientKey: otherKeyFile, ca: caFile, wantErr: "failed to load client certificate"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := NewTransport(tc.clientCert, tc.clientKey, tc.ca)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestNewTransportRotatesClientCertificate(t *testing.T) {
	t.Parallel()

	ca := newTestCA(t, "backend CA")
	backend := newTestBackend(t, ca, ca)

	dir := t.TempDir()
	certPEM, keyPEM := ca.issue(t, "front-proxy", x509.ExtKeyUsageClientAuth)
	certFile := writeTestFile(t, dir, "tls.crt", certPEM)
	keyFile := writeTestFile(t, dir, "tls.key", keyPEM)
	rt, err := NewTransport(certFile, keyFile, writeTestFile(t, dir, "ca.crt", ca.pem))
	require.NoError(t, err)

	name, err := getClientName(t.Context(), rt, backend.URL)
	require.NoError(t, err)
	require.Equal(t, "front-proxy", name)

	// Renew the client certificate in place, as e.g. cert-manager does.
	certPEM, keyPEM = ca.issue(t, "front-proxy-renewed", x509.ExtKeyUsageClientAuth)
	writeTestFile(t, dir, "tls.crt", certPEM)
	writeTestFile(t, dir, "tls.key", keyPEM)

	// The handshakes while the files are written can fail.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		name, err := getClientName(t.Context(), rt, backend.URL)
		require.NoError(c, err)
		require.Equal(c, "front-proxy-renewed", name)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
}
