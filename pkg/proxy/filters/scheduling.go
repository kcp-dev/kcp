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

package filters

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/klog/v2"

	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	"github.com/kcp-dev/sdk/apis/tenancy"

	"github.com/kcp-dev/kcp/pkg/proxy/scheduling"
	kcpproxy "github.com/kcp-dev/kcp/pkg/server/proxy"
	"github.com/kcp-dev/kcp/pkg/server/requestinfo"
)

// maxWorkspaceBytes is the largest Workspace a shard is picked for. A larger
// request body is passed on unchanged.
const maxWorkspaceBytes = 1 << 20

// WithShardScheduling writes the shard that scheduler picks for the
// LogicalCluster of a new Workspace into the Workspace, as its shard
// annotation, before the request is passed on.
//
// A request is passed on unchanged if it is anything but the creation of a
// Workspace as JSON, or if the Workspace leaves the scheduler nothing to pick,
// see withShard. The shard creating the Workspace then picks the shard.
func WithShardScheduling(handler http.Handler, scheduler *scheduling.Scheduler) http.Handler {
	if scheduler == nil {
		return handler
	}
	requestInfoResolver := requestinfo.NewFactory()

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if isWorkspaceCreationReq(req, requestInfoResolver) {
			if err := scheduleWorkspace(req, scheduler); err != nil {
				utilruntime.HandleError(fmt.Errorf("failed to schedule the LogicalCluster of a new Workspace: %w", err))
			}
		}
		handler.ServeHTTP(w, req)
	})
}

// isWorkspaceCreationReq reports whether req creates a Workspace on a shard.
func isWorkspaceCreationReq(req *http.Request, resolver request.RequestInfoResolver) bool {
	// Only a request for a shard has its /clusters/<name> prefix resolved and
	// stripped, which leaves the path of the resource.
	if kcpproxy.ShardURLFrom(req.Context()) == nil {
		return false
	}

	info, err := resolver.NewRequestInfo(req)
	if err != nil {
		return false
	}
	return info.IsResourceRequest &&
		info.Verb == "create" &&
		info.APIGroup == tenancy.GroupName &&
		info.Resource == "workspaces" &&
		info.Subresource == ""
}

// scheduleWorkspace replaces the body of req, a Workspace, with one naming the
// shard picked by scheduler. The body stays as it is if no shard is picked,
// and on every error.
func scheduleWorkspace(req *http.Request, scheduler *scheduling.Scheduler) error {
	// an invalid content type has no media type
	if mediaType, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type")); mediaType != "application/json" {
		return nil
	}
	if req.Header.Get("Content-Encoding") != "" {
		return nil
	}

	// Read one byte more than allowed to tell a body at the limit from one
	// over it, and hand on what was read in front of the rest in any case.
	read, err := io.ReadAll(io.LimitReader(req.Body, maxWorkspaceBytes+1))
	rest := req.Body
	req.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(read), rest), rest}
	if err != nil {
		return fmt.Errorf("reading the request body: %w", err)
	}
	if len(read) > maxWorkspaceBytes {
		return nil
	}

	scheduled, err := withShard(read, scheduler)
	if errors.Is(err, scheduling.ErrNoShardAvailable) {
		klog.FromContext(req.Context()).V(4).Info("No shard available for scheduling, leaving the choice to the shard creating the Workspace")
		return nil
	}
	if err != nil || scheduled == nil {
		return err
	}

	req.Body = io.NopCloser(bytes.NewReader(scheduled))
	req.ContentLength = int64(len(scheduled))
	req.Header.Set("Content-Length", strconv.Itoa(len(scheduled)))
	return rest.Close()
}

// withShard returns the Workspace with the shard picked by scheduler as its
// shard annotation, or nil if no shard is to be picked for it:
//   - it is not a JSON object, which is left to the shard to reject
//   - it already names a shard, which is the choice of the user
//   - it is mounted, as it then has no LogicalCluster
//   - it selects its location, as the scheduler does not know of selectors
func withShard(workspace []byte, scheduler *scheduling.Scheduler) ([]byte, error) {
	// decode numbers as they are written, they would lose precision as floats
	decoder := json.NewDecoder(bytes.NewReader(workspace))
	decoder.UseNumber()
	var obj map[string]any
	if err := decoder.Decode(&obj); err != nil {
		return nil, nil //nolint:nilerr // an invalid body is left to the shard to reject
	}

	if shard, _, _ := unstructured.NestedString(obj, "metadata", "annotations", corev1alpha1.LogicalClusterShardAnnotationKey); shard != "" {
		return nil, nil
	}
	if mount, found, _ := unstructured.NestedFieldNoCopy(obj, "spec", "mount"); found && mount != nil {
		return nil, nil
	}
	if selector, found, _ := unstructured.NestedFieldNoCopy(obj, "spec", "location", "selector"); found && selector != nil {
		return nil, nil
	}

	shard, err := scheduler.Schedule()
	if err != nil {
		return nil, err
	}
	if err := unstructured.SetNestedField(obj, shard, "metadata", "annotations", corev1alpha1.LogicalClusterShardAnnotationKey); err != nil {
		return nil, nil //nolint:nilerr // malformed metadata is left to the shard to reject
	}
	return json.Marshal(obj)
}
