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

package authentication

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/apis/apiserver"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/klog/v2"
	kubeauthenticator "k8s.io/kubernetes/pkg/kubeapiserver/authenticator"

	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/sdk/apis/core"
	tenancyv1alpha1 "github.com/kcp-dev/sdk/apis/tenancy/v1alpha1"
)

// authenticatorSetupTimeout is duration to wait for an authenticator to
// be initialized, means it finished the discovery of its issuers and is
// ready to validate requests.
//
// 10s is the time upstream waits in the updateAuthenticationConfig when
// an authenticator is updated.
const authenticatorSetupTimeout = 10 * time.Second

// AuthenticatorIndex implements a mapping from workspace type to authenticator.Request.
type AuthenticatorIndex interface {
	Lookup(wsType logicalcluster.Path) (authenticator.Request, bool)
}

type authenticatorKey struct {
	cluster logicalcluster.Name
	name    string
}

type authenticatorState struct {
	cancel        context.CancelCauseFunc
	authenticator authenticator.Request

	// wstResourceVersion is the WorkspaceType version the authenticator was built from.
	wstResourceVersion string
	// wacResourceVersions maps WAC name to the version the authenticator was built from.
	wacResourceVersions map[string]string
}

func getWorkspaceTypeKey(wst *tenancyv1alpha1.WorkspaceType) logicalcluster.Path {
	return logicalcluster.NewPath(wst.Annotations[core.LogicalClusterPathAnnotationKey]).Join(wst.Name)
}

var (
	errCauseUpsert      = errors.New("authentication configuration has changed")
	errCauseDelete      = errors.New("authentication configuration has been deleted")
	errCauseDeleteShard = errors.New("shard has been deleted")
	errCauseEmpty       = errors.New("no valid authentication methods configured")
	errCauseEvict       = errors.New("cache entry evicted")
)

func getAuthConfigKey(authConfig *tenancyv1alpha1.WorkspaceAuthenticationConfiguration) authenticatorKey {
	return authenticatorKey{
		cluster: logicalcluster.From(authConfig),
		name:    authConfig.Name,
	}
}

// buildAuthenticator builds a JWT authenticator from the provided WAC.
//
// The returned authenticator is not necessarily initialized yet; the upstream
// JWT authenticator performs OIDC discovery asynchronously. Callers on the
// request hot path (lazy index) should waitForAuthenticatorInit before serving
// requests. Callers driven by informer events (eager index) intentionally do
// not wait, so that a slow discovery does not block the informer event handler
// or silently drop the authenticator on timeout.
//
// baseAudiences are the audiences reported for an authenticated token.
// requiredAudiences are the audiences of which a token must contain at least
// one, in addition to an audience of the WAC. Empty requires none.
func buildAuthenticator(
	lifecycleCtx context.Context,
	baseAudiences, requiredAudiences authenticator.Audiences,
	wac *tenancyv1alpha1.WorkspaceAuthenticationConfiguration,
) (authenticatorState, error) {
	authConfig := convertAuthenticationConfiguration(wac)
	if len(requiredAudiences) > 0 {
		rule := requireAnyAudience(requiredAudiences)
		for i := range authConfig.JWT {
			authConfig.JWT[i].ClaimValidationRules = append(authConfig.JWT[i].ClaimValidationRules, rule)
		}
	}

	kubeAuthConfig := kubeauthenticator.Config{
		AuthenticationConfig: authConfig,
		APIAudiences:         baseAudiences,
	}

	ctx, cancel := context.WithCancelCause(lifecycleCtx)
	logger := klog.FromContext(ctx).WithValues("controller", controllerName)

	authn, _, _, _, err := kubeAuthConfig.New(ctx)
	if err != nil {
		logger.Error(err, "Failed to start workspace authenticator.")
		cancel(fmt.Errorf("authenticator failed to start: %w", err))
		return authenticatorState{}, err
	}

	// nil is returned whenever no valid individual auth method is configured.
	if authn == nil {
		cancel(errCauseEmpty)
		return authenticatorState{}, errCauseEmpty
	}

	return authenticatorState{cancel: cancel, authenticator: authn}, nil
}

// requireAnyAudience returns a rule admitting only tokens that contain at least
// one of the audiences.
func requireAnyAudience(audiences authenticator.Audiences) apiserver.ClaimValidationRule {
	quoted := make([]string, 0, len(audiences))
	for _, audience := range audiences {
		quoted = append(quoted, strconv.Quote(audience))
	}
	list := "[" + strings.Join(quoted, ", ") + "]"

	return apiserver.ClaimValidationRule{
		// The aud claim is either a single string or a list of strings.
		Expression: fmt.Sprintf("type(claims.aud) == string ? dyn(claims.aud) in %[1]s : dyn(claims.aud).exists(a, a in %[1]s)", list),
		Message:    "token does not contain a required API audience",
	}
}

// waitForAuthenticatorInit blocks until the authenticator's underlying JWT
// verifier has been initialized (i.e. OIDC discovery has completed), or until
// authenticatorSetupTimeout elapses.
//
// The authenticators do have a healthcheck, however this healthcheck is not
// exposed and it is not easy to expose without intrusive changes.
//
// An alternative would've been to use the update function returned by
// kubeAuthConfig.New which _does_ wait until the authenticator's healthcheck
// are ready, however that would create each authenticator twice and just
// discard the first iteration.
//
// Instead the authenticator is validated by continually authenticating a
// dummy token created with the first issuer until the error is no longer
// "not initialized".
func waitForAuthenticatorInit(ctx context.Context, authn authenticator.Request, wac *tenancyv1alpha1.WorkspaceAuthenticationConfiguration) error {
	if len(wac.Spec.JWT) == 0 {
		return nil
	}

	dummyToken := dummyTokenForIssuer(wac.Spec.JWT[0].Issuer.URL)
	return wait.PollUntilContextTimeout(ctx, time.Second, authenticatorSetupTimeout, true, func(ctx context.Context) (bool, error) {
		dummyReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "/", http.NoBody)
		dummyReq.Header.Set("Authorization", "Bearer "+dummyToken)
		_, _, err := authn.AuthenticateRequest(dummyReq)
		return err == nil || !strings.Contains(err.Error(), "not initialized"), nil
	})
}

func dummyTokenForIssuer(issuer string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"iss":%q}`, issuer)))
	return header + "." + payload + "."
}

// wrapWithSecurityFilters wraps an authenticator with security filters
// that prevent workspace-local auth from escalating to system-level access.
func wrapWithSecurityFilters(authn authenticator.Request) authenticator.Request {
	// Must run first, the filters below expect well-formed values.
	authn = RejectUntrimmedIdentity(authn)
	authn = ForbidSystemUsernames(authn)
	groupFiltered := &GroupFilter{
		Authenticator:     authn,
		DropGroupPrefixes: []string{"system:"},
	}
	return &ExtraFilter{
		Authenticator:        groupFiltered,
		DropExtraKeyContains: []string{"kcp.io"},
	}
}
