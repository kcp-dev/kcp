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

package builder

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	apiuser "k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/registry/rbac/validation"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/apis/v1alpha2/permissionclaims"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcpinformers "github.com/kcp-dev/sdk/client/informers/externalversions"
	"github.com/kcp-dev/virtual-workspace-framework/framework"
	virtualdynamic "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/apidefinition"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/apiserver"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/forwardingregistry"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/hops"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/rootapiserver"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/routing"

	"github.com/kcp-dev/kcp/pkg/authorization"
	"github.com/kcp-dev/kcp/pkg/reservedapis"
	aeadmission "github.com/kcp-dev/kcp/pkg/virtual/apiexport/admission"
	virtualapiexportauth "github.com/kcp-dev/kcp/pkg/virtual/apiexport/authorizer"
	"github.com/kcp-dev/kcp/pkg/virtual/apiexport/controllers/apireconciler"
	"github.com/kcp-dev/kcp/pkg/virtual/apiexport/schemas"
)

const (
	// VirtualWorkspaceName is the name of the virtual workspace.
	VirtualWorkspaceName string = "apiexport"
	// OriginalUserAnnotationKey is the key used in a user's "extra" to
	// specify the original user of the authenticating request.
	OriginalUserAnnotationKey = "experimental.authorization.kcp.io/original-username"
	// OriginalGroupsAnnotationKey is the key used in a user's "extra" to
	// specify the original groups of the authenticating request.
	OriginalGroupsAnnotationKey = "experimental.authorization.kcp.io/original-groups"
)

const (
	exportClusterWildcard = "exportCluster"
	exportNameWildcard    = "exportName"
)

func BuildVirtualWorkspace(
	rootPathPrefix string,
	cfg *rest.Config,
	kubeClusterClient, deepSARClient kcpkubernetesclientset.ClusterInterface,
	kcpClusterClient kcpclientset.ClusterInterface,
	cachedKcpInformers, kcpInformers kcpinformers.SharedInformerFactory,
) ([]rootapiserver.NamedVirtualWorkspace, error) {
	readyCh := make(chan struct{})

	reservedAPIs, err := reservedapis.New()
	if err != nil {
		return nil, err
	}

	apiExportAdmission := aeadmission.NewSelectorAdmission(kcpInformers.Apis().V1alpha2().APIBindings(), cachedKcpInformers.Apis().V1alpha2().APIExports(), kubeClusterClient, reservedAPIs.Reserved)

	boundOrClaimedWorkspaceContent := &virtualdynamic.DynamicVirtualWorkspace{
		RootPathResolver: framework.RootPathResolverFunc(resolveRootPath),

		ReadyChecker: framework.ReadyFunc(func() error {
			select {
			case <-readyCh:
				return nil
			default:
				return errors.New("apiexport virtual workspace controllers are not started")
			}
		}),

		BootstrapAPISetManagement: func(mainConfig genericapiserver.CompletedConfig) (apidefinition.APIDefinitionSetGetter, error) {
			// This virtual workspace serves resources by delegating to the
			// shard, and the shard may forward some of them straight back here.
			// Carrying the hop count on those calls is what lets that cycle be
			// cut off instead of spinning.
			cfg := hops.WrapConfig(cfg)

			dynamicClient, err := kcpdynamic.NewForConfig(cfg)
			if err != nil {
				return nil, fmt.Errorf("error creating privileged dynamic kcp client: %w", err)
			}

			impersonatedDynamicClientGetter := func(ctx context.Context) (kcpdynamic.ClusterInterface, error) {
				cluster, err := genericapirequest.ValidClusterFrom(ctx)
				if err != nil {
					return nil, fmt.Errorf("error getting valid cluster from context: %w", err)
				}

				user, found := genericapirequest.UserFrom(ctx)
				if !found {
					return nil, fmt.Errorf("error getting user from context")
				}

				// Wildcard requests cannot be impersonated against a concrete cluster.
				if cluster.Wildcard {
					return dynamicClient, nil
				}

				exportCluster, exportName, found := strings.Cut(string(dynamiccontext.APIDomainKeyFrom(ctx)), "/")
				if !found {
					return nil, errors.New("invalid API domain key")
				}

				// Impersonate the request user, marked as forwarded for the owner of the APIExport.
				impersonationConfig := rest.CopyConfig(cfg)
				impersonationConfig.Impersonate = newImpersonationConfig(user, authorization.APIExportGroup(logicalcluster.Name(exportCluster), exportName))
				impersonatedClient, err := kcpdynamic.NewForConfig(impersonationConfig)
				if err != nil {
					return nil, fmt.Errorf("error generating dynamic client: %w", err)
				}
				return impersonatedClient, nil
			}

			apiExportLister := cachedKcpInformers.Apis().V1alpha2().APIExports().Lister()
			apiBindingLister := kcpInformers.Apis().V1alpha2().APIBindings().Lister()
			claimed := &claimedObjects{
				getAPIExport: func(cluster logicalcluster.Name, name string) (*apisv1alpha2.APIExport, error) {
					return apiExportLister.Cluster(cluster).Get(name)
				},
				getAPIBindings: func(cluster logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error) {
					return apiBindingLister.Cluster(cluster).List(labels.Everything())
				},
				reserved: reservedAPIs.Reserved,
			}

			apiReconciler, err := apireconciler.NewAPIReconciler(
				kcpClusterClient,
				cachedKcpInformers.Apis().V1alpha1().APIResourceSchemas(),
				cachedKcpInformers.Apis().V1alpha2().APIExports(),
				reservedAPIs,
				func(apiResourceSchema *apisv1alpha1.APIResourceSchema, version string, identityHash string, optionalLabelRequirements labels.Requirements) (apidefinition.APIDefinition, error) {
					ctx, cancelFn := context.WithCancel(context.Background())

					var wrapper forwardingregistry.StorageWrapper
					if len(optionalLabelRequirements) > 0 {
						readable, err := readableRequirements(optionalLabelRequirements)
						if err != nil {
							cancelFn()
							return nil, err
						}
						wrapper = &forwardingregistry.StorageWrappers{forwardingregistry.WithLabelSelector(readable.forRequest), claimed}
					}

					storageBuilder := provideDelegatingRestStorage(ctx, impersonatedDynamicClientGetter, identityHash, wrapper)
					def, err := apiserver.CreateServingInfoFor(mainConfig, apiResourceSchema, version, storageBuilder)
					if err != nil {
						cancelFn()
						return nil, err
					}
					return &apiDefinitionWithCancel{
						APIDefinition: def,
						cancelFn:      cancelFn,
					}, nil
				},
				func(ctx context.Context, apibindingVersion string, clusterName logicalcluster.Name, apiExportName string) (apidefinition.APIDefinition, error) {
					ctx, cancelFn := context.WithCancel(ctx)

					restProvider, err := provideAPIExportFilteredRestStorage(ctx, impersonatedDynamicClientGetter, clusterName, apiExportName)
					if err != nil {
						cancelFn()
						return nil, err
					}

					def, err := apiserver.CreateServingInfoFor(
						mainConfig,
						schemas.ApisKcpDevSchemas["apibindings"],
						apibindingVersion,
						restProvider,
					)
					if err != nil {
						cancelFn()
						return nil, err
					}
					return &apiDefinitionWithCancel{
						APIDefinition: def,
						cancelFn:      cancelFn,
					}, nil
				},
			)
			if err != nil {
				return nil, err
			}

			if err := mainConfig.AddPostStartHook(apireconciler.ControllerName, func(hookContext genericapiserver.PostStartHookContext) error {
				defer close(readyCh)

				for name, informer := range map[string]cache.SharedIndexInformer{
					"apiresourceschemas": cachedKcpInformers.Apis().V1alpha1().APIResourceSchemas().Informer(),
					"apiexports":         cachedKcpInformers.Apis().V1alpha2().APIExports().Informer(),
					"apibindings":        kcpInformers.Apis().V1alpha2().APIBindings().Informer(),
				} {
					if !cache.WaitForNamedCacheSync(name, hookContext.Done(), informer.HasSynced) {
						klog.Background().Error(nil, "informer not synced")
						return nil
					}
				}

				go apiReconciler.Start(hookContext)
				return nil
			}); err != nil {
				return nil, err
			}

			return apiReconciler, nil
		},
		Authorizer: newAuthorizer(kubeClusterClient, deepSARClient, cachedKcpInformers, kcpInformers),
		Mutator:    apiExportAdmission,
		Validator:  apiExportAdmission,
	}

	return []rootapiserver.NamedVirtualWorkspace{
		{
			Name:             VirtualWorkspaceName,
			VirtualWorkspace: boundOrClaimedWorkspaceContent,
			Routes: []routing.Route{
				{
					Pattern: path.Join(rootPathPrefix, "{exportCluster}/{exportName}/clusters/{cluster}"),
					Segments: map[string]routing.Segment{
						exportClusterWildcard:     routing.ClusterNameSegment(nil),
						exportNameWildcard:        routing.KubernetesNameSegment(),
						framework.ClusterWildcard: routing.ClusterSegment(routing.ClusterOptions{AllowWildcard: true}),
					},
				},
			},
		},
	}, nil
}

type readRequirements struct {
	claimed, list, watch labels.Requirements
}

// forRequest returns the requirements for the verb of the request in ctx.
func (r *readRequirements) forRequest(ctx context.Context) labels.Requirements {
	info, ok := genericapirequest.RequestInfoFrom(ctx)
	switch {
	case ok && info.Verb == "watch":
		return r.watch
	case ok && info.Verb == "list", isWildcard(ctx):
		return r.list
	default:
		return r.claimed
	}
}

// readableRequirements returns the claim label requirements narrowed to objects which may be listed or watched.
// The authorizer does not know the objects of a request, nor the workspaces of a wildcard request.
func readableRequirements(claimed labels.Requirements) (*readRequirements, error) {
	result := &readRequirements{
		claimed: claimed,
		list:    slices.Clone(claimed),
		watch:   slices.Clone(claimed),
	}
	for _, requirement := range claimed {
		noList, err := labels.NewRequirement(permissionclaims.ToNoListLabelKey(requirement.Key()), selection.DoesNotExist, nil)
		if err != nil {
			return nil, fmt.Errorf("creating list requirement: %w", err)
		}
		noWatch, err := labels.NewRequirement(permissionclaims.ToNoWatchLabelKey(requirement.Key()), selection.DoesNotExist, nil)
		if err != nil {
			return nil, fmt.Errorf("creating watch requirement: %w", err)
		}
		result.list = append(result.list, *noList)
		result.watch = append(result.watch, *noWatch)
	}
	return result, nil
}

// resolveRootPath keys the API domain by <apiexport cluster>/<apiexport name>.
func resolveRootPath(ctx context.Context, match framework.PathMatch) (accepted bool, prefixToStrip string, completedContext context.Context) {
	key := dynamiccontext.APIDomainKey(match.Value(exportClusterWildcard) + "/" + match.Value(exportNameWildcard))
	return true, match.PrefixToStrip(), dynamiccontext.WithAPIDomainKey(ctx, key)
}

func newAuthorizer(kubeClusterClient, deepSARClient kcpkubernetesclientset.ClusterInterface, cachedKcpInformers, kcpInformers kcpinformers.SharedInformerFactory) authorizer.Authorizer {
	maximalPermissionAuth := virtualapiexportauth.NewMaximalPermissionAuthorizer(deepSARClient, cachedKcpInformers.Apis().V1alpha2().APIExports())
	maximalPermissionAuth = authorization.NewDecorator("virtual.apiexport.maxpermissionpolicy.authorization.kcp.io", maximalPermissionAuth).AddAuditLogging().AddAnonymization().AddReasonAnnotation()

	boundApiAuth := virtualapiexportauth.NewBoundAPIAuthorizer(maximalPermissionAuth, kcpInformers.Apis().V1alpha2().APIBindings(), cachedKcpInformers.Apis().V1alpha2().APIExports(), kubeClusterClient)
	boundApiAuth = authorization.NewDecorator("virtual.apiexport.boundapi.authorization.kcp.io", boundApiAuth).AddAuditLogging().AddAnonymization()

	// The content authorizer must be first to check if the user has
	// access to the APIExport the request is made for.
	apiExportsContentAuth := virtualapiexportauth.NewAPIExportsContentAuthorizer(boundApiAuth, kubeClusterClient)
	apiExportsContentAuth = authorization.NewDecorator("virtual.apiexport.content.authorization.kcp.io", apiExportsContentAuth).AddAuditLogging().AddAnonymization()

	// A dispatched request passed the authorizers above before.
	// Only what depends on the API definition it was dispatched to is decided again.
	dispatchedAuth := virtualapiexportauth.NewBoundAPIAuthorizer(
		virtualapiexportauth.NewMaximalPermissionAuthorizer(deepSARClient, cachedKcpInformers.Apis().V1alpha2().APIExports()),
		kcpInformers.Apis().V1alpha2().APIBindings(), cachedKcpInformers.Apis().V1alpha2().APIExports(), kubeClusterClient,
	)

	return authorizer.AuthorizerFunc(func(ctx context.Context, attr authorizer.Attributes) (authorizer.Decision, string, error) {
		if _, dispatched := apireconciler.DispatchFrom(ctx); dispatched {
			return dispatchedAuth.Authorize(ctx, attr)
		}
		return apiExportsContentAuth.Authorize(ctx, attr)
	})
}

// apiDefinitionWithCancel calls the cancelFn on tear-down.
type apiDefinitionWithCancel struct {
	apidefinition.APIDefinition
	cancelFn func()
}

func (d *apiDefinitionWithCancel) TearDown() {
	d.cancelFn()
	d.APIDefinition.TearDown()
}

// newImpersonationConfig builds a rest.ImpersonationConfig for the given user
// with apiExportGroup as its only synthetic group of the apiexport virtual
// workspace, and without warrants: the shard authorizes by the group.
// The groups and the Extra map are copied to avoid concurrent writes when
// multiple requests share the same user.Info reference.
func newImpersonationConfig(u apiuser.Info, apiExportGroup string) rest.ImpersonationConfig {
	groups := make([]string, 0, len(u.GetGroups())+1)
	for _, group := range u.GetGroups() {
		if !authorization.IsAPIExportGroup(group) {
			groups = append(groups, group)
		}
	}
	groups = append(groups, apiExportGroup)

	extra := make(map[string][]string, len(u.GetExtra()))
	for k, v := range u.GetExtra() {
		// the shard lowercases the key of an impersonated extra
		if strings.EqualFold(k, validation.WarrantExtraKey) {
			continue
		}
		extra[k] = slices.Clone(v)
	}
	return rest.ImpersonationConfig{
		UserName: u.GetName(),
		Groups:   groups,
		UID:      u.GetUID(),
		Extra:    extra,
	}
}
