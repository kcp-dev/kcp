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

package admission

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubeadmission "k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	apisv1alpha2informers "github.com/kcp-dev/sdk/client/informers/externalversions/apis/v1alpha2"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/admission"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"

	"github.com/kcp-dev/kcp/pkg/authorization"
	"github.com/kcp-dev/kcp/pkg/permissionclaim"
	"github.com/kcp-dev/kcp/pkg/virtual/apiexport/controllers/apireconciler"
)

type selectorAdmission struct {
	getAPIExport           func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error)
	getAPIBindingsByExport func(clusterName, apiExportName, apiExportCluster string) ([]*apisv1alpha2.APIBinding, error)
	reserved               func(resource schema.GroupResource) bool
}

// NewSelectorAdmission builds admission functions that can mutate and validate incoming requests to
// add labels from the label selector on objects claimed via permission claims.
// reserved reports whether a resource is a reserved API, only these are served without an identity.
func NewSelectorAdmission(apiBindingInformer apisv1alpha2informers.APIBindingClusterInformer, apiExportInformer apisv1alpha2informers.APIExportClusterInformer, kubeClusterClient kcpkubernetesclientset.ClusterInterface, reserved func(resource schema.GroupResource) bool) admission.MutatorValidator {
	apiBindingLister := apiBindingInformer.Lister()
	apiExportLister := apiExportInformer.Lister()

	return &selectorAdmission{
		reserved: reserved,
		getAPIExport: func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error) {
			return apiExportLister.Cluster(logicalcluster.Name(clusterName)).Get(apiExportName)
		},
		getAPIBindingsByExport: func(clusterName, apiExportName, apiExportCluster string) ([]*apisv1alpha2.APIBinding, error) {
			bindings, err := apiBindingLister.Cluster(logicalcluster.Name(clusterName)).List(labels.Everything())
			if err != nil {
				return nil, err
			}

			return authorization.APIBindingsForExport(bindings, apiExportCluster, apiExportName), nil
		},
	}
}

// selectors returns the selectors of the permission claims granting the request.
// The bool is false if the object of the request is not subject to permission claims.
func (s *selectorAdmission) selectors(ctx context.Context, a kubeadmission.Attributes) ([]apisv1alpha2.PermissionClaimSelector, bool, error) {
	targetCluster, err := genericapirequest.ValidClusterFrom(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("error getting valid cluster from context: %w", err)
	}

	if targetCluster.Wildcard || a.GetResource().Resource == "" {
		// if the target is the wildcard cluster or it's a non-resource URL request,
		// we can skip checking the APIBinding in the target cluster.
		return nil, false, nil
	}

	identityHash := apireconciler.IdentityHashFrom(ctx)
	if identityHash == "" && !s.reserved(a.GetResource().GroupResource()) {
		// without an identity the claims of every identity would grant the request
		return nil, false, fmt.Errorf("%s is served without an identity but is not a reserved API", a.GetResource().GroupResource())
	}

	if sub := a.GetSubresource(); sub != "" && sub != "status" {
		// TODO(ntnn): drop the sub!=status check once status is a required explicitly
		// The object is not the claimed one, e.g. a Scale or TokenRequest.
		// The storage checks the claimed object when it reads the parent.
		return nil, false, nil
	}

	apiDomainKey := dynamiccontext.APIDomainKeyFrom(ctx)
	parts := strings.Split(string(apiDomainKey), "/")
	if len(parts) < 2 {
		return nil, false, fmt.Errorf("invalid API domain key")
	}
	apiExportCluster, apiExportName := parts[0], parts[1]

	apiExport, err := s.getAPIExport(apiExportCluster, apiExportName)
	if err != nil {
		return nil, false, fmt.Errorf("could not get APIExport: %w", err)
	}

	apiBindings, err := s.getAPIBindingsByExport(targetCluster.Name.String(), apiExportName, apiExportCluster)
	if err != nil {
		return nil, false, fmt.Errorf("could not find suitable apibinding in target logical cluster: %w", err)
	}

	return authorization.APIExportSelectors(apiExport, apiBindings, authorizer.AttributesRecord{
		Verb:            requestVerb(ctx, a),
		APIGroup:        a.GetResource().Group,
		Resource:        a.GetResource().Resource,
		Subresource:     a.GetSubresource(),
		ResourceRequest: true,
	}, identityHash), true, nil
}

// requestVerb returns the verb a permission claim must grant for the request.
func requestVerb(ctx context.Context, a kubeadmission.Attributes) string {
	switch a.GetOperation() {
	case kubeadmission.Create:
		// a server-side apply creating the object is a patch in the request info
		return "create"
	case kubeadmission.Delete:
		return "delete"
	}
	if info, ok := genericapirequest.RequestInfoFrom(ctx); ok {
		return info.Verb
	}
	return "update"
}

func (s *selectorAdmission) Admit(ctx context.Context, a kubeadmission.Attributes, o kubeadmission.ObjectInterfaces) error {
	if a.GetOperation() != kubeadmission.Create && a.GetOperation() != kubeadmission.Update {
		// We consider only CREATE and UPDATE requests
		return nil
	}

	selectors, claimed, err := s.selectors(ctx, a)
	if err != nil {
		return kubeadmission.NewForbidden(a, err)
	}
	if !claimed || slices.ContainsFunc(selectors, func(selector apisv1alpha2.PermissionClaimSelector) bool { return selector.MatchAll }) {
		return nil
	}

	// get labels from the object that's being mutated
	u, ok := a.GetObject().(*unstructured.Unstructured)
	if !ok {
		return kubeadmission.NewForbidden(a, fmt.Errorf("unexpected type %T", a.GetObject()))
	}

	if selected(selectors, u) {
		return nil
	}

	// apply the matchLabels of the first claim which selects the object with them
	var protectedErr error
	for _, selector := range selectors {
		lbls := u.GetLabels()
		if lbls == nil {
			lbls = map[string]string{}
		}

		if err := applyMatchLabels(lbls, selector.MatchLabels); err != nil {
			if protectedErr == nil {
				protectedErr = err
			}
			continue
		}

		// matchExpressions are not applied on the object intentionally
		// because we can't properly determine what labels should be applied
		if permissionclaim.AsSelector(selector).Matches(labels.Set(lbls)) {
			u.SetLabels(lbls)
			return nil
		}
	}

	if protectedErr != nil {
		return kubeadmission.NewForbidden(a, protectedErr)
	}
	return nil
}

// applyMatchLabels adds the missing matchLabels to lbls.
// It fails if lbls has another value for one of them, because we consider it a protected key.
func applyMatchLabels(lbls, matchLabels map[string]string) error {
	for expectedKey, expectedVal := range matchLabels {
		if currVal, ok := lbls[expectedKey]; ok && currVal != expectedVal {
			return fmt.Errorf("protected label %s must have value %s", expectedKey, expectedVal)
		}
		lbls[expectedKey] = expectedVal
	}
	return nil
}

// selected reports whether any of the selectors selects u.
func selected(selectors []apisv1alpha2.PermissionClaimSelector, u *unstructured.Unstructured) bool {
	return slices.ContainsFunc(selectors, func(selector apisv1alpha2.PermissionClaimSelector) bool {
		return permissionclaim.AsSelector(selector).Matches(labels.Set(u.GetLabels()))
	})
}

func (s *selectorAdmission) Validate(ctx context.Context, a kubeadmission.Attributes, o kubeadmission.ObjectInterfaces) error {
	switch a.GetOperation() {
	case kubeadmission.Create:
	case kubeadmission.Update:
	case kubeadmission.Delete:
	default:
		// We consider only CREATE, UPDATE and DELETE requests
		return nil
	}

	selectors, claimed, err := s.selectors(ctx, a)
	if err != nil {
		return kubeadmission.NewForbidden(a, err)
	}
	if !claimed {
		return nil
	}
	if len(selectors) == 0 {
		return kubeadmission.NewForbidden(a, fmt.Errorf("no accepted permission claim grants the request"))
	}

	obj := a.GetObject()
	if obj == nil {
		obj = a.GetOldObject()
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return kubeadmission.NewForbidden(a, fmt.Errorf("unexpected type %T", obj))
	}

	if !selected(selectors, u) {
		return kubeadmission.NewForbidden(a, fmt.Errorf("object does not match required labels"))
	}

	return nil
}
