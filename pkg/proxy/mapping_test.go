/*
Copyright 2026 The KCP Authors.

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
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kcp-dev/kcp/pkg/server/proxy/types"
)

func writeMappings(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mappings.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadMappingsUnauthenticated(t *testing.T) {
	t.Parallel()
	mappings, err := loadMappings(writeMappings(t, `
- path: /services/portal
  backend: https://hub:9443
  unauthenticated: true
- path: /services/tenancy
  backend: https://hub:9443
- path: /clusters/
  backend: https://shard:6443
`))
	if err != nil {
		t.Fatal(err)
	}
	if !mappings[0].Unauthenticated || mappings[1].Unauthenticated || mappings[2].Unauthenticated {
		t.Fatalf("unauthenticated flags = %v %v %v", mappings[0].Unauthenticated, mappings[1].Unauthenticated, mappings[2].Unauthenticated)
	}
	got := unauthenticatedPaths(mappings, []string{"/auth/apps"})
	if want := []string{"/auth/apps", "/services/portal"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("unauthenticated paths = %v, want %v", got, want)
	}
}

func TestLoadMappingsRefusesUnauthenticatedKCP(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		"the default mapping": "- path: /\n  backend: https://hub:9443\n  unauthenticated: true\n",
		"the shards":          "- path: /clusters/\n  backend: https://shard:6443\n  unauthenticated: true\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := loadMappings(writeMappings(t, content))
			if err == nil || !strings.Contains(err.Error(), "unauthenticated") {
				t.Fatalf("err = %v, want a refusal", err)
			}
		})
	}
}

func TestUnauthenticatedPathsNone(t *testing.T) {
	t.Parallel()
	if got := unauthenticatedPaths([]types.PathMapping{{Path: "/services/x"}}, nil); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}
