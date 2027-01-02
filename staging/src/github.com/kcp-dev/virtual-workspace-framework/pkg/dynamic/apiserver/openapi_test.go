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

package apiserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/emicklei/go-restful/v3"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	openapinamer "k8s.io/apiserver/pkg/endpoints/openapi"
	genericapiserver "k8s.io/apiserver/pkg/server"
	utilopenapi "k8s.io/apiserver/pkg/util/openapi"
	generatedopenapi "k8s.io/kubernetes/pkg/generated/openapi"

	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	"github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/apidefinition"
	dyncamiccontext "github.com/kcp-dev/virtual-workspace-framework/pkg/dynamic/context"
)

type dynamicSchemaAPIDefinition struct {
	*mockedAPIDefinition
	getSchema func() *apisv1alpha1.APIResourceSchema
}

func (d *dynamicSchemaAPIDefinition) GetAPIResourceSchema() *apisv1alpha1.APIResourceSchema {
	return d.getSchema()
}

func newTestOpenAPIHandler(apiSetRetriever apidefinition.APIDefinitionSetGetter, cacheSize int) *openAPIHandler {
	getOpenAPIDefinitions := utilopenapi.GetOpenAPIDefinitionsWithoutDisabledFeatures(generatedopenapi.GetOpenAPIDefinitions)
	namer := openapinamer.NewDefinitionNamer(scheme)
	openapiv3Config := genericapiserver.DefaultOpenAPIV3Config(getOpenAPIDefinitions, namer)
	openapiv3Config.Info.Title = "Kubernetes"

	return newOpenAPIHandler(
		apiSetRetriever,
		restful.NewContainer(),
		openapiv3Config,
		cacheSize,
		http.NotFoundHandler(),
	)
}

func testAPIResourceSchema(group, version, plural, kind string, rawSchema []byte) *apisv1alpha1.APIResourceSchema {
	return &apisv1alpha1.APIResourceSchema{
		ObjectMeta: metav1.ObjectMeta{
			Name: version + "." + plural + "." + group,
		},
		Spec: apisv1alpha1.APIResourceSchemaSpec{
			Group: group,
			Versions: []apisv1alpha1.APIResourceVersion{
				{
					Name:   version,
					Schema: runtime.RawExtension{Raw: rawSchema},
				},
			},
			Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural:   plural,
				Singular: plural,
				Kind:     kind,
				ListKind: kind + "List",
			},
		},
	}
}

func requireOpenAPIV3IndexContains(t *testing.T, handler http.Handler, expectedPath string) {
	t.Helper()

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/openapi/v3", http.NoBody)
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var index struct {
		Paths map[string]any `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &index))
	require.Contains(t, index.Paths, expectedPath)
}

func TestOpenAPIHandlerCoalescesConcurrentRequests(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		gvr := schema.GroupVersionResource{Group: "custom.example.com", Version: "v1", Resource: "widgets"}
		validSchema := testAPIResourceSchema(gvr.Group, gvr.Version, gvr.Resource, "Widget", nil)

		var calls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})

		apiSet := apidefinition.APIDefinitionSet{
			gvr: &dynamicSchemaAPIDefinition{
				mockedAPIDefinition: &mockedAPIDefinition{},
				getSchema: func() *apisv1alpha1.APIResourceSchema {
					if calls.Add(1) == 1 {
						close(started)
					}
					<-release
					return validSchema
				},
			},
		}

		h := newTestOpenAPIHandler(nil, DefaultServiceCacheSize)

		const numWaiters = 8
		results := make([]http.Handler, 1+numWaiters)
		errs := make([]error, 1+numWaiters)

		var doneWG sync.WaitGroup
		doneWG.Add(1)
		go func() {
			defer doneWG.Done()
			results[0], errs[0] = h.handleOpenAPIRequest(apiSet, "shared-key", logr.Discard())
		}()

		<-started

		waiterDone := make(chan struct{}, numWaiters)
		for i := 1; i <= numWaiters; i++ {
			doneWG.Add(1)
			go func(idx int) {
				defer doneWG.Done()
				results[idx], errs[idx] = h.handleOpenAPIRequest(apiSet, "shared-key", logr.Discard())
				waiterDone <- struct{}{}
			}(i)
		}

		synctest.Wait()
		require.Equal(t, int32(1), calls.Load())
		select {
		case <-waiterDone:
			t.Fatal("waiter returned before in-flight generation finished")
		default:
		}

		close(release)
		doneWG.Wait()

		require.Equal(t, int32(1), calls.Load())
		for i := range results {
			require.NoError(t, errs[i])
			require.NotNil(t, results[i])
			require.Same(t, results[0], results[i])
		}

		// Subsequent request hits the cache directly without regenerating.
		cached, err := h.handleOpenAPIRequest(apiSet, "shared-key", logr.Discard())
		require.NoError(t, err)
		require.Same(t, results[0], cached)
		require.Equal(t, int32(1), calls.Load())

		requireOpenAPIV3IndexContains(t, cached, "apis/custom.example.com/v1")
	})
}

func TestOpenAPIHandlerRetriesAfterFailedGeneration(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		gvr := schema.GroupVersionResource{Group: "custom.example.com", Version: "v1", Resource: "widgets"}
		invalidSchema := testAPIResourceSchema(gvr.Group, gvr.Version, gvr.Resource, "Widget", []byte("{invalid"))
		validSchema := testAPIResourceSchema(gvr.Group, gvr.Version, gvr.Resource, "Widget", nil)

		var (
			calls      atomic.Int32
			shouldFail atomic.Bool
		)
		shouldFail.Store(true)
		started := make(chan struct{})
		release := make(chan struct{})

		apiSet := apidefinition.APIDefinitionSet{
			gvr: &dynamicSchemaAPIDefinition{
				mockedAPIDefinition: &mockedAPIDefinition{},
				getSchema: func() *apisv1alpha1.APIResourceSchema {
					if calls.Add(1) == 1 {
						close(started)
					}
					<-release
					if shouldFail.Load() {
						return invalidSchema
					}
					return validSchema
				},
			},
		}

		h := newTestOpenAPIHandler(nil, DefaultServiceCacheSize)

		// Phase 1: concurrent callers coalesce onto the single failing generation and share its error.
		const numWaiters = 4
		failErrs := make([]error, 1+numWaiters)
		var failWG sync.WaitGroup
		failWG.Add(1)
		go func() {
			defer failWG.Done()
			_, failErrs[0] = h.handleOpenAPIRequest(apiSet, "retry-key", logr.Discard())
		}()

		<-started

		for i := 1; i <= numWaiters; i++ {
			failWG.Add(1)
			go func(idx int) {
				defer failWG.Done()
				_, failErrs[idx] = h.handleOpenAPIRequest(apiSet, "retry-key", logr.Discard())
			}(i)
		}

		synctest.Wait()
		require.Equal(t, int32(1), calls.Load())
		close(release)
		failWG.Wait()

		require.Equal(t, int32(1), calls.Load())
		require.Error(t, failErrs[0])
		for i := 1; i < len(failErrs); i++ {
			require.Same(t, failErrs[0], failErrs[i])
		}
		require.Zero(t, h.services.Len())

		// Phase 2: once the schema is valid, a retry regenerates and caches the service.
		shouldFail.Store(false)

		regenerated, err := h.handleOpenAPIRequest(apiSet, "retry-key", logr.Discard())
		require.NoError(t, err)
		require.NotNil(t, regenerated)
		require.Equal(t, int32(2), calls.Load())

		cached, err := h.handleOpenAPIRequest(apiSet, "retry-key", logr.Discard())
		require.NoError(t, err)
		require.Same(t, regenerated, cached)
		require.Equal(t, int32(2), calls.Load())

		requireOpenAPIV3IndexContains(t, cached, "apis/custom.example.com/v1")
	})
}

func TestOpenAPIHandlerDifferentKeysDoNotBlockEachOther(t *testing.T) {
	t.Parallel()

	gvrA := schema.GroupVersionResource{Group: "alpha.example.com", Version: "v1", Resource: "alphas"}
	gvrB := schema.GroupVersionResource{Group: "beta.example.com", Version: "v1", Resource: "betas"}
	schemaA := testAPIResourceSchema(gvrA.Group, gvrA.Version, gvrA.Resource, "Alpha", nil)
	schemaB := testAPIResourceSchema(gvrB.Group, gvrB.Version, gvrB.Resource, "Beta", nil)

	startedA := make(chan struct{})
	releaseA := make(chan struct{})

	apiSetA := apidefinition.APIDefinitionSet{
		gvrA: &dynamicSchemaAPIDefinition{
			mockedAPIDefinition: &mockedAPIDefinition{},
			getSchema: func() *apisv1alpha1.APIResourceSchema {
				close(startedA)
				<-releaseA
				return schemaA
			},
		},
	}
	apiSetB := apidefinition.APIDefinitionSet{
		gvrB: &mockedAPIDefinition{
			apiResourceSchema: schemaB,
		},
	}

	h := newTestOpenAPIHandler(nil, DefaultServiceCacheSize)

	var (
		handlerA http.Handler
		errA     error
		wg       sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		handlerA, errA = h.handleOpenAPIRequest(apiSetA, "key-a", logr.Discard())
	}()

	<-startedA

	handlerB, errB := h.handleOpenAPIRequest(apiSetB, "key-b", logr.Discard())
	require.NoError(t, errB)
	require.NotNil(t, handlerB)
	requireOpenAPIV3IndexContains(t, handlerB, "apis/beta.example.com/v1")

	close(releaseA)
	wg.Wait()

	require.NoError(t, errA)
	require.NotNil(t, handlerA)
	require.NotSame(t, handlerA, handlerB)
	requireOpenAPIV3IndexContains(t, handlerA, "apis/alpha.example.com/v1")
}

func TestOpenAPIHandlerServeHTTP(t *testing.T) {
	t.Parallel()

	gvr := schema.GroupVersionResource{Group: "custom.example.com", Version: "v1", Resource: "widgets"}
	apiSet := mockedAPISetRetriever{
		gvr: &mockedAPIDefinition{
			apiResourceSchema: testAPIResourceSchema(gvr.Group, gvr.Version, gvr.Resource, "Widget", nil),
		},
	}

	h := newTestOpenAPIHandler(apiSet, DefaultServiceCacheSize)

	for range 2 {
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(
			dyncamiccontext.WithAPIDomainKey(t.Context(), "domain"),
			http.MethodGet,
			"/openapi/v3",
			http.NoBody,
		)
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var index struct {
			Paths map[string]any `json:"paths"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &index))
		require.Contains(t, index.Paths, "apis/custom.example.com/v1")
	}

	require.Equal(t, 1, h.services.Len())
}
