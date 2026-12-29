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

package reservedapis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/kcp-dev/logicalcluster/v3"

	rootphase0 "github.com/kcp-dev/kcp/config/root-phase0"
)

// bootstrapCacheExport returns the names of the APIExport and the
// APIResourceSchema kcp bootstraps for clustercachedresources.cache.kcp.io.
func bootstrapCacheExport(t *testing.T) (string, string) {
	t.Helper()

	exports, err := rootphase0.APIExports()
	require.NoError(t, err)
	for _, export := range exports {
		for _, resource := range export.Spec.Resources {
			if resource.Group == "cache.kcp.io" && resource.Name == "clustercachedresources" {
				return export.Name, resource.Schema
			}
		}
	}
	require.FailNow(t, "no bootstrap APIExport publishes clustercachedresources.cache.kcp.io")
	return "", ""
}

func TestClassifier_Export(t *testing.T) {
	t.Parallel()

	secrets := schema.GroupResource{Resource: "secrets"}
	crds := schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"}
	apiExports := schema.GroupResource{Group: "apis.kcp.io", Resource: "apiexports"}
	cached := schema.GroupResource{Group: "cache.kcp.io", Resource: "clustercachedresources"}
	cowboys := schema.GroupResource{Group: "wildwest.dev", Resource: "cowboys"}

	classifier, err := New()
	require.NoError(t, err)

	cacheExport, cacheSchema := bootstrapCacheExport(t)

	cases := map[string]struct {
		cluster  logicalcluster.Name
		export   string
		schema   string
		gr       schema.GroupResource
		expected Verdict
	}{
		"custom resource":                           {"tenant", "wildwest", "v1.cowboys.wildwest.dev", cowboys, Verdict{Publishable: true}},
		"custom resource in the core group":         {"tenant", "wildwest", "v1.sheriffs.core", schema.GroupResource{Resource: "sheriffs"}, Verdict{Publishable: true}},
		"custom resource from root":                 {"root", "wildwest", "v1.cowboys.wildwest.dev", cowboys, Verdict{Publishable: true}},
		"bound API kcp publishes from root":         {"tenant", "tenancy", "v1.workspaces.tenancy.kcp.io", schema.GroupResource{Group: "tenancy.kcp.io", Resource: "workspaces"}, Verdict{Publishable: true}},
		"built-in":                                  {"tenant", "secrets", "v1.secrets.core", secrets, Verdict{Reserved: true}},
		"built-in from root":                        {"root", "secrets", "v1.secrets.core", secrets, Verdict{Reserved: true}},
		"CRD management API":                        {"tenant", "crds", "v1.customresourcedefinitions.apiextensions.k8s.io", crds, Verdict{Reserved: true}},
		"system CRD":                                {"tenant", "apis", "v1.apiexports.apis.kcp.io", apiExports, Verdict{Reserved: true}},
		"system CRD from root":                      {"root", "apis", "v1.apiexports.apis.kcp.io", apiExports, Verdict{Reserved: true}},
		"bootstrap export":                          {"root", cacheExport, cacheSchema, cached, Verdict{Reserved: true, Publishable: true}},
		"bootstrap schema in another root export":   {"root", "review-owned-cache", cacheSchema, cached, Verdict{Reserved: true}},
		"bootstrap export with another schema":      {"root", cacheExport, "v1.clustercachedresources.cache.kcp.io", cached, Verdict{Reserved: true}},
		"bootstrap export publishing another API":   {"root", cacheExport, cacheSchema, secrets, Verdict{Reserved: true}},
		"bootstrap export names in a tenant":        {"tenant", cacheExport, cacheSchema, cached, Verdict{Reserved: true}},
		"bootstrap export names in a child of root": {"root:org", cacheExport, cacheSchema, cached, Verdict{Reserved: true}},
		"another bootstrap export with that schema": {"root", "tenancy.kcp.io", cacheSchema, cached, Verdict{Reserved: true}},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, cas.expected, classifier.Export(cas.cluster, cas.export, cas.schema, cas.gr))
		})
	}
}

func TestClassifier_Schema(t *testing.T) {
	t.Parallel()

	secrets := schema.GroupResource{Resource: "secrets"}
	cached := schema.GroupResource{Group: "cache.kcp.io", Resource: "clustercachedresources"}

	classifier, err := New()
	require.NoError(t, err)

	_, cacheSchema := bootstrapCacheExport(t)

	cases := map[string]struct {
		cluster  logicalcluster.Name
		schema   string
		gr       schema.GroupResource
		expected Verdict
	}{
		"custom resource":                        {"tenant", "v1.cowboys.wildwest.dev", schema.GroupResource{Group: "wildwest.dev", Resource: "cowboys"}, Verdict{Publishable: true}},
		"built-in":                               {"tenant", "v1.secrets.core", secrets, Verdict{Reserved: true}},
		"built-in from root":                     {"root", "v1.secrets.core", secrets, Verdict{Reserved: true}},
		"bootstrap schema":                       {"root", cacheSchema, cached, Verdict{Reserved: true, Publishable: true}},
		"bootstrap schema name in a tenant":      {"tenant", cacheSchema, cached, Verdict{Reserved: true}},
		"another schema for a bootstrapped API":  {"root", "v1.clustercachedresources.cache.kcp.io", cached, Verdict{Reserved: true}},
		"bootstrap schema name with another API": {"root", cacheSchema, secrets, Verdict{Reserved: true}},
	}

	for title, cas := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, cas.expected, classifier.Schema(cas.cluster, cas.schema, cas.gr))
		})
	}
}
