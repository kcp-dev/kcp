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

package proxy

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/kcp-dev/kcp/pkg/server/proxy/types"
)

func loadMappings(filename string) ([]types.PathMapping, error) {
	mappingData, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}

	var mapping []types.PathMapping
	if err := yaml.Unmarshal(mappingData, &mapping); err != nil {
		return nil, err
	}

	if err := validateMappings(mapping); err != nil {
		return nil, err
	}

	return mapping, nil
}

func validateMappings(mappings []types.PathMapping) error {
	for _, m := range mappings {
		path := m.Path
		if isShardMapping(m) {
			continue
		}
		// /clusters/ is routed by the built-in shard handler; a more specific
		// mapping below it would take precedence in the mux.
		if strings.HasPrefix(path, "/clusters/") {
			return fmt.Errorf("invalid mapping path %q: paths below /clusters/ are reserved", path)
		}
		// The Admin workspace is routed by the front-proxy itself, to the virtual
		// workspace servers of the shards.
		if strings.HasPrefix(path+"/", adminWorkspacePath+"/") {
			return fmt.Errorf("invalid mapping path %q: %s is reserved", path, adminWorkspacePath)
		}

		wildcards := strings.Count(path, "{")
		if wildcards == 0 {
			continue
		}
		if wildcards > 1 || !slices.Contains(strings.Split(path, "/"), clusterWildcard) {
			return fmt.Errorf("invalid mapping path %q: it can have %s once, as a whole path element, and no other path wildcard", path, clusterWildcard)
		}
	}

	return nil
}

func isShardMapping(m types.PathMapping) bool {
	return strings.TrimRight(m.Path, "/") == "/clusters"
}
