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

package authorizer

import (
	"context"
	"fmt"
	"slices"
	"strings"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"

	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	apisv1alpha2informers "github.com/kcp-dev/sdk/client/informers/externalversions/apis/v1alpha2"
	dynamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"

	"github.com/kcp-dev/kcp/pkg/authorization"
	"github.com/kcp-dev/kcp/pkg/virtual/apiexport/controllers/apireconciler"
)

type boundAPIAuthorizer struct {
	getAPIExport           func(clusterName, apiExportName string) (*apisv1alpha2.APIExport, error)
	getAPIBindingsByExport func(clusterName, apiExportName, apiExportCluster string) ([]*apisv1alpha2.APIBinding, error)

	delegate authorizer.Authorizer
}

var readOnlyVerbs = []string{"get", "list", "watch"}

// wildcardVerbs are the verbs a request across logical clusters may use.
var wildcardVerbs = []string{"list", "watch"}

func NewBoundAPIAuthorizer(delegate authorizer.Authorizer, apiBindingInformer apisv1alpha2informers.APIBindingClusterInformer, apiExportInformer apisv1alpha2informers.APIExportClusterInformer, kubeClusterClient kcpkubernetesclientset.ClusterInterface) authorizer.Authorizer {
	apiExportLister := apiExportInformer.Lister()
	apiBindingLister := apiBindingInformer.Lister()

	return &boundAPIAuthorizer{
		delegate: delegate,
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

func (a *boundAPIAuthorizer) Authorize(ctx context.Context, attr authorizer.Attributes) (authorizer.Decision, string, error) {
	targetCluster, err := genericapirequest.ValidClusterFrom(ctx)
	if err != nil {
		return authorizer.DecisionNoOpinion, "", fmt.Errorf("error getting valid cluster from context: %w", err)
	}

	// No APIBinding is checked for wildcard requests, so nothing but reading collections may pass.
	// NOTE(ntnn): This is also validated deeper in the stack, but nothing in the APIExport VW itself implemented this check.
	if targetCluster.Wildcard && attr.GetResource() != "" && !slices.Contains(wildcardVerbs, attr.GetVerb()) {
		return authorizer.DecisionDeny, "only list and watch are allowed across logical clusters", nil
	}

	if targetCluster.Wildcard || attr.GetResource() == "" {
		// if the target is the wildcard cluster or it's a non-resource URL request,
		// we can skip checking the APIBinding in the target cluster.
		return a.delegate.Authorize(ctx, attr)
	}

	apiDomainKey := dynamiccontext.APIDomainKeyFrom(ctx)
	parts := strings.Split(string(apiDomainKey), "/")
	if len(parts) < 2 {
		return authorizer.DecisionNoOpinion, "", fmt.Errorf("invalid API domain key")
	}
	apiExportCluster, apiExportName := parts[0], parts[1]

	apiExport, err := a.getAPIExport(apiExportCluster, apiExportName)
	if kerrors.IsNotFound(err) {
		return authorizer.DecisionNoOpinion, "", fmt.Errorf("API export not found: %w", err)
	}
	if err != nil {
		return authorizer.DecisionNoOpinion, "", err
	}

	apiBindings, err := a.getAPIBindingsByExport(targetCluster.Name.String(), apiExportName, apiExportCluster)
	if err != nil || len(apiBindings) == 0 {
		return authorizer.DecisionDeny, "could not find suitable APIBinding in target logical cluster", nil //nolint:nilerr // this is on purpose, we want to deny, not return a server error
	}

	// check if the request is for a bound resource or an accepted permission claim with correct verbs.
	// The storage and the admission restrict the request to the objects the claims select.
	if len(authorization.APIExportSelectors(apiExport, apiBindings, attr, apireconciler.IdentityHashFrom(ctx))) > 0 {
		return a.delegate.Authorize(ctx, attr)
	}

	// special case: APIBindings are always available from an APIExport VW,
	// but the provider should only be allowed to access them read-only to avoid privilege escalation.
	if attr.GetAPIGroup() == apisv1alpha2.SchemeGroupVersion.Group && attr.GetResource() == "apibindings" {
		if !slices.Contains(readOnlyVerbs, attr.GetVerb()) {
			return authorizer.DecisionNoOpinion, "write access to APIBinding is not allowed from virtual workspace", nil
		}

		return a.delegate.Authorize(ctx, attr)
	}

	// if we cannot find the API bound to the logical cluster, we deny.
	// The APIExport owner has not been invited in.
	return authorizer.DecisionDeny, "failed to find suitable reason to allow access in APIBinding", nil
}

// ConditionsAwareAuthorize. This authorizer is not conditions-aware and therefore returns unconditional Authorize decision.
func (a *boundAPIAuthorizer) ConditionsAwareAuthorize(ctx context.Context, attrs authorizer.Attributes) authorizer.ConditionsAwareDecision {
	return authorizer.ConditionsAwareDecisionFromParts(a.Authorize(ctx, attrs))
}

// EvaluateConditions fails closed because this authorizer is not conditions-aware.
func (a *boundAPIAuthorizer) EvaluateConditions(_ context.Context, _ authorizer.ConditionsAwareDecision, _ authorizer.ConditionsData) (authorizer.Decision, string, error) {
	return authorizer.DecisionDeny, "", authorizer.ErrorConditionEvaluationNotSupported
}
