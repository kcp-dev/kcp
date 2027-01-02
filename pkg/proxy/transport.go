/*
Copyright 2022 The kcp Authors.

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
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"

	"k8s.io/client-go/transport"
)

// NewTransport returns the transport to a backend of a mapping.
//
// The files are read again when they change, so that they can be rotated
// without restarting the front-proxy. The transport is made by client-go and
// rotates like the one of a kubeconfig naming the files: a changed client
// certificate and key are used for new connections within a second, and the
// connections made with the old ones are closed within five minutes. A changed
// CA bundle is used within five minutes (client-go feature gate
// ClientsAllowCARotation, on by default).
func NewTransport(clientCert, clientKeyFile, caFile string) (http.RoundTripper, error) {
	// client-go trusts the system roots without a CA file and loads the key
	// pair only to connect, so a broken mapping is refused here, at startup.
	if caFile == "" {
		return nil, errors.New("no backend server CA file")
	}
	if _, err := tls.LoadX509KeyPair(clientCert, clientKeyFile); err != nil {
		return nil, fmt.Errorf("failed to load client certificate %q or key %q: %w", clientCert, clientKeyFile, err)
	}

	rt, err := transport.New(&transport.Config{
		TLS: transport.TLSConfig{
			CAFile:   caFile,
			CertFile: clientCert,
			KeyFile:  clientKeyFile,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to load CA file %q: %w", caFile, err)
	}

	return rt, nil
}
