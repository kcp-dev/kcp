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

package builder

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"

	"k8s.io/apiserver/pkg/authentication/user"

	"github.com/kcp-dev/kcp/pkg/authorization"
)

// TestNewImpersonationConfigConcurrency verifies that newImpersonationConfig
// can be called concurrently with a shared user.Info without causing a race
// on the groups or the Extra map. This is a regression test for
// https://github.com/kcp-dev/kcp/issues/3855.
func TestNewImpersonationConfigConcurrency(t *testing.T) {
	t.Parallel()
	// spare capacity lets an append write into the shared backing array
	groups := make([]string, 2, 8)
	groups[0], groups[1] = "group1", "group2"
	sharedUser := &user.DefaultInfo{
		Name:   "testuser",
		Groups: groups,
		Extra: map[string][]string{
			"existing-key": {"val1", "val2"},
		},
	}

	const goroutines = 100
	var wg sync.WaitGroup
	wg.Add(goroutines)

	for i := range goroutines {
		go func() {
			defer wg.Done()
			group := authorization.APIExportGroup("cluster", fmt.Sprintf("export-%d", i))
			cfg := newImpersonationConfig(sharedUser, group)

			cfg.Groups[0] = "changed"
			cfg.Extra["existing-key"][0] = "changed"
		}()
	}

	wg.Wait()

	assert.Equal(t, []string{"group1", "group2"}, sharedUser.Groups, "original user groups were mutated")
	assert.Equal(t, []string{"val1", "val2"}, sharedUser.Extra["existing-key"], "original user Extra values were mutated")
}
