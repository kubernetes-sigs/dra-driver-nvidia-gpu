/*
Copyright The Kubernetes Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	nvapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/v1beta1"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/metrics"
	nvinformers "sigs.k8s.io/dra-driver-nvidia-gpu/pkg/nvidia.com/informers/externalversions"
	nvlisters "sigs.k8s.io/dra-driver-nvidia-gpu/pkg/nvidia.com/listers/resource/v1beta1"
)

type GetComputeDomainFunc func(uid string) (*nvapi.ComputeDomain, error)
type ListComputeDomainsFunc func() ([]*nvapi.ComputeDomain, error)
type UpdateComputeDomainStatusFunc func(ctx context.Context, cd *nvapi.ComputeDomain) (*nvapi.ComputeDomain, error)

const (
	// informerResyncPeriod defines how often the informer will resync its cache
	// with the API server. This helps ensure eventual consistency.
	informerResyncPeriod = 10 * time.Minute

	// mutationCacheTTL defines how long mutation cache entries remain valid.
	// This should be long enough for the informer cache to catch up but
	// not so long that stale entries cause issues.
	mutationCacheTTL = time.Hour

	computeDomainLabelKey       = "resource.nvidia.com/computeDomain"
	computeDomainCliqueLabelKey = "resource.nvidia.com/computeDomain.cliqueID"
	computeDomainFinalizer      = computeDomainLabelKey

	computeDomainDefaultChannelDeviceClass = "compute-domain-default-channel.nvidia.com"
	computeDomainChannelDeviceClass        = "compute-domain-channel.nvidia.com"
	computeDomainDaemonDeviceClass         = "compute-domain-daemon.nvidia.com"

	computeDomainResourceClaimTemplateTargetLabelKey = "resource.nvidia.com/computeDomainTarget"
	computeDomainResourceClaimTemplateTargetDaemon   = "Daemon"
	computeDomainResourceClaimTemplateTargetWorkload = "Workload"
)

type ComputeDomainManager struct {
	config        *ManagerConfig
	waitGroup     sync.WaitGroup
	cancelContext context.CancelFunc

	factory       nvinformers.SharedInformerFactory
	informer      cache.SharedIndexInformer
	lister        nvlisters.ComputeDomainLister
	mutationCache cache.MutationCache

	// daemonSetManager and nodeManager are nil when ComputeDomains share an
	// IMEX domain (see pkg/imex): then the driver never creates
	// per-ComputeDomain DaemonSets or node labels, so this machinery
	// (including the DaemonSet manager's nested ComputeDomainClique/status
	// tracking) is never constructed or started at all, rather than merely
	// left unused.
	daemonSetManager             *MultiNamespaceDaemonSetManager
	resourceClaimTemplateManager *WorkloadResourceClaimTemplateManager
	nodeManager                  *NodeManager
	claimAdmissionManager        *ClaimAdmissionManager
}

// NewComputeDomainManager creates a new ComputeDomainManager.
func NewComputeDomainManager(config *ManagerConfig) *ComputeDomainManager {
	factory := nvinformers.NewSharedInformerFactory(config.clientsets.Nvidia, informerResyncPeriod)
	informer := factory.Resource().V1beta1().ComputeDomains().Informer()
	lister := nvlisters.NewComputeDomainLister(informer.GetIndexer())

	m := &ComputeDomainManager{
		config:   config,
		factory:  factory,
		informer: informer,
		lister:   lister,
	}

	if !config.imexConfig.SharedIMEXDaemons() {
		m.daemonSetManager = NewMultiNamespaceDaemonSetManager(config, m.Get, m.List, m.UpdateStatus)
		m.nodeManager = NewNodeManager(config, m.Get)
	}
	m.resourceClaimTemplateManager = NewWorkloadResourceClaimTemplateManager(config, m.Get)
	if config.claimAdmission {
		m.claimAdmissionManager = NewClaimAdmissionManager(config, m.Get)
	}

	return m
}

// Start starts a ComputeDomainManager.
func (m *ComputeDomainManager) Start(ctx context.Context) (rerr error) {
	ctx, cancel := context.WithCancel(ctx)
	m.cancelContext = cancel

	defer func() {
		if rerr != nil {
			if err := m.Stop(); err != nil {
				klog.Errorf("error stopping ComputeDomain manager: %v", err)
			}
		}
	}()

	err := m.informer.AddIndexers(cache.Indexers{
		"uid": uidIndexer[*nvapi.ComputeDomain],
	})
	if err != nil {
		return fmt.Errorf("error adding indexer for UIDs: %w", err)
	}

	// Create mutation cache to track ComputeDomain updates
	// This reduces conflicts when multiple managers update the same ComputeDomain concurrently
	m.mutationCache = cache.NewIntegerResourceVersionMutationCache(
		klog.Background(),
		m.informer.GetStore(),
		m.informer.GetIndexer(),
		mutationCacheTTL,
		true,
	)

	_, err = m.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: m.enqueue,
		UpdateFunc: func(oldObj, newObj any) {
			m.enqueue(newObj)
		},
	})
	if err != nil {
		return fmt.Errorf("error adding event handlers for ComputeDomain informer: %w", err)
	}

	m.waitGroup.Add(1)
	go func() {
		defer m.waitGroup.Done()
		m.factory.Start(ctx.Done())
	}()

	if !cache.WaitForCacheSync(ctx.Done(), m.informer.HasSynced) {
		return fmt.Errorf("informer cache sync for ComputeDomains failed")
	}

	if m.daemonSetManager != nil {
		if err := m.daemonSetManager.Start(ctx); err != nil {
			return fmt.Errorf("error starting DaemonSet manager: %w", err)
		}
	}

	if err := m.resourceClaimTemplateManager.Start(ctx); err != nil {
		return fmt.Errorf("failed to start ResourceClaimTemplate manager: %w", err)
	}

	if m.nodeManager != nil {
		if err := m.nodeManager.Start(ctx); err != nil {
			return fmt.Errorf("error starting Node manager: %w", err)
		}
	}

	if m.claimAdmissionManager != nil {
		if err := m.claimAdmissionManager.Start(ctx); err != nil {
			return fmt.Errorf("error starting ClaimAdmission manager: %w", err)
		}
	}

	return nil
}

func (m *ComputeDomainManager) Stop() error {
	if m.claimAdmissionManager != nil {
		if err := m.claimAdmissionManager.Stop(); err != nil {
			return fmt.Errorf("error stopping ClaimAdmission manager: %w", err)
		}
	}
	if m.daemonSetManager != nil {
		if err := m.daemonSetManager.Stop(); err != nil {
			return fmt.Errorf("error stopping DaemonSet manager: %w", err)
		}
	}
	if err := m.resourceClaimTemplateManager.Stop(); err != nil {
		return fmt.Errorf("error stopping ResourceClaimTemplate manager: %w", err)
	}
	if m.nodeManager != nil {
		if err := m.nodeManager.Stop(); err != nil {
			return fmt.Errorf("error stopping Node manager: %w", err)
		}
	}
	if m.cancelContext != nil {
		m.cancelContext()
	}
	m.waitGroup.Wait()
	return nil
}

// Get gets a ComputeDomain with a specific UID from the mutation cache.
func (m *ComputeDomainManager) Get(uid string) (*nvapi.ComputeDomain, error) {
	cds, err := m.mutationCache.ByIndex("uid", uid)
	if err != nil {
		return nil, fmt.Errorf("error retrieving ComputeDomain by UID: %w", err)
	}
	if len(cds) == 0 {
		return nil, nil
	}
	if len(cds) != 1 {
		return nil, fmt.Errorf("multiple ComputeDomains with the same UID")
	}
	cd, ok := cds[0].(*nvapi.ComputeDomain)
	if !ok {
		return nil, fmt.Errorf("failed to cast to ComputeDomain")
	}
	return cd, nil
}

// List returns all ComputeDomains from the informer cache.
func (m *ComputeDomainManager) List() ([]*nvapi.ComputeDomain, error) {
	return m.lister.List(labels.Everything())
}

// UpdateStatus updates a ComputeDomain's status and caches the result in the mutation cache.
func (m *ComputeDomainManager) UpdateStatus(ctx context.Context, cd *nvapi.ComputeDomain) (*nvapi.ComputeDomain, error) {
	// Recalculate global status based on current state
	cd.Status.Status = m.calculateGlobalStatus(cd)

	metrics.ObserveComputeDomainStatus(string(cd.UID), cd.Status.Status)

	updatedCD, err := m.config.clientsets.Nvidia.ResourceV1beta1().ComputeDomains(cd.Namespace).UpdateStatus(ctx, cd, metav1.UpdateOptions{})
	if err != nil {
		return nil, err
	}
	m.mutationCache.Mutation(updatedCD)

	return updatedCD, nil
}

// RemoveFinalizer removes the finalizer from a ComputeDomain.
func (m *ComputeDomainManager) RemoveFinalizer(ctx context.Context, uid string) error {
	cd, err := m.Get(uid)
	if err != nil {
		return fmt.Errorf("error retrieving ComputeDomain: %w", err)
	}
	if cd == nil {
		return nil
	}

	if cd.GetDeletionTimestamp() == nil {
		return fmt.Errorf("attempting to remove finalizer before ComputeDomain marked for deletion")
	}

	newCD := cd.DeepCopy()
	newCD.Finalizers = []string{}
	for _, f := range cd.Finalizers {
		if f != computeDomainFinalizer {
			newCD.Finalizers = append(newCD.Finalizers, f)
		}
	}
	if len(cd.Finalizers) == len(newCD.Finalizers) {
		return nil
	}

	if _, err = m.config.clientsets.Nvidia.ResourceV1beta1().ComputeDomains(cd.Namespace).Update(ctx, newCD, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("error updating ComputeDomain: %w", err)
	}

	return nil
}

// sharedIMEXDomain reports whether ComputeDomains share an IMEX domain (see
// pkg/imex), in which case the driver never creates per-ComputeDomain
// DaemonSets, daemon ResourceClaimTemplates, or ComputeDomain node labels.
func (m *ComputeDomainManager) sharedIMEXDomain() bool {
	return m.config.imexConfig.SharedIMEXDaemons()
}

func (m *ComputeDomainManager) calculateGlobalStatus(cd *nvapi.ComputeDomain) string {
	// In a shared IMEX domain the controller does not track per-node daemon
	// readiness per ComputeDomain, so Ready means only that the ComputeDomain
	// was admitted and its workload ResourceClaimTemplate exists.
	if m.sharedIMEXDomain() {
		return nvapi.ComputeDomainStatusReady
	}

	// Mark the ComputeDomain as not ready if not enough nodes are present in the nodes list.
	if len(cd.Status.Nodes) < cd.Spec.NumNodes {
		return nvapi.ComputeDomainStatusNotReady
	}

	// If any of the individual nodes is not ready, return NotReady.
	for _, n := range cd.Status.Nodes {
		if n.Status == nvapi.ComputeDomainStatusNotReady {
			return nvapi.ComputeDomainStatusNotReady
		}
	}

	return nvapi.ComputeDomainStatusReady
}

func (m *ComputeDomainManager) updateGlobalStatus(ctx context.Context, cd *nvapi.ComputeDomain) error {
	newCD := cd.DeepCopy()
	newStatus := m.calculateGlobalStatus(newCD)

	if newCD.Status.Status == newStatus {
		metrics.ObserveComputeDomainStatus(string(newCD.UID), newStatus)
		return nil
	}

	newCD.Status.Status = newStatus
	if _, err := m.UpdateStatus(ctx, newCD); err != nil {
		return fmt.Errorf("error updating ComputeDomain status: %w", err)
	}
	return nil
}

func (m *ComputeDomainManager) addFinalizer(ctx context.Context, cd *nvapi.ComputeDomain) error {
	for _, f := range cd.Finalizers {
		if f == computeDomainFinalizer {
			return nil
		}
	}

	newCD := cd.DeepCopy()
	newCD.Finalizers = append(newCD.Finalizers, computeDomainFinalizer)
	if _, err := m.config.clientsets.Nvidia.ResourceV1beta1().ComputeDomains(cd.Namespace).Update(ctx, newCD, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("error updating ComputeDomain: %w", err)
	}

	return nil
}

func (m *ComputeDomainManager) enqueue(obj any) {
	key, err := cache.MetaNamespaceKeyFunc(obj)
	if err != nil {
		klog.Errorf("Error getting ComputeDomain key: %v", err)
		return
	}
	// ComputeDomains and DaemonSets share a queue, so namespace/name alone
	// would let events for different kinds supersede each other.
	m.config.workQueue.EnqueueWithKey(obj, "computedomain/"+key, m.onAddOrUpdate)
}

func (m *ComputeDomainManager) onAddOrUpdate(ctx context.Context, obj any) error {
	cd, ok := obj.(*nvapi.ComputeDomain)
	if !ok {
		return fmt.Errorf("failed to cast to ComputeDomain")
	}

	klog.V(2).Infof("Processing added or updated ComputeDomain: %s/%s/%s", cd.Namespace, cd.Name, cd.UID)

	cd, err := m.Get(string(cd.UID))
	if err != nil {
		return fmt.Errorf("error getting ComputeDomain: %w", err)
	}
	if cd == nil {
		return nil
	}

	// A shared IMEX domain reconciles a ComputeDomain with a much smaller set
	// of objects (no DaemonSet, no node labels) so branch out early
	if m.sharedIMEXDomain() {
		return m.onAddOrUpdateSharedDomain(ctx, cd)
	}
	return m.onAddOrUpdateDriverManaged(ctx, cd)
}

// onAddOrUpdateDriverManaged reconciles a ComputeDomain under the default,
// driver-managed model: the controller owns a per-ComputeDomain DaemonSet,
// its daemon ResourceClaimTemplate, and ComputeDomain node labels, in
// addition to the workload ResourceClaimTemplate.
func (m *ComputeDomainManager) onAddOrUpdateDriverManaged(ctx context.Context, cd *nvapi.ComputeDomain) error {
	if cd.GetDeletionTimestamp() != nil {
		if err := m.resourceClaimTemplateManager.Delete(ctx, string(cd.UID)); err != nil {
			return fmt.Errorf("error deleting ResourceClaimTemplate: %w", err)
		}

		if err := m.daemonSetManager.Delete(ctx, string(cd.UID)); err != nil {
			return fmt.Errorf("error deleting DaemonSet: %w", err)
		}

		if err := m.nodeManager.RemoveComputeDomainLabels(ctx, string(cd.UID)); err != nil {
			return fmt.Errorf("error removing ComputeDomain node labels: %w", err)
		}

		if err := m.resourceClaimTemplateManager.RemoveFinalizer(ctx, string(cd.UID)); err != nil {
			return fmt.Errorf("error removing finalizer on ResourceClaimTemplate: %w", err)
		}

		if err := m.resourceClaimTemplateManager.AssertRemoved(ctx, string(cd.UID)); err != nil {
			return fmt.Errorf("error asserting removal of ResourceClaimTemplate: %w", err)
		}

		if err := m.daemonSetManager.RemoveFinalizer(ctx, string(cd.UID)); err != nil {
			return fmt.Errorf("error removing finalizer on DaemonSet: %w", err)
		}

		if err := m.daemonSetManager.AssertRemoved(ctx, string(cd.UID)); err != nil {
			return fmt.Errorf("error asserting removal of DaemonSet: %w", err)
		}

		if err := m.RemoveFinalizer(ctx, string(cd.UID)); err != nil {
			return fmt.Errorf("error removing finalizer: %w", err)
		}

		metrics.ForgetComputeDomain(string(cd.UID))
		return nil
	}

	// Add the finalizer.
	if err := m.addFinalizer(ctx, cd); err != nil {
		return fmt.Errorf("error adding finalizer: %w", err)
	}

	// Do not wait for the next periodic label cleanup to happen.
	m.nodeManager.RemoveStaleComputeDomainLabelsAsync(ctx)

	// Create the DaemonsetManager.
	if _, err := m.daemonSetManager.Create(ctx, cd); err != nil {
		return fmt.Errorf("error creating DaemonSet: %w", err)
	}

	// Create the workload ResourceClaimTemplates.
	if err := m.resourceClaimTemplateManager.Create(ctx, cd); err != nil {
		return fmt.Errorf("error creating workload ResourceClaimTemplates: %w", err)
	}

	// Change the global Status to reflect the number of ComputeDomain daemons connected.
	if err := m.updateGlobalStatus(ctx, cd); err != nil {
		return fmt.Errorf("error updating global status on ComputeDomain '%s/%s': %w", cd.Namespace, cd.Name, err)
	}

	return nil
}

// onAddOrUpdateSharedDomain reconciles a ComputeDomain in a shared IMEX
// domain: the IMEX daemons run as a host service or in the static
// ComputeDomainDaemonSet, so the controller only manages the workload
// ResourceClaimTemplates and the ComputeDomain finalizer. Channels are
// assigned to claims at admission.
func (m *ComputeDomainManager) onAddOrUpdateSharedDomain(ctx context.Context, cd *nvapi.ComputeDomain) error {
	if cd.GetDeletionTimestamp() != nil {
		if err := m.resourceClaimTemplateManager.Delete(ctx, string(cd.UID)); err != nil {
			return fmt.Errorf("error deleting ResourceClaimTemplate: %w", err)
		}

		if err := m.resourceClaimTemplateManager.RemoveFinalizer(ctx, string(cd.UID)); err != nil {
			return fmt.Errorf("error removing finalizer on ResourceClaimTemplate: %w", err)
		}

		if err := m.resourceClaimTemplateManager.AssertRemoved(ctx, string(cd.UID)); err != nil {
			return fmt.Errorf("error asserting removal of ResourceClaimTemplate: %w", err)
		}

		if m.config.imexConfig.StaticDaemon() {
			if err := m.deleteLegacyDaemons(ctx, string(cd.UID)); err != nil {
				return err
			}
		}

		if err := m.RemoveFinalizer(ctx, string(cd.UID)); err != nil {
			return fmt.Errorf("error removing finalizer: %w", err)
		}

		metrics.ForgetComputeDomain(string(cd.UID))
		return nil
	}

	// Add the finalizer.
	if err := m.addFinalizer(ctx, cd); err != nil {
		return fmt.Errorf("error adding finalizer: %w", err)
	}

	// Create the workload ResourceClaimTemplates. Their manager adds and
	// tracks its own finalizer on each template.
	if err := m.resourceClaimTemplateManager.Create(ctx, cd); err != nil {
		return fmt.Errorf("error creating workload ResourceClaimTemplates: %w", err)
	}

	// Mark the ComputeDomain Ready. In a shared IMEX domain this only means
	// the ComputeDomain was admitted and the workload ResourceClaimTemplate
	// exists. It says nothing about nvidia-imex health.
	if err := m.updateGlobalStatus(ctx, cd); err != nil {
		return fmt.Errorf("error updating global status on ComputeDomain '%s/%s': %w", cd.Namespace, cd.Name, err)
	}

	return nil
}

// deleteLegacyDaemons deletes the per-ComputeDomain IMEX DaemonSet and daemon
// ResourceClaimTemplate left by a switch to static IMEX daemons.
func (m *ComputeDomainManager) deleteLegacyDaemons(ctx context.Context, uid string) error {
	selector := metav1.ListOptions{LabelSelector: fmt.Sprintf("%s=%s", computeDomainLabelKey, uid)}
	without := func(finalizers []string) []string {
		return slices.DeleteFunc(slices.Clone(finalizers), func(f string) bool { return f == computeDomainFinalizer })
	}
	for _, namespace := range slices.Compact(slices.Sorted(slices.Values(append([]string{m.config.driverNamespace}, m.config.additionalNamespaces...)))) {
		daemonSets := m.config.clientsets.Core.AppsV1().DaemonSets(namespace)
		list, err := daemonSets.List(ctx, selector)
		if err != nil {
			return fmt.Errorf("error listing per-ComputeDomain DaemonSets: %w", err)
		}
		for i := range list.Items {
			ds := &list.Items[i]
			if finalizers := without(ds.Finalizers); len(finalizers) != len(ds.Finalizers) {
				ds.Finalizers = finalizers
				if _, err := daemonSets.Update(ctx, ds, metav1.UpdateOptions{}); err != nil && !errors.IsNotFound(err) {
					return fmt.Errorf("error removing finalizer from DaemonSet %s/%s: %w", ds.Namespace, ds.Name, err)
				}
			}
			if err := daemonSets.Delete(ctx, ds.Name, metav1.DeleteOptions{}); err != nil && !errors.IsNotFound(err) {
				return fmt.Errorf("error deleting DaemonSet %s/%s: %w", ds.Namespace, ds.Name, err)
			}
			klog.Infof("Deleted per-ComputeDomain IMEX DaemonSet %s/%s", ds.Namespace, ds.Name)
		}

		templates := m.config.clientsets.Core.ResourceV1().ResourceClaimTemplates(namespace)
		rcts, err := templates.List(ctx, metav1.ListOptions{LabelSelector: fmt.Sprintf("%s=%s,%s=%s", computeDomainLabelKey, uid, computeDomainResourceClaimTemplateTargetLabelKey, computeDomainResourceClaimTemplateTargetDaemon)})
		if err != nil {
			return fmt.Errorf("error listing per-ComputeDomain daemon ResourceClaimTemplates: %w", err)
		}
		for i := range rcts.Items {
			rct := &rcts.Items[i]
			if finalizers := without(rct.Finalizers); len(finalizers) != len(rct.Finalizers) {
				rct.Finalizers = finalizers
				if _, err := templates.Update(ctx, rct, metav1.UpdateOptions{}); err != nil && !errors.IsNotFound(err) {
					return fmt.Errorf("error removing finalizer from ResourceClaimTemplate %s/%s: %w", rct.Namespace, rct.Name, err)
				}
			}
			if err := templates.Delete(ctx, rct.Name, metav1.DeleteOptions{}); err != nil && !errors.IsNotFound(err) {
				return fmt.Errorf("error deleting ResourceClaimTemplate %s/%s: %w", rct.Namespace, rct.Name, err)
			}
		}
	}
	return nil
}
