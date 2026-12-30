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
	"fmt"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kcp-dev/logicalcluster/v3"
	"github.com/kcp-dev/sdk/apis/core"

	rootphase0 "github.com/kcp-dev/kcp/config/root-phase0"
	systemcrds "github.com/kcp-dev/kcp/config/system-crds"
)

//go:generate go run ./gen

// Classifier tells which APIs are reserved and who may publish them.
type Classifier struct {
	// reserved holds the built-in APIs and the system CRDs.
	reserved sets.Set[schema.GroupResource]

	// bootstrapSchemas maps the names of the APIResourceSchemas kcp bootstraps
	// in the root logical cluster to the API they define.
	bootstrapSchemas map[string]schema.GroupResource
	// bootstrapExports holds the resources of the APIExports kcp bootstraps
	// in the root logical cluster.
	bootstrapExports sets.Set[exportedSchema]
}

// exportedSchema is an APIResourceSchema referenced by an APIExport, both by name.
type exportedSchema struct {
	export string
	schema string
}

// New returns a Classifier.
func New() (*Classifier, error) {
	schemas, err := rootphase0.APIResourceSchemas()
	if err != nil {
		return nil, fmt.Errorf("loading the APIResourceSchemas bootstrapped in root: %w", err)
	}
	exports, err := rootphase0.APIExports()
	if err != nil {
		return nil, fmt.Errorf("loading the APIExports bootstrapped in root: %w", err)
	}

	reserved := sets.New(builtIn...)
	for _, gr := range systemcrds.GroupResources() {
		reserved.Insert(schema.GroupResource{Group: gr.Group, Resource: gr.Resource})
	}
	bootstrapSchemas := make(map[string]schema.GroupResource, len(schemas))
	for _, s := range schemas {
		bootstrapSchemas[s.Name] = schema.GroupResource{Group: s.Spec.Group, Resource: s.Spec.Names.Plural}
	}
	bootstrapExports := sets.New[exportedSchema]()
	for _, export := range exports {
		for _, resource := range export.Spec.Resources {
			bootstrapExports.Insert(exportedSchema{export: export.Name, schema: resource.Schema})
		}
	}

	return &Classifier{
		reserved:         reserved,
		bootstrapSchemas: bootstrapSchemas,
		bootstrapExports: bootstrapExports,
	}, nil
}

// Verdict classifies one API for one publisher.
type Verdict struct {
	// Reserved reports whether the API is a built-in API or a system CRD.
	Reserved bool
	// Publishable reports whether the publisher may publish the API.
	Publishable bool
}

// Reserved reports whether gr is a built-in API or a system CRD.
func (c *Classifier) Reserved(gr schema.GroupResource) bool {
	return c.reserved.Has(gr)
}

// Schema classifies gr for the APIResourceSchema schemaName in cluster.
func (c *Classifier) Schema(cluster logicalcluster.Name, schemaName string, gr schema.GroupResource) Verdict {
	reserved := c.reserved.Has(gr)
	return Verdict{
		Reserved:    reserved,
		Publishable: !reserved || c.bootstrapsSchema(cluster, schemaName, gr),
	}
}

// Export classifies gr for the APIExport exportName in cluster publishing it through the APIResourceSchema schemaName.
func (c *Classifier) Export(cluster logicalcluster.Name, exportName, schemaName string, gr schema.GroupResource) Verdict {
	reserved := c.reserved.Has(gr)
	bootstrapped := c.bootstrapsSchema(cluster, schemaName, gr) && c.bootstrapExports.Has(exportedSchema{export: exportName, schema: schemaName})
	return Verdict{
		Reserved:    reserved,
		Publishable: !reserved || bootstrapped,
	}
}

// bootstrapsSchema reports whether kcp bootstraps the APIResourceSchema schemaName for gr in cluster.
func (c *Classifier) bootstrapsSchema(cluster logicalcluster.Name, schemaName string, gr schema.GroupResource) bool {
	bootstrapped, found := c.bootstrapSchemas[schemaName]
	return cluster == core.RootCluster && found && bootstrapped == gr
}
