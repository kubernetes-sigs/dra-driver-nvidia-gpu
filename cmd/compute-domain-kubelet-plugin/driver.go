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
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/runtime"
	coreclientset "k8s.io/client-go/kubernetes"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flock"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/imex"
	drametrics "sigs.k8s.io/dra-driver-nvidia-gpu/pkg/metrics"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/workqueue"
)

// computeDomainPublishedDevices returns the devices the kubelet plugin should
// advertise in its node ResourceSlices. Channel 0 is always advertised, for
// claims of templates from before channel reservations. With them, one more
// channel device is shared by all other channel claims on the node, while the
// controller picks their channels.
// ComputeDomain daemon devices are omitted when host-managed IMEX is used,
// since daemon claims are never valid in that mode (see
// applyComputeDomainDaemonConfig).
func computeDomainPublishedDevices(allocatable AllocatableDevices, config *Config, state channelDeviceState) []resourceapi.Device {
	hostManaged := config.imexConfig.EffectiveHostManaged()
	reservations := channelReservationsEnabled()
	var devices []resourceapi.Device
	for _, device := range allocatable {
		if device.Type() == ComputeDomainChannelType {
			if device.Channel.ID > 0 || (device.Channel.Shared() && !reservations) {
				continue
			}
		}
		if hostManaged && device.Type() == ComputeDomainDaemonType {
			continue
		}
		dev := device.GetDevice()
		if device.Channel.Shared() {
			shareChannelDevice(&dev, config, state)
		}
		devices = append(devices, dev)
	}
	// Stable ordering keeps slice contents unchanged across plugin restarts.
	slices.SortFunc(devices, func(a, b resourceapi.Device) int { return strings.Compare(a.Name, b.Name) })
	return devices
}

// shareChannelDevice lets all channel claims on the node share the channel
// device. It has no capacity: the device only brings claims to the kubelet
// plugin, and the controller bounds the channels.
func shareChannelDevice(dev *resourceapi.Device, config *Config, state channelDeviceState) {
	dev.AllowMultipleAllocations = ptr.To(true)
	// The controller assigns the channel of each claim, unique in the
	// clique of the node. With per-ComputeDomain IMEX daemons it may also
	// reject a claim of another ComputeDomain on the node, and the pod
	// waits for the decision before it binds, so that the scheduler can
	// try another node. ComputeDomains share the IMEX daemons of a shared
	// domain, so its pods bind at once and Prepare waits for the channel.
	if !config.imexConfig.SharedIMEXDaemons() {
		dev.BindingConditions = []string{imex.ChannelAdmittedCondition}
		dev.BindingFailureConditions = []string{imex.ChannelRejectedCondition}
	}
	if state.cliqueID != "" {
		dev.Attributes[imex.ChannelCliqueAttribute] = resourceapi.DeviceAttribute{StringValue: ptr.To(state.cliqueID)}
	}
	// With per-ComputeDomain IMEX daemons, a node runs one ComputeDomain.
	// The owner taint lets the scheduler skip nodes of other ComputeDomains,
	// and the admission covers claims allocated before the taint shows.
	// NoSchedule leaves claims already allocated alone.
	if state.owner != "" && !config.imexConfig.SharedIMEXDaemons() {
		dev.Taints = []resourceapi.DeviceTaint{{
			Key:    imex.ChannelOwnerTaintKey,
			Value:  state.owner,
			Effect: resourceapi.DeviceTaintEffectNoSchedule,
		}}
	}
}

// computeDomainPublishedSlices honors the per-slice device limit, which
// matters for future device types only.
func computeDomainPublishedSlices(allocatable AllocatableDevices, config *Config, state channelDeviceState) []resourceslice.Slice {
	var result []resourceslice.Slice
	for chunk := range slices.Chunk(computeDomainPublishedDevices(allocatable, config, state), resourceapi.ResourceSliceMaxDevices) {
		result = append(result, resourceslice.Slice{Devices: chunk})
	}
	return result
}

const (
	// RetryMaxTimeout limits retry scheduling in the request handlers
	// UnprepareResourceClaims() and PrepareResourceClaims(), to leave time
	// for the response before the kubelet's 45s timeout; an attempt in
	// flight may run longer. Until then, retryable errors are retried (with
	// backoff) via the workqueue abstraction.
	RetryMaxTimeout = 40 * time.Second
	// DriverPrepUprepFlockPath is the path to a lock file used to make sure
	// that calls to nodePrepareResource() / nodeUnprepareResource() never
	// interleave, node-globally.
	DriverPrepUprepFlockFileName = "pu.lock"
)

// permanentError defines an error indicating that it is permanent.
// By default, every error will be retried up to RetryMaxTimeout.
// Errors marked as permanent will not be retried.
type permanentError struct{ error }

func isPermanentError(err error) bool {
	return errors.As(err, &permanentError{})
}

// isContextError reports whether err comes from a canceled or expired context.
func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

type driver struct {
	client       coreclientset.Interface
	pluginhelper *kubeletplugin.Helper
	state        *DeviceState
	pulock       *flock.Flock
	healthcheck  *healthcheck
	publisher    *devicePublisher
}

func NewDriver(ctx context.Context, config *Config) (*driver, error) {
	state, err := NewDeviceState(ctx, config)
	if err != nil {
		return nil, err
	}

	puLockPath := filepath.Join(config.DriverPluginPath(), DriverPrepUprepFlockFileName)

	driver := &driver{
		client: config.clientsets.Core,
		state:  state,
		pulock: flock.NewFlock(puLockPath),
	}

	helper, err := kubeletplugin.Start(
		ctx,
		driver,
		kubeletplugin.KubeClient(driver.client),
		kubeletplugin.NodeName(config.flags.nodeName),
		kubeletplugin.DriverName(DriverName),
		// By default, the DRA library serializes (un)prepare calls. That is, at
		// most one such call is exposed to the driver at any given time.
		// Disable that behavior: this driver has codependent prepare() actions
		// (where for the first prepare() to eventually complete, a second
		// prepare() must be incoming). Concurrency management for incoming
		// requests is done with this driver's work queue abstraction.
		kubeletplugin.Serialize(false),
		kubeletplugin.RegistrarDirectoryPath(config.flags.kubeletRegistrarDirectoryPath),
		kubeletplugin.PluginDataDirectoryPath(config.DriverPluginPath()),
		// This plugin does not report device health (KEP-4680), so don't
		// advertise the DRAResourceHealth service to the kubelet.
		kubeletplugin.HealthService(false),
	)
	if err != nil {
		return nil, err
	}
	driver.pluginhelper = helper
	driver.publisher = newDevicePublisher(config, state.allocatable, helper.PublishResources)

	if err := state.computeDomainManager.Start(ctx); err != nil {
		return nil, fmt.Errorf("error starting ComputeDomain manager: %w", err)
	}

	// Pass checkpoint mutation functions to the cleanup manager.
	if err := state.checkpointCleanupManager.Start(ctx, driver.nodeUnprepareResource, driver.deleteExpiredPrepareAbortedClaimEntries); err != nil {
		return nil, fmt.Errorf("error starting CheckpointCleanupManager: %w", err)
	}

	healthcheck, err := setupHealthcheckPrimitives(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("error setting up healthcheck primitives: %w", err)
	}
	driver.healthcheck = healthcheck

	if err := driver.startPublishing(ctx, config); err != nil {
		return nil, err
	}

	return driver, nil
}

func (d *driver) Shutdown() error {
	if d == nil {
		return nil
	}

	if err := d.state.computeDomainManager.Stop(); err != nil {
		return fmt.Errorf("error stopping ComputeDomainManager: %w", err)
	}

	if err := d.state.checkpointCleanupManager.Stop(); err != nil {
		return fmt.Errorf("error stopping CheckpointCleanupManager: %w", err)
	}

	if d.healthcheck != nil {
		d.healthcheck.Stop()
	}

	if d.publisher != nil {
		d.publisher.Stop()
	}

	d.pluginhelper.Stop()
	return nil
}

func (d *driver) PrepareResourceClaims(ctx context.Context, claims []*resourceapi.ResourceClaim) (map[types.UID]kubeletplugin.PrepareResult, error) {
	klog.V(6).Infof("PrepareResourceClaims called with %d claim(s)", len(claims))

	results := make(map[types.UID]kubeletplugin.PrepareResult)
	// With no claims nothing cancels ctx, and Run would wait out the timeout.
	if len(claims) == 0 {
		return results, nil
	}

	ctx, cancel := context.WithTimeout(ctx, RetryMaxTimeout)
	defer cancel()
	workQueue := workqueue.New(workqueue.DefaultPrepUnprepRateLimiter())

	// Run calls back on this goroutine, so pending and results need no lock.
	pending := len(claims)
	for _, claim := range claims {
		key := fmt.Sprintf("%v", claim.UID)
		workQueue.EnqueueRawWithKey(claim, key, func(ctx context.Context, obj any) error {
			done, res := d.nodePrepareResource(ctx, claim)
			// A context error does not give the cause; keep the earlier error.
			if _, ok := results[claim.UID]; !ok || !isContextError(res.Err) {
				results[claim.UID] = res
			}
			if done {
				pending--
				if pending == 0 {
					cancel()
				}
				return nil
			}
			return fmt.Errorf("%w", res.Err)
		})
	}

	workQueue.Run(ctx)
	for _, claim := range claims {
		if _, ok := results[claim.UID]; !ok {
			results[claim.UID] = kubeletplugin.PrepareResult{Err: fmt.Errorf("not attempted before the retries stopped: %w", ctx.Err())}
		}
	}
	return results, nil
}

func (d *driver) UnprepareResourceClaims(ctx context.Context, claimRefs []kubeletplugin.NamespacedObject) (map[types.UID]error, error) {
	klog.V(6).Infof("UnprepareResourceClaims called with %d claim(s)", len(claimRefs))

	results := make(map[types.UID]error)
	// With no claims nothing cancels ctx, and Run would wait out the timeout.
	if len(claimRefs) == 0 {
		return results, nil
	}

	ctx, cancel := context.WithTimeout(ctx, RetryMaxTimeout)
	defer cancel()

	// Review: do we want to have a new queue per incoming Prepare/Unprepare
	// request?
	workQueue := workqueue.New(workqueue.DefaultPrepUnprepRateLimiter())

	// Run calls back on this goroutine, so pending and results need no lock.
	pending := len(claimRefs)
	for _, claim := range claimRefs {
		key := fmt.Sprintf("%v", claim.UID)
		workQueue.EnqueueRawWithKey(claim, key, func(ctx context.Context, obj any) error {
			done, err := d.nodeUnprepareResource(ctx, claim)
			// A context error does not give the cause; keep the earlier error.
			if _, ok := results[claim.UID]; !ok || !isContextError(err) {
				results[claim.UID] = err
			}
			if done {
				pending--
				if pending == 0 {
					cancel()
				}
				if err != nil {
					klog.V(0).Infof("Permanent error unpreparing devices for claim %v: %v", claim.UID, err)
				}
				return nil
			}
			return fmt.Errorf("%w", err)
		})
	}

	workQueue.Run(ctx)
	for _, claim := range claimRefs {
		if _, ok := results[claim.UID]; !ok {
			results[claim.UID] = fmt.Errorf("not attempted before the retries stopped: %w", ctx.Err())
		}
	}

	return results, nil
}

func (d *driver) HandleError(ctx context.Context, err error, msg string) {
	// For now we just follow the advice documented in the DRAPlugin API docs.
	// See: https://pkg.go.dev/k8s.io/apimachinery/pkg/util/runtime#HandleErrorWithContext
	runtime.HandleErrorWithContext(ctx, err, msg)
}

func (d *driver) WatchHealthStatus(context.Context, chan<- kubeletplugin.DeviceHealthReport) error {
	return kubeletplugin.ErrHealthNotSupported
}

// nodePrepareResource() returns a 2-tuple; the first value is a boolean
// indicating whether the work is 'done', the second value is a result which can
// also reflect an error. Set the boolean to `true` for any result wrapping a
// non-retryable error.
func (d *driver) nodePrepareResource(ctx context.Context, claim *resourceapi.ResourceClaim) (bool, kubeletplugin.PrepareResult) {
	t0 := time.Now()

	release, err := d.pulock.Acquire(ctx, flock.WithTimeout(10*time.Second))
	if err != nil {
		drametrics.IncNodePrepareError(DriverName, "lock_acquire")
		res := kubeletplugin.PrepareResult{
			Err: fmt.Errorf("error acquiring prep/unprep lock: %w", err),
		}
		return false, res
	}
	defer release()
	doneInFlight := drametrics.TrackInFlight(DriverName, "prepare")
	defer doneInFlight()

	if claim.Status.Allocation == nil {
		res := kubeletplugin.PrepareResult{
			Err: fmt.Errorf("no allocation set in ResourceClaim %s in namespace %s", claim.Name, claim.Namespace),
		}
		return true, res
	}

	devs, err := d.state.Prepare(ctx, claim)
	if err != nil {
		drametrics.IncNodePrepareError(DriverName, "prepare_devices")
		res := kubeletplugin.PrepareResult{
			Err: fmt.Errorf("error preparing devices for claim '%s': %w", ResourceClaimToString(claim), err),
		}
		if isPermanentError(err) {
			klog.Infof("Permanent error preparing devices for claim %v: %v", claim.UID, err)
			return true, res
		}
		return false, res
	}

	klog.V(1).Infof("Prepared devices for claim '%s': %v", ResourceClaimToString(claim), devs)
	drametrics.ObserveRequest(DriverName, "prepare", time.Since(t0))

	return true, kubeletplugin.PrepareResult{Devices: devs}
}

// Return 2-tuple: the first value is a boolean indicating to the retry logic
// whether the work is 'done'.
func (d *driver) nodeUnprepareResource(ctx context.Context, claimRef kubeletplugin.NamespacedObject) (bool, error) {
	tstart := time.Now()

	release, err := d.pulock.Acquire(ctx, flock.WithTimeout(10*time.Second))
	if err != nil {
		drametrics.IncNodeUnprepareError(DriverName, "lock_acquire")
		return false, fmt.Errorf("error acquiring prep/unprep lock: %w", err)
	}
	defer release()
	doneInFlight := drametrics.TrackInFlight(DriverName, "unprepare")
	defer doneInFlight()

	if err := d.state.Unprepare(ctx, claimRef); err != nil {
		drametrics.IncNodeUnprepareError(DriverName, "unprepare_devices")
		return isPermanentError(err), fmt.Errorf("error unpreparing devices for claim '%v': %w", claimRef.String(), err)
	}

	klog.V(1).Infof("Unprepared devices for claim '%v'", claimRef.String())
	drametrics.ObserveRequest(DriverName, "unprepare", time.Since(tstart))
	return true, nil
}

func (d *driver) deleteExpiredPrepareAbortedClaimEntries(ctx context.Context, now time.Time, ttl time.Duration) (int, error) {
	release, err := d.pulock.Acquire(ctx, flock.WithTimeout(10*time.Second))
	if err != nil {
		return 0, fmt.Errorf("error acquiring prep/unprep lock: %w", err)
	}
	defer release()

	return d.state.deleteExpiredPrepareAbortedClaimsFromCheckpoint(now, ttl)
}

// TODO: implement loop to remove CDI files from the CDI path for claimUIDs
//       that have been removed from the AllocatedClaims map.
// func (d *driver) cleanupCDIFiles(wg *sync.WaitGroup) chan error {
// 	errors := make(chan error)
// 	return errors
// }
