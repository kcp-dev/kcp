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

package virtualresources

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiextensionshelpers "k8s.io/apiextensions-apiserver/pkg/apihelpers"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/utils/ptr"

	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	cachev1alpha1 "github.com/kcp-dev/sdk/apis/cache/v1alpha1"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/hops"

	cacheclient "github.com/kcp-dev/kcp/pkg/cache/client"
	"github.com/kcp-dev/kcp/pkg/cache/client/shard"
	"github.com/kcp-dev/kcp/pkg/endpointslice"
	"github.com/kcp-dev/kcp/pkg/indexers"
	"github.com/kcp-dev/kcp/pkg/logging"
	"github.com/kcp-dev/kcp/pkg/proxy/authheaders"
	"github.com/kcp-dev/kcp/pkg/reconciler/cache/apiexportreference"
	"github.com/kcp-dev/kcp/pkg/reconciler/cache/clustercachedresources"
	"github.com/kcp-dev/kcp/pkg/reconciler/dynamicrestmapper"
	kcpfilters "github.com/kcp-dev/kcp/pkg/server/filters"
)

var (
	errorScheme = runtime.NewScheme()
	errorCodecs = serializer.NewCodecFactory(errorScheme)
)

func init() {
	errorScheme.AddUnversionedTypes(metav1.Unversioned,
		&metav1.Status{},
	)
}

type Server struct {
	GenericAPIServer *genericapiserver.GenericAPIServer
	Extra            *ExtraConfig
	drm              *dynamicrestmapper.DynamicRESTMapper
	delegate         http.Handler

	getCRD                       func(cluster logicalcluster.Name, name string) (*apiextensionsv1.CustomResourceDefinition, error)
	listClusterCachedResources   func(cluster logicalcluster.Name) ([]*cachev1alpha1.ClusterCachedResource, error)
	getUnstructuredEndpointSlice func(ctx context.Context, cluster logicalcluster.Name, shard shard.Name, gvr schema.GroupVersionResource, name string) (*unstructured.Unstructured, error)
	getAPIExportByPath           func(clusterPath logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error)
}

func NewServer(c CompletedConfig, delegationTarget genericapiserver.DelegationTarget, drm *dynamicrestmapper.DynamicRESTMapper) (*Server, error) {
	s := &Server{
		drm:      drm,
		Extra:    c.Extra,
		delegate: delegationTarget.UnprotectedHandler(),

		getUnstructuredEndpointSlice: func(ctx context.Context, cluster logicalcluster.Name, shardName shard.Name, gvr schema.GroupVersionResource, name string) (*unstructured.Unstructured, error) {
			// We assume the endpoint slice is cluster-scoped.
			return c.Extra.DynamicClusterClient.
				Cluster(cluster.Path()).
				Resource(gvr).
				Get(cacheclient.WithShardInContext(ctx, shardName), name, metav1.GetOptions{})
		},
		getCRD: func(clusterName logicalcluster.Name, name string) (*apiextensionsv1.CustomResourceDefinition, error) {
			return c.Extra.CRDLister.Lister().Cluster(clusterName).Get(name)
		},
		listClusterCachedResources: func(clusterName logicalcluster.Name) ([]*cachev1alpha1.ClusterCachedResource, error) {
			local, err := c.Extra.LocalClusterCachedResourceInformer.Lister().Cluster(clusterName).List(labels.Everything())
			if err != nil {
				return nil, err
			}
			if len(local) > 0 {
				return local, nil
			}
			// The APIExport is not on this shard, so its ClusterCachedResources
			// are only here as replicas.
			return c.Extra.GlobalClusterCachedResourceInformer.Lister().Cluster(clusterName).List(labels.Everything())
		},
		getAPIExportByPath: func(clusterPath logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error) {
			return indexers.ByPathAndNameWithFallback[*apisv1alpha2.APIExport](
				apisv1alpha2.Resource("apiexports"),
				c.Extra.LocalAPIExportInformer.Informer().GetIndexer(),
				c.Extra.GlobalAPIExportInformer.Informer().GetIndexer(),
				clusterPath,
				name,
			)
		},
	}

	var err error
	s.GenericAPIServer, err = c.Generic.New("virtual-resources-root-apiserver", delegationTarget)
	if err != nil {
		return nil, err
	}

	// We don't do discovery at all because it needs to be aggregated with other CRD-based resources.
	s.GenericAPIServer.DiscoveryGroupManager = nil
	s.GenericAPIServer.Handler.NonGoRestfulMux.HandlePrefix("/apis/", s.newApisHandler())

	return s, nil
}

func splitPath(path string) []string {
	path = strings.Trim(path, "/")
	if path == "" {
		return []string{}
	}
	return strings.Split(path, "/")
}

func (s *Server) newApisHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if len(splitPath(r.URL.Path)) > 3 {
			s.handleResource(w, r)
			return
		}

		s.delegate.ServeHTTP(w, r)
	}
}

func (s *Server) handleResource(w http.ResponseWriter, r *http.Request) {
	pathParts := splitPath(r.URL.Path)
	// Only match /apis/<group>/<version>/<resource>/...
	if len(pathParts) <= 3 || pathParts[0] != "apis" {
		s.delegate.ServeHTTP(w, r)
		return
	}

	ctx := r.Context()
	requestInfo, ok := genericapirequest.RequestInfoFrom(ctx)
	if !ok {
		responsewriters.ErrorNegotiated(
			apierrors.NewInternalError(fmt.Errorf("no RequestInfo found in the context")),
			errorCodecs, schema.GroupVersion{}, w, r,
		)
		return
	}
	if !requestInfo.IsResourceRequest {
		// Discovery requests should have been caught earlier.
		// Maybe the delegate knows what to do.
		s.delegate.ServeHTTP(w, r)
		return
	}

	clusterNameOrWildcard, wildcard, err := genericapirequest.ClusterNameOrWildcardFrom(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if wildcard {
		clusterNameOrWildcard = "*"
	}

	gr := schema.GroupResource{
		Group:    requestInfo.APIGroup,
		Resource: requestInfo.Resource,
	}
	if gr.Group == "" {
		gr.Group = "core"
	}

	// partialMetadataRequest := kcpfilters.IsPartialMetadataRequest(ctx)
	identity := kcpfilters.IdentityFromContext(ctx)

	apiBinding, err := s.getAPIBindingForRequest(clusterNameOrWildcard.String(), gr, identity)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if apiBinding == nil {
		// Not a virtual resource: the resource is not provided by an APIBinding.
		s.delegate.ServeHTTP(w, r)
		return
	}

	var (
		crdName              string
		parentUsesCRDStorage bool
	)
	for _, boundResource := range apiBinding.Status.BoundResources {
		if boundResource.Group == gr.Group && boundResource.Resource == gr.Resource {
			crdName = boundResource.Schema.UID

			// Virtual resources have zero storage versions, because they don't use
			// CRD storage. Storage versions therefore mean the parent object lives in
			// etcd -- but a custom subresource of it may still be served by a virtual
			// workspace, so this rules out treating the parent as virtual and nothing
			// more.
			parentUsesCRDStorage = len(boundResource.StorageVersions) > 0

			break
		}
	}

	// When the parent is in etcd, only a custom subresource can still be served
	// elsewhere. The parent itself, and the subresources belonging to its own shape,
	// leave here without resolving the bound CRD or the APIExport -- which is what
	// keeps every ordinary status and scale write on the path it took before.
	if parentUsesCRDStorage && !requestsCustomSubresource(requestInfo.Subresource) {
		s.delegate.ServeHTTP(w, r)
		return
	}

	if crdName == "" {
		// This should not happen, the indexers returned a binding for this specific GR.
		responsewriters.ErrorNegotiated(
			apierrors.NewInternalError(fmt.Errorf("resource not available")),
			errorCodecs, schema.GroupVersion{Group: requestInfo.APIGroup, Version: requestInfo.APIVersion}, w, r,
		)
		return
	}

	// We do what the apiextensions apiserver does: return 404 on not found, !NamesAccepted or !Established.
	crd, err := s.getCRD(logicalcluster.Name("system:bound-crds"), crdName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			responsewriters.ErrorNegotiated(
				apierrors.NewNotFound(schema.GroupResource{Group: requestInfo.APIGroup, Resource: requestInfo.Resource}, requestInfo.Name),
				errorCodecs, schema.GroupVersion{Group: requestInfo.APIGroup, Version: requestInfo.APIVersion}, w, r,
			)
			return
		}
		utilruntime.HandleError(err)
		responsewriters.ErrorNegotiated(
			apierrors.NewInternalError(fmt.Errorf("error resolving resource: %v", err)),
			errorCodecs, schema.GroupVersion{Group: requestInfo.APIGroup, Version: requestInfo.APIVersion}, w, r,
		)
		return
	}
	if !apiextensionshelpers.IsCRDConditionTrue(crd, apiextensionsv1.NamesAccepted) &&
		!apiextensionshelpers.IsCRDConditionTrue(crd, apiextensionsv1.Established) {
		responsewriters.ErrorNegotiated(
			apierrors.NewNotFound(schema.GroupResource{Group: requestInfo.APIGroup, Resource: requestInfo.Resource}, requestInfo.Name),
			errorCodecs, schema.GroupVersion{Group: requestInfo.APIGroup, Version: requestInfo.APIVersion}, w, r,
		)
		return
	}

	// Get the origin APIExport, and check that the resource has virtual storage. Otherwise delegate the request.

	apiExportPath := logicalcluster.NewPath(apiBinding.Spec.Reference.Export.Path)
	if apiExportPath.Empty() {
		apiExportPath = logicalcluster.NewPath(logicalcluster.From(apiBinding).String())
	}
	apiExport, err := s.getAPIExportByPath(apiExportPath, apiBinding.Spec.Reference.Export.Name)
	if err != nil {
		utilruntime.HandleError(err)
		responsewriters.ErrorNegotiated(
			apierrors.NewInternalError(fmt.Errorf("error resolving resource: %v", err)),
			errorCodecs, schema.GroupVersion{Group: requestInfo.APIGroup, Version: requestInfo.APIVersion}, w, r,
		)
		return
	}

	// A custom subresource is looked up as its own entry. status and scale belong to
	// the object's shape, so they follow the parent to wherever the parent is served.
	lookupSubresource := ""
	if requestsCustomSubresource(requestInfo.Subresource) {
		lookupSubresource = requestInfo.Subresource
	}

	virtualStorage := resolveVirtualStorage(apiExport, gr, lookupSubresource)
	if virtualStorage == nil {
		// Neither this resource nor the subresource it names is served elsewhere: the
		// binding's export declares no virtual storage for it.
		s.delegate.ServeHTTP(w, r)
		return
	}

	// We have a virtual resource. Before forwarding, check how far this request
	// has already travelled: the virtual workspace it is on its way to may
	// serve it by delegating back here, and only the count says whether that is
	// one leg of a legitimate chain or a lap of a cycle.
	inboundHops := hops.FromHeader(r.Header)
	if hops.Exceeded(inboundHops) {
		err := fmt.Errorf("request for %s has been forwarded %d times without being served: "+
			"the virtual workspace advertised for it delegates it back to this shard. "+
			"Check that the endpoint slice referenced by the APIExport points at a virtual workspace "+
			"that serves %s, and that --shard-virtual-workspace-url does not point back at this shard",
			gr, inboundHops, gr)
		utilruntime.HandleError(err)
		responsewriters.ErrorNegotiated(
			apierrors.NewInternalError(err),
			errorCodecs, schema.GroupVersion{Group: requestInfo.APIGroup, Version: requestInfo.APIVersion}, w, r,
		)
		return
	}

	// Get the endpoint URL, create a proxy handler and serve from that endpoint.

	apiExportShard := shard.Name(apiExport.Annotations[shard.AnnotationKey])
	if apiExportShard.Empty() {
		apiExportShard = shard.New(s.Extra.ShardName)
	}
	vrEndpointURL, err := s.getVirtualResourceURL(ctx, logicalcluster.From(apiExport), apiExport.Name, apiExportShard, virtualStorage)
	if err != nil {
		utilruntime.HandleError(err)
		if deserializeErr, ok := err.(*endpointslice.DeserializeError); ok {
			if deserializeErr.Code == endpointslice.NoEndpoints {
				responsewriters.ErrorNegotiated(
					apierrors.NewInternalError(fmt.Errorf("error resolving resource %s; please contact APIExport owner to resolve", gr)),
					errorCodecs, schema.GroupVersion{Group: requestInfo.APIGroup, Version: requestInfo.APIVersion}, w, r,
				)
				return
			}
		}
		responsewriters.ErrorNegotiated(
			apierrors.NewInternalError(fmt.Errorf("error resolving resource: %v", err)),
			errorCodecs, schema.GroupVersion{Group: requestInfo.APIGroup, Version: requestInfo.APIVersion}, w, r,
		)
		return
	}

	// Who the shard is to the endpoint depends on whose endpoint it is: the
	// slice names the URL, and a slice that is not kcp's own is written by the
	// provider.
	vwClientConfig := s.Extra.VWClientConfigs.For(ptr.Deref(virtualStorage.Reference.APIGroup, ""), vrEndpointURL)
	vrHandler, err := newVirtualResourceHandler(klog.FromContext(ctx), vwClientConfig, vrEndpointURL, clusterNameOrWildcard.String(), inboundHops, httpstream.IsUpgradeRequest(r))
	if err != nil {
		utilruntime.HandleError(err)
		responsewriters.ErrorNegotiated(
			apierrors.NewInternalError(fmt.Errorf("error serving resource: %v", err)),
			errorCodecs, schema.GroupVersion{Group: requestInfo.APIGroup, Version: requestInfo.APIVersion}, w, r,
		)
		return
	}

	vrHandler.ServeHTTP(w, r)
}

func (s *Server) getVirtualResourceURL(ctx context.Context, apiExportCluster logicalcluster.Name, apiExportName string, apiExportShard shard.Name, virtual *apisv1alpha2.ResourceSchemaStorageVirtual) (string, error) {
	gvr, err := s.resolveReferenceGVR(apiExportCluster, apiExportName, virtual.Reference)
	if err != nil {
		return "", err
	}

	slice, err := s.getUnstructuredEndpointSlice(ctx, apiExportCluster, apiExportShard, gvr, virtual.Reference.Name)
	if err != nil {
		return "", err
	}

	endpoints, err := endpointslice.ListEndpointsFromUnstructured(*slice)
	if err != nil {
		return "", err
	}

	var shardLabels labels.Set
	if s.Extra.ThisShardLabels != nil {
		shardLabels = s.Extra.ThisShardLabels()
	}

	return endpointslice.PickURL(s.Extra.ShardVirtualWorkspaceURLGetter(), shardLabels, endpoints)
}

// resolveReferenceGVR turns the kind an APIExport reference names into the
// resource to fetch it as.
//
// The obvious way to do this is a RESTMapper for the APIExport's logical
// cluster, and that is what this used to do. It only works when the APIExport
// is on the shard serving the request: the referenced type is typically a plain
// CustomResourceDefinition in the provider's own workspace, and CRDs are not
// replicated, so a shard has no mappings for a logical cluster it does not
// serve. Every custom subresource of an APIExport bound across a shard boundary
// therefore failed with "no matches for kind", before any endpoint was looked
// up.
//
// The resolution has already been done, though, on the shard that does hold the
// APIExport: the apiexportreference controller resolves each reference there and
// records the result in a ClusterCachedResource, which IS replicated -- and the
// clustercachedresources controller annotates that object with the kind it
// resolved to, for the cache server's own CRD lister. So the mapping a foreign
// shard needs is already published; read it from there, and keep the RESTMapper
// as a fallback for the window before that object exists.
func (s *Server) resolveReferenceGVR(apiExportCluster logicalcluster.Name, apiExportName string, ref corev1.TypedLocalObjectReference) (schema.GroupVersionResource, error) {
	group := ptr.Deref(ref.APIGroup, "")

	cachedResources, err := s.listClusterCachedResources(apiExportCluster)
	if err != nil {
		return schema.GroupVersionResource{}, err
	}
	for _, cachedResource := range cachedResources {
		if cachedResource.Annotations[apiexportreference.AnnotationReferencedBy] != apiExportName ||
			cachedResource.Annotations[clustercachedresources.AnnotationResourceKind] != ref.Kind ||
			cachedResource.Spec.Group != group {
			continue
		}
		// A ClusterCachedResource standing in for a reference caches exactly the
		// object that was referenced, so the name has to match too: two
		// references can share a kind and differ only in which object they name.
		if !sets.New(cachedResource.Spec.Names...).Has(ref.Name) {
			continue
		}
		return schema.GroupVersionResource{
			Group:    cachedResource.Spec.Group,
			Version:  cachedResource.Spec.Version,
			Resource: cachedResource.Spec.Resource,
		}, nil
	}

	mapping, err := s.drm.ForCluster(apiExportCluster).RESTMapping(schema.GroupKind{Group: group, Kind: ref.Kind})
	if err != nil {
		return schema.GroupVersionResource{}, err
	}
	return mapping.Resource, nil
}

func (s *Server) getAPIBindingForRequest(
	clusterNameOrWildcard string,
	gr schema.GroupResource,
	identity string,
) (*apisv1alpha2.APIBinding, error) {
	var (
		apiBindings []*apisv1alpha2.APIBinding
		err         error
	)
	if clusterNameOrWildcard == "*" {
		apiBindings, err = indexers.ByIndex[*apisv1alpha2.APIBinding](
			s.Extra.APIBindingInformer.Informer().GetIndexer(),
			indexers.APIBindingByIdentityAndGroupResource,
			indexers.IdentityGroupResourceKeyFunc(identity, gr.Group, gr.Resource),
		)
	} else {
		apiBindings, err = indexers.ByIndex[*apisv1alpha2.APIBinding](
			s.Extra.APIBindingInformer.Informer().GetIndexer(),
			indexers.APIBindingByBoundResources,
			indexers.APIBindingBoundResourceValue(logicalcluster.Name(clusterNameOrWildcard), gr.Group, gr.Resource),
		)
	}
	if err != nil {
		return nil, err
	}

	if len(apiBindings) > 0 {
		// Matching cluster/identity and bound GR should mean we have the correct APIBinding.
		// This is similar to what we're doing in apiBindingAwareCRDLister when selecting
		// a binding by identity wildcard.
		return apiBindings[0], nil
	}

	// This GR does not seem to be provided by an APIBinding.
	return nil, nil
}

func newVirtualResourceHandler(logger klog.Logger, cfg *rest.Config, vwURL, clusterNameOrWildcard string, inboundHops int, isUpgrade bool) (http.Handler, error) {
	scopedURL, err := url.Parse(virtualResourceURLWithCluster(vwURL, clusterNameOrWildcard))
	if err != nil {
		return nil, err
	}

	if isUpgrade {
		// ReverseProxy tunnels an HTTP/1.1 protocol upgrade, but only over a
		// connection that is actually HTTP/1.1. If the transport negotiates HTTP/2
		// with the virtual workspace, the Upgrade header is dropped and a streaming
		// subresource fails in a way that looks like the backend refusing it.
		//
		// This is decided from the request rather than from the declaration: the
		// client asking to upgrade is exactly the condition under which HTTP/2
		// breaks, and it needs no field on the API to say so.
		cfg = rest.CopyConfig(cfg)
		cfg.NextProtos = []string{"http/1.1"}
	}

	tr, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, err
	}

	proxy := &httputil.ReverseProxy{
		Transport: tr,
		ErrorLog:  logging.NewReverseProxyErrorLog(logger),
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(scopedURL)
			// The caller's credential is for this shard and stops here. The
			// endpoint learns who asked from the identity headers below, and
			// authenticates the shard by what the transport presents.
			r.Out.Header.Del("Authorization")
			hops.SetHeader(r.Out.Header, inboundHops+1)
			// Say who asked.
			//
			// The connection to the virtual workspace authenticates as this shard,
			// so without this the virtual workspace sees the shard and authorizes
			// that instead of the caller -- and a provider's backend is told the
			// shard's identity rather than the user's. The virtual workspace
			// believes these headers only over a connection whose client
			// certificate its --requestheader-client-ca-file trusts, which is the
			// same arrangement the front proxy already uses to reach shards.
			//
			// Stamping strips any inbound copies first, so a client cannot assert
			// an identity by setting the headers itself.
			if user, ok := genericapirequest.UserFrom(r.Out.Context()); ok {
				authheaders.SetAuthHeaders(r.Out.Header, user,
					authheaders.DefaultUserHeader, authheaders.DefaultGroupHeader, authheaders.DefaultExtraHeaderPrefix)
			} else {
				authheaders.ClearAuthHeaders(r.Out.Header,
					authheaders.DefaultUserHeader, authheaders.DefaultGroupHeader, authheaders.DefaultExtraHeaderPrefix)
			}
		},
	}

	return proxy, nil
}

func virtualResourceURLWithCluster(vwURL, clusterNameOrWildcard string) string {
	// Formats the URL like so:
	//     <Virtual resource VW endpoint>/clusters/<Target cluster>
	// E.g.:
	//     /services/replication/1oget0q1249b2vcy/sheriffs/clusters/385doly4poks8a45/apis/wildwest.dev/v1alpha1/sheriffs
	return fmt.Sprintf("%s/clusters/%s", vwURL, clusterNameOrWildcard)
}

// resolveVirtualStorage decides which virtual workspace, if any, serves a request.
//
// A custom subresource is an entry in its own right, named "<resource>/<subresource>"
// in the style of an RBAC rule, and it is resolved before the parent's storage
// because the two are independent: "virtualmachines/ssh" may be served remotely
// while the object it hangs off stays in etcd. status and scale are never declared
// that way, so they keep following the parent as they always have.
//
// The caller decides whether the request names a custom subresource; passing an
// empty subresource asks for whatever serves the resource itself.
func resolveVirtualStorage(apiExport *apisv1alpha2.APIExport, gr schema.GroupResource, subresource string) *apisv1alpha2.ResourceSchemaStorageVirtual {
	name := gr.Resource
	if subresource != "" {
		name += "/" + subresource
	}

	for i := range apiExport.Spec.Resources {
		resource := &apiExport.Spec.Resources[i]
		if resource.Group == gr.Group && resource.Name == name {
			return resource.Storage.Virtual
		}
	}

	return nil
}

// requestsCustomSubresource reports whether a request names a subresource that
// something other than the resource's own storage could serve.
//
// A request for the resource itself never does. Nor does one for status or scale:
// those belong to the object's shape, so they are served wherever the resource is,
// and admission refuses a custom subresource that takes either name.
func requestsCustomSubresource(subresource string) bool {
	return subresource != "" && !apisv1alpha2.IsSchemaOwnedSubresource(subresource)
}
