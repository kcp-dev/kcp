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

package apiexport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/logicalcluster/v3"
	adminv1alpha1 "github.com/kcp-dev/sdk/apis/admin/v1alpha1"
	"github.com/kcp-dev/sdk/apis/apis"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	kcpinformers "github.com/kcp-dev/sdk/client/informers/externalversions"
	adminv1alpha1listers "github.com/kcp-dev/sdk/client/listers/admin/v1alpha1"
	apisv1alpha1listers "github.com/kcp-dev/sdk/client/listers/apis/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/admission/initializers"
	"github.com/kcp-dev/kcp/pkg/reconciler/apis/apibinding"
	"github.com/kcp-dev/kcp/pkg/reconciler/apis/apiexporthistory"
	builtinapiexport "github.com/kcp-dev/kcp/pkg/virtual/apiexport/schemas/builtin"
)

// PluginName is the name used to identify this admission webhook.
const PluginName = "apis.kcp.io/APIExport"

// Register registers the reserved name admission webhook.
func Register(plugins *admission.Plugins) {
	plugins.Register(PluginName,
		func(_ io.Reader) (admission.Interface, error) {
			return NewAPIExportAdmission(builtinapiexport.IsBuiltInAPI), nil
		})
}

// APIExportAdmission is an admission plugin for checking APIExport validity.
type APIExportAdmission struct {
	*admission.Handler

	isBuiltIn func(apis.GroupResource) bool

	hasSynced               func() bool
	apiResourceSchemaLister apisv1alpha1listers.APIResourceSchemaClusterLister
	historyLister           adminv1alpha1listers.APIExportHistoryClusterLister
}

// NewAPIExportAdmission constructs a new APIExportAdmission admission plugin.
func NewAPIExportAdmission(isBuiltIn func(apis.GroupResource) bool) *APIExportAdmission {
	return &APIExportAdmission{
		Handler:   admission.NewHandler(admission.Create, admission.Update),
		isBuiltIn: isBuiltIn,
	}
}

// Ensure that the required admission interfaces are implemented.
var _ = admission.ValidationInterface(&APIExportAdmission{})
var _ = admission.InitializationValidator(&APIExportAdmission{})
var _ = initializers.WantsKcpInformers(&APIExportAdmission{})

// SetKcpInformers implements initializers.WantsKcpInformers.
func (e *APIExportAdmission) SetKcpInformers(local, _ kcpinformers.SharedInformerFactory) {
	apiResourceSchemas := local.Apis().V1alpha1().APIResourceSchemas()
	histories := local.Admin().V1alpha1().APIExportHistories()

	e.hasSynced = func() bool {
		return apiResourceSchemas.Informer().HasSynced() && histories.Informer().HasSynced()
	}
	e.apiResourceSchemaLister = apiResourceSchemas.Lister()
	e.historyLister = histories.Lister()
}

// ValidateInitialization implements admission.InitializationValidator.
func (e *APIExportAdmission) ValidateInitialization() error {
	if e.apiResourceSchemaLister == nil {
		return fmt.Errorf(PluginName + " plugin needs an APIResourceSchema lister")
	}
	if e.historyLister == nil {
		return fmt.Errorf(PluginName + " plugin needs an APIExportHistory lister")
	}
	if e.hasSynced == nil {
		return fmt.Errorf(PluginName + " plugin needs an informer sync check")
	}
	return nil
}

// Validate ensures that the APIExport is valid.
func (e *APIExportAdmission) Validate(ctx context.Context, a admission.Attributes, _ admission.ObjectInterfaces) (err error) {
	if a.GetResource().GroupResource() != apisv1alpha2.Resource("apiexports") || a.GetKind().GroupKind() != apisv1alpha2.Kind("APIExport") {
		return nil
	}

	u, ok := a.GetObject().(*unstructured.Unstructured)
	if !ok {
		return fmt.Errorf("unexpected type %T", a.GetObject())
	}

	if a.GetSubresource() == "status" {
		if a.GetOperation() == admission.Update {
			return validateStatusUpdate(a, u)
		}
		return nil
	}

	switch a.GetKind().GroupVersion().Version {
	case apisv1alpha1.SchemeGroupVersion.Version:
		// v1alpha1 is deprecated, but we still need to support it for a while
		// for backward compatibility.
		// We have one non-shared validation, which checks if annotations, carrying overhanging
		// resource schemas, are set correctly.

		ae := &apisv1alpha1.APIExport{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, ae); err != nil {
			return fmt.Errorf("failed to convert unstructured to APIExport: %w", err)
		}

		// Before we convert to v1alpha2, we need to validate the annotations overhanging:
		if err := validateOverhangingResourceSchemas(ctx, a, ae); err != nil {
			return admission.NewForbidden(a, err)
		}
		if err := validateOverhangingPermissionClaims(ctx, a, ae); err != nil {
			return admission.NewForbidden(a, err)
		}

		v2 := new(apisv1alpha2.APIExport)
		err := apisv1alpha2.Convert_v1alpha1_APIExport_To_v1alpha2_APIExport(ae, v2, nil)
		if err != nil {
			return fmt.Errorf("failed to convert v1alpha1 APIExport to v1alpha2: %w", err)
		}

		if err := e.validatev1alpha2(ctx, a, v2); err != nil {
			return err
		}
	case apisv1alpha2.SchemeGroupVersion.Version:
		// v1alpha2 is the current version.
		ae := &apisv1alpha2.APIExport{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, ae); err != nil {
			return fmt.Errorf("failed to convert unstructured to APIExport: %w", err)
		}
		if err := e.validatev1alpha2(ctx, a, ae); err != nil {
			return err
		}

	default:
		return admission.NewForbidden(a,
			field.Invalid(
				field.NewPath("apiVersion"),
				a.GetKind().GroupVersion().String(),
				fmt.Sprintf("unsupported API version %s", a.GetKind().GroupVersion().String())))
	}
	return nil
}

// validateStatusUpdate keeps status.identityHash immutable for everyone but
// kcp itself. The identity keys the storage of every consumer's bound
// instances and is what permission claims and wildcard clients address the
// export by; a status write that changed it would make the writer's export
// serve another export's consumers' data. kcp changes it only to withdraw an
// authorization. The field sits at the same path in every served version.
func validateStatusUpdate(a admission.Attributes, u *unstructured.Unstructured) error {
	old, ok := a.GetOldObject().(*unstructured.Unstructured)
	if !ok {
		return fmt.Errorf("unexpected type %T", a.GetOldObject())
	}
	oldHash, _, err := unstructured.NestedString(old.Object, "status", "identityHash")
	if err != nil {
		return fmt.Errorf("failed to read status.identityHash: %w", err)
	}
	newHash, _, err := unstructured.NestedString(u.Object, "status", "identityHash")
	if err != nil {
		return fmt.Errorf("failed to read status.identityHash: %w", err)
	}
	if oldHash == "" || newHash == oldHash || isSystemPrivileged(a) {
		return nil
	}
	return admission.NewForbidden(a,
		field.Forbidden(
			field.NewPath("status").Child("identityHash"),
			"identityHash is immutable once set"))
}

func isSystemPrivileged(a admission.Attributes) bool {
	if a.GetUserInfo() == nil {
		return false
	}
	for _, g := range a.GetUserInfo().GetGroups() {
		if g == user.SystemPrivilegedGroup {
			return true
		}
	}
	return false
}

func (e *APIExportAdmission) validatev1alpha2(ctx context.Context, a admission.Attributes, ae *apisv1alpha2.APIExport) (err error) {
	for i, pc := range ae.Spec.PermissionClaims {
		if pc.IdentityHash == "" && !e.isBuiltIn(pc.GroupResource) && pc.Group != apis.GroupName {
			return admission.NewForbidden(a,
				field.Invalid(
					field.NewPath("spec").
						Child("permissionClaims").
						Index(i).
						Child("identityHash"),
					"",
					"identityHash is required for API types that are not built-in"))
		}
	}

	// A custom subresource entry is only meaningful next to the resource it hangs
	// off, so collect the exported resources before validating the entries.
	exported := sets.New[string]()
	for _, rs := range ae.Spec.Resources {
		if !rs.IsSubresource() {
			exported.Insert(rs.Group + "/" + rs.Name)
		}
	}

	for i, rs := range ae.Spec.Resources {
		if err := validateResourceSchema(rs, exported, field.NewPath("spec").Child("resources").Index(i)); err != nil {
			return admission.NewForbidden(a, err)
		}
	}

	if err := validateSubresourceClaims(ae, exported); err != nil {
		return admission.NewForbidden(a, err)
	}

	return e.validateHistory(ctx, a, ae)
}

// validateHistory rejects schemas that change the scope of a group resource the
// APIExport has served before.
func (e *APIExportAdmission) validateHistory(ctx context.Context, a admission.Attributes, ae *apisv1alpha2.APIExport) error {
	if a.GetOperation() != admission.Update {
		return nil // a newly created APIExport cannot have a history yet
	}

	// Do not wait for the informers here: the system APIExports are written while
	// bootstrapping, before the kcp informers this plugin needs are started. Only
	// those privileged writes are exempt, everybody else fails closed.
	if e.hasSynced == nil {
		return nil
	}
	if !e.hasSynced() {
		if isSystemPrivileged(a) {
			return nil
		}
		return admission.NewForbidden(a, fmt.Errorf("not yet ready to handle request"))
	}

	clusterName, err := request.ClusterNameFrom(ctx)
	if err != nil {
		return fmt.Errorf("failed to retrieve cluster from context: %w", err)
	}

	recorded := map[schema.GroupResource]apiextensionsv1.ResourceScope{}

	history, err := e.historyLister.Cluster(apibinding.SystemBoundCRDsClusterName).Get(apiexporthistory.HistoryName(clusterName, ae.Name))
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get scope history for APIExport %s: %w", ae.Name, err)
	} else if err == nil && history.Annotations[adminv1alpha1.APIExportUIDAnnotationKey] == string(ae.UID) {
		for _, resource := range history.Status.Resources {
			recorded[schema.GroupResource{Group: resource.Group, Resource: resource.Resource}] = resource.Scope
		}
	}

	old, err := e.oldAPIExport(a)
	if err != nil {
		return err
	}
	if old != nil {
		for gr, scope := range e.servedScopes(clusterName, old) {
			if _, ok := recorded[gr]; !ok {
				recorded[gr] = scope
			}
		}
	}

	if len(recorded) == 0 {
		return nil
	}

	for i, resource := range ae.Spec.Resources {
		ars, err := e.apiResourceSchemaLister.Cluster(clusterName).Get(resource.Schema)
		if apierrors.IsNotFound(err) {
			if _, ok := recorded[schema.GroupResource{Group: resource.Group, Resource: resource.Name}]; !ok {
				continue
			}
			return admission.NewForbidden(a, field.Invalid(
				field.NewPath("spec").Child("resources").Index(i).Child("schema"),
				resource.Schema,
				fmt.Sprintf("APIResourceSchema %q is not known yet and %s.%s has a recorded resource scope, retry once the APIResourceSchema is observed",
					resource.Schema, resource.Name, resource.Group)))
		} else if err != nil {
			return fmt.Errorf("failed to get APIResourceSchema %s: %w", resource.Schema, err)
		}

		gr := schema.GroupResource{Group: ars.Spec.Group, Resource: ars.Spec.Names.Plural}
		scope, ok := recorded[gr]
		if !ok || scope == ars.Spec.Scope {
			continue
		}

		return admission.NewForbidden(a, field.Invalid(
			field.NewPath("spec").Child("resources").Index(i).Child("schema"),
			resource.Schema,
			fmt.Sprintf("%s has been served with scope %q by this APIExport, it cannot be served with scope %q; "+
				"use a different group resource or a new APIExport instead", gr, scope, ars.Spec.Scope)))
	}

	return nil
}

// validateSubresourceClaims checks that a claim on a custom subresource comes
// with a claim on the resource it hangs off.
//
// A subresource is served under its parent, so an APIExport that claims one
// without the other builds no API at all: the claim would be a declaration that
// quietly serves nothing, which reads from the outside as the subresource simply
// not existing.
//
// status and scale are exempt. They belong to the object's shape rather than
// being entries of their own, and claiming status alone has always been allowed:
// the authorizer reads such a claim as narrowing what the parent claim already
// covers.
func validateSubresourceClaims(ae *apisv1alpha2.APIExport, exported sets.Set[string]) *field.Error {
	claimed := sets.New[string]()
	for _, pc := range ae.Spec.PermissionClaims {
		claimed.Insert(pc.Group + "/" + pc.Resource)
	}

	for i, pc := range ae.Spec.PermissionClaims {
		resource, subresource, isSubresource := strings.Cut(pc.Resource, "/")
		if !isSubresource || apisv1alpha2.IsSchemaOwnedSubresource(subresource) {
			continue
		}

		parent := pc.Group + "/" + resource
		if claimed.Has(parent) || exported.Has(parent) {
			continue
		}

		return field.Invalid(
			field.NewPath("spec").Child("permissionClaims").Index(i).Child("resource"), pc.Resource,
			fmt.Sprintf("a claim on a custom subresource requires a claim on %q, which is what serves it", resource))
	}

	return nil
}

func (e *APIExportAdmission) oldAPIExport(a admission.Attributes) (*apisv1alpha2.APIExport, error) {
	u, ok := a.GetOldObject().(*unstructured.Unstructured)
	if !ok {
		return nil, nil
	}

	switch a.GetKind().GroupVersion().Version {
	case apisv1alpha1.SchemeGroupVersion.Version:
		old := &apisv1alpha1.APIExport{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, old); err != nil {
			return nil, fmt.Errorf("failed to convert unstructured to APIExport: %w", err)
		}
		v2 := new(apisv1alpha2.APIExport)
		if err := apisv1alpha2.Convert_v1alpha1_APIExport_To_v1alpha2_APIExport(old, v2, nil); err != nil {
			return nil, fmt.Errorf("failed to convert v1alpha1 APIExport to v1alpha2: %w", err)
		}
		return v2, nil
	case apisv1alpha2.SchemeGroupVersion.Version:
		old := &apisv1alpha2.APIExport{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, old); err != nil {
			return nil, fmt.Errorf("failed to convert unstructured to APIExport: %w", err)
		}
		return old, nil
	}

	return nil, nil
}

func (e *APIExportAdmission) servedScopes(clusterName logicalcluster.Name, ae *apisv1alpha2.APIExport) map[schema.GroupResource]apiextensionsv1.ResourceScope {
	scopes := make(map[schema.GroupResource]apiextensionsv1.ResourceScope, len(ae.Spec.Resources))
	for _, resource := range ae.Spec.Resources {
		ars, err := e.apiResourceSchemaLister.Cluster(clusterName).Get(resource.Schema)
		if err != nil {
			continue
		}
		scopes[schema.GroupResource{Group: ars.Spec.Group, Resource: ars.Spec.Names.Plural}] = ars.Spec.Scope
	}
	return scopes
}

func validateResourceSchema(resourceSchema apisv1alpha2.ResourceSchema, exported sets.Set[string], path *field.Path) *field.Error {
	group := resourceSchema.Group
	if group == "" {
		group = "core"
	}

	resource, subresource := resourceSchema.SplitName()

	// The schema is named after whichever part of the entry it describes: a
	// subresource entry describes the subresource's own kind, not its parent's.
	schemaFor := resource
	if resourceSchema.IsSubresource() {
		schemaFor = subresource
	}

	// TODO(mjudeikis): Once v1alpha1 is removed, we can relax this if we chose to.
	// We should revisit this once we have a better understanding of the APIExport usage patterns.
	expectedSuffix := fmt.Sprintf(".%s.%s", schemaFor, group)
	if !strings.HasSuffix(resourceSchema.Schema, expectedSuffix) {
		return field.Invalid(path.Child("schema"), resourceSchema.Schema, fmt.Sprintf("must end in %s", expectedSuffix))
	}

	if !resourceSchema.IsSubresource() {
		return nil
	}

	// status and scale belong to the object's shape and are declared on the
	// APIResourceSchema, served by the parent's own storage. Allowing an export to
	// redeclare either would mean two different things answering for one path.
	if subresource == "status" || subresource == "scale" {
		return field.Invalid(path.Child("name"), resourceSchema.Name,
			"status and scale are declared on the APIResourceSchema, not as custom subresources")
	}

	// A subresource is always served remotely: there is no CustomResourceDefinition
	// for it to live in.
	if resourceSchema.Storage.CRD != nil || resourceSchema.Storage.Virtual == nil {
		return field.Invalid(path.Child("storage"), resourceSchema.Storage,
			"a custom subresource must use virtual storage")
	}
	if resourceSchema.Storage.Virtual.Reference.Kind == "" || resourceSchema.Storage.Virtual.Reference.Name == "" {
		return field.Required(path.Child("storage").Child("virtual").Child("reference"),
			"a custom subresource must name the object carrying its virtual workspace URL")
	}

	// Without its parent the entry describes a subresource of nothing, and would
	// be served under a resource this export does not offer.
	if !exported.Has(resourceSchema.Group + "/" + resource) {
		return field.Invalid(path.Child("name"), resourceSchema.Name,
			fmt.Sprintf("resource %q is not exported by this APIExport", resource))
	}

	return nil
}

func validateOverhangingResourceSchemas(_ context.Context, _ admission.Attributes, ae *apisv1alpha1.APIExport) error {
	// TODO(mjudeikis): Remove this once we are sure that all APIExport objects are
	// converted to v1alpha2.
	if _, ok := ae.Annotations[apisv1alpha2.ResourceSchemasAnnotation]; ok {
		// validate if we can decode overhanging resource schemas. If not, we will fail.
		var overhanging []apisv1alpha2.ResourceSchema //nolint:prealloc
		if err := json.Unmarshal([]byte(ae.Annotations[apisv1alpha2.ResourceSchemasAnnotation]), &overhanging); err != nil {
			return field.Invalid(field.NewPath("metadata").Child("annotations").Key(apisv1alpha2.ResourceSchemasAnnotation), ae.Annotations[apisv1alpha2.ResourceSchemasAnnotation], "failed to decode overhanging resource schemas")
		}

		// validate duplicates. We could have duplicates in annotations itself, or in spec + annotations.
		// We convert to v2 to check for duplicates.
		v2Schemas := make([]apisv1alpha2.ResourceSchema, len(ae.Spec.LatestResourceSchemas))
		err := apisv1alpha2.Convert_v1alpha1_LatestResourceSchema_To_v1alpha2_ResourceSchema(ae.Spec.LatestResourceSchemas, &v2Schemas)
		if err != nil {
			return field.Invalid(field.NewPath("spec").Child("latestResourceSchemas"), ae.Spec.LatestResourceSchemas, "failed to convert spec.LatestResourceSchema")
		}
		overhanging = append(overhanging, v2Schemas...)

		seen := map[string]struct{}{}
		for _, rs := range overhanging {
			if _, ok := seen[rs.Schema]; ok {
				return field.Invalid(field.NewPath("metadata").Child("annotations").Key(apisv1alpha2.ResourceSchemasAnnotation), ae.Annotations[apisv1alpha2.ResourceSchemasAnnotation], "duplicate resource schema")
			}
			seen[rs.Schema] = struct{}{}
		}
	}
	return nil
}

func validateOverhangingPermissionClaims(_ context.Context, _ admission.Attributes, ae *apisv1alpha1.APIExport) error {
	// TODO(xmudrii): Remove this once we are sure that all APIExport objects are
	// converted to v1alpha2.
	if _, ok := ae.Annotations[apisv1alpha2.PermissionClaimsAnnotation]; ok {
		// validate if we can decode overhanging permission claims. If not, we will fail.
		var overhanging []apisv1alpha2.PermissionClaim
		if err := json.Unmarshal([]byte(ae.Annotations[apisv1alpha2.PermissionClaimsAnnotation]), &overhanging); err != nil {
			return field.Invalid(field.NewPath("metadata").Child("annotations").Key(apisv1alpha2.PermissionClaimsAnnotation), ae.Annotations[apisv1alpha2.PermissionClaimsAnnotation], "failed to decode overhanging permission claims")
		}

		// validate mismatches. We could have mismatches between the spec and the annotation
		// (e.g. a resource present in the annotation, but not in the spec).
		// We convert to v2 to check for mismatches.
		v2Claims := make([]apisv1alpha2.PermissionClaim, len(ae.Spec.PermissionClaims))
		for i, v1pc := range ae.Spec.PermissionClaims {
			var v2pc apisv1alpha2.PermissionClaim
			err := apisv1alpha2.Convert_v1alpha1_PermissionClaim_To_v1alpha2_PermissionClaim(&v1pc, &v2pc, nil)
			if err != nil {
				return field.Invalid(field.NewPath("spec").Child("permissionClaims").Index(i), ae.Spec.PermissionClaims, "failed to convert spec.PermissionClaims")
			}
			v2Claims = append(v2Claims, v2pc)
		}

		for _, o := range overhanging {
			var found bool
			for _, pc := range v2Claims {
				if pc.EqualGRI(o) {
					found = true

					break
				}
			}
			if !found {
				return field.Invalid(field.NewPath("metadata").Child("annotations").Key(apisv1alpha2.PermissionClaimsAnnotation), ae.Annotations[apisv1alpha2.PermissionClaimsAnnotation], "permission claims defined in annotation do not match permission claims defined in spec")
			}
		}
	}
	return nil
}
