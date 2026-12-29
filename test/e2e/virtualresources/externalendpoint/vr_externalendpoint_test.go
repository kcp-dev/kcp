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

// Package externalendpoint covers a virtual resource served by a virtual
// workspace that is not kcp's: a server a provider runs, named by an endpoint
// slice of a kind the provider defines.
//
// Such an endpoint is wherever the provider says it is, so what the shard
// presents there is all the provider gets. The tests hold the shard to that:
// the request arrives with who it is from and with nothing that authenticates
// to kcp, the shard is known by its client certificate, and the provider
// decides about the caller by asking kcp, as itself, with a
// SubjectAccessReview.
package externalendpoint

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	kcpapiextensionsclientset "github.com/kcp-dev/client-go/apiextensions/client"
	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	kcpkubernetesclientset "github.com/kcp-dev/client-go/kubernetes"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"
	kcptestingserver "github.com/kcp-dev/sdk/testing/server"

	"github.com/kcp-dev/kcp/test/e2e/fixtures/wildwest"
	wildwestv1alpha1 "github.com/kcp-dev/kcp/test/e2e/fixtures/wildwest/apis/wildwest/v1alpha1"
	"github.com/kcp-dev/kcp/test/e2e/framework"
)

const (
	// shardClientName is the common name of the certificate the shard
	// presents at a provider's endpoint.
	shardClientName = "kcp-virtual-resources"

	// rideVerb is a verb only the provider knows: kcp authorizes the request
	// it forwards (list), and the provider asks about this one on top.
	rideVerb = "ride"

	cowboysResource = "cowboys"
	sliceGroup      = "endpoints.example.dev"
	sliceName       = "cowboys"
)

var (
	cowboysGVR = wildwestv1alpha1.SchemeGroupVersion.WithResource(cowboysResource)
	slicesGVR  = schema.GroupVersionResource{Group: sliceGroup, Version: "v1", Resource: "endpointslices"}
)

// TestExternalVirtualWorkspace is a provider that serves a resource from a
// server of its own, and a consumer whose users read that resource through
// kcp.
//
//nolint:paralleltest // the subtests move one endpoint between servers and read what they saw, in order.
func TestExternalVirtualWorkspace(t *testing.T) {
	t.Parallel()
	framework.Suite(t, "control-plane")

	pki := newPKI(t)
	server := kcptesting.PrivateKcpServer(t, kcptestingserver.WithCustomArguments(
		"--token-auth-file", framework.DefaultTokenAuthFile,
		"--feature-gates=WorkspaceMounts=true,CacheAPIs=true,WorkspaceAuthentication=true,LogicalClusterMigration=true",
		// What the shard is to a provider's endpoint: a client certificate,
		// and the CA it verifies the endpoint against.
		"--virtual-resource-endpoint-client-cert-file="+pki.clientCertFile,
		"--virtual-resource-endpoint-client-key-file="+pki.clientKeyFile,
		"--virtual-resource-endpoint-ca-file="+pki.caFile,
	))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cfg := server.BaseConfig(t)
	kcpClusterClient, err := kcpclientset.NewForConfig(cfg)
	require.NoError(t, err)
	kubeClusterClient, err := kcpkubernetesclientset.NewForConfig(cfg)
	require.NoError(t, err)
	apiExtensionsClusterClient, err := kcpapiextensionsclientset.NewForConfig(cfg)
	require.NoError(t, err)
	dynamicClusterClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err)

	orgPath, _ := kcptesting.NewWorkspaceFixture(t, server, core.RootCluster.Path(), kcptesting.WithType(core.RootCluster.Path(), "organization"))
	providerPath, _ := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerPath, consumerWorkspace := kcptesting.NewWorkspaceFixture(t, server, orgPath)
	consumerCluster := logicalcluster.Name(consumerWorkspace.Spec.Cluster)

	//
	// The provider's server. It serves over plain http and over TLS; which
	// one kcp is sent to is what the endpoint slice says. kcp only forwards
	// over TLS: a request names its caller.
	//

	external := &externalVirtualWorkspace{t: t, pki: pki}
	plain := httptest.NewServer(external)
	t.Cleanup(plain.Close)
	secure := httptest.NewUnstartedServer(external)
	secure.TLS = &tls.Config{
		Certificates: []tls.Certificate{pki.serving},
		// Asked for, not required: what a certificate is worth is the
		// handler's to say, as it is a real provider's.
		ClientAuth: tls.RequestClientCert,
		MinVersion: tls.VersionTLS12,
	}
	secure.StartTLS()
	t.Cleanup(secure.Close)

	//
	// The provider: the kind of its endpoint slice, the slice, the API it
	// exports from there, and the identity its server asks kcp as.
	//

	t.Logf("Creating the provider's endpoint slice kind and slice in %q", providerPath)
	_, err = apiExtensionsClusterClient.Cluster(providerPath).ApiextensionsV1().CustomResourceDefinitions().Create(ctx, endpointSliceCRD(), metav1.CreateOptions{})
	require.NoError(t, err)
	slices := dynamicClusterClient.Cluster(providerPath).Resource(slicesGVR)
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := slices.Create(ctx, &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": slicesGVR.GroupVersion().String(),
			"kind":       "EndpointSlice",
			"metadata":   map[string]interface{}{"name": sliceName},
		}}, metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return false, err.Error()
		}
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "waiting for the endpoint slice kind to be served")
	pointAt := func(url string) {
		t.Helper()
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			slice, err := slices.Get(ctx, sliceName, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			slice.Object["status"] = map[string]interface{}{
				"endpoints": []interface{}{map[string]interface{}{
					"url":    url,
					"shards": map[string]interface{}{"matchAll": true},
				}},
			}
			if _, err := slices.UpdateStatus(ctx, slice, metav1.UpdateOptions{}); err != nil {
				return false, err.Error()
			}
			return true, ""
		}, wait.ForeverTestTimeout, 100*time.Millisecond, "pointing the endpoint slice at %s", url)
	}
	pointAt(secure.URL)

	gr := metav1.GroupResource{Group: wildwestv1alpha1.SchemeGroupVersion.Group, Resource: cowboysResource}
	cowboysSchema, err := apisv1alpha1.CRDToAPIResourceSchema(wildwest.CRD(t, gr), "today")
	require.NoError(t, err)
	_, err = kcpClusterClient.Cluster(providerPath).ApisV1alpha1().APIResourceSchemas().Create(ctx, cowboysSchema, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Logf("Creating the APIExport in %q", providerPath)
	reviews := apisv1alpha2.PermissionClaim{
		GroupResource: apisv1alpha2.GroupResource{Group: authorizationv1.GroupName, Resource: "subjectaccessreviews"},
		Verbs:         []string{"create"},
	}
	apiExport, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(ctx, &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "external-cowboys"},
		Spec: apisv1alpha2.APIExportSpec{
			Resources: []apisv1alpha2.ResourceSchema{{
				Group:  gr.Group,
				Name:   gr.Resource,
				Schema: cowboysSchema.Name,
				Storage: apisv1alpha2.ResourceSchemaStorage{
					Virtual: &apisv1alpha2.ResourceSchemaStorageVirtual{
						Reference: corev1.TypedLocalObjectReference{
							APIGroup: ptr.To(sliceGroup),
							Kind:     "EndpointSlice",
							Name:     sliceName,
						},
					},
				},
			}},
			// How the provider's server asks kcp about a caller, in the
			// workspace the caller is in.
			PermissionClaims: []apisv1alpha2.PermissionClaim{reviews},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Logf("Creating the identity of the provider's server in %q", providerPath)
	providerKube := kubeClusterClient.Cluster(providerPath)
	_, err = providerKube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "provider"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = providerKube.CoreV1().ServiceAccounts("provider").Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "server"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = providerKube.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "external-cowboys-content"},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{apisv1alpha1.SchemeGroupVersion.Group}, Resources: []string{"apiexports/content"},
			ResourceNames: []string{apiExport.Name}, Verbs: []string{"*"},
		}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = providerKube.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "external-cowboys-content"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "external-cowboys-content"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: "provider", Name: "server"}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	var providerToken string
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		token, err := providerKube.CoreV1().ServiceAccounts("provider").CreateToken(ctx, "server", &authenticationv1.TokenRequest{}, metav1.CreateOptions{})
		if err != nil {
			return false, err.Error()
		}
		providerToken = token.Status.Token
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "waiting for a token of the provider's ServiceAccount")

	// Where the APIExport's virtual workspace is: known once a workspace has
	// bound the export.
	var exportURL string

	// The provider's own way into the consumer's workspace: its APIExport's
	// virtual workspace, as its ServiceAccount. Nothing it was sent.
	providerConfig := rest.AnonymousClientConfig(rest.CopyConfig(cfg))
	providerConfig.BearerToken = providerToken
	external.review = func(ctx context.Context, cluster, user string, groups []string) (bool, error) {
		scoped := rest.CopyConfig(providerConfig)
		scoped.Host = exportURL + "/clusters/" + cluster
		client, err := kubernetes.NewForConfig(scoped)
		if err != nil {
			return false, err
		}
		sar, err := client.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{
				User: user, Groups: groups,
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Group: gr.Group, Version: wildwestv1alpha1.SchemeGroupVersion.Version, Resource: gr.Resource,
					Namespace: "default", Verb: rideVerb,
				},
			},
		}, metav1.CreateOptions{})
		if err != nil {
			return false, err
		}
		return sar.Status.Allowed, nil
	}

	//
	// The consumer: binds the API, accepting what the provider claims. Both
	// of its users may list cowboys; only user-1 may ride.
	//

	t.Logf("Binding the APIExport in %q", consumerPath)
	_, err = kcpClusterClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Create(ctx, &apisv1alpha2.APIBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "external-cowboys"},
		Spec: apisv1alpha2.APIBindingSpec{
			Reference: apisv1alpha2.BindingReference{
				Export: &apisv1alpha2.ExportBindingReference{Path: providerPath.String(), Name: apiExport.Name},
			},
			PermissionClaims: []apisv1alpha2.AcceptablePermissionClaim{{
				ScopedPermissionClaim: apisv1alpha2.ScopedPermissionClaim{
					PermissionClaim: reviews,
					Selector:        apisv1alpha2.PermissionClaimSelector{MatchAll: true},
				},
				State: apisv1alpha2.ClaimAccepted,
			}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	kcptestinghelpers.Eventually(t, func() (bool, string) {
		slice, err := kcpClusterClient.Cluster(providerPath).ApisV1alpha1().APIExportEndpointSlices().Get(ctx, apiExport.Name, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		if len(slice.Status.APIExportEndpoints) == 0 {
			return false, "no endpoints yet"
		}
		exportURL = slice.Status.APIExportEndpoints[0].URL
		return true, ""
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "waiting for the APIExport's virtual workspace URL")

	framework.AdmitWorkspaceAccess(ctx, t, kubeClusterClient, consumerPath, []string{"user-1", "user-2"}, nil, false)
	consumerKube := kubeClusterClient.Cluster(consumerPath)
	for name, verbs := range map[string][]string{"user-1": {"get", "list", rideVerb}, "user-2": {"get", "list"}} {
		_, err = consumerKube.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-cowboys"},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{gr.Group}, Resources: []string{gr.Resource}, Verbs: verbs}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = consumerKube.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-cowboys"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name + "-cowboys"},
			Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: name}},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
	}

	listAs := func(user string) (*unstructured.UnstructuredList, error) {
		client, err := kcpdynamic.NewForConfig(framework.StaticTokenUserConfig(user, cfg))
		require.NoError(t, err)
		return client.Cluster(consumerPath).Resource(cowboysGVR).Namespace("default").List(ctx, metav1.ListOptions{})
	}
	// listed waits until user-1's list is answered by the provider's server
	// over the wanted transport, and returns the request it was answered
	// from.
	listed := func(overTLS bool) seenRequest {
		t.Helper()
		var last seenRequest
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			external.forget()
			list, err := listAs("user-1")
			if err != nil {
				return false, err.Error()
			}
			if len(list.Items) != 1 || list.Items[0].GetName() != "woody" {
				return false, fmt.Sprintf("listed %d cowboys, want the provider's one", len(list.Items))
			}
			for _, seen := range external.requests() {
				if seen.resource && seen.overTLS == overTLS {
					last = seen
					return true, ""
				}
			}
			return false, "the provider's server did not answer over the wanted transport yet"
		}, wait.ForeverTestTimeout, 500*time.Millisecond, "waiting for user-1 to list cowboys from the provider's server")
		return last
	}

	t.Run("a request reaches the provider's server with who it is from", func(t *testing.T) {
		seen := listed(true)
		require.Equal(t, consumerCluster.String(), seen.cluster, "the request is for the consumer's logical cluster")
		require.Equal(t, "user-1", seen.header.Get("X-Remote-User"), "the shard names the caller")
		require.Contains(t, seen.header.Values("X-Remote-Group"), "system:authenticated")
	})

	t.Run("nothing that authenticates to kcp is sent to the provider's server", func(t *testing.T) {
		// Whoever answers at the address the provider wrote reads what is
		// sent there: discovery and the request alike.
		listed(true)
		seen := external.requests()
		require.NotEmpty(t, seen)
		for _, request := range seen {
			external.requireNoCredential(t, cfg, consumerPath, request)
		}
	})

	t.Run("the shard is known by its client certificate", func(t *testing.T) {
		pointAt(secure.URL)
		seen := listed(true)
		require.Equal(t, shardClientName, seen.clientName, "the shard presents the certificate it was given, verified against its CA")
		require.Equal(t, "user-1", seen.header.Get("X-Remote-User"))
		for _, request := range external.requests() {
			external.requireNoCredential(t, cfg, consumerPath, request)
		}
	})

	t.Run("the provider decides about the caller with a SubjectAccessReview", func(t *testing.T) {
		// kcp lets both users list. The provider asks kcp, as itself, whether
		// the caller may ride, and only user-1 may.
		listed(true)
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := listAs("user-2")
			if err == nil {
				return false, "user-2 listed cowboys, whom the provider's review should refuse"
			}
			return apierrors.IsForbidden(err), fmt.Sprintf("want Forbidden from the provider, got: %v", err)
		}, wait.ForeverTestTimeout, 500*time.Millisecond, "waiting for the provider to refuse user-2")
		require.GreaterOrEqual(t, external.reviewed("user-1"), 1, "the provider asked kcp about user-1")
		require.GreaterOrEqual(t, external.reviewed("user-2"), 1, "the provider asked kcp about user-2")
	})

	discoverAs := func(user string) {
		client, err := kcpclientset.NewForConfig(framework.StaticTokenUserConfig(user, cfg))
		require.NoError(t, err)
		// What is asked of the provider's server is what matters, not the answer.
		_, _ = client.Cluster(consumerPath).Discovery().ServerResourcesForGroupVersion(wildwestv1alpha1.SchemeGroupVersion.String())
	}
	// refused waits until kcp refuses to forward to the endpoint, and fails
	// when anything is sent to the provider's server afterwards.
	refused := func() {
		t.Helper()
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			_, err := listAs("user-1")
			return apierrors.IsInternalError(err), fmt.Sprintf("want the forward to be refused, got: %v", err)
		}, wait.ForeverTestTimeout, 500*time.Millisecond, "waiting for kcp to refuse the endpoint")
		external.forget()
		_, err := listAs("user-1")
		require.True(t, apierrors.IsInternalError(err), "want the forward to be refused, got: %v", err)
		discoverAs("user-1")
		require.Empty(t, external.requests(), "nothing is sent to an endpoint kcp refuses")
	}

	t.Run("an endpoint that is not https is refused", func(t *testing.T) {
		// A request names its caller, which is not for whoever listens in.
		pointAt(plain.URL)
		refused()
	})

	t.Run("an endpoint with a query is refused", func(t *testing.T) {
		// The cluster a request is for is appended to the endpoint. After
		// a "?" it was a query, and the provider's server was asked for a
		// path of no cluster.
		pointAt(secure.URL)
		listed(true)
		pointAt(secure.URL + "?")
		refused()
	})

	t.Run("a redirect of the endpoint is not followed for discovery", func(t *testing.T) {
		// kcp validated the endpoint, not where it sends kcp next.
		var redirected atomic.Int32
		redirector := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirected.Add(1)
			http.Redirect(w, r, secure.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}))
		redirector.TLS = &tls.Config{
			Certificates: []tls.Certificate{pki.serving},
			MinVersion:   tls.VersionTLS12,
		}
		redirector.StartTLS()
		t.Cleanup(redirector.Close)

		pointAt(secure.URL)
		listed(true)
		pointAt(redirector.URL)
		kcptestinghelpers.Eventually(t, func() (bool, string) {
			external.forget()
			redirected.Store(0)
			discoverAs("user-1")
			return redirected.Load() > 0, "the redirecting server was not asked yet"
		}, wait.ForeverTestTimeout, 500*time.Millisecond, "waiting for discovery to reach the redirecting server")
		require.Empty(t, external.requests(), "kcp does not follow the redirect")
	})
}

// seenRequest is a request as the provider's server received it.
type seenRequest struct {
	path    string
	header  http.Header
	overTLS bool
	// clientName is the common name of the client certificate the request
	// came with, when it verifies against the test's CA for client use.
	clientName string
	// resource is true for a request for cowboys, false for discovery.
	resource bool
	cluster  string
}

// externalVirtualWorkspace is the provider's server: it answers discovery and
// lists of cowboys under /clusters/<cluster>, the way kcp forwards them.
type externalVirtualWorkspace struct {
	t   *testing.T
	pki *pki

	// review asks kcp whether the caller may ride in the cluster.
	review func(ctx context.Context, cluster, user string, groups []string) (bool, error)

	mu      sync.Mutex
	seen    []seenRequest
	reviews map[string]int
}

func (e *externalVirtualWorkspace) forget() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seen = nil
}

func (e *externalVirtualWorkspace) requests() []seenRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]seenRequest(nil), e.seen...)
}

func (e *externalVirtualWorkspace) reviewed(user string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reviews[user]
}

func (e *externalVirtualWorkspace) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	seen := seenRequest{path: r.URL.Path, header: r.Header.Clone(), overTLS: r.TLS != nil}
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		leaf := r.TLS.PeerCertificates[0]
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: e.pki.pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err == nil {
			seen.clientName = leaf.Subject.CommonName
		}
	}
	rest := r.URL.Path
	if after, ok := strings.CutPrefix(rest, "/clusters/"); ok {
		seen.cluster, rest, _ = strings.Cut(after, "/")
		rest = "/" + rest
	}
	groupVersion := "/apis/" + wildwestv1alpha1.SchemeGroupVersion.String()
	seen.resource = strings.HasPrefix(rest, groupVersion+"/") && strings.HasSuffix(rest, "/"+cowboysResource)
	e.mu.Lock()
	e.seen = append(e.seen, seen)
	e.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch {
	case rest == groupVersion:
		// What kcp asks to learn which verbs the resource takes.
		e.writeJSON(w, metav1.APIResourceList{
			TypeMeta:     metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"},
			GroupVersion: wildwestv1alpha1.SchemeGroupVersion.String(),
			APIResources: []metav1.APIResource{{
				Name: cowboysResource, SingularName: "cowboy", Kind: "Cowboy", Namespaced: true, Verbs: []string{"get", "list"},
			}},
		})
	case seen.resource:
		user, groups := r.Header.Get("X-Remote-User"), r.Header.Values("X-Remote-Group")
		allowed, err := e.review(r.Context(), seen.cluster, user, groups)
		e.mu.Lock()
		if e.reviews == nil {
			e.reviews = map[string]int{}
		}
		e.reviews[user]++
		e.mu.Unlock()
		if err != nil {
			e.t.Logf("the provider's SubjectAccessReview for %q in %s: %v", user, seen.cluster, err)
			e.writeStatus(w, apierrors.NewInternalError(err))
			return
		}
		if !allowed {
			e.writeStatus(w, apierrors.NewForbidden(schema.GroupResource{Group: wildwestv1alpha1.SchemeGroupVersion.Group, Resource: cowboysResource}, "", fmt.Errorf("%s may not %s", user, rideVerb)))
			return
		}
		e.writeJSON(w, map[string]interface{}{
			"apiVersion": wildwestv1alpha1.SchemeGroupVersion.String(),
			"kind":       "CowboyList",
			"metadata":   map[string]interface{}{"resourceVersion": "1"},
			"items": []interface{}{map[string]interface{}{
				"apiVersion": wildwestv1alpha1.SchemeGroupVersion.String(),
				"kind":       "Cowboy",
				"metadata":   map[string]interface{}{"name": "woody", "namespace": "default"},
				"spec":       map[string]interface{}{"intent": "served from outside kcp"},
			}},
		})
	default:
		e.writeStatus(w, apierrors.NewNotFound(schema.GroupResource{}, r.URL.Path))
	}
}

// requireNoCredential fails the test when the request carries anything that
// authenticates to kcp: a credential in a header, tried against kcp itself.
func (e *externalVirtualWorkspace) requireNoCredential(t *testing.T, cfg *rest.Config, workspace logicalcluster.Path, request seenRequest) {
	t.Helper()
	for name, values := range request.header {
		switch http.CanonicalHeaderKey(name) {
		case "Authorization", "Proxy-Authorization", "Cookie":
			for _, value := range values {
				t.Errorf("%s reached the provider's server with a %s header (%d characters)", request.path, name, len(value))
				if token, ok := strings.CutPrefix(value, "Bearer "); ok {
					replayed := rest.AnonymousClientConfig(rest.CopyConfig(cfg))
					replayed.BearerToken = token
					client, err := kcpkubernetesclientset.NewForConfig(replayed)
					require.NoError(t, err)
					review, err := client.Cluster(workspace).AuthenticationV1().SelfSubjectReviews().Create(context.Background(), &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
					if err == nil {
						t.Errorf("that bearer authenticates to kcp as %q in groups %v", review.Status.UserInfo.Username, review.Status.UserInfo.Groups)
					}
				}
			}
		}
	}
}

func (e *externalVirtualWorkspace) writeStatus(w http.ResponseWriter, err *apierrors.StatusError) {
	status := err.Status()
	status.TypeMeta = metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}
	w.WriteHeader(int(status.Code))
	e.writeJSON(w, status)
}

func (e *externalVirtualWorkspace) writeJSON(w http.ResponseWriter, v any) {
	if err := json.NewEncoder(w).Encode(v); err != nil {
		e.t.Logf("the provider failed to write its response: %v", err)
	}
}

// endpointSliceCRD is the provider's own endpoint slice kind: an object with
// URLs in its status, which is all kcp asks of one.
func endpointSliceCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "endpointslices." + sliceGroup},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: sliceGroup,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: "EndpointSlice", ListKind: "EndpointSliceList", Plural: "endpointslices", Singular: "endpointslice"},
			Scope: apiextensionsv1.ClusterScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: ptr.To(true),
				}},
			}},
		},
	}
}

// pki is one certificate authority and what it signed: the client certificate
// the shard presents, and the serving certificate of the provider's server.
type pki struct {
	caFile, clientCertFile, clientKeyFile string
	pool                                  *x509.CertPool
	serving                               tls.Certificate
}

func newPKI(t *testing.T) *pki {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "provider endpoints"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	sign := func(serial int64, template *x509.Certificate) (certPEM, keyPEM []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		template.SerialNumber = big.NewInt(serial)
		template.NotBefore, template.NotAfter = now.Add(-time.Hour), now.Add(24*time.Hour)
		template.KeyUsage = x509.KeyUsageDigitalSignature
		der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
		require.NoError(t, err)
		keyDER, err := x509.MarshalECPrivateKey(key)
		require.NoError(t, err)
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	}

	out := &pki{
		caFile:         filepath.Join(dir, "ca.crt"),
		clientCertFile: filepath.Join(dir, "shard-client.crt"),
		clientKeyFile:  filepath.Join(dir, "shard-client.key"),
		pool:           x509.NewCertPool(),
	}
	out.pool.AddCert(ca)
	require.NoError(t, os.WriteFile(out.caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600))

	clientCert, clientKey := sign(2, &x509.Certificate{
		Subject: pkix.Name{CommonName: shardClientName}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	require.NoError(t, os.WriteFile(out.clientCertFile, clientCert, 0o600))
	require.NoError(t, os.WriteFile(out.clientKeyFile, clientKey, 0o600))

	servingCert, servingKey := sign(3, &x509.Certificate{
		Subject: pkix.Name{CommonName: "provider"}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	})
	out.serving, err = tls.X509KeyPair(servingCert, servingKey)
	require.NoError(t, err)
	return out
}
