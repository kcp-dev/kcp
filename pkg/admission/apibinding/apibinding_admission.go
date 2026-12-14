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

package apibinding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/authentication/user"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/apis/v1alpha2/permissionclaims"
	"github.com/kcp-dev/sdk/apis/core"
	kcpinformers "github.com/kcp-dev/sdk/client/informers/externalversions"

	kcpinitializers "github.com/kcp-dev/kcp/pkg/admission/initializers"
	"github.com/kcp-dev/kcp/pkg/authorization/delegated"
	"github.com/kcp-dev/kcp/pkg/indexers"
	"github.com/kcp-dev/kcp/pkg/permissionclaim"
)

const (
	PluginName = "apis.kcp.io/APIBinding"
)

func Register(plugins *admission.Plugins) {
	plugins.Register(PluginName,
		func(_ io.Reader) (admission.Interface, error) {
			p := &apiBindingAdmission{
				Handler:          admission.NewHandler(admission.Create, admission.Update),
				createAuthorizer: delegated.NewDelegatedAuthorizer,
			}
			p.getAPIExport = func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error) {
				return indexers.ByPathAndNameWithFallback[*apisv1alpha2.APIExport](apisv1alpha2.Resource("apiexports"), p.apiExportIndexer, p.cacheAPIExportIndexer, path, name)
			}

			return p, nil
		})
}

type apiBindingAdmission struct {
	*admission.Handler

	getAPIExport func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error)

	apiExportIndexer      cache.Indexer
	cacheAPIExportIndexer cache.Indexer

	deepSARClient    kcpkubernetesclientset.ClusterInterface
	createAuthorizer delegated.DelegatedAuthorizerFactory
}

// Ensure that the required admission interfaces are implemented.
var (
	_ = admission.ValidationInterface(&apiBindingAdmission{})
	_ = admission.MutationInterface(&apiBindingAdmission{})
	_ = admission.InitializationValidator(&apiBindingAdmission{})
	_ = kcpinitializers.WantsDeepSARClient(&apiBindingAdmission{})
	_ = kcpinitializers.WantsKcpInformers(&apiBindingAdmission{})
)

func (o *apiBindingAdmission) Admit(ctx context.Context, a admission.Attributes, _ admission.ObjectInterfaces) error {
	clusterName, err := genericapirequest.ClusterNameFrom(ctx)
	if err != nil {
		return apierrors.NewInternalError(err)
	}

	// Skip if the object is not an APIBinding
	// (v1alpha2 doesn't mean the resource version, we're only taking the resource from that package)
	if a.GetResource().GroupResource() != apisv1alpha2.Resource("apibindings") {
		return nil
	}

	// If we're working with v1alpha1 object, check the overhanging permission claims
	if a.GetResource().GroupVersion() == apisv1alpha1.SchemeGroupVersion {
		ab := &apisv1alpha1.APIBinding{}
		if err := validateOverhangingPermissionClaims(ctx, a, ab); err != nil {
			return admission.NewForbidden(a, err)
		}
	}

	u, ok := a.GetObject().(*unstructured.Unstructured)
	if !ok {
		return fmt.Errorf("unexpected type %T", a.GetObject())
	}

	ab, err := getAPIBinding(u, a.GetResource().Version)
	if err != nil {
		return fmt.Errorf("failed to convert unstructured to APIBinding: %w", err)
	}

	if !ab.BindingReference().HasExport() {
		// should not happen due to validation.
		return nil
	}

	exportPath := ab.BindingReference().ExportPath()
	exportName := ab.BindingReference().ExportName()

	var oldAPIBinding apiBinding
	if a.GetOperation() == admission.Update {
		u, ok := a.GetOldObject().(*unstructured.Unstructured)
		if !ok {
			return fmt.Errorf("unexpected type %T", a.GetObject())
		}

		oldAPIBinding, err = getAPIBinding(u, a.GetResource().Version)
		if err != nil {
			return fmt.Errorf("failed to convert unstructured to APIBinding: %w", err)
		}
	}

	switch {
	case a.GetOperation() == admission.Create,
		a.GetOperation() == admission.Update && !ab.BindingReference().DeepEqual(oldAPIBinding.BindingReference()),
		a.GetOperation() == admission.Update && ab.Labels()[apisv1alpha1.InternalAPIBindingExportLabelKey] != oldAPIBinding.Labels()[apisv1alpha1.InternalAPIBindingExportLabelKey]:

		// unified forbidden error that does not leak workspace existence
		action := "create"
		if a.GetOperation() == admission.Update {
			action = "update"
		}
		forbidden := admission.NewForbidden(a, fmt.Errorf("unable to %s APIBinding: no permission to bind to export %s", action,
			logicalcluster.NewPath(exportPath).Join(exportName).String()))

		// get cluster name of export
		var exportClusterName logicalcluster.Name
		if exportPath == "" {
			exportClusterName = clusterName
		} else if exportPath == core.RootCluster.String() {
			// special case to allow bootstrapping
			exportClusterName = core.RootCluster
		} else {
			path := logicalcluster.NewPath(exportPath)
			export, err := o.getAPIExport(path, exportName)
			if err != nil {
				return forbidden
			}
			exportClusterName = logicalcluster.From(export)
		}

		// set labels. Only the label is written back, see below at matchAllSubresourceClaims.
		lbls := u.GetLabels()
		if lbls == nil {
			lbls = map[string]string{}
		}
		lbls[apisv1alpha1.InternalAPIBindingExportLabelKey] = permissionclaims.ToAPIBindingExportLabelValue(
			exportClusterName,
			exportName,
		)
		u.SetLabels(lbls)
	}

	// subresource claims have no selector, set a matchAll so users
	// don't have to repeat it for every subresource
	if a.GetResource().Version == apisv1alpha2.SchemeGroupVersion.Version {
		if err := matchAllSubresourceClaims(u); err != nil {
			return err
		}
	}

	return nil
}

// matchAllSubresourceClaims sets selector.matchAll on the permission claims of
// u that claim a subresource.
//
// It changes u in place instead of writing back the typed APIBinding: the
// typed round trip drops the fields that are empty and omitempty, but
// defaulted by the schema (the group and the identityHash of a permission
// claim). The object would then differ from the stored one, which gets these
// defaults when it is read, and every update, even one changing nothing,
// would increase metadata.generation.
func matchAllSubresourceClaims(u *unstructured.Unstructured) error {
	// u is the admitted object and owned by this plugin, no need to copy.
	field, found, err := unstructured.NestedFieldNoCopy(u.Object, "spec", "permissionClaims")
	if err != nil {
		return fmt.Errorf("failed to read spec.permissionClaims: %w", err)
	}
	if !found {
		return nil
	}
	claims, ok := field.([]interface{})
	if !ok {
		return fmt.Errorf("failed to read spec.permissionClaims: expected a list, got %T", field)
	}

	for i := range claims {
		claim, ok := claims[i].(map[string]interface{})
		if !ok {
			continue
		}
		resource, _, _ := unstructured.NestedString(claim, "resource")
		if !strings.Contains(resource, "/") {
			continue
		}
		if matchAll, _, _ := unstructured.NestedBool(claim, "selector", "matchAll"); matchAll {
			continue
		}
		if err := unstructured.SetNestedField(claim, true, "selector", "matchAll"); err != nil {
			return fmt.Errorf("failed to set spec.permissionClaims[%d].selector.matchAll: %w", i, err)
		}
	}

	return nil
}

// Validate validates the creation and updating of APIBinding resources. It also performs a SubjectAccessReview
// making sure the user is allowed to use the 'bind' verb with the referenced APIExport.
func (o *apiBindingAdmission) Validate(ctx context.Context, a admission.Attributes, _ admission.ObjectInterfaces) error {
	clusterName, err := genericapirequest.ClusterNameFrom(ctx)
	if err != nil {
		return apierrors.NewInternalError(err)
	}

	// Skip if the object is not an APIBinding
	// (v1alpha2 doesn't mean the resource version, we're only taking the resource from that package)
	if a.GetResource().GroupResource() != apisv1alpha2.Resource("apibindings") {
		return nil
	}

	u, ok := a.GetObject().(*unstructured.Unstructured)
	if !ok {
		return fmt.Errorf("unexpected type %T", a.GetObject())
	}

	ab, err := getAPIBinding(u, a.GetResource().Version)
	if err != nil {
		return fmt.Errorf("failed to convert unstructured to APIBinding: %w", err)
	}

	// Object validation
	var errs field.ErrorList
	var oldAPIBinding apiBinding
	switch a.GetOperation() {
	case admission.Create:
		errs = ab.Validate()
	case admission.Update:
		u, ok = a.GetOldObject().(*unstructured.Unstructured)
		if !ok {
			return fmt.Errorf("unexpected type %T", a.GetOldObject())
		}
		oldAPIBinding, err = getAPIBinding(u, a.GetResource().Version)
		if err != nil {
			return fmt.Errorf("failed to convert unstructured to APIBinding: %w", err)
		}

		errs = ab.ValidateUpdate(oldAPIBinding)
	}
	if len(errs) > 0 {
		return admission.NewForbidden(a, fmt.Errorf("%v", errs))
	}

	exportPath := ab.BindingReference().ExportPath()
	exportName := ab.BindingReference().ExportName()

	if err := o.validateReplicatedResourceClaims(ab, clusterName, exportPath, exportName); err != nil {
		return admission.NewForbidden(a, err)
	}

	switch {
	case a.GetOperation() == admission.Create,
		a.GetOperation() == admission.Update && !ab.BindingReference().DeepEqual(oldAPIBinding.BindingReference()),
		a.GetOperation() == admission.Update && ab.Labels()[apisv1alpha1.InternalAPIBindingExportLabelKey] != oldAPIBinding.Labels()[apisv1alpha1.InternalAPIBindingExportLabelKey]:

		// unified forbidden error that does not leak workspace existence
		action := "create"
		if a.GetOperation() == admission.Update {
			action = "update"
		}
		forbidden := admission.NewForbidden(a, fmt.Errorf("unable to %s APIBinding: no permission to bind to export %s", action,
			logicalcluster.NewPath(exportPath).Join(exportName).String()))

		// get cluster name of export
		var exportClusterName logicalcluster.Name
		if exportPath == "" {
			exportClusterName = clusterName
		} else if exportPath == core.RootCluster.String() {
			// special case to allow bootstrapping
			exportClusterName = core.RootCluster
		} else {
			path := logicalcluster.NewPath(exportPath)
			export, err := o.getAPIExport(path, exportName)
			if err != nil {
				return forbidden
			}
			exportClusterName = logicalcluster.From(export)
		}

		// Access check: either the user may bind, or the workspace the
		// APIBinding lives in may bind (system:kcp:apibinding:cluster:<name>).
		if err := o.checkAPIExportAccess(ctx, a.GetUserInfo(), exportClusterName, exportName); err != nil {
			if err := o.checkAPIExportAccess(ctx, BindingClusterUser(clusterName), exportClusterName, exportName); err != nil {
				return forbidden
			}
		}

		// Verify the labels
		value := ab.Labels()[apisv1alpha1.InternalAPIBindingExportLabelKey]
		if expected := permissionclaims.ToAPIBindingExportLabelValue(
			exportClusterName,
			exportName,
		); value != expected {
			return admission.NewForbidden(a, field.Invalid(field.NewPath("metadata").Child("labels").Key(apisv1alpha1.InternalAPIBindingExportLabelKey), value, fmt.Sprintf("must be set to %q", expected)))
		}
	}

	return nil
}

// validateReplicatedResourceClaims refuses a permission claim that narrows by
// label a resource the producing APIExport serves from a ClusterCachedResource.
//
// Such a resource is one read-only copy replicated to every consumer, so there is
// no per-consumer object to carry the claim label a selector is enforced through.
// The APIExport virtual workspace consequently serves these claims without a
// label requirement, which is only sound while the claim asks for every object.
// Accepting a narrowed claim would mean serving it as though it had asked for
// everything, so it is refused where the author can still see why.
//
// A claim on a resource whose producer this shard cannot resolve is left alone:
// that is either a binding whose export is unreadable, which the access check
// below reports, or an informer that has not caught up, and neither should
// surface here as an invalid selector.
func (o *apiBindingAdmission) validateReplicatedResourceClaims(ab apiBinding, clusterName logicalcluster.Name, exportPath, exportName string) error {
	// Only v1alpha2 claims carry a selector, and a claim is only narrowed when it
	// sets one instead of matchAll.
	v2, ok := ab.(*apiBindingV1alpha2)
	if !ok || exportName == "" {
		return nil
	}
	narrowed := func(claim apisv1alpha2.AcceptablePermissionClaim) bool {
		return !claim.Selector.MatchAll &&
			(len(claim.Selector.MatchLabels) > 0 || len(claim.Selector.MatchExpressions) > 0)
	}
	if !slices.ContainsFunc(v2.binding.Spec.PermissionClaims, narrowed) {
		return nil
	}

	path := logicalcluster.NewPath(exportPath)
	if path.Empty() {
		path = clusterName.Path()
	}
	export, err := o.getAPIExport(path, exportName)
	if err != nil {
		return nil
	}

	var errs field.ErrorList
	for i, claim := range v2.binding.Spec.PermissionClaims {
		if !narrowed(claim) {
			continue
		}
		gr := schema.GroupResource{Group: claim.Group, Resource: claim.Resource}
		if !permissionclaim.ServedFromClusterCachedResource(export, gr) {
			continue
		}
		errs = append(errs, field.Invalid(
			field.NewPath("spec", "permissionClaims").Index(i).Child("selector"),
			claim.Selector,
			fmt.Sprintf("%s is served from a ClusterCachedResource -- one read-only copy shared by every consumer -- so a per-object selector cannot be applied to it; claim it with matchAll or not at all", gr),
		))
	}
	if len(errs) > 0 {
		return fmt.Errorf("%v", errs)
	}
	return nil
}

func (o *apiBindingAdmission) checkAPIExportAccess(ctx context.Context, user user.Info, apiExportClusterName logicalcluster.Name, apiExportName string) error {
	logger := klog.FromContext(ctx)
	authz, err := o.createAuthorizer(apiExportClusterName, o.deepSARClient, delegated.Options{})
	if err != nil {
		// Logging a more specific error for the operator
		logger.Error(err, "error creating authorizer from delegating authorizer config")
		// Returning a less specific error to the end user
		return errors.New("unable to authorize request")
	}
	return CheckAPIExportAccess(ctx, user, apiExportName, authz)
}

// ValidateInitialization ensures the required injected fields are set.
func (o *apiBindingAdmission) ValidateInitialization() error {
	if o.deepSARClient == nil {
		return fmt.Errorf(PluginName + " plugin needs a deepSARClient")
	}
	if o.apiExportIndexer == nil {
		return fmt.Errorf(PluginName + " plugin needs an APIExport indexer")
	}
	if o.cacheAPIExportIndexer == nil {
		return fmt.Errorf(PluginName + " plugin needs a cache APIExport indexer")
	}
	return nil
}

// SetDeepSARClient is an admission plugin initializer function that injects a client capable of deep SAR requests into
// this admission plugin.
func (o *apiBindingAdmission) SetDeepSARClient(client kcpkubernetesclientset.ClusterInterface) {
	o.deepSARClient = client
}

func (o *apiBindingAdmission) SetKcpInformers(local, global kcpinformers.SharedInformerFactory) {
	apiExportsReady := local.Apis().V1alpha2().APIExports().Informer().HasSynced
	cacheAPIExportsReady := local.Apis().V1alpha2().APIExports().Informer().HasSynced
	o.SetReadyFunc(func() bool {
		return apiExportsReady() && cacheAPIExportsReady()
	})
	o.apiExportIndexer = local.Apis().V1alpha2().APIExports().Informer().GetIndexer()
	o.cacheAPIExportIndexer = global.Apis().V1alpha2().APIExports().Informer().GetIndexer()

	indexers.AddIfNotPresentOrDie(local.Tenancy().V1alpha1().WorkspaceTypes().Informer().GetIndexer(), cache.Indexers{
		indexers.ByLogicalClusterPathAndName: indexers.IndexByLogicalClusterPathAndName,
	})
	indexers.AddIfNotPresentOrDie(global.Tenancy().V1alpha1().WorkspaceTypes().Informer().GetIndexer(), cache.Indexers{
		indexers.ByLogicalClusterPathAndName: indexers.IndexByLogicalClusterPathAndName,
	})
}

func validateOverhangingPermissionClaims(_ context.Context, _ admission.Attributes, ab *apisv1alpha1.APIBinding) error {
	// TODO(xmudrii): Remove this once we are sure that all APIExport objects are
	// converted to v1alpha2.
	if _, ok := ab.Annotations[apisv1alpha2.PermissionClaimsAnnotation]; ok {
		// validate if we can decode overhanging permission claims. If not, we will fail.
		var overhanging []apisv1alpha2.PermissionClaim
		if err := json.Unmarshal([]byte(ab.Annotations[apisv1alpha2.PermissionClaimsAnnotation]), &overhanging); err != nil {
			return field.Invalid(field.NewPath("metadata").Child("annotations").Key(apisv1alpha2.PermissionClaimsAnnotation), ab.Annotations[apisv1alpha2.PermissionClaimsAnnotation], "failed to decode overhanging permission claims")
		}

		// validate mismatches. We could have mismatches between the spec and the annotation
		// (e.g. a resource present in the annotation, but not in the spec).
		// We convert to v2 to check for mismatches.
		v2Claims := make([]apisv1alpha2.PermissionClaim, len(ab.Spec.PermissionClaims))
		for i, v1pc := range ab.Spec.PermissionClaims {
			var v2pc apisv1alpha2.PermissionClaim
			err := apisv1alpha2.Convert_v1alpha1_PermissionClaim_To_v1alpha2_PermissionClaim(&v1pc.PermissionClaim, &v2pc, nil)
			if err != nil {
				return field.Invalid(field.NewPath("spec").Child("permissionClaims").Index(i), ab.Spec.PermissionClaims, "failed to convert spec.PermissionClaims")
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
				return field.Invalid(field.NewPath("metadata").Child("annotations").Key(apisv1alpha2.PermissionClaimsAnnotation), ab.Annotations[apisv1alpha2.PermissionClaimsAnnotation], "permission claims defined in annotation do not match permission claims defined in spec")
			}
		}
	}
	return nil
}
