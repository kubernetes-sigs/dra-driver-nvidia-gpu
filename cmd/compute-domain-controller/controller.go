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

// Package main implements a Kubernetes Device Resource Allocation (DRA) driver controller
package main

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/klog/v2"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flags"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/imex"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/workqueue"
)

// ManagerConfig defines the common configuration options shared across all managers.
// It contains essential fields for driver identification, Kubernetes client access,
// and work queue management.
type ManagerConfig struct {
	// driverName is the unique identifier for this DRA driver
	driverName string

	// driverNamespace is the Kubernetes namespace where the driver operates
	driverNamespace string

	// imageName is the full image name to use when rendering templates
	imageName string

	// cdDaemonImagePullPolicy is applied when creating per-ComputeDomain daemons.
	cdDaemonImagePullPolicy corev1.PullPolicy

	// maxNodesPerIMEXDomain is the maximum number of nodes per IMEX domain to allocate
	maxNodesPerIMEXDomain int

	// imexConfig holds the resolved imex.daemonLifecycle configuration.
	imexConfig imex.Config

	// imexConfigOverrides holds arbitrary nvidia-imex daemon config file
	// overrides (resources.computeDomains.imex.config Helm value), passed
	// through to dynamically rendered compute-domain-daemon DaemonSets.
	imexConfigOverrides map[string]string

	// imexMaxChannels bounds the reserved IMEX channel IDs.
	imexMaxChannels int

	// claimAdmission is false if the cluster does not serve
	// resource.k8s.io/v1 ResourceClaims.
	claimAdmission bool

	// clientsets provides access to various Kubernetes API client interfaces
	clientsets flags.ClientSets

	// workQueue manages the asynchronous processing of tasks
	workQueue *workqueue.WorkQueue

	// additionalNamespaces is a list of additional namespaces
	// where the driver can manage resources
	additionalNamespaces []string

	// logVerbosityCDDaemon controls the log verbosity for dynamically launched
	// ComputeDomain daemons.
	logVerbosityCDDaemon int

	// httpEndpoint is the TCP network address where the HTTP server for diagnostics
	// (including pprof and metrics) will listen
	httpEndpoint string

	// metricsPath is the HTTP path for Prometheus metrics
	metricsPath string

	// imagePullSecretNames are the names of the image pull secrets to apply to dynamically rendered compute-domain-daemon
	imagePullSecretNames []string

	// cdDaemonPriorityClassName is the priority class for dynamically rendered compute-domain-daemon.
	cdDaemonPriorityClassName string
}

// Controller manages the lifecycle of the DRA driver and its components.
type Controller struct {
	// config holds the controller's configuration settings
	config *Config
}

// NewController creates and initializes a new Controller instance with the provided configuration.
func NewController(config *Config) *Controller {
	return &Controller{config: config}
}

// Run starts the controller's main loop and manages the lifecycle of its components.
// It initializes the work queue, starts the ComputeDomain manager, and handles
// graceful shutdown when the context is cancelled.
func (c *Controller) Run(ctx context.Context) error {
	workQueue := workqueue.New(workqueue.DefaultControllerRateLimiter())

	managerConfig := &ManagerConfig{
		driverName:                c.config.driverName,
		driverNamespace:           c.config.flags.namespace,
		additionalNamespaces:      c.config.flags.additionalNamespaces.Value(),
		imageName:                 c.config.flags.imageName,
		cdDaemonImagePullPolicy:   corev1.PullPolicy(c.config.flags.cdDaemonImagePullPolicy),
		maxNodesPerIMEXDomain:     c.config.flags.maxNodesPerIMEXDomain,
		imexConfig:                c.config.imexConfig,
		imexConfigOverrides:       c.config.imexConfigOverrides,
		imexMaxChannels:           c.config.flags.imexMaxChannels,
		clientsets:                c.config.clientsets,
		workQueue:                 workQueue,
		logVerbosityCDDaemon:      c.config.flags.logVerbosityCDDaemon,
		httpEndpoint:              c.config.flags.httpEndpoint,
		metricsPath:               c.config.flags.metricsPath,
		imagePullSecretNames:      c.config.imagePullSecretNames,
		cdDaemonPriorityClassName: c.config.cdDaemonPriorityClassName,
	}

	claimAdmission, err := claimAdmissionSupported(c.config.clientsets.Core)
	if err != nil {
		return err
	}
	if !claimAdmission {
		klog.Infof("Not admitting IMEX channels: %s ResourceClaims are not served", resourceapi.SchemeGroupVersion)
	}
	managerConfig.claimAdmission = claimAdmission

	// TODO: log full, nested cliFlags structure.
	klog.Infof("controller manager config: %+v", managerConfig)

	cdManager := NewComputeDomainManager(managerConfig)

	if err := cdManager.Start(ctx); err != nil {
		return fmt.Errorf("error starting ComputeDomain manager: %w", err)
	}

	// Static IMEX daemons are shared by all ComputeDomains.
	var cddsManager *ComputeDomainDaemonSetManager
	if !managerConfig.imexConfig.StaticDaemon() {
		reportStaticDaemonsDisabled(ctx, managerConfig)
	} else {
		cddsManager = NewComputeDomainDaemonSetManager(managerConfig, cdManager.claimAdmissionManager.channelClaimNodes)
		if err := cddsManager.Start(ctx); err != nil {
			return fmt.Errorf("error starting ComputeDomainDaemonSet manager: %w", err)
		}
	}

	workQueue.Run(ctx)

	if cddsManager != nil {
		if err := cddsManager.Stop(); err != nil {
			return fmt.Errorf("error stopping ComputeDomainDaemonSet manager: %w", err)
		}
	}
	if err := cdManager.Stop(); err != nil {
		return fmt.Errorf("error stopping ComputeDomain manager: %w", err)
	}

	return nil
}
