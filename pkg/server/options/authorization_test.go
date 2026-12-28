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
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apiserver/pkg/authorization/authorizer"
)

func TestWithGates(t *testing.T) {
	t.Parallel()

	fixed := func(dec authorizer.Decision, err error) authorizer.Authorizer {
		return authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
			return dec, "", err
		})
	}

	for name, tc := range map[string]struct {
		grant, gate authorizer.Decision
		gateErr     error
		want        authorizer.Decision
	}{
		"allow passes a gate without opinion": {grant: authorizer.DecisionAllow, gate: authorizer.DecisionNoOpinion, want: authorizer.DecisionAllow},
		"gate denies an allow":                {grant: authorizer.DecisionAllow, gate: authorizer.DecisionDeny, want: authorizer.DecisionDeny},
		"gate error does not allow":           {grant: authorizer.DecisionAllow, gate: authorizer.DecisionNoOpinion, gateErr: errors.New("boom"), want: authorizer.DecisionNoOpinion},
		"gate does not grant":                 {grant: authorizer.DecisionNoOpinion, gate: authorizer.DecisionAllow, want: authorizer.DecisionNoOpinion},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dec, _, err := withGates(fixed(tc.grant, nil), fixed(tc.gate, tc.gateErr)).Authorize(t.Context(), authorizer.AttributesRecord{})
			require.Equal(t, tc.gateErr, err)
			require.Equal(t, tc.want, dec)
		})
	}
}
