/*
Copyright 2026 The KCP Authors.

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
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWithUnauthenticatedPaths(t *testing.T) {
	t.Parallel()
	mark := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Served-By", name)
		})
	}
	handler := WithUnauthenticatedPaths(mark("authenticated"), mark("unauthenticated"), []string{"/services/portal", "/auth/apps/"})

	tests := map[string]string{
		"/services/portal":          "unauthenticated",
		"/services/portal/":         "unauthenticated",
		"/services/portal/index.js": "unauthenticated",
		"/services/portalx":         "authenticated",
		"/services/portal-admin/":   "authenticated",
		"/auth/apps":                "unauthenticated",
		"/auth/apps/callback":       "unauthenticated",
		"/auth":                     "authenticated",
		"/clusters/root/version":    "authenticated",
		"/":                         "authenticated",
	}
	for path, want := range tests {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody))
			if got := rec.Header().Get("X-Served-By"); got != want {
				t.Fatalf("%s served by %q, want %q", path, got, want)
			}
		})
	}
}

func TestWithUnauthenticatedPathsNoneConfigured(t *testing.T) {
	t.Parallel()
	authenticated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	if got := WithUnauthenticatedPaths(authenticated, nil, nil); got == nil {
		t.Fatal("nil handler")
	}
	rec := httptest.NewRecorder()
	WithUnauthenticatedPaths(authenticated, nil, nil).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/services/portal/", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
}
