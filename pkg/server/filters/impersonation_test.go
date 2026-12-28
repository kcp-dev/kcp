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

package filters

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	"k8s.io/apiserver/pkg/endpoints/request"
	rbacregistryvalidation "k8s.io/kubernetes/pkg/registry/rbac/validation"

	authorizationbootstrap "github.com/kcp-dev/kcp/pkg/authorization/bootstrap"
)

func TestValidImpersonation(t *testing.T) {
	t.Parallel()
	var systemUserGroup = "system:user:group"
	nonExistingGroup := "non-existing-group"

	tests := []struct {
		name            string
		userGroups      []string
		requestedGroups []string
		expectedResult  bool
	}{
		{
			name:            "Single group - allowed",
			userGroups:      []string{authorizationbootstrap.SystemMastersGroup},
			requestedGroups: []string{authorizationbootstrap.SystemKcpAdminGroup},
			expectedResult:  true,
		},
		{
			name:            "Multiple groups - allowed",
			userGroups:      []string{authorizationbootstrap.SystemMastersGroup},
			requestedGroups: []string{authorizationbootstrap.SystemKcpAdminGroup, systemUserGroup},
			expectedResult:  true,
		},
		{
			name:            "Single group - not allowed",
			userGroups:      []string{authorizationbootstrap.SystemKcpAdminGroup},
			requestedGroups: []string{authorizationbootstrap.SystemMastersGroup},
			expectedResult:  false,
		},
		{
			name:            "Multiple groups - mixed permissions",
			userGroups:      []string{authorizationbootstrap.SystemKcpAdminGroup},
			requestedGroups: []string{authorizationbootstrap.SystemMastersGroup, systemUserGroup},
			expectedResult:  false,
		},
		{
			name:            "Multiple groups - lower permissions only",
			userGroups:      []string{systemUserGroup},
			requestedGroups: []string{authorizationbootstrap.SystemKcpAdminGroup, authorizationbootstrap.SystemMastersGroup},
			expectedResult:  false,
		},
		{
			name:            "system:authenticated is beyond unprivileged",
			userGroups:      []string{systemUserGroup},
			requestedGroups: []string{user.AllAuthenticated},
			expectedResult:  false,
		},
		{
			name:            "system:authenticated can impersonate itself",
			userGroups:      []string{systemUserGroup, user.AllAuthenticated},
			requestedGroups: []string{user.AllAuthenticated},
			expectedResult:  true,
		},
		{
			name:            "Empty user groups",
			userGroups:      []string{},
			requestedGroups: []string{authorizationbootstrap.SystemKcpAdminGroup},
			expectedResult:  false,
		},
		{
			name:            "Empty requested groups",
			userGroups:      []string{authorizationbootstrap.SystemMastersGroup},
			requestedGroups: []string{},
			expectedResult:  true,
		},
		{
			name:            "Unknown requested group",
			userGroups:      []string{authorizationbootstrap.SystemMastersGroup},
			requestedGroups: []string{nonExistingGroup},
			expectedResult:  true,
		},
		{
			name:            "user is in requesting 'system:authenticated' group without having 'system:authenticated' group",
			userGroups:      []string{"bob"},
			requestedGroups: []string{user.AllAuthenticated},
			expectedResult:  false,
		},
		{
			name:            "user is in requesting 'system:authenticated' group with 'system:authenticated' group",
			userGroups:      []string{"bob", user.AllAuthenticated},
			requestedGroups: []string{user.AllAuthenticated},
			expectedResult:  true,
		},
		{
			name:            "user is in requesting 'system:authenticated' group with privileged group",
			userGroups:      []string{"bob", authorizationbootstrap.SystemMastersGroup},
			requestedGroups: []string{user.AllAuthenticated},
			expectedResult:  true,
		},
		{
			name:            "non-masters cannot impersonate a synthetic initializer group",
			userGroups:      []string{"team-a-users", user.AllAuthenticated},
			requestedGroups: []string{authorizationbootstrap.SystemKcpInitializerGroupPrefix + "root:team-a:rogue"},
			expectedResult:  false,
		},
		{
			name:            "non-masters cannot impersonate a synthetic terminator group",
			userGroups:      []string{"team-a-users", user.AllAuthenticated},
			requestedGroups: []string{authorizationbootstrap.SystemKcpTerminatorGroupPrefix + "root:team-a:rogue"},
			expectedResult:  false,
		},
		{
			name:            "masters can impersonate a synthetic initializer group (lifecycle VW proxy path)",
			userGroups:      []string{authorizationbootstrap.SystemMastersGroup},
			requestedGroups: []string{authorizationbootstrap.SystemKcpInitializerGroupPrefix + "root:team-a:rogue"},
			expectedResult:  true,
		},
		{
			name:            "a user already holding a lifecycle group may re-assert it",
			userGroups:      []string{authorizationbootstrap.SystemKcpInitializerGroupPrefix + "root:team-a:rogue", user.AllAuthenticated},
			requestedGroups: []string{authorizationbootstrap.SystemKcpInitializerGroupPrefix + "root:team-a:rogue"},
			expectedResult:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := validImpersonation(tt.userGroups, tt.requestedGroups)
			if result != tt.expectedResult {
				t.Errorf("checkImpersonation(%v, %v) = %v; want %v",
					tt.userGroups, tt.requestedGroups, result, tt.expectedResult)
			}
		})
	}
}

var _ user.Info = (*mockUser)(nil)

// mockUser represents a mock user for testing purposes.
type mockUser struct {
	Name   string
	UID    string
	Groups []string
	Extra  map[string][]string
}

func (u *mockUser) GetName() string {
	return u.Name
}

func (u *mockUser) GetUID() string {
	return u.UID
}

func (u *mockUser) GetGroups() []string {
	return u.Groups
}

func (u *mockUser) GetExtra() map[string][]string {
	return u.Extra
}

func TestWithImpersonationGatekeeper(t *testing.T) {
	t.Parallel()
	// Define the special groups as per the original code.
	// These should match the groups defined in the main code for accurate privilege simulation.
	const (
		SystemMastersGroup  = authorizationbootstrap.SystemMastersGroup
		SystemKcpAdminGroup = authorizationbootstrap.SystemKcpAdminGroup
	)

	// Define test cases
	tests := []struct {
		name                     string
		impersonateUserHeader    string
		impersonateGroupHeader   []string
		otherHeaders             map[string]string
		user                     user.Info
		expectedStatus           int
		expectedImpersonationKey bool
		expectedOriginalUser     bool
		handlerCalled            bool
	}{
		{
			name:                   "No impersonation headers",
			impersonateUserHeader:  "",
			impersonateGroupHeader: nil,
			user:                   nil,
			expectedStatus:         http.StatusOK,
			handlerCalled:          true,
		},
		{
			name:                   "Impersonation headers present, no user in context",
			impersonateUserHeader:  "impersonated-user",
			impersonateGroupHeader: []string{"group1"},
			user:                   nil,
			expectedStatus:         http.StatusForbidden,
			handlerCalled:          false,
		},
		{
			name:                   "Impersonation headers present, valid impersonation with normal group",
			impersonateUserHeader:  "impersonated-user",
			impersonateGroupHeader: []string{"group1"},
			user: &mockUser{
				Name:   "requester",
				UID:    "uid-123",
				Groups: []string{"group1", "group2"},
				Extra:  nil,
			},
			expectedStatus:           http.StatusOK,
			expectedImpersonationKey: true,
			expectedOriginalUser:     true,
			handlerCalled:            true,
		},
		{
			name:                   "Impersonation headers present, invalid impersonation with higher privilege group",
			impersonateUserHeader:  "impersonated-user",
			impersonateGroupHeader: []string{SystemMastersGroup},
			user: &mockUser{
				Name:   "requester",
				UID:    "uid-456",
				Groups: []string{"group1", "group2"},
				Extra:  nil,
			},
			expectedStatus: http.StatusForbidden,
			handlerCalled:  false,
		},
		{
			name:                   "Impersonation headers present, valid impersonation with same privilege group",
			impersonateUserHeader:  "impersonated-user",
			impersonateGroupHeader: []string{SystemKcpAdminGroup},
			user: &mockUser{
				Name:   "requester",
				UID:    "uid-789",
				Groups: []string{SystemKcpAdminGroup, "group2"},
				Extra:  nil,
			},
			expectedStatus:           http.StatusOK,
			expectedImpersonationKey: true,
			expectedOriginalUser:     true,
			handlerCalled:            true,
		},
		{
			name:                   "Impersonation headers present, invalid impersonation with higher privilege group",
			impersonateUserHeader:  "impersonated-user",
			impersonateGroupHeader: []string{SystemMastersGroup},
			user: &mockUser{
				Name:   "requester",
				UID:    "uid-101",
				Groups: []string{SystemKcpAdminGroup},
				Extra:  nil,
			},
			expectedStatus: http.StatusForbidden,
			handlerCalled:  false,
		},
		{
			name:                   "Impersonation headers present only for groups, invalid impersonation with higher privilege group",
			impersonateGroupHeader: []string{SystemMastersGroup},
			user: &mockUser{
				Name:   "requester",
				UID:    "uid-101",
				Groups: []string{"group1"},
				Extra:  nil,
			},
			expectedStatus: http.StatusForbidden,
			handlerCalled:  false,
		},
		{
			name:                   "Impersonation headers present only for groups, valid impersonation with random group",
			impersonateGroupHeader: []string{"group2"},
			user: &mockUser{
				Name:   "requester",
				UID:    "uid-101",
				Groups: []string{"group1"},
				Extra:  nil,
			},
			expectedStatus:           http.StatusOK,
			expectedImpersonationKey: true,
			expectedOriginalUser:     true,
			handlerCalled:            true,
		},
		{
			name:                   "Impersonation headers present only for groups, invalid impersonation with privileged group",
			impersonateGroupHeader: []string{SystemKcpAdminGroup},
			user: &mockUser{
				Name:   "requester",
				UID:    "uid-101",
				Groups: []string{"group1"},
				Extra:  nil,
			},
			expectedStatus: http.StatusForbidden,
			handlerCalled:  false,
		},
		{
			name: "Impersonation headers present only for extras, valid impersonation",
			otherHeaders: map[string]string{
				"Impersonate-Extra-Super-Secure-data": "bob",
			},
			user: &mockUser{
				Name:   "requester",
				UID:    "uid-101",
				Groups: []string{"group1"},
				Extra:  nil,
			},
			expectedStatus:           http.StatusOK,
			expectedImpersonationKey: true,
			expectedOriginalUser:     true,
			handlerCalled:            true,
		},
		{
			name:                  "Unprivileged requestor cannot inject a reserved kcp extra",
			impersonateUserHeader: "puppet",
			otherHeaders: map[string]string{
				// percent-encoded key, as a client sends it: authentication.kcp.io/reserved
				"Impersonate-Extra-authentication.kcp.io%2Freserved": "value",
			},
			user: &mockUser{
				Name:   "requester",
				UID:    "uid-202",
				Groups: []string{"group1", user.AllAuthenticated},
				Extra:  nil,
			},
			expectedStatus: http.StatusForbidden,
			handlerCalled:  false,
		},
		{
			name:                  "Unprivileged requestor may supply a kcp scopes extra (scopes only narrow access)",
			impersonateUserHeader: "puppet",
			otherHeaders: map[string]string{
				"Impersonate-Extra-authentication.kcp.io%2Fscopes": "cluster:other",
			},
			user: &mockUser{
				Name:   "requester",
				UID:    "uid-203",
				Groups: []string{"group1"},
				Extra:  nil,
			},
			expectedStatus:           http.StatusOK,
			expectedImpersonationKey: true,
			expectedOriginalUser:     true,
			handlerCalled:            true,
		},
		{
			name:                  "Unprivileged requestor may supply a service account cluster name (foreign cluster is out of scope)",
			impersonateUserHeader: "system:serviceaccount:default:default",
			otherHeaders: map[string]string{
				"Impersonate-Extra-authentication.kcp.io%2Fcluster-name": "other-cluster",
			},
			user: &mockUser{
				Name:   "requester",
				UID:    "uid-206",
				Groups: []string{"group1", user.AllAuthenticated},
				Extra:  nil,
			},
			expectedStatus:           http.StatusOK,
			expectedImpersonationKey: true,
			expectedOriginalUser:     true,
			handlerCalled:            true,
		},
		{
			name:                  "Unprivileged requestor may supply a kcp warrant extra (validated and scoped later in WithImpersonationScoping)",
			impersonateUserHeader: "puppet",
			otherHeaders: map[string]string{
				"Impersonate-Extra-authorization.kcp.io%2Fwarrant": `{"groups":["system:masters"]}`,
			},
			user: &mockUser{
				Name:   "requester",
				UID:    "uid-205",
				Groups: []string{"group1", user.AllAuthenticated},
				Extra:  nil,
			},
			expectedStatus:           http.StatusOK,
			expectedImpersonationKey: true,
			expectedOriginalUser:     true,
			handlerCalled:            true,
		},
		{
			name:                  "system:masters requestor may carry any kcp extra (trusted VW path)",
			impersonateUserHeader: "puppet",
			otherHeaders: map[string]string{
				"Impersonate-Extra-authentication.kcp.io%2Freserved": "value",
			},
			user: &mockUser{
				Name:   "requester",
				UID:    "uid-204",
				Groups: []string{authorizationbootstrap.SystemMastersGroup},
				Extra:  nil,
			},
			expectedStatus:           http.StatusOK,
			expectedImpersonationKey: true,
			expectedOriginalUser:     true,
			handlerCalled:            true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			handlerCalledFlag := false

			// Create a mock handler that sets the flag when called
			mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := r.Context()

				impersonationFlag, ok := ctx.Value(impersonationContextKey).(bool)
				assert.True(t, ok, "context should always contain impersonation context key")
				assert.Equal(t, tt.expectedImpersonationKey, impersonationFlag, "impersonation context key should match expected value")

				if tt.expectedOriginalUser {
					user, ok := ctx.Value(originalUserContextKey).(user.Info)
					assert.True(t, ok, "context should include original user (impersonation requestor)")
					assert.Equal(t, tt.user, user, "user stored in context should equal requesting user")
				}

				handlerCalledFlag = true
				w.WriteHeader(http.StatusOK)
			})

			// Wrap the handler with WithImpersonationGatekeeper
			wrappedHandler := WithImpersonationGatekeeper(mockHandler)

			// Create a new HTTP request
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://kcp.io/foo", http.NoBody)

			// Set impersonation headers if present
			if tt.impersonateUserHeader != "" {
				req.Header.Set(authenticationv1.ImpersonateUserHeader, tt.impersonateUserHeader)
			}
			for _, group := range tt.impersonateGroupHeader {
				req.Header.Add(authenticationv1.ImpersonateGroupHeader, group)
			}
			if tt.otherHeaders != nil {
				for key, value := range tt.otherHeaders {
					req.Header.Set(key, value)
				}
			}

			// Set up context with user if provided
			ctx := req.Context()
			if tt.user != nil {
				ctx = request.WithUser(ctx, tt.user)
			}
			req = req.WithContext(ctx)

			// Create a ResponseRecorder to capture the response
			rr := httptest.NewRecorder()

			// Serve the HTTP request
			wrappedHandler.ServeHTTP(rr, req)

			// Assert the expected status code
			assert.Equal(t, tt.expectedStatus, rr.Code, "Unexpected status code")

			// Assert whether the handler was called
			assert.Equal(t, tt.handlerCalled, handlerCalledFlag, "Handler called state mismatch")
		})
	}
}

// TestWithScoping tests the WithScoping middleware.
func TestWithScoping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name               string
		originalUser       user.Info
		impersonatedUser   user.Info
		cluster            *request.Cluster
		expectedStatus     int
		handlerCalled      bool
		expectedExtraScope string
		expectedWarrants   []string
		noImpersonationKey bool
	}{
		{
			name:               "no scoping marker. Programmers error.",
			originalUser:       &mockUser{Name: "original-user"},
			impersonatedUser:   &mockUser{Name: "test-user", UID: "uid-123", Groups: []string{"group1"}, Extra: nil},
			cluster:            &request.Cluster{Name: "cluster-1"},
			expectedStatus:     http.StatusInternalServerError,
			handlerCalled:      false,
			noImpersonationKey: true,
		},
		{
			name:             "No user in context",
			originalUser:     &mockUser{Name: "original-user"},
			impersonatedUser: nil,
			cluster:          &request.Cluster{Name: "cluster-1"},
			expectedStatus:   http.StatusInternalServerError,
			handlerCalled:    false,
		},
		{
			name:         "No cluster in context",
			originalUser: &mockUser{Name: "original-user"},
			impersonatedUser: &mockUser{
				Name:   "test-user",
				UID:    "uid-123",
				Groups: []string{"group1"},
				Extra:  nil,
			},
			expectedStatus: http.StatusInternalServerError,
			handlerCalled:  false,
		},
		{
			name:         "Valid user and cluster with no existing extra scopes",
			originalUser: &mockUser{Name: "original-user"},
			impersonatedUser: &mockUser{
				Name:   "test-user",
				UID:    "uid-456",
				Groups: []string{"group1"},
				Extra:  nil,
			},
			cluster:            &request.Cluster{Name: "cluster-2"},
			expectedStatus:     http.StatusOK,
			handlerCalled:      true,
			expectedExtraScope: "cluster:cluster-2",
		},
		{
			name:         "Valid user and cluster with existing extra scopes",
			originalUser: &mockUser{Name: "original-user"},
			impersonatedUser: &mockUser{
				Name:   "test-user",
				UID:    "uid-789",
				Groups: []string{"group1"},
				Extra: map[string][]string{
					"existing.key": {"value1"},
				},
			},
			cluster:            &request.Cluster{Name: "cluster-3"},
			expectedStatus:     http.StatusOK,
			handlerCalled:      true,
			expectedExtraScope: "cluster:cluster-3",
		},
		{
			name:         "Original user was part of system:masters group",
			originalUser: &mockUser{Name: "original-user", Groups: []string{"system:masters"}},
			impersonatedUser: &mockUser{
				Name: "test-user",
				UID:  "uid-789",
				Extra: map[string][]string{
					rbacregistryvalidation.WarrantExtraKey: {`{"user":"w","groups":["system:kcp:admin"]}`},
				},
			},
			cluster:            &request.Cluster{Name: "cluster-4"},
			expectedStatus:     http.StatusOK,
			handlerCalled:      true,
			expectedExtraScope: "",
			// warrants of system:masters are left untouched.
			expectedWarrants: []string{`{"user":"w","groups":["system:kcp:admin"]}`},
		},
		{
			name:         "Client-supplied warrant without scope gets scoped to the cluster",
			originalUser: &mockUser{Name: "original-user"},
			impersonatedUser: &mockUser{
				Name: "test-user",
				UID:  "uid-900",
				Extra: map[string][]string{
					rbacregistryvalidation.WarrantExtraKey: {`{"user":"w","groups":["team"]}`},
				},
			},
			cluster:            &request.Cluster{Name: "cluster-5"},
			expectedStatus:     http.StatusOK,
			handlerCalled:      true,
			expectedExtraScope: "cluster:cluster-5",
			expectedWarrants:   []string{`{"user":"w","groups":["team"],"extra":{"authentication.kcp.io/scopes":["cluster:cluster-5"]}}`},
		},
		// Locks in that a warrant cannot mint a privileged group: the authorizers
		// treat warrant groups like the groups of the user itself.
		{
			name:         "Warrant carrying privileged groups is forbidden",
			originalUser: &mockUser{Name: "original-user", Groups: []string{"system:authenticated"}},
			impersonatedUser: &mockUser{
				Name: "test-user",
				UID:  "uid-910",
				Extra: map[string][]string{
					rbacregistryvalidation.WarrantExtraKey: {`{"user":"w","groups":["system:kcp:external-logical-cluster-admin","system:kcp:admin"]}`},
				},
			},
			cluster:        &request.Cluster{Name: "cluster-14"},
			expectedStatus: http.StatusForbidden,
			handlerCalled:  false,
		},
		{
			name:         "Warrant carrying system:masters is forbidden",
			originalUser: &mockUser{Name: "original-user", Groups: []string{"system:kcp:admin"}},
			impersonatedUser: &mockUser{
				Name: "test-user",
				UID:  "uid-911",
				Extra: map[string][]string{
					rbacregistryvalidation.WarrantExtraKey: {`{"user":"w","groups":["system:masters"]}`},
				},
			},
			cluster:        &request.Cluster{Name: "cluster-15"},
			expectedStatus: http.StatusForbidden,
			handlerCalled:  false,
		},
		{
			name:         "Warrant carrying a lifecycle group is forbidden",
			originalUser: &mockUser{Name: "original-user"},
			impersonatedUser: &mockUser{
				Name: "test-user",
				UID:  "uid-912",
				Extra: map[string][]string{
					rbacregistryvalidation.WarrantExtraKey: {`{"user":"w","groups":["system:kcp:initializer:root:universal"]}`},
				},
			},
			cluster:        &request.Cluster{Name: "cluster-16"},
			expectedStatus: http.StatusForbidden,
			handlerCalled:  false,
		},
		{
			name:         "Nested warrant carrying a privileged group is forbidden",
			originalUser: &mockUser{Name: "original-user"},
			impersonatedUser: &mockUser{
				Name: "test-user",
				UID:  "uid-913",
				Extra: map[string][]string{
					rbacregistryvalidation.WarrantExtraKey: {`{"user":"outer","extra":{"authorization.kcp.io/warrant":["{\"user\":\"inner\",\"groups\":[\"system:kcp:logical-cluster-admin\"]}"]}}`},
				},
			},
			cluster:        &request.Cluster{Name: "cluster-17"},
			expectedStatus: http.StatusForbidden,
			handlerCalled:  false,
		},
		{
			name:         "Warrant carrying a privileged group the requester holds is scoped and allowed",
			originalUser: &mockUser{Name: "original-user", Groups: []string{"system:kcp:admin"}},
			impersonatedUser: &mockUser{
				Name: "test-user",
				UID:  "uid-914",
				Extra: map[string][]string{
					rbacregistryvalidation.WarrantExtraKey: {`{"user":"w","groups":["system:kcp:admin"]}`},
				},
			},
			cluster:            &request.Cluster{Name: "cluster-18"},
			expectedStatus:     http.StatusOK,
			handlerCalled:      true,
			expectedExtraScope: "cluster:cluster-18",
			expectedWarrants:   []string{`{"user":"w","groups":["system:kcp:admin"],"extra":{"authentication.kcp.io/scopes":["cluster:cluster-18"]}}`},
		},
		{
			name:         "Warrant carrying a reserved kcp.io extra is forbidden",
			originalUser: &mockUser{Name: "original-user"},
			impersonatedUser: &mockUser{
				Name: "test-user",
				UID:  "uid-915",
				Extra: map[string][]string{
					rbacregistryvalidation.WarrantExtraKey: {`{"user":"w","extra":{"authentication.kcp.io/reserved":["value"]}}`},
				},
			},
			cluster:        &request.Cluster{Name: "cluster-19"},
			expectedStatus: http.StatusForbidden,
			handlerCalled:  false,
		},
		{
			name:         "Client-supplied warrant with foreign scope is intersected with the cluster",
			originalUser: &mockUser{Name: "original-user"},
			impersonatedUser: &mockUser{
				Name: "test-user",
				UID:  "uid-901",
				Extra: map[string][]string{
					rbacregistryvalidation.WarrantExtraKey: {`{"user":"w","extra":{"authentication.kcp.io/scopes":["cluster:other"]}}`},
				},
			},
			cluster:            &request.Cluster{Name: "cluster-6"},
			expectedStatus:     http.StatusOK,
			handlerCalled:      true,
			expectedExtraScope: "cluster:cluster-6",
			expectedWarrants:   []string{`{"user":"w","extra":{"authentication.kcp.io/scopes":["cluster:other","cluster:cluster-6"]}}`},
		},
		{
			name:         "Service account impersonated with the request cluster as cluster name is allowed",
			originalUser: &mockUser{Name: "original-user"},
			impersonatedUser: &mockUser{
				Name:  "system:serviceaccount:default:sa",
				UID:   "uid-903",
				Extra: map[string][]string{"authentication.kcp.io/cluster-name": {"cluster-8"}},
			},
			cluster:            &request.Cluster{Name: "cluster-8"},
			expectedStatus:     http.StatusOK,
			handlerCalled:      true,
			expectedExtraScope: "cluster:cluster-8",
		},
		{
			name:         "Service account impersonated with a foreign cluster name is forbidden",
			originalUser: &mockUser{Name: "original-user"},
			impersonatedUser: &mockUser{
				Name:  "system:serviceaccount:default:sa",
				UID:   "uid-904",
				Extra: map[string][]string{"authentication.kcp.io/cluster-name": {"victim"}},
			},
			cluster:        &request.Cluster{Name: "cluster-9"},
			expectedStatus: http.StatusForbidden,
			handlerCalled:  false,
		},
		{
			name:         "Warrant claiming a foreign service account cluster name is forbidden",
			originalUser: &mockUser{Name: "original-user"},
			impersonatedUser: &mockUser{
				Name: "test-user",
				UID:  "uid-905",
				Extra: map[string][]string{
					rbacregistryvalidation.WarrantExtraKey: {`{"user":"system:serviceaccount:default:controller","extra":{"authentication.kcp.io/cluster-name":["victim"]}}`},
				},
			},
			cluster:        &request.Cluster{Name: "cluster-10"},
			expectedStatus: http.StatusForbidden,
			handlerCalled:  false,
		},
		{
			name:         "Nested warrant claiming a foreign service account cluster name is forbidden",
			originalUser: &mockUser{Name: "original-user"},
			impersonatedUser: &mockUser{
				Name: "test-user",
				UID:  "uid-906",
				Extra: map[string][]string{
					rbacregistryvalidation.WarrantExtraKey: {`{"user":"outer","extra":{"authorization.kcp.io/warrant":["{\"user\":\"system:serviceaccount:default:controller\",\"extra\":{\"authentication.kcp.io/cluster-name\":[\"victim\"]}}"]}}`},
				},
			},
			cluster:        &request.Cluster{Name: "cluster-11"},
			expectedStatus: http.StatusForbidden,
			handlerCalled:  false,
		},
		{
			name:         "Warrant claiming the request cluster as service account cluster name is scoped and allowed",
			originalUser: &mockUser{Name: "original-user"},
			impersonatedUser: &mockUser{
				Name: "test-user",
				UID:  "uid-907",
				Extra: map[string][]string{
					rbacregistryvalidation.WarrantExtraKey: {`{"user":"system:serviceaccount:default:controller","extra":{"authentication.kcp.io/cluster-name":["cluster-12"]}}`},
				},
			},
			cluster:            &request.Cluster{Name: "cluster-12"},
			expectedStatus:     http.StatusOK,
			handlerCalled:      true,
			expectedExtraScope: "cluster:cluster-12",
			expectedWarrants:   []string{`{"user":"system:serviceaccount:default:controller","extra":{"authentication.kcp.io/cluster-name":["cluster-12"],"authentication.kcp.io/scopes":["cluster:cluster-12"]}}`},
		},
		{
			name:         "system:masters may carry a warrant with a foreign service account cluster name (trusted VW path)",
			originalUser: &mockUser{Name: "original-user", Groups: []string{"system:masters"}},
			impersonatedUser: &mockUser{
				Name: "test-user",
				UID:  "uid-908",
				Extra: map[string][]string{
					rbacregistryvalidation.WarrantExtraKey: {`{"user":"system:serviceaccount:default:rest","groups":["system:kcp:admin"],"extra":{"authentication.kcp.io/cluster-name":["target"]}}`},
				},
			},
			cluster:          &request.Cluster{Name: "cluster-13"},
			expectedStatus:   http.StatusOK,
			handlerCalled:    true,
			expectedWarrants: []string{`{"user":"system:serviceaccount:default:rest","groups":["system:kcp:admin"],"extra":{"authentication.kcp.io/cluster-name":["target"]}}`},
		},
		{
			name:         "Nested warrants are scoped recursively and malformed warrants are dropped",
			originalUser: &mockUser{Name: "original-user"},
			impersonatedUser: &mockUser{
				Name: "test-user",
				UID:  "uid-902",
				Extra: map[string][]string{
					rbacregistryvalidation.WarrantExtraKey: {
						`{"user":"outer","extra":{"authorization.kcp.io/warrant":["{\"user\":\"inner\",\"groups\":[\"team\"]}"]}}`,
						`not-json`,
					},
				},
			},
			cluster:            &request.Cluster{Name: "cluster-7"},
			expectedStatus:     http.StatusOK,
			handlerCalled:      true,
			expectedExtraScope: "cluster:cluster-7",
			expectedWarrants: []string{
				`{"user":"outer","extra":{"authentication.kcp.io/scopes":["cluster:cluster-7"],"authorization.kcp.io/warrant":["{\"user\":\"inner\",\"groups\":[\"team\"],\"extra\":{\"authentication.kcp.io/scopes\":[\"cluster:cluster-7\"]}}"]}}`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			called := false

			// Create a mock handler that sets the flag when called
			mock := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true

				// Retrieve the user from the context to verify extra scopes
				u, exists := request.UserFrom(r.Context())
				if !exists {
					t.Errorf("Expected user in context, but not found")
					responsewriters.InternalError(w, r, fmt.Errorf("no user in context"))
					return
				}

				// Verify that the extra scope is correctly added
				extra := u.GetExtra()
				expectedScope := tt.expectedExtraScope
				if expectedScope != "" {
					scopes, ok := extra["authentication.kcp.io/scopes"]
					assert.True(t, ok, "Expected 'authentication.kcp.io/scopes' in user extra")
					assert.Contains(t, scopes, expectedScope, "Expected scope not found in user extra")
				}
				if tt.expectedWarrants != nil {
					assert.Equal(t, tt.expectedWarrants, extra[rbacregistryvalidation.WarrantExtraKey], "Unexpected warrants in user extra")
				}

				w.WriteHeader(http.StatusOK)
			})
			wrapped := WithImpersonationScoping(mock)

			// prepare the request
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://kcp.io/foo", http.NoBody)
			ctx := req.Context()
			if !tt.noImpersonationKey {
				ctx = context.WithValue(ctx, impersonationContextKey, true)
				ctx = context.WithValue(ctx, originalUserContextKey, tt.originalUser)
			}
			if tt.impersonatedUser != nil {
				ctx = request.WithUser(ctx, tt.impersonatedUser)
			}
			if tt.cluster != nil {
				ctx = request.WithCluster(ctx, *tt.cluster)
			}
			req = req.WithContext(ctx)

			// send the request
			rr := httptest.NewRecorder()
			wrapped.ServeHTTP(rr, req)

			// Assert the expected status code
			assert.Equal(t, tt.expectedStatus, rr.Code, "Unexpected status code")
			assert.Equal(t, tt.handlerCalled, called, "Handler called state mismatch")
		})
	}
}
