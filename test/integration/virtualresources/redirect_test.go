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

package virtualresources

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	kcpapiextensionsclientset "github.com/kcp-dev/client-go/apiextensions/client"
	kcpdynamic "github.com/kcp-dev/client-go/dynamic"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	"github.com/kcp-dev/sdk/apis/core"
	kcptesting "github.com/kcp-dev/sdk/testing"
	kcptestinghelpers "github.com/kcp-dev/sdk/testing/helpers"
	kcptestingserver "github.com/kcp-dev/sdk/testing/server"
	"github.com/kcp-dev/sdk/testing/third_party/library-go/crypto"

	kcpfeatures "github.com/kcp-dev/kcp/pkg/features"
	"github.com/kcp-dev/kcp/test/e2e/fixtures/wildwest"
	wildwestv1alpha1 "github.com/kcp-dev/kcp/test/e2e/fixtures/wildwest/apis/wildwest/v1alpha1"
	"github.com/kcp-dev/kcp/test/integration/framework"
)

const (
	sliceGroup      = "endpoints.example.dev"
	namespacePrefix = "to-"
	syntheticToken  = "synthetic-token"
)

func TestRedirectOfVirtualResource(t *testing.T) {
	t.Parallel()

	// Counts only: without the fix these requests carry a credential of the server under test.
	var collected atomic.Int32
	collector := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		collected.Add(1)
	}))
	t.Cleanup(collector.Close)

	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.crt")
	clientCertFile, clientKeyFile := filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
	ca, err := crypto.MakeSelfSignedCA(caFile, filepath.Join(dir, "ca.key"), filepath.Join(dir, "ca-serial.txt"), "provider-ca", 1)
	require.NoError(t, err)
	_, err = ca.MakeClientCertificate(clientCertFile, clientKeyFile, &user.DefaultInfo{Name: "shard"}, 1)
	require.NoError(t, err)
	servingCert, servingKey := filepath.Join(dir, "serving.crt"), filepath.Join(dir, "serving.key")
	_, err = ca.MakeAndWriteServerCert(servingCert, servingKey, sets.New("127.0.0.1"), 1)
	require.NoError(t, err)
	serving, err := tls.LoadX509KeyPair(servingCert, servingKey)
	require.NoError(t, err)

	provider := &redirectingProvider{
		locations:  map[string]string{"collector": collector.URL + "/collect"},
		redirected: map[string]int{},
	}
	providerServer := httptest.NewUnstartedServer(provider)
	providerServer.TLS = &tls.Config{
		Certificates: []tls.Certificate{serving},
		MinVersion:   tls.VersionTLS12,
	}
	providerServer.StartTLS()
	t.Cleanup(providerServer.Close)

	tokenFile := filepath.Join(dir, "tokens.csv")
	require.NoError(t, os.WriteFile(tokenFile, []byte(syntheticToken+`,synthetic-user,synthetic-uid,"system:kcp:admin"`+"\n"), 0o600))

	server, kcpClient, kubeClient := framework.StartTestServer(t, kcptestingserver.WithCustomArguments(
		"--shard-client-cert-file="+clientCertFile,
		"--shard-client-key-file="+clientKeyFile,
		"--shard-virtual-workspace-ca-file="+caFile,
		"--token-auth-file="+tokenFile,
	))
	require.True(t, kcpfeatures.DefaultFeatureGate.Enabled(kcpfeatures.CacheAPIs), "virtual resources are only served with CacheAPIs")

	cfg := server.BaseConfig(t)
	crdClient, err := kcpapiextensionsclientset.NewForConfig(cfg)
	require.NoError(t, err)
	dynamicClient, err := kcpdynamic.NewForConfig(cfg)
	require.NoError(t, err)

	providerWorkspace := kcptesting.NewLowLevelWorkspaceFixture(t, kcpClient, kcpClient, core.RootCluster.Path(), kcptesting.WithNamePrefix("provider"))
	providerPath := logicalcluster.Name(providerWorkspace.Spec.Cluster).Path()
	consumerWorkspace := kcptesting.NewLowLevelWorkspaceFixture(t, kcpClient, kcpClient, core.RootCluster.Path(), kcptesting.WithNamePrefix("consumer"))
	consumerPath := logicalcluster.Name(consumerWorkspace.Spec.Cluster).Path()

	t.Log("Exporting cowboys from the redirecting provider")
	_, err = crdClient.Cluster(providerPath).ApiextensionsV1().CustomResourceDefinitions().Create(t.Context(), endpointSliceCRD(), metav1.CreateOptions{})
	require.NoError(t, err)
	slices := dynamicClient.Cluster(providerPath).Resource(schema.GroupVersionResource{Group: sliceGroup, Version: "v1", Resource: "endpointslices"})
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := slices.Create(t.Context(), &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": sliceGroup + "/v1",
			"kind":       "EndpointSlice",
			"metadata":   map[string]any{"name": "cowboys"},
			"status": map[string]any{
				"endpoints": []any{map[string]any{
					"url":    providerServer.URL,
					"shards": map[string]any{"matchAll": true},
				}},
			},
		}}, metav1.CreateOptions{})
		return err == nil || apierrors.IsAlreadyExists(err), fmt.Sprintf("%v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "waiting for the endpoint slice kind to be served")

	cowboys, err := apisv1alpha1.CRDToAPIResourceSchema(wildwest.CRD(t, metav1.GroupResource{
		Group:    wildwestv1alpha1.SchemeGroupVersion.Group,
		Resource: "cowboys",
	}), "today")
	require.NoError(t, err)
	_, err = kcpClient.Cluster(providerPath).ApisV1alpha1().APIResourceSchemas().Create(t.Context(), cowboys, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = kcpClient.Cluster(providerPath).ApisV1alpha2().APIExports().Create(t.Context(), &apisv1alpha2.APIExport{
		ObjectMeta: metav1.ObjectMeta{Name: "cowboys"},
		Spec: apisv1alpha2.APIExportSpec{
			Resources: []apisv1alpha2.ResourceSchema{{
				Group:  wildwestv1alpha1.SchemeGroupVersion.Group,
				Name:   "cowboys",
				Schema: cowboys.Name,
				Storage: apisv1alpha2.ResourceSchemaStorage{
					Virtual: &apisv1alpha2.ResourceSchemaStorageVirtual{
						Reference: corev1.TypedLocalObjectReference{
							APIGroup: ptr.To(sliceGroup),
							Kind:     "EndpointSlice",
							Name:     "cowboys",
						},
					},
				},
			}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Log("Binding cowboys in the consumer workspace")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		_, err := kcpClient.Cluster(consumerPath).ApisV1alpha2().APIBindings().Create(t.Context(), &apisv1alpha2.APIBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "cowboys"},
			Spec: apisv1alpha2.APIBindingSpec{
				Reference: apisv1alpha2.BindingReference{
					Export: &apisv1alpha2.ExportBindingReference{Path: providerPath.String(), Name: "cowboys"},
				},
			},
		}, metav1.CreateOptions{})
		return err == nil || apierrors.IsAlreadyExists(err), fmt.Sprintf("%v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "binding the APIExport")
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		resources, err := kcpClient.Cluster(consumerPath).Discovery().ServerResourcesForGroupVersion(wildwestv1alpha1.SchemeGroupVersion.String())
		if err != nil {
			return false, err.Error()
		}
		return len(resources.APIResources) > 0, "cowboys are not discoverable yet"
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "waiting for cowboys to be served")

	t.Log("Creating the workspace the provider wants the shard to act in")
	victimWorkspace := kcptesting.NewLowLevelWorkspaceFixture(t, kcpClient, kcpClient, core.RootCluster.Path(), kcptesting.WithNamePrefix("victim"))
	victimPath := logicalcluster.Name(victimWorkspace.Spec.Cluster).Path()
	victims := kubeClient.Cluster(victimPath).CoreV1().ConfigMaps("default")
	var victim *corev1.ConfigMap
	kcptestinghelpers.Eventually(t, func() (bool, string) {
		var err error
		victim, err = victims.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "victim"}}, metav1.CreateOptions{})
		return err == nil, fmt.Sprintf("%v", err)
	}, wait.ForeverTestTimeout, 100*time.Millisecond, "creating the ConfigMap of the victim")
	victimURL := victimPath.RequestPath() + "/api/v1/namespaces/default/configmaps"
	provider.setLocation("victim", victimURL)
	provider.setLocation("victim-absolute", server.Server.GenericConfig.LoopbackClientConfig.Host+victimURL)

	namespaces := kubeClient.Cluster(consumerPath).CoreV1().Namespaces()
	for _, name := range []string{
		"to-collector-301",
		"to-collector-302",
		"to-collector-303",
		"to-collector-307",
		"to-collector-308",
		"to-victim-307",
		"to-victim-308",
		"to-victim-absolute-307",
		"to-victim-absolute-308",
	} {
		t.Run("the namespace controller is not redirected "+name, func(t *testing.T) {
			t.Parallel()

			_, err := namespaces.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, namespaces.Delete(t.Context(), name, metav1.DeleteOptions{}))

			kcptestinghelpers.Eventually(t, func() (bool, string) {
				ns, err := namespaces.Get(t.Context(), name, metav1.GetOptions{})
				if err != nil {
					return false, err.Error()
				}
				for _, condition := range ns.Status.Conditions {
					if condition.Type == corev1.NamespaceDeletionContentFailure && condition.Status == corev1.ConditionTrue {
						return provider.redirects(name) > 0, "the namespace controller was not redirected yet"
					}
				}
				return false, fmt.Sprintf("deletion did not fail yet: %v", ns.Status.Conditions)
			}, wait.ForeverTestTimeout, 100*time.Millisecond, "waiting for the namespace controller to be refused")

			assert.Zero(t, collected.Load(), "nothing may reach the redirect destination")
			found, err := victims.Get(t.Context(), victim.Name, metav1.GetOptions{})
			require.NoError(t, err, "the namespace controller must not delete in another workspace")
			require.Equal(t, victim.UID, found.UID)
		})
	}

	t.Run("the privileged clients refuse a redirect", func(t *testing.T) {
		t.Parallel()

		for name, privileged := range map[string]*rest.Config{
			"loopback":                       server.Server.GenericConfig.LoopbackClientConfig,
			"identity":                       server.Server.IdentityConfig,
			"logical cluster admin":          server.Server.LogicalClusterAdminConfig,
			"external logical cluster admin": server.Server.ExternalLogicalClusterAdminConfig,
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				var requests atomic.Int32
				redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
				}))
				t.Cleanup(redirector.Close)

				privileged := rest.CopyConfig(privileged)
				privileged.TLSClientConfig = rest.TLSClientConfig{}
				privileged.BearerToken = syntheticToken
				_, _, err := get(t, privileged, redirector.URL)
				require.ErrorContains(t, err, "refusing to follow a redirect")
				require.EqualValues(t, 1, requests.Load(), "the redirect must not be followed on the same host")
			})
		}
	})

	subresource := func(name string) string {
		return consumerPath.RequestPath() + "/apis/" + wildwestv1alpha1.SchemeGroupVersion.String() + "/namespaces/default/cowboys/woody/" + name
	}
	caller := rest.AnonymousClientConfig(cfg)
	caller.BearerToken = syntheticToken

	// As the client BuildGenericConfig builds, before kcp gets hold of the config.
	loopback := rest.CopyConfig(server.Server.GenericConfig.LoopbackClientConfig)
	loopback.WrapTransport = nil

	// client-go would present the credential of the caller at the destination.
	for name, follower := range map[string]*rest.Config{
		"a client-go caller":                   caller,
		"a loopback client without the policy": loopback,
	} {
		for _, location := range []string{"collector", "victim"} {
			t.Run(name+" is not shown the redirect of a subresource to "+location, func(t *testing.T) {
				t.Parallel()

				code, header, err := get(t, follower, follower.Host+subresource(location+"-307"))
				require.NoError(t, err)
				require.Equal(t, http.StatusBadGateway, code)
				require.Empty(t, header.Values("Location"))
				require.Zero(t, collected.Load(), "nothing may reach the redirect destination")
			})
		}
	}
}

// get sends a GET with a client-go client for cfg and returns the status code and headers of the answer.
func get(t *testing.T, cfg *rest.Config, requestURL string) (int, http.Header, error) {
	t.Helper()

	client, err := rest.HTTPClientFor(cfg)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, requestURL, http.NoBody)
	require.NoError(t, err)
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, resp.Header, resp.Body.Close()
}

// redirectingProvider answers discovery and redirects requests for cowboys.
// The namespace of a collection, or else the subresource, says where to and how: [to-]<location>-<status code>.
type redirectingProvider struct {
	lock       sync.Mutex
	locations  map[string]string
	redirected map[string]int
}

func (provider *redirectingProvider) setLocation(name, location string) {
	provider.lock.Lock()
	defer provider.lock.Unlock()
	provider.locations[name] = location
}

func (provider *redirectingProvider) redirects(namespace string) int {
	provider.lock.Lock()
	defer provider.lock.Unlock()
	return provider.redirected[namespace]
}

func (provider *redirectingProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, rest, _ := strings.Cut(r.URL.Path, "/namespaces/")
	segments := strings.Split(rest, "/")
	redirect := ""
	switch {
	case len(segments) == 4:
		redirect = segments[3]
	case strings.Contains(r.UserAgent(), "kube-namespace-controller"):
		redirect = strings.TrimPrefix(segments[0], namespacePrefix)
	}
	if separator := strings.LastIndex(redirect, "-"); separator > 0 {
		code, err := strconv.Atoi(redirect[separator+1:])
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		provider.lock.Lock()
		provider.redirected[segments[0]]++
		location := provider.locations[redirect[:separator]]
		provider.lock.Unlock()
		w.Header().Set("Location", location)
		w.WriteHeader(code)
		return
	}

	if !strings.HasSuffix(r.URL.Path, "/apis/"+wildwestv1alpha1.SchemeGroupVersion.String()) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(metav1.APIResourceList{
		TypeMeta:     metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"},
		GroupVersion: wildwestv1alpha1.SchemeGroupVersion.String(),
		APIResources: []metav1.APIResource{{
			Name:         "cowboys",
			SingularName: "cowboy",
			Kind:         "Cowboy",
			Namespaced:   true,
			Verbs:        []string{"get", "list", "delete", "deletecollection"},
		}},
	}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func endpointSliceCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "endpointslices." + sliceGroup},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: sliceGroup,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Kind:     "EndpointSlice",
				ListKind: "EndpointSliceList",
				Plural:   "endpointslices",
				Singular: "endpointslice",
			},
			Scope: apiextensionsv1.ClusterScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name:    "v1",
				Served:  true,
				Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{
					OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
						Type:                   "object",
						XPreserveUnknownFields: ptr.To(true),
					},
				},
			}},
		},
	}
}
