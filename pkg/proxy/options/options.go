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

package options

import (
	"fmt"
	"os"
	"path/filepath"

	apiserveroptions "k8s.io/apiserver/pkg/server/options"
	cliflag "k8s.io/component-base/cli/flag"

	"github.com/kcp-dev/kcp/pkg/proxy/scheduling"
)

type Options struct {
	SecureServing  apiserveroptions.SecureServingOptionsWithLoopback
	Authentication Authentication
	MappingFile    string
	RootDirectory  string
	// RootKubeconfig is parsed but ignored. The proxy does not use the root
	// shard: shard discovery, the core identities and service account lookups
	// go through the peers, and --shard-peer-kubeconfig is required. A proxy
	// started with --root-kubeconfig alone fails validation.
	//
	// Deprecated: ignored, to be removed.
	RootKubeconfig           string
	ShardsKubeconfig         string
	ShardsPeerKubeconfigs    []string
	ProfilerAddress          string
	CorsAllowedOriginList    []string
	LogicalClusterScheduling string
}

func NewOptions() *Options {
	o := &Options{
		SecureServing:  *apiserveroptions.NewSecureServingOptions().WithLoopback(),
		Authentication: *NewAuthentication(),
		RootDirectory:  ".kcp",
	}

	// override all the things
	o.SecureServing.BindPort = 443
	o.SecureServing.ServerCert.CertDirectory = ""
	o.SecureServing.ServerCert.PairName = "apiserver" // we want to reuse the apiserver certs by default
	return o
}

func (o *Options) AddFlags(fss *cliflag.NamedFlagSets) {
	o.SecureServing.AddFlags(fss.FlagSet("secure-serving"))
	o.Authentication.AddFlags(fss.FlagSet("authentication"))

	fs := fss.FlagSet("proxy")
	fs.StringVar(&o.MappingFile, "mapping-file", o.MappingFile, "Config file mapping paths to backends")
	fs.StringVar(&o.RootDirectory, "root-directory", o.RootDirectory, "Root directory.")
	fs.StringVar(&o.RootKubeconfig, "root-kubeconfig", "", "Ignored. The proxy does not use the root shard any more; --shard-peer-kubeconfig is required instead.")
	if err := fs.MarkDeprecated("root-kubeconfig", "it is ignored; the proxy discovers shards, the core identities and service accounts through --shard-peer-kubeconfig, which is required."); err != nil {
		panic(err)
	}
	fs.StringVar(&o.ShardsKubeconfig, "shards-kubeconfig", o.ShardsKubeconfig, "The path to the kubeconfig used for communication with all shards. The server name if provided is replaced with a shard's hostname.")
	fs.StringSliceVar(&o.ShardsPeerKubeconfigs, "shard-peer-kubeconfig", o.ShardsPeerKubeconfigs, "Repeatable path to a kubeconfig whose named clusters are seed peer shards; all files' clusters are merged into one seed list. The proxy discovers Shards and the identities of the core APIs through the Admin workspace (/services/admin) of the peers - requests are distributed round-robin with failover - and never talks to the root shard for them. The seeds are used for bootstrapping and as a last-resort fallback only: once shards are discovered, requests go to the discovered shards, which join and leave the peer set at runtime, so the files do not have to track short-lived shards.")
	fs.StringVar(&o.ProfilerAddress, "profiler-address", "", "[Address]:port to bind the profiler to")
	fs.StringVar(&o.LogicalClusterScheduling, "logical-cluster-scheduling", o.LogicalClusterScheduling, fmt.Sprintf("The algorithm the proxy picks the shard of a new Workspace's LogicalCluster with. Supported: %q. If empty, the proxy does not pick a shard and the shard hosting the Workspace does.", scheduling.P2CCount))
	fs.StringSliceVar(&o.CorsAllowedOriginList, "cors-allowed-origins", o.CorsAllowedOriginList, "List of allowed origins for CORS, comma separated.  An allowed origin can be a regular expression to support subdomain matching. If this list is empty CORS will not be enabled.")
}

func (o *Options) Complete() error {
	if !filepath.IsAbs(o.RootDirectory) {
		pwd, err := os.Getwd()
		if err != nil {
			return err
		}
		o.RootDirectory = filepath.Join(pwd, o.RootDirectory)
	}

	if len(o.SecureServing.ServerCert.CertDirectory) == 0 {
		o.SecureServing.ServerCert.CertDirectory = o.RootDirectory
	}
	if !filepath.IsAbs(o.SecureServing.ServerCert.CertDirectory) {
		o.SecureServing.ServerCert.CertDirectory = filepath.Join(o.RootDirectory, o.SecureServing.ServerCert.CertDirectory)
	}

	return o.SecureServing.MaybeDefaultWithSelfSignedCerts("localhost", []string{"kubernetes.default.svc", "kubernetes.default", "kubernetes"}, nil)
}

func (o *Options) Validate() []error {
	var errs []error

	if o.MappingFile == "" {
		errs = append(errs, fmt.Errorf("--mapping-file is required"))
	}
	if len(o.ShardsKubeconfig) == 0 {
		errs = append(errs, fmt.Errorf("--shards-kubeconfig is required"))
	}
	if len(o.ShardsPeerKubeconfigs) == 0 {
		errs = append(errs, fmt.Errorf("--shard-peer-kubeconfig is required"))
	}
	if o.LogicalClusterScheduling != "" && o.LogicalClusterScheduling != scheduling.P2CCount {
		errs = append(errs, fmt.Errorf("unknown --logical-cluster-scheduling %q, supported: %q", o.LogicalClusterScheduling, scheduling.P2CCount))
	}

	errs = append(errs, o.SecureServing.Validate()...)
	errs = append(errs, o.Authentication.Validate()...)

	return errs
}
