/*
Copyright 2021 The kcp Authors.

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

package framework

import (
	"context"
	"math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/rest"

	kcpcrypto "github.com/kcp-dev/apimachinery/v2/pkg/util/crypto"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	cachev1alpha1 "github.com/kcp-dev/sdk/apis/cache/v1alpha1"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	testing2 "github.com/kcp-dev/sdk/testing"

	"github.com/kcp-dev/kcp/pkg/admission/workspace"
	"github.com/kcp-dev/kcp/pkg/authorization"
	bootstrappolicy "github.com/kcp-dev/kcp/pkg/authorization/bootstrap"
	"github.com/kcp-dev/kcp/pkg/server"
)

type ArtifactFunc func(*testing.T, func() (runtime.Object, error))

// StaticTokenUserConfig returns a user config based on static user tokens defined in "test/e2e/framework/auth-tokens.csv".
// The token being used is "[username]-token".
func StaticTokenUserConfig(username string, cfg *rest.Config) *rest.Config {
	return ConfigWithToken(username+"-token", cfg)
}

// ConfigWithToken returns a copy of the given rest.Config with the given token set.
func ConfigWithToken(token string, cfg *rest.Config) *rest.Config {
	cfgCopy := rest.CopyConfig(cfg)
	cfgCopy.CertData = nil
	cfgCopy.KeyData = nil
	cfgCopy.BearerToken = token
	return cfgCopy
}

// UniqueGroup returns a unique API group with the given suffix by prefixing
// some random 8 character base36 string. suffix must start with a dot if the
// random string should be dot-separated.
func UniqueGroup(suffix string) string {
	ret := kcpcrypto.Base36.IntPad(rand.Uint64(), kcpcrypto.Base36Uint64Width)[:8] + suffix
	if ret[0] >= '0' && ret[0] <= '9' {
		return "a" + ret[1:]
	}
	return ret
}

// ShardVirtualWorkspaceConfig returns shardCfg, the config of a shard,
// pointed at the server of the virtual workspaces of that shard.
// A shard does not proxy to a virtual workspace server.
func ShardVirtualWorkspaceConfig(t *testing.T, shardCfg *rest.Config) *rest.Config {
	t.Helper()

	client, err := kcpclientset.NewForConfig(shardCfg)
	require.NoError(t, err)
	// Every shard holds its own Shard object there.
	shards, err := client.Cluster(logicalcluster.NewPath("system:shard")).CoreV1alpha1().Shards().List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, shards.Items, 1)

	cfg := rest.CopyConfig(shardCfg)
	cfg.Host = shards.Items[0].Spec.VirtualWorkspaceURL
	return cfg
}

// VirtualWorkspaceURL returns the virtual workspace URL base URL of the shard
// the workspace is scheduled on.
func VirtualWorkspaceURL(ctx context.Context, cfg *rest.Config, ws *tenancyv1alpha1.Workspace, urls []string) (string, bool, error) {
	shard, err := testing2.WorkspaceShard(ctx, cfg, ws)
	if err != nil {
		return "", false, err
	}

	for _, url := range urls {
		if strings.HasPrefix(url, shard.Spec.VirtualWorkspaceURL) {
			return url, true, nil
		}
	}

	return "", false, nil
}

// ExportVirtualWorkspaceURLs returns the URLs of the virtual workspaces of the
// given APIExportEndpointSlice.
func ExportVirtualWorkspaceURLs(export *apisv1alpha1.APIExportEndpointSlice) []string {
	urls := make([]string, 0, len(export.Status.APIExportEndpoints))
	for _, vw := range export.Status.APIExportEndpoints {
		urls = append(urls, vw.URL)
	}
	return urls
}

// ReplicationVirtualWorkspaceURLs returns the URLs of the virtual workspaces of the
// given ClusterCachedResourceEndpointSlice.
func ReplicationVirtualWorkspaceURLs(slice *cachev1alpha1.ClusterCachedResourceEndpointSlice) []string {
	urls := make([]string, 0, len(slice.Status.ClusterCachedResourceEndpoints))
	for _, vw := range slice.Status.ClusterCachedResourceEndpoints {
		urls = append(urls, vw.URL)
	}
	return urls
}

// WithRequiredGroups is a privileged action, so we return a privileged option type, and only the helpers that
// use the system:master config can consume this. However, workspace initialization requires a valid user annotation
// on the workspace object to impersonate during initialization, and system:master bypasses setting that, so we
// end up needing to hard-code something conceivable.
func WithRequiredGroups(groups ...string) testing2.PrivilegedWorkspaceOption {
	return func(ws *tenancyv1alpha1.Workspace) {
		if ws.Annotations == nil {
			ws.Annotations = map[string]string{}
		}
		ws.Annotations[authorization.RequiredGroupsAnnotationKey] = strings.Join(groups, ",")
		userInfo, err := workspace.WorkspaceOwnerAnnotationValue(&user.DefaultInfo{
			Name:   server.KcpBootstrapperUserName,
			Groups: []string{user.AllAuthenticated, bootstrappolicy.SystemKcpWorkspaceBootstrapper},
		})
		if err != nil {
			// should never happen
			panic(err)
		}
		ws.Annotations[tenancyv1alpha1.ExperimentalWorkspaceOwnerAnnotationKey] = userInfo
	}
}
