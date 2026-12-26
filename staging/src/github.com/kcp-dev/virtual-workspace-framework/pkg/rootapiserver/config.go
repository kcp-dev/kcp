/*
Copyright 2023 The kcp Authors.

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

package rootapiserver

import (
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/apiserver/pkg/util/compatibility"
	"k8s.io/client-go/rest"

	corev1alpha1informers "github.com/kcp-dev/sdk/client/informers/externalversions/core/v1alpha1"
	"github.com/kcp-dev/virtual-workspace-framework/framework"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"
)

// NamedVirtualWorkspace is a virtual workspace served at a path pattern.
type NamedVirtualWorkspace struct {
	Name string

	// Routes are the paths the virtual workspace serves, e.g.
	// /services/apiexport/{exportCluster}/{exportName}/clusters/{cluster},
	// each with the [routing.Segment] that validate its path wildcards.
	// No other virtual workspace may have a route with the same pattern.
	//
	// A pattern must not end in a path wildcard like {trail...}: the
	// framework registers each pattern as is and with a trailing
	// /{trail...} for the kube-like API path.
	Routes []routing.Route

	// Patterns are the http.ServeMux patterns of the paths the virtual
	// workspace serves, e.g.
	// /services/apiexport/{exportCluster}/{exportName}/clusters/{cluster}.
	// At least one is required. A pattern must not end in a wildcard
	// like {trail...}: the framework registers each pattern as is and with
	// a trailing /{trail...} for the kube-like API path.
	// The framework.ClusterWildcard, if present, sets the logical cluster.
	// Virtual workspaces sharing a pattern are tried in order.
	//
	// Deprecated: use Routes. A virtual workspace sets either Routes or Patterns.
	Patterns []string

	framework.VirtualWorkspace
}

type Config struct {
	Generic *genericapiserver.RecommendedConfig
	Extra   ExtraConfig
}

type ExtraConfig struct {
	VirtualWorkspaces []NamedVirtualWorkspace
	KcpClusterClient  corev1alpha1informers.LogicalClusterClusterInformer
}

type completedConfig struct {
	Generic genericapiserver.CompletedConfig
	Extra   *ExtraConfig
}

type CompletedConfig struct {
	// Embed a private pointer that cannot be instantiated outside of this package.
	*completedConfig
}

// Complete fills in any fields not set that are required to have valid data. It's mutating the receiver.
func (c *Config) Complete() CompletedConfig {
	if c == nil {
		return CompletedConfig{}
	}

	cfg := completedConfig{
		c.Generic.Complete(),
		&c.Extra,
	}

	return CompletedConfig{&cfg}
}

func (c *completedConfig) WithOpenAPIAggregationController(delegatedAPIServer *genericapiserver.GenericAPIServer) error {
	return nil
}

func NewConfig(recommendedConfig *genericapiserver.RecommendedConfig) (*Config, error) {
	// Loopback is not wired for now, since virtual workspaces are expected to delegate to
	// some APIServer.
	// The RootAPIServer is just a proxy to the various virtual workspaces.
	// We might consider a giving a special meaning to a global loopback config, in the future
	// but that's not the case for now.
	recommendedConfig.Config.LoopbackClientConfig = &rest.Config{
		Host: "loopback-config-not-wired-for-now",
	}
	recommendedConfig.EffectiveVersion = compatibility.DefaultBuildEffectiveVersion()

	ret := &Config{
		Generic: recommendedConfig,
		Extra:   ExtraConfig{},
	}

	return ret, nil
}
