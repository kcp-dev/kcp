/*
Copyright 2026 The kcp Authors.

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
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/utils/ptr"

	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/apis/v1alpha2/permissionclaims"
	"github.com/kcp-dev/sdk/apis/core"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"
	kcptestingserver "github.com/kcp-dev/sdk/testing/server"

	"github.com/kcp-dev/kcp/config/helpers"
	webhookserver "github.com/kcp-dev/kcp/test/e2e/fixtures/webhook"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

// bindClaims binds the APIExport in the consumer and accepts the claims.
func bindClaims(t *testing.T, client kcpclientset.ClusterInterface, consumer, provider logicalcluster.Path, exportName, bindingName string, claims ...apisv1alpha2.ScopedPermissionClaim) {
	t.Helper()

	binding := &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{Name: bindingName},
		Spec: apisv1alpha2.APIBindingSpec{
			Reference: apisv1alpha2.BindingReference{Export: &apisv1alpha2.ExportBindingReference{Path: provider.String(), Name: exportName}},
		},
	}
	for _, claim := range claims {
		binding.Spec.PermissionClaims = append(binding.Spec.PermissionClaims, apisv1alpha2.AcceptablePermissionClaim{
			ScopedPermissionClaim: claim,
			State:                 apisv1alpha2.ClaimAccepted,
		})
	}
	bindings := client.Cluster(consumer).ApisV1alpha2().APIBindings()
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := bindings.Create(t.Context(), binding, metav1.CreateOptions{})
		return err == nil, fmt.Sprintf("error creating APIBinding: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
		return bindings.Get(t.Context(), bindingName, metav1.GetOptions{})
	}, kcptestinghelpers.Is(apisv1alpha2.PermissionClaimsApplied))
}

// TestServiceAccountTokenClaimSeveralBindings validates that a token can only be minted for a ServiceAccount
// the APIBinding granting the token creation selects.
func TestServiceAccountTokenClaimSeveralBindings(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)
	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumer := logicalcluster.Name(consumerWorkspace.Spec.Cluster)

	mintable := map[string]string{"mintable": "yes"}
	for name, labels := range map[string]map[string]string{"selected": mintable, "unselected": nil} {
		_, err := kubeClusterClient.Cluster(consumerPath).CoreV1().ServiceAccounts("default").Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}

	list := apisv1alpha2.PermissionClaim{GroupResource: apisv1alpha2.GroupResource{Resource: "serviceaccounts"}, Verbs: []string{"list"}}
	mint := apisv1alpha2.PermissionClaim{GroupResource: apisv1alpha2.GroupResource{Resource: "serviceaccounts/token"}, Verbs: []string{"create"}}
	_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "tokens"},
		Spec:       apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{list, mint}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	all := apisv1alpha2.PermissionClaimSelector{MatchAll: true}
	bindClaims(t, kcpClusterClient, consumerPath, providerPath, "tokens", "mint-selected",
		apisv1alpha2.ScopedPermissionClaim{
			PermissionClaim: list,
			Selector:        apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: mintable}},
		},
		apisv1alpha2.ScopedPermissionClaim{PermissionClaim: mint, Selector: all},
	)

	vwCfg := rest.CopyConfig(cfg)
	vwCfg.Host = vwURL(t, kcpClusterClient, cfg, providerPath, "tokens", consumerWorkspace, consumerPath)
	vwClient, err := kcpkubernetesclientset.NewForConfig(vwCfg)
	require.NoError(t, err)
	serviceAccounts := vwClient.Cluster(consumer.Path()).CoreV1().ServiceAccounts("default")
	createToken := func(name string) error {
		_, err := serviceAccounts.CreateToken(t.Context(), name, &authenticationv1.TokenRequest{}, metav1.CreateOptions{})
		return err
	}

	kcptestinghelpers.Eventually(t, func() (bool, string) {
		err := createToken("selected")
		return err == nil, fmt.Sprintf("error: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	err = createToken("unselected")
	require.True(t, apierrors.IsNotFound(err), "expected not found, got: %v", err)

	t.Logf("Another APIBinding only granting to list all ServiceAccounts")
	bindClaims(t, kcpClusterClient, consumerPath, providerPath, "tokens", "list-all", apisv1alpha2.ScopedPermissionClaim{PermissionClaim: list, Selector: all})
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		found, err := serviceAccounts.List(t.Context(), metav1.ListOptions{})
		if err != nil {
			return false, err.Error()
		}
		return slices.ContainsFunc(found.Items, func(sa corev1.ServiceAccount) bool { return sa.Name == "unselected" }), fmt.Sprintf("%d listed", len(found.Items))
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	err = createToken("unselected")
	require.True(t, apierrors.IsNotFound(err), "list must not allow to mint a token: %v", err)
	require.NoError(t, createToken("selected"))
}

// TestServiceAccountTokenClaimReplacedAccount validates that a token is only minted for the ServiceAccount the virtual workspace checked the claims for, not for another one that took its name in the meantime.
func TestServiceAccountTokenClaimReplacedAccount(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)
	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumer := logicalcluster.Name(consumerWorkspace.Spec.Cluster)
	consumerServiceAccounts := kubeClusterClient.Cluster(consumerPath).CoreV1().ServiceAccounts("default")

	mintable := map[string]string{"mintable": "yes"}
	for _, name := range []string{"replaced", "eligible"} {
		_, err := consumerServiceAccounts.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: mintable}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}

	list := apisv1alpha2.PermissionClaim{GroupResource: apisv1alpha2.GroupResource{Resource: "serviceaccounts"}, Verbs: []string{"list"}}
	mint := apisv1alpha2.PermissionClaim{GroupResource: apisv1alpha2.GroupResource{Resource: "serviceaccounts/token"}, Verbs: []string{"create"}}
	_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "tokens"},
		Spec:       apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{list, mint}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	bindClaims(t, kcpClusterClient, consumerPath, providerPath, "tokens", "tokens",
		apisv1alpha2.ScopedPermissionClaim{
			PermissionClaim: list,
			Selector:        apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: mintable}},
		},
		apisv1alpha2.ScopedPermissionClaim{PermissionClaim: mint, Selector: apisv1alpha2.PermissionClaimSelector{MatchAll: true}},
	)

	t.Logf("A webhook in the consumer holds the token request back once the virtual workspace forwarded it")
	scheme := runtime.NewScheme()
	require.NoError(t, admissionv1.AddToScheme(scheme))
	require.NoError(t, authenticationv1.AddToScheme(scheme))
	var hold atomic.Bool
	held, release := make(chan struct{}), make(chan struct{})
	releaseHeld := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseHeld)
	webhook := webhookserver.AdmissionWebhookServer{
		ResponseFn: func(_ runtime.Object, review *admissionv1.AdmissionReview) (*admissionv1.AdmissionResponse, error) {
			if review.Request.Name == "replaced" && hold.CompareAndSwap(true, false) {
				close(held)
				<-release
			}
			return &admissionv1.AdmissionResponse{Allowed: true}, nil
		},
		ObjectGVK:    authenticationv1.SchemeGroupVersion.WithKind("TokenRequest"),
		Deserializer: serializer.NewCodecFactory(scheme).UniversalDeserializer(),
	}
	port, err := kcptestingserver.GetFreePort(t)
	require.NoError(t, err)
	certDir := filepath.Dir(server.KubeconfigPath())
	webhook.StartTLS(t, filepath.Join(certDir, "apiserver.crt"), filepath.Join(certDir, "apiserver.key"), cfg.Host, port)
	webhookURL := webhook.GetURL()
	_, err = kubeClusterClient.Cluster(consumerPath).AdmissionregistrationV1().MutatingWebhookConfigurations().Create(t.Context(), &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "hold-token-requests"},
		Webhooks: []admissionregistrationv1.MutatingWebhook{{
			Name: "hold-token-requests.kcp.io",
			ClientConfig: admissionregistrationv1.WebhookClientConfig{
				URL:      &webhookURL,
				CABundle: cfg.CAData,
			},
			Rules: []admissionregistrationv1.RuleWithOperations{{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"serviceaccounts/token"},
				},
			}},
			SideEffects:             ptr.To(admissionregistrationv1.SideEffectClassNone),
			TimeoutSeconds:          ptr.To[int32](30),
			AdmissionReviewVersions: []string{"v1"},
		}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	vwCfg := rest.CopyConfig(cfg)
	vwCfg.Host = vwURL(t, kcpClusterClient, cfg, providerPath, "tokens", consumerWorkspace, consumerPath)
	vwClient, err := kcpkubernetesclientset.NewForConfig(vwCfg)
	require.NoError(t, err)
	createToken := func(name string) error {
		_, err := vwClient.Cluster(consumer.Path()).CoreV1().ServiceAccounts("default").CreateToken(t.Context(), name, &authenticationv1.TokenRequest{}, metav1.CreateOptions{})
		return err
	}
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		err := createToken("eligible")
		return err == nil && webhook.Calls() > 0, fmt.Sprintf("webhook calls: %d, error: %v", webhook.Calls(), err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	t.Logf("A token request naming a UID is only served for the ServiceAccount with that UID")
	eligible, err := consumerServiceAccounts.Get(t.Context(), "eligible", metav1.GetOptions{})
	require.NoError(t, err)
	createTokenFor := func(uid types.UID) error {
		_, err := vwClient.Cluster(consumer.Path()).CoreV1().ServiceAccounts("default").CreateToken(t.Context(), "eligible", &authenticationv1.TokenRequest{ObjectMeta: metav1.ObjectMeta{UID: uid}}, metav1.CreateOptions{})
		return err
	}
	require.NoError(t, createTokenFor(eligible.UID))
	err = createTokenFor("another-uid")
	require.True(t, apierrors.IsConflict(err), "the token must not be minted for another UID than the request names: %v", err)

	t.Logf("A token request for the selected ServiceAccount is pending in the consumer")
	hold.Store(true)
	pending := make(chan error, 1)
	go func() { pending <- createToken("replaced") }()
	select {
	case <-held:
	case err := <-pending:
		require.FailNow(t, "the token request was not held back", "error: %v", err)
	case <-time.After(wait.ForeverTestTimeout):
		require.FailNow(t, "the token request did not reach the consumer")
	}

	t.Logf("The consumer replaces the ServiceAccount with one the claim does not select")
	require.NoError(t, consumerServiceAccounts.Delete(t.Context(), "replaced", metav1.DeleteOptions{}))
	_, err = consumerServiceAccounts.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "replaced"}}, metav1.CreateOptions{})
	require.NoError(t, err)

	releaseHeld()
	err = <-pending
	require.True(t, apierrors.IsConflict(err), "the token must not be minted for the ServiceAccount that took the name: %v", err)
	require.NoError(t, createToken("eligible"), "tokens of other selected ServiceAccounts are still minted")
}

func TestClaimedObjectReplacedWhileRequestPending(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)
	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerConfigMaps := kubeClusterClient.Cluster(consumerPath).CoreV1().ConfigMaps("default")

	selected := map[string]string{"claimed": "yes"}
	claim := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{
			Resource: "configmaps",
		},
		Verbs: []string{"get", "update", "delete"},
	}
	_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "configmaps"},
		Spec:       apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{claim}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	bindClaims(t, kcpClusterClient, consumerPath, providerPath, "configmaps", "configmaps", apisv1alpha2.ScopedPermissionClaim{
		PermissionClaim: claim,
		Selector:        apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: selected}},
	})
	for _, name := range []string{"updated", "deleted"} {
		_, err := consumerConfigMaps.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: selected}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}

	t.Logf("A webhook in the consumer holds a request back once the virtual workspace forwarded it")
	type gate struct {
		name           string
		held, released chan struct{}
	}
	var hold atomic.Pointer[gate]
	scheme := runtime.NewScheme()
	require.NoError(t, admissionv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	webhook := webhookserver.AdmissionWebhookServer{
		ResponseFn: func(_ runtime.Object, review *admissionv1.AdmissionReview) (*admissionv1.AdmissionResponse, error) {
			if g := hold.Load(); g != nil && review.Request.Name == g.name && hold.CompareAndSwap(g, nil) {
				close(g.held)
				<-g.released
			}
			return &admissionv1.AdmissionResponse{Allowed: true}, nil
		},
		ObjectGVK:    corev1.SchemeGroupVersion.WithKind("ConfigMap"),
		Deserializer: serializer.NewCodecFactory(scheme).UniversalDeserializer(),
	}
	port, err := kcptestingserver.GetFreePort(t)
	require.NoError(t, err)
	certDir := filepath.Dir(server.KubeconfigPath())
	webhook.StartTLS(t, filepath.Join(certDir, "apiserver.crt"), filepath.Join(certDir, "apiserver.key"), cfg.Host, port)
	webhookURL := webhook.GetURL()
	_, err = kubeClusterClient.Cluster(consumerPath).AdmissionregistrationV1().ValidatingWebhookConfigurations().Create(t.Context(), &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "hold-configmaps"},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{{
			Name: "hold-configmaps.kcp.io",
			ClientConfig: admissionregistrationv1.WebhookClientConfig{
				URL:      &webhookURL,
				CABundle: cfg.CAData,
			},
			Rules: []admissionregistrationv1.RuleWithOperations{{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update, admissionregistrationv1.Delete},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"configmaps"},
				},
			}},
			ObjectSelector:          &metav1.LabelSelector{MatchLabels: selected},
			SideEffects:             ptr.To(admissionregistrationv1.SideEffectClassNone),
			TimeoutSeconds:          ptr.To[int32](30),
			AdmissionReviewVersions: []string{"v1"},
		}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	vwCfg := rest.CopyConfig(cfg)
	vwCfg.Host = vwURL(t, kcpClusterClient, cfg, providerPath, "configmaps", consumerWorkspace, consumerPath)
	vwClient, err := kcpkubernetesclientset.NewForConfig(vwCfg)
	require.NoError(t, err)
	vwConfigMaps := vwClient.Cluster(logicalcluster.Name(consumerWorkspace.Spec.Cluster).Path()).CoreV1().ConfigMaps("default")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		// an update the webhook sees shows that both the virtual workspace and the webhook are in place
		_, err := vwConfigMaps.Update(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "updated", Labels: selected}}, metav1.UpdateOptions{})
		return err == nil && webhook.Calls() > 0, fmt.Sprintf("webhook calls: %d, error: %v", webhook.Calls(), err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	// replacedDuring returns the result of request after the consumer replaced the object
	// with one the claim does not select, while the request was pending in the consumer.
	replacedDuring := func(name string, request func() error) error {
		g := &gate{name: name, held: make(chan struct{}), released: make(chan struct{})}
		release := sync.OnceFunc(func() { close(g.released) })
		t.Cleanup(release)
		hold.Store(g)

		result := make(chan error, 1)
		go func() { result <- request() }()
		select {
		case <-g.held:
		case err := <-result:
			require.FailNow(t, "the request was not held back", "error: %v", err)
		case <-time.After(wait.ForeverTestTimeout):
			require.FailNow(t, "the request did not reach the consumer")
		}

		require.NoError(t, consumerConfigMaps.Delete(t.Context(), name, metav1.DeleteOptions{}))
		_, err := consumerConfigMaps.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: map[string]string{"replacement": "yes"}}, metav1.CreateOptions{})
		require.NoError(t, err)
		release()
		return <-result
	}

	t.Logf("An update without resource version is pending while the object is replaced")
	err = replacedDuring("updated", func() error {
		_, err := vwConfigMaps.Update(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "updated", Labels: selected}, Data: map[string]string{"provider": "yes"}}, metav1.UpdateOptions{})
		return err
	})
	require.True(t, apierrors.IsConflict(err), "the object that took the name must not be updated: %v", err)
	replacement, err := consumerConfigMaps.Get(t.Context(), "updated", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"replacement": "yes"}, replacement.Data, "the object that took the name must not be updated")

	t.Logf("A delete is pending while the object is replaced")
	err = replacedDuring("deleted", func() error {
		return vwConfigMaps.Delete(t.Context(), "deleted", metav1.DeleteOptions{})
	})
	require.True(t, apierrors.IsConflict(err), "the object that took the name must not be deleted: %v", err)
	_, err = consumerConfigMaps.Get(t.Context(), "deleted", metav1.GetOptions{})
	require.NoError(t, err, "the object that took the name must not be deleted")
}

// TestMaximalPermissionPolicyClaimChangedIdentity validates that the maximal permission policy of an identity
// keeps deciding who lists its objects while the virtual workspace still serves a claim the APIExport changed away from.
func TestMaximalPermissionPolicyClaimChangedIdentity(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)
	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)
	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	// exports of one APIResourceSchema would share the storage on a shard
	providerPaths := map[string]logicalcluster.Path{}
	for _, name := range []string{"a", "b"} {
		providerPaths[name], _ = kcptesting.NewWorkspaceFixture(t, server, orgPath)
	}
	claimerPath, claimerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	otherConsumerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)

	const claimerUser = "user-1"
	framework.AdmitWorkspaceAccess(t.Context(), t, kubeClusterClient, orgPath, []string{claimerUser}, nil, false)
	framework.AdmitWorkspaceAccess(t.Context(), t, kubeClusterClient, claimerPath, []string{claimerUser}, nil, true)
	claimerCfg := framework.StaticTokenUserConfig(claimerUser, rest.CopyConfig(cfg))
	claimerKcpClient, err := kcpclientset.NewForConfig(claimerCfg)
	require.NoError(t, err)

	t.Logf("Identity a has a maximal permission policy that only allows the admin, identity b has none")
	_, err = kubeClusterClient.Cluster(providerPaths["a"]).RbacV1().ClusterRoles().Create(t.Context(), &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "admin-maximal-permission-policy"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{"wildwest.dev"}, Resources: []string{"cowboys"}, Verbs: []string{"*"}}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = kubeClusterClient.Cluster(providerPaths["a"]).RbacV1().ClusterRoleBindings().Create(t.Context(), &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "admin-maximal-permission-policy"},
		Subjects:   []rbacv1.Subject{{Kind: "User", Name: apisv1alpha1.MaximalPermissionPolicyRBACUserGroupPrefix + "kcp-admin"}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.SchemeGroupVersion.Group, Kind: "ClusterRole", Name: "admin-maximal-permission-policy"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	policies := map[string]*apisv1alpha2.MaximalPermissionPolicy{
		"a": {Local: &apisv1alpha2.LocalAPIExportPolicy{}},
		"b": nil,
	}
	claims := map[string]apisv1alpha2.PermissionClaim{}
	for name, policy := range policies {
		providerPath := providerPaths[name]
		mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(kcpClusterClient.Cluster(providerPath).Discovery()))
		require.NoError(t, helpers.CreateResourceFromFS(t.Context(), dynamicClusterClient.Cluster(providerPath), mapper, nil, "apiresourceschema_cowboys.yaml", testFiles))
		providerExports := kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports()
		_, err := providerExports.Create(t.Context(), &apisv1alpha2.APIExport{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: apisv1alpha2.APIExportSpec{
				Resources: []apisv1alpha2.ResourceSchema{{
					Name:    "cowboys",
					Group:   "wildwest.dev",
					Schema:  "today.cowboys.wildwest.dev",
					Storage: apisv1alpha2.ResourceSchemaStorage{CRD: &apisv1alpha2.ResourceSchemaStorageCRD{}},
				}},
				MaximalPermissionPolicy: policy,
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
			export, err := providerExports.Get(t.Context(), name, metav1.GetOptions{})
			if err == nil {
				claims[name] = apisv1alpha2.PermissionClaim{
					GroupResource: apisv1alpha2.GroupResource{Group: "wildwest.dev", Resource: "cowboys"},
					IdentityHash:  export.Status.IdentityHash,
					Verbs:         []string{"list"},
				}
			}
			return export, err
		}, kcptestinghelpers.Is(apisv1alpha2.APIExportIdentityValid))
	}
	all := func(claim apisv1alpha2.PermissionClaim) apisv1alpha2.ScopedPermissionClaim {
		return apisv1alpha2.ScopedPermissionClaim{PermissionClaim: claim, Selector: apisv1alpha2.PermissionClaimSelector{MatchAll: true}}
	}

	t.Logf("The claimer claims identity a, the consumer has an object of it and accepts the claim")
	claimerExports := claimerKcpClient.Cluster(claimerPath).ApisV1alpha2().APIExports()
	_, err = claimerExports.Create(t.Context(), &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "claimer"},
		Spec:       apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{claims["a"]}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	bindClaims(t, kcpClusterClient, consumerPath, providerPaths["a"], "a", "a")
	bindClaims(t, kcpClusterClient, consumerPath, claimerPath, "claimer", "claimer", all(claims["a"]), all(claims["b"]))
	// identity b has to be bound somewhere to be listed across logical clusters
	bindClaims(t, kcpClusterClient, otherConsumerPath, providerPaths["b"], "b", "b")
	cowboys := schema.GroupVersionResource{Group: "wildwest.dev", Version: "v1alpha1", Resource: "cowboys"}
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := dynamicClusterClient.Cluster(consumerPath).Resource(cowboys).Namespace("default").Create(t.Context(), &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "wildwest.dev/v1alpha1",
			"kind":       "Cowboy",
			"metadata":   map[string]any{"name": "woody"},
		}}, metav1.CreateOptions{})
		return err == nil || apierrors.IsAlreadyExists(err), fmt.Sprintf("error: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)

	vwHost := vwURL(t, kcpClusterClient, cfg, claimerPath, "claimer", consumerWorkspace, consumerPath)
	vwCowboys := func(userCfg *rest.Config) dynamic.ResourceInterface {
		vwCfg := rest.CopyConfig(userCfg)
		vwCfg.Host = vwHost
		vwClient, err := kcpdynamic.NewForConfig(vwCfg)
		require.NoError(t, err)
		return vwClient.Cluster(logicalcluster.Wildcard).Resource(cowboys)
	}
	adminCowboys, claimerCowboys := vwCowboys(cfg), vwCowboys(claimerCfg)
	t.Logf("The object is served to an admin, but not to the claimer the policy of identity a denies")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		list, err := adminCowboys.List(t.Context(), metav1.ListOptions{})
		if err != nil {
			return false, err.Error()
		}
		return len(list.Items) == 1, fmt.Sprintf("%d listed", len(list.Items))
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	_, err = claimerCowboys.List(t.Context(), metav1.ListOptions{})
	require.True(t, apierrors.IsForbidden(err), "the maximal permission policy of identity a must deny the claimer: %v", err)

	t.Logf("The claimer changes its claim to identity b and lists until the virtual workspace caught up")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		export, err := claimerExports.Get(t.Context(), "claimer", metav1.GetOptions{})
		require.NoError(t, err)
		export.Spec.PermissionClaims = []apisv1alpha2.PermissionClaim{claims["b"]}
		_, err = claimerExports.Update(t.Context(), export, metav1.UpdateOptions{})
		return err == nil, fmt.Sprintf("error: %v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
	// no pause between the requests, the virtual workspace serves the former claim only for a moment
	deadline := time.Now().Add(wait.ForeverTestTimeout)
	for {
		list, err := claimerCowboys.List(t.Context(), metav1.ListOptions{})
		if err == nil {
			require.Empty(t, list.Items, "objects of identity a must not be served to the claimer its policy denies")
			break
		}
		require.True(t, time.Now().Before(deadline), "the virtual workspace did not serve the claim for identity b: %v", err)
	}

	t.Logf("The object of identity a loses the label of the claim, and is not labeled for the claim of identity b")
	claimKey, _, err := permissionclaims.ToLabelKeyAndValue(logicalcluster.Name(claimerWorkspace.Spec.Cluster), "claimer", claims["b"])
	require.NoError(t, err)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		woody, err := dynamicClusterClient.Cluster(consumerPath).Resource(cowboys).Namespace("default").Get(t.Context(), "woody", metav1.GetOptions{})
		require.NoError(t, err)
		_, labeled := woody.GetLabels()[claimKey]
		return !labeled, fmt.Sprintf("labels: %v", woody.GetLabels())
	}, wait.ForeverTestTimeout, 100*time.Millisecond)
}

// TestPermissionClaimIdentities validates that a permission claim only grants access to the identity it names.
func TestPermissionClaimIdentities(t *testing.T) {
	t.Parallel()
	framework.Suite(t, framework.ParallelSuite)

	server := kcptesting.SharedKcpServer(t)
	cfg := server.BaseConfig(t)
	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)

	t.Logf("Two APIExports of the same APIResourceSchema have different identities")
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(kcpClusterClient.Cluster(providerPath).Discovery()))
	require.NoError(t, helpers.CreateResourceFromFS(t.Context(), dynamicClusterClient.Cluster(providerPath), mapper, nil, "apiresourceschema_cowboys.yaml", testFiles))
	identities := map[string]string{}
	for _, name := range []string{"a", "b"} {
		_, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), &apisv1alpha2.APIExport{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: apisv1alpha2.APIExportSpec{Resources: []apisv1alpha2.ResourceSchema{{
				Name:    "cowboys",
				Group:   "wildwest.dev",
				Schema:  "today.cowboys.wildwest.dev",
				Storage: apisv1alpha2.ResourceSchemaStorage{CRD: &apisv1alpha2.ResourceSchemaStorageCRD{}},
			}}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		kcptestinghelpers.EventuallyCondition(t, func() (conditions.Getter, error) {
			export, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Get(t.Context(), name, metav1.GetOptions{})
			if err == nil {
				identities[name] = export.Status.IdentityHash
			}
			return export, err
		}, kcptestinghelpers.Is(apisv1alpha2.APIExportIdentityValid))
	}
	require.NotEqual(t, identities["a"], identities["b"])

	cowboys := schema.GroupVersionResource{Group: "wildwest.dev", Version: "v1alpha1", Resource: "cowboys"}
	claimFor := func(resource, identity string, verbs ...string) apisv1alpha2.PermissionClaim {
		return apisv1alpha2.PermissionClaim{
			GroupResource: apisv1alpha2.GroupResource{Group: "wildwest.dev", Resource: resource},
			IdentityHash:  identities[identity],
			Verbs:         verbs,
		}
	}
	accepted := func(claim apisv1alpha2.PermissionClaim) apisv1alpha2.ScopedPermissionClaim {
		return apisv1alpha2.ScopedPermissionClaim{PermissionClaim: claim, Selector: apisv1alpha2.PermissionClaimSelector{MatchAll: true}}
	}
	cowboy := func(name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "wildwest.dev/v1alpha1",
			"kind":       "Cowboy",
			"metadata":   map[string]any{"name": name},
		}}
	}

	t.Run("status of another identity", func(t *testing.T) {
		t.Parallel()

		claimerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
		consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
		consumerCowboys := dynamicClusterClient.Cluster(consumerPath).Resource(cowboys).Namespace("default")

		readA, updateStatusB := claimFor("cowboys", "a", "get"), claimFor("cowboys/status", "b", "update")
		_, err := kcpClusterClient.Cluster(claimerPath).ApisV1alpha2().APIExports().Create(t.Context(), &apisv1alpha2.APIExport{
			ObjectMeta: metav1.ObjectMeta{Name: "claimer"},
			Spec:       apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{readA, updateStatusB}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		bindClaims(t, kcpClusterClient, consumerPath, providerPath, "a", "a")
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := consumerCowboys.Create(t.Context(), cowboy("woody"), metav1.CreateOptions{})
			return err == nil, fmt.Sprintf("error: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)
		bindClaims(t, kcpClusterClient, consumerPath, claimerPath, "claimer", "claimer", accepted(readA), accepted(updateStatusB))

		vwCowboys := vwCowboysClient(t, cfg, kcpClusterClient, consumerWorkspace, claimerPath, "claimer", cowboys)
		var read *unstructured.Unstructured
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			var err error
			read, err = vwCowboys.Get(t.Context(), "woody", metav1.GetOptions{})
			return err == nil, fmt.Sprintf("error: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)
		require.NoError(t, unstructured.SetNestedField(read.Object, "changed", "status", "result"))
		_, err = vwCowboys.Update(t.Context(), read, metav1.UpdateOptions{}, "status")
		require.True(t, apierrors.IsForbidden(err), "claim for the status of identity b must not grant writes to identity a: %v", err)
	})

	t.Run("claim changed to another identity", func(t *testing.T) {
		t.Parallel()

		claimerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
		consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
		consumerCowboys := dynamicClusterClient.Cluster(consumerPath).Resource(cowboys).Namespace("default")
		exports := kcpClusterClient.Cluster(claimerPath).ApisV1alpha2().APIExports()
		bindings := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings()

		claimA, claimB := claimFor("cowboys", "a", "get", "create"), claimFor("cowboys", "b", "get", "create")
		configMaps := apisv1alpha2.PermissionClaim{GroupResource: apisv1alpha2.GroupResource{Resource: "configmaps"}, Verbs: []string{"list"}}
		_, err := exports.Create(t.Context(), &apisv1alpha2.APIExport{
			ObjectMeta: metav1.ObjectMeta{Name: "claimer"},
			Spec:       apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{claimA}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		bindClaims(t, kcpClusterClient, consumerPath, providerPath, "a", "a")
		bindClaims(t, kcpClusterClient, consumerPath, claimerPath, "claimer", "claimer", accepted(claimA))
		vwCowboys := vwCowboysClient(t, cfg, kcpClusterClient, consumerWorkspace, claimerPath, "claimer", cowboys)
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := vwCowboys.Create(t.Context(), cowboy("granted"), metav1.CreateOptions{})
			return err == nil, fmt.Sprintf("error: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)

		t.Logf("The claim changes to identity b, a new claim shows when the virtual workspace caught up")
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			export, err := exports.Get(t.Context(), "claimer", metav1.GetOptions{})
			require.NoError(t, err)
			export.Spec.PermissionClaims = []apisv1alpha2.PermissionClaim{claimB, configMaps}
			_, err = exports.Update(t.Context(), export, metav1.UpdateOptions{})
			return err == nil, fmt.Sprintf("error: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			binding, err := bindings.Get(t.Context(), "claimer", metav1.GetOptions{})
			require.NoError(t, err)
			binding.Spec.PermissionClaims = nil
			for _, claim := range []apisv1alpha2.PermissionClaim{claimB, configMaps} {
				binding.Spec.PermissionClaims = append(binding.Spec.PermissionClaims, apisv1alpha2.AcceptablePermissionClaim{
					ScopedPermissionClaim: accepted(claim),
					State:                 apisv1alpha2.ClaimAccepted,
				})
			}
			_, err = bindings.Update(t.Context(), binding, metav1.UpdateOptions{})
			return err == nil, fmt.Sprintf("error: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)
		vwConfigMaps := vwCowboysClient(t, cfg, kcpClusterClient, consumerWorkspace, claimerPath, "claimer", corev1.SchemeGroupVersion.WithResource("configmaps"))
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := vwConfigMaps.List(t.Context(), metav1.ListOptions{})
			return err == nil, fmt.Sprintf("error: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)

		_, err = vwCowboys.Create(t.Context(), cowboy("leaked"), metav1.CreateOptions{})
		require.Error(t, err, "identity b is not bound in the consumer")
		_, err = consumerCowboys.Get(t.Context(), "leaked", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "claim for identity b must not write to identity a: %v", err)
	})

	// Validate that a create dispatched to the storage of identity a is not granted by the claim for identity b the export changes to while the request body is pending.
	t.Run("claim changed to another identity while a create is pending", func(t *testing.T) {
		t.Parallel()

		claimerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
		consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
		consumerCowboys := dynamicClusterClient.Cluster(consumerPath).Resource(cowboys).Namespace("default")
		exports := kcpClusterClient.Cluster(claimerPath).ApisV1alpha2().APIExports()
		bindings := kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings()

		claimA, claimB := claimFor("cowboys", "a", "get", "create"), claimFor("cowboys", "b", "get", "create")
		configMaps := apisv1alpha2.PermissionClaim{GroupResource: apisv1alpha2.GroupResource{Resource: "configmaps"}, Verbs: []string{"list"}}
		scopedA := apisv1alpha2.ScopedPermissionClaim{
			PermissionClaim: claimA,
			Selector:        apisv1alpha2.PermissionClaimSelector{LabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"scope": "a"}}},
		}
		_, err := exports.Create(t.Context(), &apisv1alpha2.APIExport{
			ObjectMeta: metav1.ObjectMeta{Name: "claimer"},
			Spec:       apisv1alpha2.APIExportSpec{PermissionClaims: []apisv1alpha2.PermissionClaim{claimA}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		bindClaims(t, kcpClusterClient, consumerPath, providerPath, "a", "a")
		bindClaims(t, kcpClusterClient, consumerPath, claimerPath, "claimer", "claimer", scopedA)
		vwCowboys := vwCowboysClient(t, cfg, kcpClusterClient, consumerWorkspace, claimerPath, "claimer", cowboys)
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := vwCowboys.Create(t.Context(), cowboy("granted"), metav1.CreateOptions{})
			return err == nil, fmt.Sprintf("error: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)

		t.Logf("A create is dispatched to identity a, its body is held back")
		vwCfg := rest.CopyConfig(cfg)
		vwCfg.Host = vwURL(t, kcpClusterClient, cfg, claimerPath, "claimer", consumerWorkspace, consumerPath)
		httpClient, err := rest.HTTPClientFor(vwCfg)
		require.NoError(t, err)
		pending := cowboy("pending")
		pending.SetLabels(map[string]string{"scope": "b"})
		payload, err := pending.MarshalJSON()
		require.NoError(t, err)
		body, bodyWriter := io.Pipe()
		t.Cleanup(func() { _ = bodyWriter.Close() })
		// the server asks for the body once the request reached the storage of the API
		dispatched := make(chan struct{})
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{Got100Continue: sync.OnceFunc(func() { close(dispatched) })})
		url := fmt.Sprintf("%s/clusters/%s/apis/wildwest.dev/v1alpha1/namespaces/default/cowboys", vwCfg.Host, consumerWorkspace.Spec.Cluster)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Expect", "100-continue")
		var (
			resp    *http.Response
			respErr error
		)
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			resp, respErr = httpClient.Do(req) //nolint:bodyclose // the body is being closed.
		}()
		select {
		case <-dispatched:
		case <-answered:
			require.FailNow(t, "the create was answered without its body", "error: %v", respErr)
		case <-time.After(wait.ForeverTestTimeout):
			require.FailNow(t, "the create was not dispatched")
		}

		t.Logf("The claim changes to identity b, granted for all objects, a new claim shows when the virtual workspace caught up")
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			export, err := exports.Get(t.Context(), "claimer", metav1.GetOptions{})
			require.NoError(t, err)
			export.Spec.PermissionClaims = []apisv1alpha2.PermissionClaim{claimB, configMaps}
			_, err = exports.Update(t.Context(), export, metav1.UpdateOptions{})
			return err == nil, fmt.Sprintf("error: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			binding, err := bindings.Get(t.Context(), "claimer", metav1.GetOptions{})
			require.NoError(t, err)
			binding.Spec.PermissionClaims = nil
			for _, claim := range []apisv1alpha2.ScopedPermissionClaim{scopedA, accepted(claimB), accepted(configMaps)} {
				binding.Spec.PermissionClaims = append(binding.Spec.PermissionClaims, apisv1alpha2.AcceptablePermissionClaim{
					ScopedPermissionClaim: claim,
					State:                 apisv1alpha2.ClaimAccepted,
				})
			}
			_, err = bindings.Update(t.Context(), binding, metav1.UpdateOptions{})
			return err == nil, fmt.Sprintf("error: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)
		vwConfigMaps := vwCowboysClient(t, cfg, kcpClusterClient, consumerWorkspace, claimerPath, "claimer", corev1.SchemeGroupVersion.WithResource("configmaps"))
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := vwConfigMaps.List(t.Context(), metav1.ListOptions{})
			return err == nil, fmt.Sprintf("error: %v", err)
		}, wait.ForeverTestTimeout, 100*time.Millisecond)

		_, err = bodyWriter.Write(payload)
		require.NoError(t, err)
		require.NoError(t, bodyWriter.Close())
		<-answered
		require.NoError(t, respErr)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusForbidden, resp.StatusCode, "the claim for identity a does not select the object")
		_, err = consumerCowboys.Get(t.Context(), "pending", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "claim for identity b must not write to identity a: %v", err)
	})
}
