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

package helpers

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kcp-dev/sdk/apis/cache"
	"github.com/kcp-dev/sdk/apis/core"
)

// IsRootOnlyGroup reports whether only the root workspace may define APIs in
// group. This is cache.kcp.io: kcp trusts the URLs in its endpoint slices, and
// an export of a workspace's own type by that name must not pass for kcp's.
//
// The reservation is on the APIResourceSchemas and APIExports that define the
// group, not on CRDs: binding root's cache.kcp.io export creates a bound CRD in
// that group in system:bound-crds, as it does for any other export.
func IsRootOnlyGroup(group string) bool {
	return group == cache.GroupName || strings.HasSuffix(group, "."+cache.GroupName)
}

// ValidateRootOnlyGroup returns an error if group may only be defined in the
// root workspace and the request is for another logical cluster.
func ValidateRootOnlyGroup(ctx context.Context, group string) error {
	if !IsRootOnlyGroup(group) {
		return nil
	}
	clusterName, err := request.ClusterNameFrom(ctx)
	if err != nil {
		return fmt.Errorf("failed to retrieve cluster from context: %w", err)
	}
	if clusterName == core.RootCluster {
		return nil
	}
	return fmt.Errorf("%s is a reserved group", group)
}
