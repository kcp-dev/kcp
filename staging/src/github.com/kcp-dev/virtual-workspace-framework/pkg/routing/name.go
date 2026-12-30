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

package routing

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// KubernetesNameSegment returns the Segment for a path wildcard that holds
// the name of a Kubernetes object.
// The consumer reads the value with [http.Request.PathValue].
func KubernetesNameSegment() Segment {
	return func(ctx context.Context, value string) (context.Context, error) {
		if problems := validation.IsDNS1123Subdomain(value); len(problems) > 0 {
			return nil, fmt.Errorf("%q is not a Kubernetes object name: %s", value, strings.Join(problems, ", "))
		}
		return ctx, nil
	}
}
