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
	"net/url"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/rest"

	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	cachev1alpha1 "github.com/kcp-dev/sdk/apis/cache/v1alpha1"
)

// ownGroups are the API groups of the endpoint slices kcp publishes itself.
// Their URLs are written by kcp's controllers and name kcp's own virtual
// workspaces. A slice of any other group is a kind somebody defined, and its
// URL is whatever its author wrote.
var ownGroups = sets.New(apisv1alpha1.SchemeGroupVersion.Group, cachev1alpha1.SchemeGroupVersion.Group)

// ClientConfigs is what a shard presents at the URL an endpoint slice
// advertises for a virtual resource.
//
// There are two because there are two kinds of endpoint. A slice kcp
// publishes points at one of kcp's own virtual workspaces, and the shard
// reaches it as itself. A slice of a provider's own kind points wherever the
// provider says, and whoever may write that slice chooses where the request
// goes: anything sent there that authenticates to kcp is handed to them.
type ClientConfigs struct {
	// Own is presented to kcp's own virtual workspaces. It may carry the
	// loopback bearer token, which is system:masters on this server.
	Own *rest.Config

	// Foreign is presented everywhere else. It must carry nothing that
	// authenticates to kcp when replayed: no bearer token, and a client
	// certificate only (presenting one gives away no key).
	Foreign *rest.Config

	// OwnURL is this shard's virtual workspace URL.
	OwnURL func() string
}

// For returns the configuration to reach endpointURL with, taken from a slice
// of the API group sliceGroup. The result is a copy, with no host.
//
// Own is chosen only for a slice kcp publishes, and, while Own carries a
// bearer token, only for a URL on this server: a token goes to whoever
// answers, so the kind of the slice alone is not enough to send it.
func (c ClientConfigs) For(sliceGroup, endpointURL string) *rest.Config {
	cfg := c.Foreign
	if ownGroups.Has(sliceGroup) && (!carriesToken(c.Own) || c.isOwnServer(endpointURL)) {
		cfg = c.Own
	}
	cfg = rest.CopyConfig(cfg)
	cfg.Host = ""
	return cfg
}

// isOwnServer reports whether endpointURL is served by this server: its
// virtual workspace URL, or the address its loopback configuration dials.
func (c ClientConfigs) isOwnServer(endpointURL string) bool {
	if c.OwnURL != nil && sameServer(endpointURL, c.OwnURL()) {
		return true
	}
	return sameServer(endpointURL, c.Own.Host)
}

func carriesToken(cfg *rest.Config) bool {
	return cfg.BearerToken != "" || cfg.BearerTokenFile != "" || cfg.Username != "" || cfg.Password != "" ||
		cfg.AuthProvider != nil || cfg.ExecProvider != nil
}

// sameServer reports whether a and b are https URLs of one host and port. A
// token is never sent in the clear, so nothing but https is the same server.
func sameServer(a, b string) bool {
	ua, err := url.Parse(a)
	if err != nil || ua.Scheme != "https" || ua.Host == "" {
		return false
	}
	ub, err := url.Parse(b)
	if err != nil || ub.Scheme != "https" || ub.Host == "" {
		return false
	}
	return strings.EqualFold(hostPort(ua), hostPort(ub))
}

func hostPort(u *url.URL) string {
	if u.Port() != "" {
		return u.Host
	}
	return u.Host + ":443"
}
