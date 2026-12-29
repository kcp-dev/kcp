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

// Package storageproviders selects the built-in APIs of the generic control plane that kcp serves.
package storageproviders

import (
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	flowcontrolv1 "k8s.io/api/flowcontrol/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	controlplaneapiserver "k8s.io/kubernetes/pkg/controlplane/apiserver"
)

// unserved lists the API groups of the generic control plane kcp does not serve.
var unserved = sets.New(
	flowcontrolv1.GroupName,
	autoscalingv1.GroupName,
)

// Served returns the providers of the API groups kcp serves.
func Served(providers []controlplaneapiserver.RESTStorageProvider) []controlplaneapiserver.RESTStorageProvider {
	served := make([]controlplaneapiserver.RESTStorageProvider, 0, len(providers))
	for _, provider := range providers {
		if !unserved.Has(provider.GroupName()) {
			served = append(served, provider)
		}
	}
	return served
}
