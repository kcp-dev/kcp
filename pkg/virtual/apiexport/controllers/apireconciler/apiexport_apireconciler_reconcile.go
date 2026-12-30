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

package apireconciler

import (
	"context"
	"fmt"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/sdk/apis/apis"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/apis/v1alpha2/permissionclaims"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/apidefinition"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"

	"github.com/kcp-dev/kcp/pkg/indexers"
	"github.com/kcp-dev/kcp/pkg/logging"
	"github.com/kcp-dev/kcp/pkg/virtual/apiexport/schemas"
	apiexportbuiltin "github.com/kcp-dev/kcp/pkg/virtual/apiexport/schemas/builtin"
)

func (c *APIReconciler) reconcile(ctx context.Context, apiExport *apisv1alpha2.APIExport, apiDomainKey dynamiccontext.APIDomainKey) error {
	logger := klog.FromContext(ctx)
	ctx = klog.NewContext(ctx, logger)

	// An identity hash that was not verified against the identity secret may belong to another export.
	if apiExport == nil || apiExport.Status.IdentityHash == "" || !conditions.IsTrue(apiExport, apisv1alpha2.APIExportIdentityValid) {
		// remove the APIDomain
		c.mutex.Lock()
		oldSet, found := c.apiSets[apiDomainKey]
		delete(c.apiSets, apiDomainKey)
		c.mutex.Unlock()

		if !found {
			logger.V(3).Info("no APIs found for API domain key")
			return nil
		}

		logger.V(2).Info("deleting APIs for API domain key")
		// Established watches outlive the removed definitions unless they are torn down.
		for _, oldDef := range oldSet {
			oldDef.TearDown()
		}
		return nil
	}

	c.mutex.RLock()
	oldSet := c.apiSets[apiDomainKey]
	c.mutex.RUnlock()

	// Get schemas and identities for base api export.
	apiResourceSchemas, reserved, err := c.getSchemasFromAPIExport(ctx, apiExport)
	if err != nil {
		return err
	}
	identities := map[schema.GroupResource]string{}
	for gr := range apiResourceSchemas {
		// reserved APIs are not stored per identity
		if !reserved.Has(gr) {
			identities[gr] = apiExport.Status.IdentityHash
		}
	}

	clusterName := logicalcluster.From(apiExport)

	// Find schemas for claimed resources
	claims := map[schema.GroupResource]apisv1alpha2.PermissionClaim{}
	claimsAPIBindings := false
	for _, pc := range apiExport.Spec.PermissionClaims {
		logger := logger.WithValues("claim", pc.String())
		logger.V(4).Info("evaluating claim")

		// claim references a subresource, the API comes from the parent resource claim
		if strings.Contains(pc.Resource, "/") {
			continue
		}

		// APIExport resources have priority over claimed resources
		gr := schema.GroupResource{Group: pc.Group, Resource: pc.Resource}
		if _, found := apiResourceSchemas[gr]; found {
			if otherClaim, found := claims[gr]; found {
				logger.Info("permission claim is shadowed by another claim", "claim", pc, "otherClaim", otherClaim)
				continue
			}

			logger.Info("permission claim is shadowed by exported resource", "claim", pc)
			continue
		}

		if apiexportbuiltin.IsBuiltInAPI(pc.GroupResource) {
			for _, targetGR := range claimedBuiltInGroupResources(pc) {
				if _, found := apiResourceSchemas[targetGR]; found {
					continue
				}

				schemaForClaim, err := builtInSchemaWithClusterAnnotation(clusterName, targetGR)
				if err != nil {
					return err
				}
				apiResourceSchemas[targetGR] = schemaForClaim
				claims[targetGR] = pc
			}

			continue
		}
		if pc.Group == apis.GroupName {
			apisSchema, found := schemas.ApisKcpDevSchemas[pc.Resource]
			if !found {
				logger.Info("permission claim is for an unknown resource", "claim", pc)
				continue
			}

			if pc.Resource == "apibindings" {
				claimsAPIBindings = true
			}

			apiResourceSchemas[gr] = apisSchema
			claims[gr] = pc
			continue
		}
		if pc.IdentityHash == "" {
			// NOTE(hasheddan): this is checked by admission so we should never
			// hit this case.
			logger.Info("permission claim is not internal and does not have an identity hash", "claim", pc)
			continue
		}

		logger = logger.WithValues("identity", pc.IdentityHash)

		logger.V(4).Info("getting APIExports by identity")
		exports, err := c.apiExportIndexer.ByIndex(indexers.APIExportByIdentity, pc.IdentityHash)
		if err != nil {
			return err
		}

		logger.V(4).Info("got APIExports", "count", len(exports))

		// there might be multiple exports with the same identity hash all exporting the same GR.
		// This is fine. Same identity means same owner. They have to ensure the schemas are compatible.
		// The kcp server resource handlers will make sure the right structural schemas are applied. Here,
		// we can just pick one. To make it deterministic, we sort the exports.
		sort.Slice(exports, func(i, j int) bool {
			a := exports[i].(*apisv1alpha2.APIExport)
			b := exports[j].(*apisv1alpha2.APIExport)
			return a.Name < b.Name && logicalcluster.From(a).String() < logicalcluster.From(b).String()
		})

		for _, obj := range exports {
			export := obj.(*apisv1alpha2.APIExport)
			logger := logger.WithValues(logging.FromPrefix("candidateAPIExport", export)...)
			logger.V(4).Info("getting APIResourceSchemas for candidate APIExport")
			candidates, candidatesReserved, err := c.getSchemasFromAPIExport(ctx, export)
			if err != nil {
				return err
			}
			logger.V(4).Info("got APIResourceSchemas for candidate APIExport", "count", len(candidates))
			for _, apiResourceSchema := range candidates {
				logger := logger.WithValues(logging.FromPrefix("candidateAPIResourceSchema", apiResourceSchema)...)
				logger = logger.WithValues("candidateGroup", apiResourceSchema.Spec.Group, "candidateResource", apiResourceSchema.Spec.Names.Plural)
				logger.V(4).Info("evaluating candidate APIResourceSchema")
				if apiResourceSchema.Spec.Group != pc.Group || apiResourceSchema.Spec.Names.Plural != pc.Resource {
					logger.V(4).Info("not a match")
					continue
				}
				logger.V(4).Info("got a match!")
				apiResourceSchemas[gr] = apiResourceSchema
				// reserved APIs are not stored per identity
				delete(identities, gr)
				if !candidatesReserved.Has(gr) {
					identities[gr] = pc.IdentityHash
				}
				claims[gr] = pc
			}
		}
	}

	// reconcile APIs for APIResourceSchemas
	newSet := apidefinition.APIDefinitionSet{}
	newGVRs := []string{}
	preservedGVR := []string{}
	for _, apiResourceSchema := range apiResourceSchemas {
		for _, version := range apiResourceSchema.Spec.Versions {
			if !version.Served {
				continue
			}

			gvr := schema.GroupVersionResource{
				Group:    apiResourceSchema.Spec.Group,
				Version:  version.Name,
				Resource: apiResourceSchema.Spec.Names.Plural,
			}

			var labelReqs labels.Requirements
			if c, ok := claims[gvr.GroupResource()]; ok {
				key, label, err := permissionclaims.ToLabelKeyAndValue(clusterName, apiExport.Name, c)
				if err != nil {
					return fmt.Errorf("failed to convert permission claim %v to label key and value: %w", c, err)
				}
				claimLabels := []string{label}
				if gvr.GroupResource() == apisv1alpha2.Resource("apibindings") {
					_, fallbackLabel := permissionclaims.ToReflexiveAPIBindingLabelKeyAndValue(logicalcluster.From(apiExport), apiExport.Name)
					claimLabels = append(claimLabels, fallbackLabel)
				}
				req, err := labels.NewRequirement(key, selection.In, claimLabels)
				if err != nil {
					return fmt.Errorf("failed to create label requirement for permission claim %v: %w", c, err)
				}
				labelReqs = labels.Requirements{*req}
			}

			// exports with different identities can share a schema, so the schema alone does not tell whether the storage is still the right one
			identity, selector := identities[gvr.GroupResource()], labels.NewSelector().Add(labelReqs...).String()
			if identity == "" && !c.reservedAPIs.Reserved(gvr.GroupResource()) {
				// To validate claims an identity must be present with the exception of reserved APIs.
				logger.Error(nil, "not serving an API without identity that is not reserved", "gvr", gvr)
				continue
			}
			if oldDef, ok := oldSet[gvr].(apiResourceSchemaApiDefinition); ok &&
				oldDef.UID == apiResourceSchema.UID && oldDef.IdentityHash == identity && oldDef.labelSelector == selector {
				newSet[gvr] = oldDef
				preservedGVR = append(preservedGVR, gvrString(gvr))
				continue
			}

			logger.Info("creating API definition", "gvr", gvr, "labels", labelReqs)
			apiDefinition, err := c.createAPIDefinition(apiResourceSchema, version.Name, identity, labelReqs)
			if err != nil {
				// TODO(ncdc): would be nice to expose some sort of user-visible error
				logger.Error(err, "error creating api definition", "gvr", gvr)
				continue
			}

			claim, claimed := claims[gvr.GroupResource()]
			newSet[gvr] = apiResourceSchemaApiDefinition{
				APIDefinition: apiDefinition,
				UID:           apiResourceSchema.UID,
				IdentityHash:  identity,
				labelSelector: selector,
				dispatch: Dispatch{
					IdentityHash:        identity,
					Claimed:             claimed,
					ClaimedIdentityHash: claim.IdentityHash,
				},
			}
			newGVRs = append(newGVRs, gvrString(gvr))
		}
	}

	// always serve apibindings, either through a claim, or with this fallback
	if !claimsAPIBindings {
		for _, gvr := range []schema.GroupVersionResource{apisv1alpha1.SchemeGroupVersion.WithResource("apibindings"), apisv1alpha2.SchemeGroupVersion.WithResource("apibindings")} {
			// Replacing the definition tears down its watches, so keep an existing fallback.
			if oldDef, ok := oldSet[gvr].(apiResourceSchemaApiDefinition); ok && oldDef.fallbackAPIBinding {
				newSet[gvr] = oldDef
				preservedGVR = append(preservedGVR, gvrString(gvr))
				continue
			}

			d, err := c.createAPIBindingAPIDefinition(ctx, gvr.Version, clusterName, apiExport.Name)
			if err != nil {
				// TODO(ncdc): would be nice to expose some sort of user-visible error
				logger.Error(err, "error creating api definition for apibindings")
				continue
			}

			newSet[gvr] = apiResourceSchemaApiDefinition{
				APIDefinition:      d,
				fallbackAPIBinding: true,
			}
			newGVRs = append(newGVRs, gvrString(gvr))
		}
	}

	// cleanup old definitions
	removedGVRs := []string{}
	for gvr, oldDef := range oldSet {
		if newDef, found := newSet[gvr]; !found || oldDef.(apiResourceSchemaApiDefinition).APIDefinition != newDef.(apiResourceSchemaApiDefinition).APIDefinition {
			removedGVRs = append(removedGVRs, gvrString(gvr))
			oldDef.TearDown()
		}
	}

	logger.V(2).Info("updating APIs", "new", newGVRs, "preserved", preservedGVR, "removed", removedGVRs)

	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.apiSets[apiDomainKey] = newSet

	return nil
}

type apiResourceSchemaApiDefinition struct {
	apidefinition.APIDefinition

	UID types.UID
	// IdentityHash is the identity requests are forwarded with.
	IdentityHash string
	// labelSelector selects the claimed objects, empty if the resource is not claimed.
	labelSelector string

	// fallbackAPIBinding marks the read-only apibindings definition served without a claim.
	fallbackAPIBinding bool

	// dispatch is what requests served by the definition carry in their context.
	dispatch Dispatch
}

// WithRequestContext implements apidefinition.RequestContexter.
func (d apiResourceSchemaApiDefinition) WithRequestContext(ctx context.Context) context.Context {
	return WithDispatch(ctx, d.dispatch)
}

// Dispatch describes the API definition a request was dispatched to.
type Dispatch struct {
	// IdentityHash is the identity the request is forwarded with, empty for reserved APIs.
	IdentityHash string
	// Claimed reports whether the API is served through a permission claim of the APIExport.
	Claimed bool
	// ClaimedIdentityHash is the identity of that permission claim.
	ClaimedIdentityHash string
}

type dispatchKey struct{}

// WithDispatch adds the API definition the request was dispatched to the context.
func WithDispatch(ctx context.Context, dispatch Dispatch) context.Context {
	return context.WithValue(ctx, dispatchKey{}, dispatch)
}

// DispatchFrom returns the API definition the request was dispatched to.
// The bool is false before the request was dispatched to an API.
func DispatchFrom(ctx context.Context) (Dispatch, bool) {
	dispatch, ok := ctx.Value(dispatchKey{}).(Dispatch)
	return dispatch, ok
}

// WithIdentityHash adds the identity the request is forwarded with to the context.
func WithIdentityHash(ctx context.Context, identityHash string) context.Context {
	return WithDispatch(ctx, Dispatch{IdentityHash: identityHash})
}

// IdentityHashFrom returns the identity the request is forwarded with.
// It is empty for reserved APIs.
// It is empty before the request was dispatched to an API.
func IdentityHashFrom(ctx context.Context) string {
	dispatch, _ := DispatchFrom(ctx)
	return dispatch.IdentityHash
}

func gvrString(gvr schema.GroupVersionResource) string {
	group := gvr.Group
	if group == "" {
		group = "core"
	}
	return fmt.Sprintf("%s.%s.%s", gvr.Resource, gvr.Version, group)
}

// getSchemasFromAPIExport returns the APIResourceSchemas the APIExport may publish, and which of their APIs are reserved.
func (c *APIReconciler) getSchemasFromAPIExport(ctx context.Context, apiExport *apisv1alpha2.APIExport) (map[schema.GroupResource]*apisv1alpha1.APIResourceSchema, sets.Set[schema.GroupResource], error) {
	logger := klog.FromContext(ctx)
	apiResourceSchemas := map[schema.GroupResource]*apisv1alpha1.APIResourceSchema{}
	reserved := sets.New[schema.GroupResource]()
	for _, resourceSchema := range apiExport.Spec.Resources {
		apiExportClusterName := logicalcluster.From(apiExport)
		apiResourceSchema, err := c.apiResourceSchemaLister.Cluster(apiExportClusterName).Get(resourceSchema.Schema)
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, nil, err
		}
		if apierrors.IsNotFound(err) {
			logger.WithValues(
				"schema", resourceSchema.Schema,
				"exportClusterName", apiExportClusterName,
				"exportName", apiExport.Name,
			).V(3).Info("APIResourceSchema for APIExport not found")
			continue
		}
		gr := schema.GroupResource{Group: apiResourceSchema.Spec.Group, Resource: apiResourceSchema.Spec.Names.Plural}
		// admission does not cover APIResourceSchemas persisted before it rejected reserved APIs
		verdict := c.reservedAPIs.Export(apiExportClusterName, apiExport.Name, resourceSchema.Schema, gr)
		if !verdict.Publishable {
			logger.WithValues(
				"schema", resourceSchema.Schema,
				"exportClusterName", apiExportClusterName,
				"exportName", apiExport.Name,
			).Info("not serving APIResourceSchema for an API served by kcp itself", "groupResource", gr)
			continue
		}
		apiResourceSchemas[gr] = apiResourceSchema
		if verdict.Reserved {
			reserved.Insert(gr)
		}
	}

	return apiResourceSchemas, reserved, nil
}

// claimedBuiltInGroupResources returns all built-in group/resources to register for a claim.
// For events, we intentionally register both API groups so both API paths are served:
// - core/v1 events    (group "")
// - events.k8s.io/v1  (group "events.k8s.io").
func claimedBuiltInGroupResources(pc apisv1alpha2.PermissionClaim) []schema.GroupResource {
	primary := schema.GroupResource{Group: pc.Group, Resource: pc.Resource}
	if pc.Resource != "events" || (pc.Group != "" && pc.Group != "events.k8s.io") {
		return []schema.GroupResource{primary}
	}

	otherGroup := "events.k8s.io"
	if pc.Group == "events.k8s.io" {
		otherGroup = ""
	}

	return []schema.GroupResource{
		primary,
		{Group: otherGroup, Resource: "events"},
	}
}

func builtInSchemaWithClusterAnnotation(clusterName logicalcluster.Name, gr schema.GroupResource) (*apisv1alpha1.APIResourceSchema, error) {
	internalSchema, err := apiexportbuiltin.GetBuiltInAPISchema(apisv1alpha1.GroupResource{
		Group:    gr.Group,
		Resource: gr.Resource,
	})
	if err != nil {
		return nil, err
	}

	shallow := *internalSchema
	if shallow.Annotations == nil {
		shallow.Annotations = make(map[string]string)
	}
	shallow.Annotations[logicalcluster.AnnotationKey] = clusterName.String()

	return &shallow, nil
}
