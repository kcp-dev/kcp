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

package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/emicklei/go-restful/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/tools/cache"

	kcpcache "github.com/kcp-dev/apimachinery/v2/pkg/cache"
	kcpapiextensionsv1listers "github.com/kcp-dev/client-go/apiextensions/listers/apiextensions/v1"
	"github.com/kcp-dev/logicalcluster/v3"

	kcpfilters "github.com/kcp-dev/kcp/pkg/server/filters"
)

func TestRejectResourceIdentity(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		identity string
		expected int
	}{
		"request without identity reaches the built-in API": {"", http.StatusOK},
		"request with identity is rejected":                 {"hash", http.StatusNotFound},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			ws := new(restful.WebService).Path("/api/v1")
			ws.Route(ws.GET("/secrets").To(func(_ *restful.Request, res *restful.Response) {
				res.WriteHeader(http.StatusOK)
			}))
			container := restful.NewContainer()
			container.Add(ws)
			container.Filter(rejectResourceIdentity)

			ctx := request.WithRequestInfo(t.Context(), &request.RequestInfo{
				IsResourceRequest: true,
				APIVersion:        "v1",
				Resource:          "secrets",
				Verb:              "list",
			})
			if cas.identity != "" {
				ctx = kcpfilters.WithIdentity(ctx, cas.identity)
			}
			recorder := httptest.NewRecorder()
			container.ServeHTTP(recorder, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/secrets", http.NoBody))

			assert.Equal(t, cas.expected, recorder.Code)
		})
	}
}

func TestAPIBindingAwareCRDLister_Get(t *testing.T) {
	t.Parallel()

	crds := cache.NewIndexer(kcpcache.MetaClusterNamespaceKeyFunc, cache.Indexers{kcpcache.ClusterIndexName: kcpcache.ClusterIndexFunc})
	require.NoError(t, crds.Add(&apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "apiexports.apis.kcp.io",
			Annotations: map[string]string{logicalcluster.AnnotationKey: SystemCRDClusterName.String()},
		},
	}))
	lister := &apiBindingAwareCRDClusterLister{
		crdLister: kcpapiextensionsv1listers.NewCustomResourceDefinitionClusterLister(crds),
	}

	t.Run("Get a system CRD without identity", func(t *testing.T) {
		t.Parallel()

		crd, err := lister.Cluster("*").Get(t.Context(), "apiexports.apis.kcp.io")
		require.NoError(t, err)
		assert.Equal(t, "apiexports.apis.kcp.io", crd.Name)
	})

	t.Run("Verify that a system CRD is not found under an identity", func(t *testing.T) {
		t.Parallel()

		for _, cluster := range []logicalcluster.Name{"*", "tenant"} {
			_, err := lister.Cluster(cluster).Get(kcpfilters.WithIdentity(t.Context(), "hash"), "apiexports.apis.kcp.io")
			assert.True(t, apierrors.IsNotFound(err), "cluster %s: expected NotFound, got %v", cluster, err)
		}
	})
}
