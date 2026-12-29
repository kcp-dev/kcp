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

package apiresourceschema

import (
	"context"
	"fmt"
	"io"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/admission"
	kuser "k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"

	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/admission/helpers"
	"github.com/kcp-dev/kcp/pkg/reservedapis"
)

const (
	PluginName = "tenancy.kcp.io/APIResourceSchema"
)

func Register(plugins *admission.Plugins) {
	plugins.Register(PluginName,
		func(_ io.Reader) (admission.Interface, error) {
			reservedAPIs, err := reservedapis.New()
			if err != nil {
				return nil, err
			}
			return &apiResourceSchemaValidation{
				Handler:      admission.NewHandler(admission.Create, admission.Update),
				reservedAPIs: reservedAPIs,
			}, nil
		})
}

type apiResourceSchemaValidation struct {
	*admission.Handler

	reservedAPIs *reservedapis.Classifier
}

// Ensure that the required admission interfaces are implemented.
var _ = admission.ValidationInterface(&apiResourceSchemaValidation{})

// Validate does validation of a APIResourceSchema for create and update.
func (o *apiResourceSchemaValidation) Validate(ctx context.Context, a admission.Attributes, _ admission.ObjectInterfaces) (err error) {
	if a.GetResource().GroupResource() != apisv1alpha1.Resource("apiresourceschemas") {
		return nil
	}

	u, ok := a.GetObject().(*unstructured.Unstructured)
	if !ok {
		return fmt.Errorf("unexpected type %T", a.GetObject())
	}
	schema := &apisv1alpha1.APIResourceSchema{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, schema); err != nil {
		return fmt.Errorf("failed to convert unstructured to APIResourceSchema: %w", err)
	}

	if err := helpers.ValidateRootOnlyGroup(ctx, schema.Spec.Group); err != nil {
		return admission.NewForbidden(a, field.Forbidden(field.NewPath("spec", "group"), err.Error()))
	}

	// first all steps where we need no lister
	var old *apisv1alpha1.APIResourceSchema
	switch a.GetOperation() {
	case admission.Create:
		// The name and the spec are immutable, an update cannot change what is published.
		// A reserved APIResourceSchema persisted before this check is not served and stays maintainable.
		if err := o.validateNotReserved(ctx, a, schema); err != nil {
			return err
		}

		if errs := ValidateAPIResourceSchema(ctx, schema); len(errs) > 0 {
			return admission.NewForbidden(a, fmt.Errorf("%v", errs))
		}

	case admission.Update:
		u, ok = a.GetOldObject().(*unstructured.Unstructured)
		if !ok {
			return fmt.Errorf("unexpected type %T", a.GetOldObject())
		}
		old = &apisv1alpha1.APIResourceSchema{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, old); err != nil {
			return fmt.Errorf("failed to convert unstructured to APIResourceSchema: %w", err)
		}

		if errs := ValidateAPIResourceSchemaUpdate(ctx, schema, old); len(errs) > 0 {
			return admission.NewForbidden(a, fmt.Errorf("%v", errs))
		}
	}

	return nil
}

// validateNotReserved rejects a schema that defines an API kcp serves itself.
// Only kcp itself passes, for the APIResourceSchemas it bootstraps in the root logical cluster.
func (o *apiResourceSchemaValidation) validateNotReserved(ctx context.Context, a admission.Attributes, schema *apisv1alpha1.APIResourceSchema) error {
	clusterName, err := request.ClusterNameFrom(ctx)
	if err != nil {
		return fmt.Errorf("failed to retrieve cluster from context: %w", err)
	}
	gr := kschema.GroupResource{Group: schema.Spec.Group, Resource: schema.Spec.Names.Plural}
	verdict := o.reservedAPIs.Schema(clusterName, schema.Name, gr)
	// write access to the root logical cluster does not make its holder kcp
	if !verdict.Publishable || verdict.Reserved && !isSystemPrivileged(a) {
		return admission.NewForbidden(a, field.Forbidden(field.NewPath("spec", "names", "plural"),
			fmt.Sprintf("%s is served by kcp itself and cannot be published by an APIResourceSchema", gr)))
	}
	return nil
}

func isSystemPrivileged(a admission.Attributes) bool {
	u := a.GetUserInfo()
	if u == nil {
		return false
	}
	return sets.New(u.GetGroups()...).Has(kuser.SystemPrivilegedGroup)
}
