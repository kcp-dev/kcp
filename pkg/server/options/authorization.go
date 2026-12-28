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
	"context"
	"fmt"

	"github.com/spf13/pflag"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/authorization/authorizerfactory"
	"k8s.io/apiserver/pkg/authorization/path"
	"k8s.io/apiserver/pkg/authorization/union"
	"k8s.io/apiserver/pkg/informerfactoryhack"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/apiserver/pkg/server/egressselector"
	"k8s.io/client-go/tools/cache"
	authzmodes "k8s.io/kubernetes/pkg/kubeapiserver/authorizer/modes"
	kubeoptions "k8s.io/kubernetes/pkg/kubeapiserver/options"

	kcpkubernetesinformers "github.com/kcp-dev/client-go/informers"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
	kcpinformers "github.com/kcp-dev/sdk/client/informers/externalversions"

	authz "github.com/kcp-dev/kcp/pkg/authorization"
	kcpfeatures "github.com/kcp-dev/kcp/pkg/features"
	"github.com/kcp-dev/kcp/pkg/indexers"
)

type Authorization struct {
	// AlwaysAllowPaths are HTTP paths which are excluded from authorization. They can be plain
	// paths or end in * in which case prefix-match is applied. A leading / is optional.
	AlwaysAllowPaths []string

	// AlwaysAllowGroups are groups which are allowed to take any actions.  In kube, this is privileged system group.
	AlwaysAllowGroups []string

	// Webhook contains flags to enable an external HTTPS webhook to perform
	// authorization against. Note that not all built-in options are supported by kcp.
	Webhook *kubeoptions.BuiltInAuthorizationOptions

	// AuthorizationOrder is the list of authorizers that allows to rearrange the default order.
	// The default is two authorizers in a union: RBAC and Webhook.
	AuthorizationOrder []string
}

const (
	// authorizerAlwaysAllowGroups is used to authorize one of the configured always-allow groups, by default system:masters.
	//
	// Deprecated: the AlwaysAllowGroups authorizer is now always checked before other authorizers.
	authorizerAlwaysAllowGroups string = "AlwaysAllowGroups"
	// authorizerAlwaysAllowPaths is used to authorize one of the preconfigured paths that do not require authorization, like /healthz, /readyz and /livez.
	//
	// Deprecated: the AlwaysAllowPaths authorizer is now always checked before other authorizers.
	authorizerAlwaysAllowPaths string = "AlwaysAllowPaths"
	// authorizerWebhook is the authorizer to make an external webhook call.
	authorizerWebhook string = "Webhook"
	// authorizerRBAC is the authorizer to use Role Based Access Control.
	authorizerRBAC string = "RBAC"
)

var defaultAuthorizers = []string{authorizerRBAC, authorizerWebhook}

var deprecatedAuthorizers = sets.NewString(authorizerAlwaysAllowGroups, authorizerAlwaysAllowPaths)

func isValidAuthorizer(authorizer string) bool {
	return sets.NewString(defaultAuthorizers...).Has(authorizer) || deprecatedAuthorizers.Has(authorizer)
}

func NewAuthorization() *Authorization {
	return &Authorization{
		// This allows the kubelet to always get health and readiness without causing an authorization check.
		// This field can be cleared by callers if they don't want this behavior.
		AlwaysAllowPaths:   []string{"/healthz", "/readyz", "/livez"},
		AlwaysAllowGroups:  []string{user.SystemPrivilegedGroup},
		Webhook:            kubeoptions.NewBuiltInAuthorizationOptions(),
		AuthorizationOrder: defaultAuthorizers,
	}
}

// WithAlwaysAllowGroups appends the list of paths to AlwaysAllowGroups.
func (s *Authorization) WithAlwaysAllowGroups(groups ...string) *Authorization {
	s.AlwaysAllowGroups = append(s.AlwaysAllowGroups, groups...)
	return s
}

// WithAlwaysAllowPaths appends the list of paths to AlwaysAllowPaths.
func (s *Authorization) WithAlwaysAllowPaths(paths ...string) *Authorization {
	s.AlwaysAllowPaths = append(s.AlwaysAllowPaths, paths...)
	return s
}

func (s *Authorization) Complete() error {
	if s == nil {
		return nil
	}

	// kcp only supports optionally specifying an external authorization webhook
	// in addition to the built-in authorization logic.
	if s.Webhook.WebhookConfigFile != "" {
		s.Webhook.Modes = []string{authzmodes.ModeWebhook}
	} else {
		s.Webhook = nil
	}

	return nil
}

func (s *Authorization) Validate() []error {
	if s == nil {
		return nil
	}

	allErrors := []error{}

	if s.Webhook != nil {
		if errs := s.Webhook.Validate(); len(errs) > 0 {
			allErrors = append(allErrors, errs...)
		}
	}

	if len(s.AuthorizationOrder) > 0 {
		for _, authz := range s.AuthorizationOrder {
			if !isValidAuthorizer(authz) {
				allErrors = append(allErrors, fmt.Errorf("invalid authorizer: %q", authz))
			}
		}
	}

	return allErrors
}

func (s *Authorization) AddFlags(fs *pflag.FlagSet) {
	if s == nil {
		return
	}

	fs.StringSliceVar(&s.AlwaysAllowPaths, "authorization-always-allow-paths", s.AlwaysAllowPaths,
		"A list of HTTP paths to skip during authorization, i.e. these are authorized without "+
			"contacting the 'core' kubernetes server.")

	fs.StringSliceVar(&s.AuthorizationOrder, "authorization-order", s.AuthorizationOrder,
		"A list of authorizers that should be enabled, allowing administrator rearrange the default order. "+
			"Always-allow groups and paths are always consulted first and their names are accepted but ignored. "+
			"The default order is: RBAC,Webhook.")

	// Only surface selected, webhook-related CLI flags

	fs.StringVar(&s.Webhook.WebhookConfigFile, "authorization-webhook-config-file", s.Webhook.WebhookConfigFile,
		"File with optional webhook configuration in kubeconfig format. The API server will query the remote service to determine access on the API server's secure port.")

	fs.StringVar(&s.Webhook.WebhookVersion, "authorization-webhook-version", s.Webhook.WebhookVersion,
		"The API version of the authorization.k8s.io SubjectAccessReview to send to and expect from the webhook.")

	fs.DurationVar(&s.Webhook.WebhookCacheAuthorizedTTL, "authorization-webhook-cache-authorized-ttl", s.Webhook.WebhookCacheAuthorizedTTL,
		"The duration to cache 'authorized' responses from the webhook authorizer.")

	fs.DurationVar(&s.Webhook.WebhookCacheUnauthorizedTTL, "authorization-webhook-cache-unauthorized-ttl", s.Webhook.WebhookCacheUnauthorizedTTL,
		"The duration to cache 'unauthorized' responses from the webhook authorizer.")
}

func (s *Authorization) ApplyTo(ctx context.Context, config *genericapiserver.Config, kubeInformers, globalKubeInformers kcpkubernetesinformers.SharedInformerFactory, kcpInformers, globalKcpInformers kcpinformers.SharedInformerFactory) error {
	// authorizers are sorted into five distinct groups, behind the
	// warrants gate that denies every user carrying a warrant unless
	// the Warrants feature gate is enabled:
	// 1. bypass: These _must_ be consulted first and if they Allow
	//       access MUST be allowed, as they e.g. let system identities
	//       bypass authorization checks.
	//       Any other decision is ignored.
	// 2. pre-gates: Structural gates are checks that can run before
	//       even handing the request to the user-configured
	//       authorizers, e.g. to validate that a LogicalCluster exists.
	//       If they Deny access MUST be denied.
	//       Any other decision is ignored.
	// 3. pre-grant: These are kcp authored grants vital to kcp functionality.
	//       They decide for the identities they are responsible for,
	//       e.g. initializers and terminators, and have no opinion
	//       on all other identities.
	//       If they Allow grants are skipped.
	//       If they Deny access MUST be denied.
	// 4. grant: These are user configurable. At the time of writing
	//       this is kube RBAC and the authz webhook.
	//       These may Allow or Deny.
	//       If they Deny access MUST be denied.
	//       Grants are only valid for members of the required groups
	//       of a workspace, otherwise access MUST be denied.
	//       If they Allow or NoOpinion the gates are checked.
	// 5. gates: These are vital authorization checks for kcp
	//       functionality. E.g. they protect system CRD
	//       APIExports/-Bindings and enforce the
	//       MaximalPermissionPolicy.
	//       If they Deny access MUST be denied.
	//       Any other decision is ignored.

	localLogicalClusterLister := kcpInformers.Core().V1alpha1().LogicalClusters().Lister()
	globalLogicalClusterLister := globalKcpInformers.Core().V1alpha1().LogicalClusters().Lister()

	// logical clusters not served by this shard are only visible through the global informers
	getLogicalCluster := func(cluster logicalcluster.Name) (*corev1alpha1.LogicalCluster, error) {
		obj, err := localLogicalClusterLister.Cluster(cluster).Get(corev1alpha1.LogicalClusterName)
		if errors.IsNotFound(err) {
			return globalLogicalClusterLister.Cluster(cluster).Get(corev1alpha1.LogicalClusterName)
		}
		if err != nil {
			return nil, err
		}
		return obj, nil
	}

	getAPIBindings := func(cluster logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error) {
		return kcpInformers.Apis().V1alpha2().APIBindings().Lister().Cluster(cluster).List(labels.Everything())
	}

	// APIExports of other shards are only visible through the global informers
	localAPIExportLister := kcpInformers.Apis().V1alpha2().APIExports().Lister()
	globalAPIExportLister := globalKcpInformers.Apis().V1alpha2().APIExports().Lister()
	getAPIExport := func(cluster logicalcluster.Name, name string) (*apisv1alpha2.APIExport, error) {
		obj, err := localAPIExportLister.Cluster(cluster).Get(name)
		if errors.IsNotFound(err) {
			return globalAPIExportLister.Cluster(cluster).Get(name)
		}
		if err != nil {
			return nil, err
		}
		return obj, nil
	}

	// Warrants are denied for everybody unless enabled, before anything can allow.
	warrantsGate := authz.NewDecorator("gate-warrants", authz.NewWarrantsGateAuthorizer(kcpfeatures.DefaultFeatureGate.Enabled(kcpfeatures.Warrants))).AddAuditLogging().AddAnonymization().AddReasonAnnotation()

	// Always allow groups and paths must run before other checks.
	// Otherwise a webhook could deny access to e.g. health endpoints.
	var bypass []union.NamedAuthorizer
	if len(s.AlwaysAllowGroups) > 0 {
		bypass = append(bypass, union.NamedAuthorizer{AuthorizerName: authorizerAlwaysAllowGroups, Authorizer: authorizerfactory.NewPrivilegedGroups(s.AlwaysAllowGroups...)})
	}
	if len(s.AlwaysAllowPaths) > 0 {
		a, err := path.NewAuthorizer(s.AlwaysAllowPaths)
		if err != nil {
			return err
		}
		bypass = append(bypass, union.NamedAuthorizer{AuthorizerName: authorizerAlwaysAllowPaths, Authorizer: a})
	}

	// bootstrap rules defined once for every workspace
	bootstrapAuth, bootstrapRules := authz.NewBootstrapPolicyAuthorizer(kubeInformers)
	bootstrapAuth = authz.NewDecorator("grant-bootstrap", bootstrapAuth).AddAuditLogging().AddAnonymization().AddReasonAnnotation()

	bypass = append(bypass,
		// The logical cluster management identities operate on logical clusters themselves - in
		// every phase and before any content exists.
		union.NamedAuthorizer{
			AuthorizerName: "bypass-logicalclustermanagement",
			Authorizer:     authz.NewDecorator("bypass-logicalclustermanagement", authz.NewLogicalClusterManagementBypassAuthorizer(bootstrapAuth)).AddAuditLogging().AddAnonymization(),
		},
	)

	// pre-gates run before any grant
	preGate := authz.NewDecorator("pregate-existence", authz.NewLogicalClusterExistenceAuthorizer(getLogicalCluster)).AddAuditLogging().AddAnonymization().AddReasonAnnotation()

	localWorkspaceTypeIndexer := kcpInformers.Tenancy().V1alpha1().WorkspaceTypes().Informer().GetIndexer()
	globalWorkspaceTypeIndexer := globalKcpInformers.Tenancy().V1alpha1().WorkspaceTypes().Informer().GetIndexer()
	indexers.AddIfNotPresentOrDie(localWorkspaceTypeIndexer, cache.Indexers{
		indexers.ByLogicalClusterPathAndName: indexers.IndexByLogicalClusterPathAndName,
	})
	indexers.AddIfNotPresentOrDie(globalWorkspaceTypeIndexer, cache.Indexers{
		indexers.ByLogicalClusterPathAndName: indexers.IndexByLogicalClusterPathAndName,
	})

	// WorkspaceTypes of other shards are only visible through the global informers
	getWorkspaceType := func(path logicalcluster.Path, name string) (*tenancyv1alpha1.WorkspaceType, error) {
		return indexers.ByPathAndNameWithFallback[*tenancyv1alpha1.WorkspaceType](tenancyv1alpha1.Resource("workspacetypes"), localWorkspaceTypeIndexer, globalWorkspaceTypeIndexer, path, name)
	}

	// pre-grants are kcp authored grants, they skip grants on Allow
	preGrants := []union.NamedAuthorizer{
		// Initializers and terminators act according to the permissions their WorkspaceType declares.
		{
			AuthorizerName: "pregrant-lifecycle",
			Authorizer:     authz.NewDecorator("pregrant-lifecycle", authz.NewLifecycleGroupsAuthorizer(getLogicalCluster, getWorkspaceType)).AddAuditLogging().AddAnonymization().AddReasonAnnotation(),
		},
		// The owner of an APIExport acts through the apiexport virtual workspace according to
		// what the APIBindings of the logical cluster provide to the APIExport.
		{
			AuthorizerName: "pregrant-apiexport",
			Authorizer:     authz.NewDecorator("pregrant-apiexport", authz.NewAPIExportGroupsAuthorizer(getLogicalCluster, getAPIBindings, getAPIExport)).AddAuditLogging().AddAnonymization().AddReasonAnnotation(),
		},
	}

	// grants are the configured authorizers.
	// They may grant or deny access.
	// If they grant the additional gate authorizers below can still
	// overrule, e.g. to let a MaximalPermissionPolicy deny access
	// a webhook (which has no knowledge of the MPP) may grant.
	var grants []union.NamedAuthorizer

	for _, authorizer := range s.AuthorizationOrder {
		switch authorizer {
		case authorizerRBAC:

			// resolves RBAC resources in the workspace
			localAuth, localResolver := authz.NewLocalAuthorizer(kubeInformers)
			localAuth = authz.NewDecorator("grant-local", localAuth).AddAuditLogging().AddAnonymization().AddReasonAnnotation()

			globalAuth, _ := authz.NewGlobalAuthorizer(kubeInformers, globalKubeInformers)
			globalAuth = authz.NewDecorator("grant-global", globalAuth).AddAuditLogging().AddAnonymization().AddReasonAnnotation()

			rbacAuth, err := union.New(
				union.NamedAuthorizer{AuthorizerName: "grant-bootstrap", Authorizer: bootstrapAuth},
				union.NamedAuthorizer{AuthorizerName: "grant-local", Authorizer: localAuth},
				union.NamedAuthorizer{AuthorizerName: "grant-global", Authorizer: globalAuth},
			)
			if err != nil {
				return err
			}

			// rbacAccess checks if the user has the access verb on the workspace.
			// If it does the rest auf the rbac authz chain is checked.
			// If it does not it returns NoOpinion - the Webhook may still grant access and aurhorization.
			//
			// rbacAccess determines if users have access to the workspace itself - by default, in Kube there is a set
			// of default permissions given even to system:authenticated (like access to discovery) - this authorizer allows
			// kcp to make workspaces entirely invisible to users that have not been given access, by making system:authenticated
			// mean nothing unless they also have `verb=access` on `/`.
			rbacAccess := authz.NewWorkspaceContentAuthorizer(kubeInformers, globalKubeInformers, getLogicalCluster)(rbacAuth)
			rbacAccess = authz.NewDecorator("grant-content", rbacAccess).AddAuditLogging().AddAnonymization().AddReasonAnnotation()

			grants = append(grants, union.NamedAuthorizer{AuthorizerName: authorizerRBAC, Authorizer: rbacAccess})
			config.RuleResolver = union.NewRuleResolvers(bootstrapRules, localResolver)
		case authorizerWebhook:
			// Re-use the authorizer from the generic control plane (this is only set for webhooks).
			// This is a grant: it may open access, the gates below can still take it away.
			// NB: Due to the inner workings of Kubernetes' webhook authorizer, this authorizer will actually
			// always be a union of a privilegedGroupAuthorizer for system:masters and the webhook itself,
			// ensuring the webhook isn't called for that privileged group.
			if webhook := s.Webhook; webhook != nil && webhook.WebhookConfigFile != "" {
				authorizationConfig, err := webhook.ToAuthorizationConfig(informerfactoryhack.Wrap(kubeInformers))
				if err != nil {
					return err
				}

				if config.EgressSelector != nil {
					egressDialer, err := config.EgressSelector.Lookup(egressselector.ControlPlane.AsNetworkContext())
					if err != nil {
						return err
					}
					authorizationConfig.CustomDial = egressDialer
				}

				authorizer, _, err := authorizationConfig.New(ctx, config.APIServerID)
				if err != nil {
					return err
				}
				authorizer = authz.WithWarrantsAndScopes(authorizer)
				authorizer = authz.NewDecorator("grant-webhook", authorizer).AddAuditLogging().AddAnonymization().AddReasonAnnotation()
				grants = append(grants, union.NamedAuthorizer{AuthorizerName: authorizerWebhook, Authorizer: authorizer})
			}
		case authorizerAlwaysAllowGroups, authorizerAlwaysAllowPaths:
			// TODO(ntnn): These used to be configurable in the authorization order.
			// They are still recognized for backwards compatibility but are now always checked first.
			// This should be removed after a few releases.
			continue
		default:
			return fmt.Errorf("invalid authorizer: %q", authorizer)
		}
	}

	noOpinion := authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
		return authorizer.DecisionNoOpinion, "", nil
	})

	// workspaces are annotated to list the groups required on users wishing to access the workspace -
	// this is mostly useful when adding a core set of groups to an org workspace and having them inherited
	// by child workspaces; this gives administrators of an org control over which users can be given access
	// to content in sub-workspaces
	// requiredGroups only gates the grants if set on the logical cluster the access is checked for, since e.g.
	// initializer or terminators cannot have the required groups.
	requiredGroups := authz.NewRequiredGroupsAuthorizer(getLogicalCluster)(noOpinion)
	requiredGroups = authz.NewDecorator("gate-requiredgroups", requiredGroups).AddAuditLogging().AddAnonymization()

	// kcp gate authorizers - skipped for Deep SAR
	var gates authorizer.Authorizer = noOpinion

	// enforce maximal permission policy
	gates = authz.NewMaximalPermissionPolicyAuthorizer(kubeInformers, globalKubeInformers, kcpInformers, globalKcpInformers)(gates)
	gates = authz.NewDecorator("gate-maxpermissionpolicy", gates).AddAuditLogging().AddAnonymization().AddReasonAnnotation()

	// protect status updates to apiexport and apibinding
	gates = authz.NewSystemCRDAuthorizer(gates)
	gates = authz.NewDecorator("gate-systemcrd", gates).AddAuditLogging().AddAnonymization().AddReasonAnnotation()

	bypassAuth, err := union.New(bypass...)
	if err != nil {
		return err
	}
	preGrantsAuth, err := union.New(preGrants...)
	if err != nil {
		return err
	}
	grantsUnion, err := union.New(grants...)
	if err != nil {
		return err
	}
	grantsAuth := authorizer.AuthorizerFunc(func(ctx context.Context, attr authorizer.Attributes) (authorizer.Decision, string, error) {
		dec, reason, err := grantsUnion.Authorize(ctx, attr)
		if err != nil || dec == authorizer.DecisionDeny {
			return dec, reason, err
		}

		gateDec, gateReason, err := requiredGroups.Authorize(ctx, attr)
		if err != nil || gateDec == authorizer.DecisionDeny {
			return gateDec, gateReason, err
		}

		return dec, reason, nil
	})

	config.Authorization.Authorizer = authorizer.AuthorizerFunc(func(ctx context.Context, attr authorizer.Attributes) (authorizer.Decision, string, error) {
		// check warrants, the allow groups must not carry them either
		if dec, reason, err := warrantsGate.Authorize(ctx, attr); err != nil {
			return authorizer.DecisionNoOpinion, reason, err
		} else if dec == authorizer.DecisionDeny {
			return dec, reason, nil
		}

		// check allow groups/paths
		if dec, reason, err := bypassAuth.Authorize(ctx, attr); err != nil {
			return authorizer.DecisionNoOpinion, "", err
		} else if dec == authorizer.DecisionAllow {
			return dec, reason, nil
		}

		// check pre-gates
		if dec, reason, err := preGate.Authorize(ctx, attr); err != nil {
			return authorizer.DecisionNoOpinion, reason, err
		} else if dec == authorizer.DecisionDeny {
			return dec, reason, nil
		}

		// check pre-grants
		dec, reason, err := preGrantsAuth.Authorize(ctx, attr)
		if err != nil {
			return authorizer.DecisionNoOpinion, reason, err
		}
		if dec == authorizer.DecisionDeny {
			return dec, reason, nil
		}

		// check grants, unless a pre-grant already allowed
		if dec != authorizer.DecisionAllow {
			dec, reason, err = grantsAuth.Authorize(ctx, attr)
			if err != nil {
				return authorizer.DecisionNoOpinion, reason, err
			}
			if dec == authorizer.DecisionDeny {
				return dec, reason, nil
			}
		}

		// pre-grants and grants either Allow or NoOpinion

		// gates may still Deny
		gateDec, gateReason, err := gates.Authorize(ctx, attr)
		if err != nil {
			return authorizer.DecisionNoOpinion, gateReason, err
		}
		if gateDec == authorizer.DecisionDeny {
			return gateDec, gateReason, nil
		}

		return dec, reason, nil
	})

	return nil
}
