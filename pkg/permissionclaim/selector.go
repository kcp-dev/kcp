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

package permissionclaim

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
)

// AsSelector returns the label selector for the objects a permission claim selects.
// An invalid selector selects nothing.
func AsSelector(selector apisv1alpha2.PermissionClaimSelector) labels.Selector {
	if selector.MatchAll {
		return labels.Everything()
	}
	result, err := metav1.LabelSelectorAsSelector(&selector.LabelSelector)
	if err != nil {
		return labels.Nothing()
	}
	return result
}
