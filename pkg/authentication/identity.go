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

package authentication

import (
	"errors"
	"fmt"
	"net/http"
	"net/textproto"

	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
)

// RejectUntrimmedIdentity wraps an authenticator and rejects identities with leading or trailing whitespace in the username, UID, a group or an extra value.
func RejectUntrimmedIdentity(delegate authenticator.Request) authenticator.Request {
	return authenticator.RequestFunc(func(req *http.Request) (*authenticator.Response, bool, error) {
		resp, authenticated, err := delegate.AuthenticateRequest(req)
		if err != nil || !authenticated {
			return resp, authenticated, err
		}
		if resp == nil || resp.User == nil {
			return nil, false, errors.New("authenticated request without user")
		}
		if err := validateTrimmedIdentity(resp.User); err != nil {
			return nil, false, err
		}
		return resp, authenticated, nil
	})
}

func validateTrimmedIdentity(info user.Info) error {
	if !isTrimmed(info.GetName()) {
		return errors.New("username has leading or trailing whitespace")
	}
	if !isTrimmed(info.GetUID()) {
		return errors.New("UID has leading or trailing whitespace")
	}
	for _, group := range info.GetGroups() {
		if !isTrimmed(group) {
			return fmt.Errorf("group %q has leading or trailing whitespace", group)
		}
	}
	for key, values := range info.GetExtra() {
		for _, value := range values {
			if !isTrimmed(value) {
				return fmt.Errorf("extra %q has a value with leading or trailing whitespace", key)
			}
		}
	}
	return nil
}

// isTrimmed uses the same trimming as net/http.
func isTrimmed(value string) bool {
	return textproto.TrimString(value) == value
}
