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

package apibinding

import (
	"strings"

	"k8s.io/apiserver/pkg/authentication/user"

	"github.com/kcp-dev/logicalcluster/v3"

	authorizationbootstrap "github.com/kcp-dev/kcp/pkg/authorization/bootstrap"
)

// bindingPathGroupPrefix starts every binding group derived from the path of the
// workspace the APIBinding is created in.
const bindingPathGroupPrefix = authorizationbootstrap.SystemKcpBindingGroupPrefix + "path:"

// bindingPathGroups returns one binding group per prefix of path, the most
// specific first, so that a ClusterRoleBinding to the group of one prefix allows
// the bind for every workspace at or below it. An empty, invalid or wildcard
// path gives no groups.
func bindingPathGroups(path logicalcluster.Path) []string {
	// IsValid accepts the wildcard, and a group for it must never exist.
	if !path.IsValid() || path == logicalcluster.Wildcard {
		return nil
	}

	// Split by hand: Path.Parent keeps a system: path whole and never reaches the top.
	segments := strings.Split(path.String(), ":")
	groups := make([]string, 0, len(segments))
	for i := len(segments); i > 0; i-- {
		groups = append(groups, bindingPathGroupPrefix+strings.Join(segments[:i], ":"))
	}
	return groups
}

// bindingGroupsUser returns a user that holds only the binding groups of path,
// so the bind permission can be checked apart from the requester. It has no
// name, so only a binding to one of its groups can match, and no extra, so no
// scope applies. When path gives no groups, there is no such user.
func bindingGroupsUser(path logicalcluster.Path) (user.Info, bool) {
	groups := bindingPathGroups(path)
	if len(groups) == 0 {
		return nil, false
	}
	return &user.DefaultInfo{Groups: groups}, true
}
