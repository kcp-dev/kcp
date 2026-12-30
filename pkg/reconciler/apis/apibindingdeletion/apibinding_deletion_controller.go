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

package apibindingdeletion

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	kcpcache "github.com/kcp-dev/apimachinery/v2/pkg/cache"
	kcpapiextensionsv1informers "github.com/kcp-dev/client-go/apiextensions/informers/apiextensions/v1"
	kcpmetadata "github.com/kcp-dev/client-go/metadata"
	"github.com/kcp-dev/logicalcluster/v3"
	apisv1alpha1 "github.com/kcp-dev/sdk/apis/apis/v1alpha1"
	apisv1alpha2 "github.com/kcp-dev/sdk/apis/apis/v1alpha2"
	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"
	conditionsv1alpha1 "github.com/kcp-dev/sdk/apis/third_party/conditions/apis/conditions/v1alpha1"
	"github.com/kcp-dev/sdk/apis/third_party/conditions/util/conditions"
	kcpclientset "github.com/kcp-dev/sdk/client/clientset/versioned/cluster"
	apisv1alpha2client "github.com/kcp-dev/sdk/client/clientset/versioned/typed/apis/v1alpha2"
	apisv1alpha1informers "github.com/kcp-dev/sdk/client/informers/externalversions/apis/v1alpha1"
	apisv1alpha2informers "github.com/kcp-dev/sdk/client/informers/externalversions/apis/v1alpha2"
	corev1alpha1informers "github.com/kcp-dev/sdk/client/informers/externalversions/core/v1alpha1"
	apisv1alpha1listers "github.com/kcp-dev/sdk/client/listers/apis/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/indexers"
	"github.com/kcp-dev/kcp/pkg/informer"
	"github.com/kcp-dev/kcp/pkg/logging"
	"github.com/kcp-dev/kcp/pkg/permissionclaim"
	"github.com/kcp-dev/kcp/pkg/reconciler/committer"
	"github.com/kcp-dev/kcp/pkg/reconciler/core/logicalclusterdeletion/deletion"
)

const (
	ControllerName = "kcp-apibindingdeletion"

	APIBindingFinalizer = "apis.kcp.io/apibinding-finalizer"

	DeletionRecheckEstimateSeconds = 5

	// ResourceDeletionFailedReason is the reason for condition BindingResourceDeleteSuccess that deletion of
	// some CRs is failed.
	ResourceDeletionFailedReason = "ResourceDeletionFailed"

	// ResourceRemainingReason is the reason for condition BindingResourceDeleteSuccess that some CR resource still
	// exists when apibinding is deleting.
	ResourceRemainingReason = "SomeResourcesRemain"

	// ResourceFinalizersRemainReason is the reason for condition BindingResourceDeleteSuccess that finalizers on some
	// CRs still exist.
	ResourceFinalizersRemainReason = "SomeFinalizersRemain"

	// PermissionClaimLabelsRemainReason is the reason for condition BindingResourceDeleteSuccess that the
	// permission claim labels of this APIBinding have not been withdrawn from the claimed resources yet.
	PermissionClaimLabelsRemainReason = permissionclaim.LabelsRemainReason

	// WaitingForSuccessorReason is the reason for condition BindingResourceDeleteSuccess that instances of some
	// bound resources are intentionally kept per deletionPolicy=WaitForSuccessor, holding the finalizer until a
	// successor APIBinding adopts them.
	WaitingForSuccessorReason = "WaitingForSuccessor"
)

func NewController(
	metadataClient kcpmetadata.ClusterInterface,
	kcpClusterClient kcpclientset.ClusterInterface,
	apiBindingInformer apisv1alpha2informers.APIBindingClusterInformer,
	apiExportInformer, globalAPIExportInformer apisv1alpha2informers.APIExportClusterInformer,
	apiResourceSchemaInformer, globalAPIResourceSchemaInformer apisv1alpha1informers.APIResourceSchemaClusterInformer,
	logicalClusterInformer corev1alpha1informers.LogicalClusterClusterInformer,
	crdInformer kcpapiextensionsv1informers.CustomResourceDefinitionClusterInformer,
) *Controller {
	c := &Controller{
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{
				Name: ControllerName,
			},
		),
		listResources: func(ctx context.Context, cluster logicalcluster.Path, gvr schema.GroupVersionResource) (*metav1.PartialObjectMetadataList, error) {
			return metadataClient.Cluster(cluster).Resource(gvr).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
		},
		deleteResources: func(ctx context.Context, cluster logicalcluster.Path, gvr schema.GroupVersionResource, namespace string) error {
			background := metav1.DeletePropagationBackground
			opts := metav1.DeleteOptions{PropagationPolicy: &background}
			return metadataClient.Cluster(cluster).Resource(gvr).Namespace(namespace).DeleteCollection(ctx, opts, metav1.ListOptions{})
		},
		getAPIBinding: func(cluster logicalcluster.Name, name string) (*apisv1alpha2.APIBinding, error) {
			return apiBindingInformer.Lister().Cluster(cluster).Get(name)
		},
		listAPIBindings: func(cluster logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error) {
			return apiBindingInformer.Lister().Cluster(cluster).List(labels.Everything())
		},
		getAPIExportByPath: func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error) {
			return indexers.ByPathAndNameWithFallback[*apisv1alpha2.APIExport](apisv1alpha2.Resource("apiexports"), apiExportInformer.Informer().GetIndexer(), globalAPIExportInformer.Informer().GetIndexer(), path, name)
		},
		getAPIResourceSchema: informer.NewScopedGetterWithFallback[*apisv1alpha1.APIResourceSchema, apisv1alpha1listers.APIResourceSchemaLister](apiResourceSchemaInformer.Lister(), globalAPIResourceSchemaInformer.Lister()),
		getLogicalCluster: func(cluster logicalcluster.Name) (*corev1alpha1.LogicalCluster, error) {
			return logicalClusterInformer.Lister().Cluster(cluster).Get(corev1alpha1.LogicalClusterName)
		},
		getCRD: func(cluster logicalcluster.Name, name string) (*apiextensionsv1.CustomResourceDefinition, error) {
			return crdInformer.Lister().Cluster(cluster).Get(name)
		},
		commit: committer.NewCommitter[*APIBinding, Patcher, *APIBindingSpec, *APIBindingStatus](kcpClusterClient.ApisV1alpha2().APIBindings()),
	}

	// Ensure the index used by getAPIExportByPath exists. AddIfNotPresentOrDie is
	// idempotent across the controllers sharing these informer instances.
	indexers.AddIfNotPresentOrDie(apiExportInformer.Informer().GetIndexer(), cache.Indexers{
		indexers.ByLogicalClusterPathAndName: indexers.IndexByLogicalClusterPathAndName,
	})
	indexers.AddIfNotPresentOrDie(globalAPIExportInformer.Informer().GetIndexer(), cache.Indexers{
		indexers.ByLogicalClusterPathAndName: indexers.IndexByLogicalClusterPathAndName,
	})

	_, _ = apiBindingInformer.Informer().AddEventHandler(cache.FilteringResourceEventHandler{
		FilterFunc: func(obj interface{}) bool {
			switch obj := obj.(type) {
			case *apisv1alpha2.APIBinding:
				return !obj.DeletionTimestamp.IsZero()
			default:
				return false
			}
		},
		Handler: cache.ResourceEventHandlerFuncs{
			AddFunc:    func(obj interface{}) { c.enqueue(obj) },
			UpdateFunc: func(_, obj interface{}) { c.enqueue(obj) },
		},
	})

	return c
}

type APIBinding = apisv1alpha2.APIBinding
type APIBindingSpec = apisv1alpha2.APIBindingSpec
type APIBindingStatus = apisv1alpha2.APIBindingStatus
type Patcher = apisv1alpha2client.APIBindingInterface
type Resource = committer.Resource[*APIBindingSpec, *APIBindingStatus]
type CommitFunc = func(context.Context, *Resource, *Resource) error

type Controller struct {
	queue workqueue.TypedRateLimitingInterface[string]

	listResources   func(ctx context.Context, cluster logicalcluster.Path, gvr schema.GroupVersionResource) (*metav1.PartialObjectMetadataList, error)
	deleteResources func(ctx context.Context, cluster logicalcluster.Path, gvr schema.GroupVersionResource, namespace string) error

	getAPIBinding        func(cluster logicalcluster.Name, name string) (*apisv1alpha2.APIBinding, error)
	listAPIBindings      func(cluster logicalcluster.Name) ([]*apisv1alpha2.APIBinding, error)
	getAPIExportByPath   func(path logicalcluster.Path, name string) (*apisv1alpha2.APIExport, error)
	getAPIResourceSchema func(cluster logicalcluster.Name, name string) (*apisv1alpha1.APIResourceSchema, error)
	getLogicalCluster    func(cluster logicalcluster.Name) (*corev1alpha1.LogicalCluster, error)
	getCRD               func(cluster logicalcluster.Name, name string) (*apiextensionsv1.CustomResourceDefinition, error)

	commit CommitFunc
}

func (c *Controller) enqueue(obj interface{}) {
	key, err := kcpcache.DeletionHandlingMetaClusterNamespaceKeyFunc(obj)
	if err != nil {
		utilruntime.HandleError(err)
		return
	}
	logger := logging.WithQueueKey(logging.WithReconciler(klog.Background(), ControllerName), key)
	logger.V(4).Info("queueing APIBinding")
	c.queue.Add(key)
}

func (c *Controller) Start(ctx context.Context, numThreads int) {
	defer utilruntime.HandleCrash()
	defer c.queue.ShutDown()

	logger := logging.WithReconciler(klog.FromContext(ctx), ControllerName)
	ctx = klog.NewContext(ctx, logger)
	logger.Info("Starting controller")
	defer logger.Info("Shutting down controller")

	for range numThreads {
		go wait.Until(func() { c.startWorker(ctx) }, time.Second, ctx.Done())
	}

	<-ctx.Done()
}

func (c *Controller) startWorker(ctx context.Context) {
	for c.processNextWorkItem(ctx) {
	}
}

func (c *Controller) processNextWorkItem(ctx context.Context) bool {
	// Wait until there is a new item in the working queue
	k, quit := c.queue.Get()
	if quit {
		return false
	}
	key := k

	logger := logging.WithQueueKey(klog.FromContext(ctx), key)
	ctx = klog.NewContext(ctx, logger)
	logger.V(4).Info("processing key")

	// No matter what, tell the queue we're done with this key, to unblock
	// other workers.
	defer c.queue.Done(key)

	err := c.process(ctx, key)

	if err == nil {
		// no error, forget this entry and return
		c.queue.Forget(key)
		return true
	}

	var estimate *deletion.ResourcesRemainingError
	if errors.As(err, &estimate) {
		t := estimate.Estimate/2 + 1
		duration := time.Duration(t) * time.Second
		logger.V(3).Info("custom resources remaining for APIBinding, waiting", "duration", duration)
		c.queue.AddAfter(key, duration)
	} else {
		// rather than wait for a full resync, re-add the workspace to the queue to be processed
		c.queue.AddRateLimited(key)
		utilruntime.HandleError(fmt.Errorf("deletion of apibinding %v failed: %w", key, err))
	}

	return true
}

func (c *Controller) process(ctx context.Context, key string) error {
	logger := klog.FromContext(ctx)
	startTime := time.Now()
	cluster, _, name, err := kcpcache.SplitMetaClusterNamespaceKey(key)
	if err != nil {
		utilruntime.HandleError(err)
		return nil
	}
	clusterName := logicalcluster.Name(cluster.String()) // TODO: remove when SplitMetaClusterNamespaceKey is updated

	defer func() {
		logger.V(4).Info("finished syncing", "duration", time.Since(startTime))
	}()

	apibinding, deleteErr := c.getAPIBinding(clusterName, name)
	if apierrors.IsNotFound(deleteErr) {
		logger.V(3).Info("APIBinding has been deleted")
		return nil
	}
	if deleteErr != nil {
		utilruntime.HandleError(fmt.Errorf("unable to retrieve apibinding %v from store: %w", key, deleteErr))
		return deleteErr
	}
	logger = logging.WithObject(logger, apibinding)
	ctx = klog.NewContext(ctx, logger)

	if apibinding.DeletionTimestamp.IsZero() {
		return nil
	}

	oldResource := &Resource{ObjectMeta: apibinding.ObjectMeta, Spec: &apibinding.Spec, Status: &apibinding.Status}
	apibindingCopy := apibinding.DeepCopy()
	resourceRemaining, deleteErr := c.deleteAllCRs(ctx, apibindingCopy)
	if deleteErr != nil {
		conditions.MarkFalse(
			apibindingCopy,
			apisv1alpha2.BindingResourceDeleteSuccess,
			ResourceDeletionFailedReason,
			conditionsv1alpha1.ConditionSeverityError,
			"%v",
			deleteErr,
		)

		newResource := &Resource{ObjectMeta: apibindingCopy.ObjectMeta, Spec: &apibindingCopy.Spec, Status: &apibindingCopy.Status}
		if err := c.commit(ctx, oldResource, newResource); err != nil {
			return err
		}

		return deleteErr
	}

	apibindingCopy, remainingErr := c.mutateResourceRemainingStatus(resourceRemaining, apibindingCopy)
	if remainingErr != nil {
		newResource := &Resource{ObjectMeta: apibindingCopy.ObjectMeta, Spec: &apibindingCopy.Spec, Status: &apibindingCopy.Status}
		if err := c.commit(ctx, oldResource, newResource); err != nil {
			return err
		}

		return remainingErr
	}

	// The permissionclaimlabel controller withdraws the claim labels of a deleting APIBinding from
	// the claimed resources once the condition below tells it that all CRs are gone, and clears
	// status.appliedPermissionClaims when that is done. Hold the finalizer until then: the labels
	// are the only thing scoping wildcard access to claimed resources in the APIExport virtual
	// workspace, so they must not outlive the binding.
	if remaining := len(apibindingCopy.Status.AppliedPermissionClaims); remaining > 0 {
		conditions.MarkFalse(
			apibindingCopy,
			apisv1alpha2.BindingResourceDeleteSuccess,
			PermissionClaimLabelsRemainReason,
			conditionsv1alpha1.ConditionSeverityError,
			"waiting for %d permission claim(s) to be withdrawn from the claimed resources",
			remaining,
		)
		newResource := &Resource{ObjectMeta: apibindingCopy.ObjectMeta, Spec: &apibindingCopy.Spec, Status: &apibindingCopy.Status}
		if err := c.commit(ctx, oldResource, newResource); err != nil {
			return err
		}
		return fmt.Errorf("%d permission claim(s) of APIBinding %s|%s still applied", remaining, clusterName, name)
	}

	// Commit the status update from mutateResourceRemainingStatus first.
	// The committer rejects simultaneous spec/metadata + status changes, so the
	// finalizer removal below must go in a separate patch.
	statusResource := &Resource{ObjectMeta: apibindingCopy.ObjectMeta, Spec: &apibindingCopy.Spec, Status: &apibindingCopy.Status}
	if err := c.commit(ctx, oldResource, statusResource); err != nil {
		return err
	}

	filtered := make([]string, 0, len(apibindingCopy.Finalizers))
	for i := range apibindingCopy.Finalizers {
		if apibindingCopy.Finalizers[i] == APIBindingFinalizer {
			continue
		}
		filtered = append(filtered, apibindingCopy.Finalizers[i])
	}
	if len(apibindingCopy.Finalizers) == len(filtered) {
		return nil
	}
	finalizersCopy := apibindingCopy.DeepCopy()
	finalizersCopy.Finalizers = filtered
	logger.V(2).Info("finalizing APIBinding")
	oldResource = &Resource{ObjectMeta: apibindingCopy.ObjectMeta, Spec: &apibindingCopy.Spec, Status: &apibindingCopy.Status}
	newResource := &Resource{ObjectMeta: finalizersCopy.ObjectMeta, Spec: &finalizersCopy.Spec, Status: &finalizersCopy.Status}
	return c.commit(ctx, oldResource, newResource)
}

func (c *Controller) mutateResourceRemainingStatus(resourceRemaining gvrDeletionMetadataTotal, apibinding *apisv1alpha2.APIBinding) (*apisv1alpha2.APIBinding, error) {
	if len(resourceRemaining.finalizersToNumRemaining) != 0 {
		// requeue if there are still remaining finalizers
		remainingByFinalizer := []string{}
		for finalizer, numRemaining := range resourceRemaining.finalizersToNumRemaining {
			if numRemaining == 0 {
				continue
			}
			remainingByFinalizer = append(remainingByFinalizer, fmt.Sprintf("%s in %d resource instances", finalizer, numRemaining))
		}
		// sort for stable updates
		sort.Strings(remainingByFinalizer)
		conditions.MarkFalse(
			apibinding,
			apisv1alpha2.BindingResourceDeleteSuccess,
			ResourceFinalizersRemainReason,
			conditionsv1alpha1.ConditionSeverityError,
			"Some content in the workspace has finalizers remaining: %s",
			strings.Join(remainingByFinalizer, ", "),
		)

		return apibinding, &deletion.ResourcesRemainingError{
			Estimate: DeletionRecheckEstimateSeconds,
			Message:  fmt.Sprintf("finalizers %s remaining", strings.Join(remainingByFinalizer, ", ")),
		}
	}

	if resourceRemaining.gvrsWaitingForSuccessor.Len() != 0 {
		// requeue until a successor APIBinding adopts the retained resources
		waiting := []string{}
		for gvr := range resourceRemaining.gvrsWaitingForSuccessor {
			waiting = append(waiting, fmt.Sprintf("%s.%s has %d resource instances", gvr.Resource, gvr.Group, resourceRemaining.gvrToNumRemaining[gvr]))
		}
		// sort for stable updates
		sort.Strings(waiting)

		conditions.MarkFalse(
			apibinding,
			apisv1alpha2.BindingResourceDeleteSuccess,
			WaitingForSuccessorReason,
			conditionsv1alpha1.ConditionSeverityInfo,
			"Per deletionPolicy=WaitForSuccessor, instances are kept until a successor APIBinding adopts them: %s",
			strings.Join(waiting, ", "),
		)

		return apibinding, &deletion.ResourcesRemainingError{
			Estimate: DeletionRecheckEstimateSeconds,
			Message:  fmt.Sprintf("waiting for successor to adopt %s", strings.Join(waiting, ", ")),
		}
	}

	if len(resourceRemaining.gvrToNumRemaining) != 0 {
		// requeue if there are still remaining resources
		remainingResources := []string{}
		for gvr, numRemaining := range resourceRemaining.gvrToNumRemaining {
			if numRemaining == 0 {
				continue
			}
			remainingResources = append(remainingResources, fmt.Sprintf("%s.%s has %d resource instances", gvr.Resource, gvr.Group, numRemaining))
		}
		// sort for stable updates
		sort.Strings(remainingResources)

		conditions.MarkFalse(
			apibinding,
			apisv1alpha2.BindingResourceDeleteSuccess,
			ResourceRemainingReason,
			conditionsv1alpha1.ConditionSeverityError,
			"Some resources are remaining: %s",
			strings.Join(remainingResources, ", "),
		)

		return apibinding, &deletion.ResourcesRemainingError{
			Estimate: DeletionRecheckEstimateSeconds,
			Message:  fmt.Sprintf("resources %s remaining", strings.Join(remainingResources, ", ")),
		}
	}

	conditions.MarkTrue(apibinding, apisv1alpha2.BindingResourceDeleteSuccess)

	return apibinding, nil
}
