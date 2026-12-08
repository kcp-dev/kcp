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
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"time"

	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/rest"

	"github.com/kcp-dev/kcp/pkg/authorization/bootstrap"
)

// ForwarderUserName is who a shard is at the endpoint of a virtual resource.
// A certificate issued for the shard to present there carries it as its common
// name, and bootstrap.SystemKcpVirtualResourceForwarderGroup as its
// organization.
const ForwarderUserName = "system:kcp:virtual-resource-forwarder"

// ClientOptions is what a shard has been given to reach the endpoints of
// virtual resources with.
type ClientOptions struct {
	// CertFile and KeyFile are the client certificate the shard presents.
	// When empty, one is generated that lives as long as the process does.
	CertFile, KeyFile string

	// CAFile verifies the serving certificate of an endpoint. When empty, the
	// system roots do.
	CAFile string

	// OwnCAFiles and OwnCAData verify kcp's own virtual workspaces, and are
	// trusted on top of the above. Files that are not set are skipped.
	OwnCAFiles []string
	OwnCAData  [][]byte
}

// NewClientConfig returns how a shard reaches the endpoint an endpoint slice
// advertises for a virtual resource. The configuration has no host: the caller
// copies it and sets one.
//
// The same configuration is used for every endpoint. The URL comes from the
// slice, so whoever can write the slice decides where the request is sent: to
// one of kcp's own virtual workspaces, or to a server the provider runs. The
// configuration is therefore safe to point anywhere:
//
//   - It authenticates with a TLS client certificate and sends no bearer
//     token. The receiving server sees the certificate but never the private
//     key, so it cannot reuse it to act as the shard.
//   - The certificate's identity (ForwarderUserName) has no permissions in
//     kcp. The only thing that accepts it is a virtual workspace serving a
//     virtual resource, which trusts that the shard already authorized the
//     caller. A provider's server is expected to treat it the same way.
//
// A certificate given in o is expected to be issued by the client CA, which is
// how every server of kcp recognizes it, and no authenticator is returned.
// Without one, a certificate is generated that no CA vouches for, and the
// returned authenticator recognizes exactly that certificate: the server
// forwarding the request has to add it to its own authenticators to be able to
// reach the virtual workspaces it serves itself.
func NewClientConfig(o ClientOptions) (*rest.Config, authenticator.Request, error) {
	roots, err := rootsFor(o)
	if err != nil {
		return nil, nil, err
	}
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    roots,
	}

	var own authenticator.Request
	if o.CertFile != "" {
		// Read at every handshake, so a rotated certificate is picked up.
		load := func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, err := tls.LoadX509KeyPair(o.CertFile, o.KeyFile)
			if err != nil {
				return nil, fmt.Errorf("failed to load the virtual resource endpoint client certificate: %w", err)
			}
			return &cert, nil
		}
		if _, err := load(nil); err != nil {
			return nil, nil, err
		}
		tlsConfig.GetClientCertificate = load
	} else {
		cert, err := generateForwarderCertificate()
		if err != nil {
			return nil, nil, err
		}
		tlsConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return cert, nil }
		own = authenticateCertificate(cert.Certificate[0])
	}

	// A transport of our own because the roots are the system's plus kcp's,
	// which a rest.Config cannot say: a CA bundle there replaces the system roots.
	return &rest.Config{
		Transport: utilnet.SetTransportDefaults(&http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSClientConfig:     tlsConfig,
			TLSHandshakeTimeout: 10 * time.Second,
			MaxIdleConnsPerHost: 25,
			IdleConnTimeout:     90 * time.Second,
		}),
	}, own, nil
}

// authenticateCertificate authenticates a request presenting exactly the given
// client certificate as the forwarder. Presenting a certificate proves holding
// its key, so only the process that generated it passes.
func authenticateCertificate(der []byte) authenticator.Request {
	return authenticator.RequestFunc(func(req *http.Request) (*authenticator.Response, bool, error) {
		if req.TLS == nil || len(req.TLS.PeerCertificates) == 0 || !bytes.Equal(req.TLS.PeerCertificates[0].Raw, der) {
			return nil, false, nil
		}
		return &authenticator.Response{User: &user.DefaultInfo{
			Name:   ForwarderUserName,
			Groups: []string{bootstrap.SystemKcpVirtualResourceForwarderGroup, user.AllAuthenticated},
		}}, true, nil
	})
}

func rootsFor(o ClientOptions) (*x509.CertPool, error) {
	var roots *x509.CertPool
	if o.CAFile != "" {
		roots = x509.NewCertPool()
		if err := appendFile(roots, o.CAFile); err != nil {
			return nil, err
		}
	} else {
		var err error
		if roots, err = x509.SystemCertPool(); err != nil {
			return nil, fmt.Errorf("failed to load the system roots: %w", err)
		}
	}
	for _, file := range o.OwnCAFiles {
		if file == "" {
			continue
		}
		if err := appendFile(roots, file); err != nil {
			return nil, err
		}
	}
	for _, data := range o.OwnCAData {
		roots.AppendCertsFromPEM(data)
	}
	return roots, nil
}

func appendFile(pool *x509.CertPool, file string) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("failed to read CA bundle %s: %w", file, err)
	}
	if !pool.AppendCertsFromPEM(data) {
		return fmt.Errorf("CA bundle %s holds no certificate", file)
	}
	return nil
}

// generateForwarderCertificate makes the client certificate of a shard that
// was given none. It is signed by nobody, so it is known only to the process
// that made it.
func generateForwarderCertificate() (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   ForwarderUserName,
			Organization: []string{bootstrap.SystemKcpVirtualResourceForwarderGroup},
		},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	if len(der) == 0 {
		return nil, errors.New("generated an empty certificate")
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}
