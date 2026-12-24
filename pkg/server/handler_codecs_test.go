/*
Copyright 2022 The kcp Authors.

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

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/emicklei/go-restful/v3"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
)

func TestMergeCRDsIntoCoreGroupMissingCluster(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		accept      string
		contentType string
		decode      func([]byte, *metav1.Status) error
	}{
		{
			name:        "JSON",
			accept:      "application/json",
			contentType: "application/json",
			decode: func(data []byte, status *metav1.Status) error {
				return json.Unmarshal(data, status)
			},
		},
		{
			name:        "YAML",
			accept:      "application/yaml",
			contentType: "application/yaml",
			decode: func(data []byte, status *metav1.Status) error {
				return yaml.Unmarshal(data, status)
			},
		},
		{
			name:        "unsupported XML falls back to JSON",
			accept:      "application/xml",
			contentType: "application/json",
			decode: func(data []byte, status *metav1.Status) error {
				return json.Unmarshal(data, status)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/widgets", http.NoBody)
			req.Header.Set("Accept", tt.accept)

			info := &request.RequestInfo{
				IsResourceRequest: true,
				APIGroup:          "",
				APIVersion:        "v1",
				Resource:          "widgets",
			}
			req = req.WithContext(request.WithRequestInfo(req.Context(), info))

			recorder := httptest.NewRecorder()
			restfulReq := restful.NewRequest(req)
			restfulRes := restful.NewResponse(recorder)

			filter := mergeCRDsIntoCoreGroup(
				nil,
				func(http.ResponseWriter, *http.Request) {
					t.Fatal("CRD handler should not be called")
				},
				func(http.ResponseWriter, *http.Request) {
					t.Fatal("core handler should not be called")
				},
			)

			filter(restfulReq, restfulRes, &restful.FilterChain{})

			require.Equal(t, http.StatusInternalServerError, recorder.Code)
			require.Equal(t, tt.contentType, recorder.Header().Get("Content-Type"))

			var status metav1.Status
			require.NoError(t, tt.decode(recorder.Body.Bytes(), &status))
			require.Equal(t, metav1.StatusFailure, status.Status)
			require.Equal(t, metav1.StatusReasonInternalError, status.Reason)
			require.Equal(t, int32(http.StatusInternalServerError), status.Code)
		})
	}
}
