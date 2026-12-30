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

package routing

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/sdk/apis/core"
	kcptesting "github.com/kcp-dev/sdk/testing"

	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// connectionHeader names headers in the Connection header of every request,
// which makes a proxy delete them.
type connectionHeader struct {
	delegate http.RoundTripper
	names    string
}

func (c connectionHeader) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Connection", c.names)
	return c.delegate.RoundTrip(req)
}

// A client must not be able to strip the identity a forwarder vouches for by naming its headers in Connection.
// The server behind it would then see the forwarder, or a caller without its groups and scopes.
func TestConnectionHeaderDoesNotStripIdentity(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	path, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path())

	review := func(cfg *rest.Config) authenticationv1.UserInfo {
		client, err := kcpkubernetesclientset.NewForConfig(cfg)
		require.NoError(t, err)
		got, err := client.Cluster(path).AuthenticationV1().SelfSubjectReviews().Create(t.Context(), &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
		require.NoError(t, err)
		return got.Status.UserInfo
	}

	// HTTP/2 has no Connection header.
	cfg := rest.CopyConfig(server.BaseConfig(t))
	cfg.NextProtos = []string{"http/1.1"}
	expected := review(cfg)
	require.NotEmpty(t, expected.Username)

	stripping := rest.CopyConfig(cfg)
	stripping.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return connectionHeader{
			delegate: rt,
			names:    "X-Remote-User, X-Remote-Group, X-Remote-Extra-Authentication.kcp.io%2fscopes, X-Remote-Extra-Authorization.kcp.io%2fwarrant",
		}
	})
	require.Equal(t, expected, review(stripping))
}
