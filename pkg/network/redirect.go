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

package network

import (
	"fmt"
	"net/http"

	utilnet "k8s.io/apimachinery/pkg/util/net"
)

// RejectRedirects makes a client fail on a redirect instead of following it.
// It is meant for rest.Config.Wrap, whose wrappers are inherited by copies of the config.
func RejectRedirects(rt http.RoundTripper) http.RoundTripper {
	return &rejectRedirects{delegate: rt}
}

type rejectRedirects struct {
	delegate http.RoundTripper
}

var _ utilnet.RoundTripperWrapper = (*rejectRedirects)(nil)

func (rt *rejectRedirects) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := rt.delegate.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.StatusCode != http.StatusNotModified {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("refusing to follow a redirect (status %d)", resp.StatusCode)
	}
	return resp, nil
}

func (rt *rejectRedirects) WrappedRoundTripper() http.RoundTripper {
	return rt.delegate
}
