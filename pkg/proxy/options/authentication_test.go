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

package options

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewAuthenticationDropsTheBindingGroupPrefixByDefault(t *testing.T) {
	t.Parallel()
	auth := NewAuthentication()

	require.Contains(t, auth.DropGroups, "system:kcp:binding:*",
		"the front proxy must strip the groups APIBinding admission checks the bind permission for, so no client can assert them")
}
