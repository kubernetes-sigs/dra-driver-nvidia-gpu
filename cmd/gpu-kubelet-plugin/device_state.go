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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/pmezard/go-difflib/difflib"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
	cperrors "k8s.io/kubernetes/pkg/kubelet/checkpointmanager/errors"
	"k8s.io/mount-utils"
	"k8s.io/utils/ptr"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"

	"github.com/sirupsen/logrus"

	configapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/v1beta1"
	"sigs.k8s.io/dra-driver-nvidia-gpu/internal/common"
	"sigs.k8s.io/dra-driver-nvidia-gpu/internal/lookup/root"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/bootid"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/fabricmanager"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flock"
	drametrics "sigs.k8s.io/dra-driver-nvidia-gpu/pkg/metrics"
)

type OpaqueDeviceConfig struct {
	Requests []string
	Config   runtime.Object
}

type DeviceConfigState struct {
	MpsControlDaemonID string              `json:"mpsControlDaemonID"`
	MpsApplied         *bool               `json:"mpsApplied,omitempty"`
	Config             configapi.Interface `json:"-"` // don't serialize this.
	containerEdits     *cdiapi.ContainerEdits
	TimeSliceApplied   *bool `json:"timeSliceApplied,omitempty"`
}

type nvmlHealthMonitor interface {
	Suspend() error
	Resume()
}

type DeviceState struct {
	sync.Mutex
	cdi                      *CDIHandler
	tsManager                *TimeSlicingManager
	mpsManager               *MpsManager
	vfioPciManager           *VfioPciManager
	nvmlHealthMonitor        nvmlHealthMonitor
	checkpointCleanupManager *CheckpointCleanupManager
	config                   *Config

	// Allocatable devices grouped by physical GPU.
	// This is useful for grouped announcement
	// (e.g., when announcing one ResourceSlice per physical GPU).
	perGPUAllocatable *PerGPUAllocatableDevices

	nvdevlib          *deviceLib
	checkpointManager checkpointmanager.CheckpointManager
	localIPCManager   *LocalIPCManager

	fmManager *fabricmanager.Manager

	// Device checkpoint read/write lock, file-based for multi-process synchronization.
	deviceCpLock *flock.Flock
	// Slice checkpoint read/write lock, file-based for multi-process synchronization.
	sliceCpLock *flock.Flock

	// taintsMu guards the taints of every allocatable device. It is separate
	// from the DeviceState lock, which Prepare and Unprepare hold for their
	// whole duration, so that a health event is recorded, published and
	// reported to the kubelet even while one of them is slow or stuck. It is
	// a leaf lock: it may be taken with or without the DeviceState lock held,
	// but the DeviceState lock must never be taken while holding it.
	taintsMu sync.RWMutex
	// onTaintsChanged is invoked, without taintsMu held, after device taints
	// were added, updated or removed. The driver uses it to wake the
	// KEP-4680 health watchers (see device_health_status.go).
	onTaintsChanged func()
	// taintsChanged records a taint modification so that notifyTaintsChanged
	// can report it once the locks are released, on success and error paths
	// alike.
	taintsChanged atomic.Bool
}

// newFabricManager opens a Fabric Manager connection when the
// FabricManagerPartitioning feature is enabled and this node has an
// NVSwitch/NVLink fabric. It returns (nil, nil) when Fabric Manager is not
// applicable (feature disabled, mock NVML in use, or no fabric detected).
func newFabricManager(nvdevlib *deviceLib, driver *root.Driver) (*fabricmanager.Manager, error) {
	if common.UsingAltProcDevices() {
		klog.Infof("Mock NVML proc is in use; skipping Fabric Manager")
		return nil, nil
	}

	hasFabric, err := fabricmanager.HasFabricManagerFabric(nvdevlib.hostRoot)
	if err != nil {
		return nil, fmt.Errorf("FabricManagerPartitioning enabled but fabric detection failed: %w", err)
	}
	if !hasFabric {
		klog.Infof("FabricManagerPartitioning enabled but no NVSwitch/NVLink5 fabric detected on this node; skipping Fabric Manager")
		return nil, nil
	}

	libPath, err := driver.LibraryPath("libnvfm.so")
	if err != nil {
		return nil, fmt.Errorf("FabricManagerPartitioning enabled but fabric manager library not found: %w", err)
	}
	fmManager, err := fabricmanager.OpenFabricManager(libPath)
	if err != nil {
		return nil, fmt.Errorf("FabricManagerPartitioning enabled but Fabric Manager could not be opened: %w", err)
	}
	return fmManager, nil
}

func NewDeviceState(ctx context.Context, config *Config) (*DeviceState, error) {
	driver := root.New(root.WithDriverRoot(config.flags.containerDriverRoot))
	devRoot := driver.DevRoot
	klog.Infof("Using devRoot=%v", devRoot)

	nvdevlib, err := newDeviceLib(driver, config.flags.hostRoot, config.flags.vgpuPolicy)
	if err != nil {
		return nil, fmt.Errorf("failed to create device library: %w", err)
	}

	checkpointManager, err := checkpointmanager.NewCheckpointManager(config.DriverPluginPath())
	if err != nil {
		return nil, fmt.Errorf("unable to create checkpoint manager: %w", err)
	}

	// Keep the manager available when the gate is disabled so previously
	// prepared claims can still be restored and removed.
	localIPCManager := NewLocalIPCManager(config.DriverPluginPath(), mount.New(""))

	cpLockPath := filepath.Join(config.DriverPluginPath(), "cp.lock")
	sliceCpLockPath := filepath.Join(config.DriverPluginPath(), "slice-cp.lock")

	state := &DeviceState{
		config:            config,
		deviceCpLock:      flock.NewFlock(cpLockPath),
		sliceCpLock:       flock.NewFlock(sliceCpLockPath),
		checkpointManager: checkpointManager,
		localIPCManager:   localIPCManager,
		nvdevlib:          nvdevlib,
	}
	state.checkpointCleanupManager = NewCheckpointCleanupManager(state, config.clientsets.Resource)

	currentBootID, err := bootid.GetCurrentBootID()
	if err != nil {
		return nil, fmt.Errorf("read node boot id: %w", err)
	}

	checkpoints, err := checkpointManager.ListCheckpoints()
	if err != nil {
		return nil, fmt.Errorf("unable to list checkpoints: %w", err)
	}

	cp, err := state.reconcileDeviceCheckpoint(ctx, checkpoints, currentBootID)
	if err != nil {
		return nil, fmt.Errorf("unable to verify checkpoint: %w", err)
	}

	if featuregates.Enabled(featuregates.PassthroughSupport) {
		_, err = state.reconcileSliceCheckpoint(ctx, checkpoints, currentBootID)
		if err != nil {
			return nil, fmt.Errorf("unable to verify slice checkpoint: %w", err)
		}
	}

	cpPerGPUAllocatable, err := state.getPerGPUAllocatableDevicesFromCheckpoint(cp)
	if err != nil {
		return nil, fmt.Errorf("error restoring per-GPU allocatable devices from checkpoint: %w", err)
	}

	perGPUAllocatable, err := nvdevlib.enumerateAllPossibleDevices(cpPerGPUAllocatable)
	if err != nil {
		return nil, fmt.Errorf("error enumerating all possible devices: %w", err)
	}
	state.perGPUAllocatable = perGPUAllocatable

	hostDriverRoot := config.flags.hostDriverRoot

	// Let nvcdi logs see the light of day (emit to standard streams) when we've
	// been configured with verbosity level 7 or higher.
	cdilogger := logrus.New()
	if config.flags.klogVerbosity < 7 {
		klog.Infof("Muting CDI logger (verbosity is smaller 7: %d)", config.flags.klogVerbosity)
		cdilogger.SetOutput(io.Discard)
	}

	cdiOptions := []cdiOption{
		WithNvml(nvdevlib.nvmllib),
		WithDeviceLib(nvdevlib),
		WithDriverRoot(driver.Root),
		WithDevRoot(devRoot),
		WithTargetDriverRoot(hostDriverRoot),
		WithNVIDIACDIHookPath(config.flags.nvidiaCDIHookPath),
		WithCDIRoot(config.flags.cdiRoot),
		WithLogger(cdilogger),
	}
	if featuregates.Enabled(featuregates.PassthroughSupport) && nvdevlib.IsVfioEnabled() {
		vfioCDIHandler, err := NewVfioCDIHandler(nvdevlib)
		if err != nil {
			return nil, fmt.Errorf("unable to create vfio CDI handler: %w", err)
		}
		cdiOptions = append(cdiOptions, WithVfioCDIHandler(vfioCDIHandler))
	}

	if featuregates.Enabled(featuregates.VGPUSupport) {
		cdiOptions = append(cdiOptions, WithVgpuCDIHandler(NewVgpuCDIHandler(nvdevlib)))
	}
	cdi, err := NewCDIHandler(cdiOptions...)
	if err != nil {
		return nil, fmt.Errorf("unable to create CDI handler: %w", err)
	}
	state.cdi = cdi

	var fullGPUuuids []string
	devices := perGPUAllocatable.GetAllDevices()
	for _, dev := range devices {
		if dev.Gpu != nil {
			fullGPUuuids = append(fullGPUuuids, dev.Gpu.UUID)
		}
	}

	klog.V(2).Infof("Warming up CDI device spec cache for GPUs %v", fullGPUuuids)
	cdi.WarmupDevSpecCache(fullGPUuuids)

	if featuregates.Enabled(featuregates.TimeSlicingSettings) {
		state.tsManager = NewTimeSlicingManager(nvdevlib)
	}

	if featuregates.Enabled(featuregates.MPSSupport) {
		state.mpsManager = NewMpsManager(config, nvdevlib, hostDriverRoot, MpsControlDaemonTemplatePath)
	}

	if featuregates.Enabled(featuregates.PassthroughSupport) && nvdevlib.IsVfioEnabled() {
		state.vfioPciManager = NewVfioPciManager(driver.Root, hostDriverRoot, nvdevlib, true /* nvidiaEnabled */)
	}

	if featuregates.Enabled(featuregates.FabricManagerPartitioning) {
		fmManager, err := newFabricManager(nvdevlib, driver)
		if err != nil {
			return nil, err
		}
		state.fmManager = fmManager
	}

	// Attach Fabric Manager partition mappings to every discovered GPU. The
	// FM Manager (owned by DeviceState) matches GPU identities to the partition
	// members. VFIO devices publish the mapping via their parent GpuInfo.
	if state.fabricManagerPartitioningEnabled() {
		for _, gpu := range nvdevlib.gpuInfosByUUID {
			if err := state.attachFabricManagerPartitions(gpu); err != nil {
				return nil, fmt.Errorf("attaching fabric manager partitions for GPU %s: %w", gpu.CanonicalName(), err)
			}
		}
	}

	return state, nil
}

func (s *DeviceState) Prepare(ctx context.Context, claim *resourceapi.ResourceClaim) ([]kubeletplugin.Device, error) {

	if err := s.validateAdminAccessRequest(claim); err != nil {
		return nil, err
	}

	tplock0 := time.Now()
	s.Lock()
	defer s.Unlock()
	klog.V(6).Infof("t_prep_state_lock_acq %.3f s", time.Since(tplock0).Seconds())

	claimUID := string(claim.UID)

	tgcp0 := time.Now()
	cp, err := s.getDeviceCheckpoint(ctx)
	if err != nil {
		return nil, fmt.Errorf("unable to get checkpoint: %w", err)
	}
	klog.V(7).Infof("t_prep_get_checkpoint %.3f s", time.Since(tgcp0).Seconds())

	// Check for existing 'completed' claim preparation before updating the
	// checkpoint with 'PrepareStarted'. Otherwise, we effectively mark a
	// perfectly prepared claim as only partially prepared, which may have
	// negative side effects during Unprepare() (currently a noop in this case:
	// unprepare noop: claim preparation started but not completed).
	preparedClaim, exists := cp.V3.PreparedClaims[claimUID]
	if exists && preparedClaim.CheckpointState == ClaimCheckpointStatePrepareCompleted {
		// Make this a noop. Associated device(s) has/ave been prepared by us.
		// Prepare() must be idempotent, as it may be invoked more than once per
		// claim (and actual device preparation must happen at most once).
		klog.V(4).Infof("Skip prepare: claim already in PrepareCompleted state: %s", ResourceClaimToString(claim))
		if err := s.localIPCManager.Restore(claimUID, preparedClaim.Status.Allocation); err != nil {
			return nil, fmt.Errorf("unable to restore local IPC directory for prepared claim: %w", err)
		}
		return append(preparedClaim.PreparedDevices.GetDevices(), getAdminDevices(claimUID, preparedClaim.Status.Allocation)...), nil
	}

	// In certain scenarios, the same device can be prepared/allocated more than once for different claims
	// due to races between data processing in different goroutines in the scheduler, or when pods are
	// force-deleted while the kubelet still considers the devices allocated.
	// To prevent this, we check whether any device requested in the incoming claim has already been prepared
	// and fail the request if so (unless the prior preparation was performed with admin access).
	// More details: https://github.com/kubernetes/kubernetes/pull/136269
	if err := s.validateNoOverlappingPreparedDevices(cp, claim); err != nil {
		return nil, fmt.Errorf("unable to prepare claim %v: %w", claimUID, err)
	}

	if featuregates.Enabled(featuregates.VGPUSupport) {
		if err := s.cleanupUnreferencedVgpuDevices(cp); err != nil {
			return nil, fmt.Errorf("cleaning up vGPUs before Prepare: %w", err)
		}
	}

	// Relevant for DynamicMIG: a previous preparation attempt for the same
	// claim might have resulted in complete or partial GI/CI creation. Roll
	// that back, and retry creation from scratch (that maybe can later be
	// optimized into filling the gaps).
	if exists && preparedClaim.CheckpointState == ClaimCheckpointStatePrepareStarted {
		klog.V(4).Infof("Claim %s already in PrepareStarted state: attempt rollback before new prepare", ResourceClaimToString(claim))
		if err := s.rollbackPartiallyPreparedClaim(ctx, claimUID, preparedClaim, cp); err != nil {
			return nil, fmt.Errorf("failed to roll back partially prepared claim %s: %w", PreparedClaimToString(&preparedClaim, claimUID), err)
		}
	}

	// Check host device-node readiness before prepareDevices can mutate MIG,
	// sharing, passthrough, or Fabric Manager state. A retry first rolls back
	// mutations left by its prior incomplete attempt above.
	if err := s.validateClaimCDIDeviceNodes(claim); err != nil {
		return nil, fmt.Errorf("unable to prepare claim %v: %w", claimUID, err)
	}

	if featuregates.Enabled(featuregates.MPSSupport) {
		if err := s.validateMpsClaim(claim); err != nil {
			return nil, fmt.Errorf("unable to prepare claim %v: %w", claimUID, err)
		}
	}

	tucp0 := time.Now()
	err = s.updateDeviceCheckpoint(ctx, func(cp *Checkpoint) {
		cp.V3.PreparedClaims[claimUID] = PreparedClaim{
			CheckpointState: ClaimCheckpointStatePrepareStarted,
			Status:          claim.Status,
			Name:            claim.Name,
			Namespace:       claim.Namespace,
		}
	})
	if err != nil {
		return nil, fmt.Errorf("unable to update checkpoint: %w", err)
	}
	klog.V(6).Infof("t_prep_update_checkpoint %.3f s", time.Since(tucp0).Seconds())
	klog.V(6).Infof("checkpoint updated for claim %v", claimUID)

	localIPCInfo, err := s.localIPCManager.Prepare(claimUID, claim.Status.Allocation)
	if err != nil {
		return nil, fmt.Errorf("unable to prepare local IPC directory: %w", err)
	}
	var claimContainerEdits *cdiapi.ContainerEdits
	if localIPCInfo != nil {
		claimContainerEdits = localIPCInfo.GetCDIContainerEdits()
	}

	tprep0 := time.Now()
	preparedDevices, err := s.prepareDevices(ctx, claim, cp)
	klog.V(6).Infof("t_prep_core %.3f s (claim %s)", time.Since(tprep0).Seconds(), ResourceClaimToString(claim))
	if err != nil {
		return nil, fmt.Errorf("failed to prepare devices: %w", err)
	}

	// TODO: Remove this once partitionable device support is introduced for vfio devices.
	if (featuregates.Enabled(featuregates.PassthroughSupport) && s.nvdevlib.IsVfioEnabled()) && !featuregates.Enabled(featuregates.VGPUSupport) {
		for _, device := range preparedDevices.GetDevices() {
			allocatableDevice := s.perGPUAllocatable.GetAllocatableDevice(device.DeviceName)
			if allocatableDevice == nil {
				klog.Warningf("allocatable not found for device: %v", device.DeviceName)
				continue
			}
		}
	}

	adminDevices := getAdminDevices(claimUID, claim.Status.Allocation)

	tccsf0 := time.Now()
	if err := s.cdi.CreateClaimSpecFile(claimUID, preparedDevices, claimContainerEdits, adminDevices); err != nil {
		return nil, fmt.Errorf("unable to create CDI spec file for claim: %w", err)
	}
	klog.V(7).Infof("t_prep_ccsf %.3f s", time.Since(tccsf0).Seconds())

	tucp20 := time.Now()
	err = s.updateDeviceCheckpoint(ctx, func(cp *Checkpoint) {
		cp.V3.PreparedClaims[claimUID] = PreparedClaim{
			CheckpointState: ClaimCheckpointStatePrepareCompleted,
			Status:          claim.Status,
			PreparedDevices: preparedDevices,
			Name:            claim.Name,
			Namespace:       claim.Namespace,
		}
	})
	if err != nil {
		return nil, fmt.Errorf("unable to update checkpoint: %w", err)
	}
	klog.V(6).Infof("checkpoint updated for claim %v", claimUID)
	klog.V(7).Infof("t_prep_ucp2 %.3f s", time.Since(tucp20).Seconds())

	return append(preparedDevices.GetDevices(), adminDevices...), nil
}

// DestroyUnknownMIGDevices() relies on the checkpoint as the source of truth.
// It tries to tear down any existing MIG device that is not referenced by
// currently checkpointed claims in ClaimCheckpointStatePrepareCompleted state.
//
// This routine is currently called once during startup before accepting
// requests from the kubelet. TODO: a better mechanism to make sure it does not
// conflict with overlapping Prepare() and Unprepare() activities (from e.g. a
// separate plugin process, during an upgrade) would be to hold on to file-based
// lock on the checkpoint (during the entire operation). Notworthy: the
// operation may potentially take significant wall time.
//
// We need to learn over time how workload running on a to-be-torn-down MIG
// device may and should affect the teardown attempt.
//
// There may be a fundamental need to invoke this type of cleanup periodically,
// instead of once during startup.
//
// Note: there are other cleanup strategies performed at runtime: (1) periodic
// cleanup of partially prepared but _stale_ claims (2) attempted rollback in
// the Prepare() path for a specific, non-stale claim). Especially once/if this
// method here is executed periodically, there is overlap with (1) -- but there
// are decisive differences:
//
// - This routine here (0) does not mutate the checkpoint. It only tears down
// devices. (1) removes entries from the checkpoint after confirming cleanup.
// (1) may also tear down MIG devices that (0) would otherwise tear down: one
// wins, and that is OK.
//
// - (2) is something that (1) cannot achieve, because the claim in question is
// not stale. A previous Prepare() attempt was executed partially and any state
// mutations performed may make an immediately retried Prepare() fail (with
// "insufficient resources"). In that case, (2) performs an active rollback in
// the business logic of the retried Prepare() call, to help resolve the
// conflict quickly (from the user's point of view). (0) may also help but not
// in a timely fashion.
//
// All cleanup strategies are critical but also dangerous -- when designed or
// implemented wrongly, they may affect workload.
//
// Significance of this cleanup:
//
// 1) Healing out-of-band MIG device creation. Forbidden by design (make sure to
// document tha). Sometimes, MIG devices however still get created manually,
// out-of-band). It is convenient for the system to recover from that
// automatically.
//
// 2) Recovering from interruptions within a multi-step transaction (as of bugs
// within this plugin, issues in the NVML management layer, invasive operations,
// etc). There is a lot of room, especially over time, for state to be drifting
// as of partially performed transactions.
func (s *DeviceState) DestroyUnknownMIGDevices(ctx context.Context) {
	logpfx := "Destroy unknown MIG devices"
	cp, err := s.getDeviceCheckpoint(ctx)
	if err != nil {
		klog.Errorf("%s: unable to get checkpoint: %s", logpfx, err)
		return
	}

	// Get checkpointed claims in PrepareCompleted state. Only MIG devices
	// referenced in those will be retained. That is, the below's logic tears
	// down MIG devices that correspond to claims in a PrepareStarted limbo
	// state -- that can only be correct when there are no overlapping
	// NodePrepareResources() executions.
	filtered := make(PreparedClaimsByUID)
	for uid, claim := range cp.V3.PreparedClaims {
		if claim.CheckpointState == ClaimCheckpointStatePrepareCompleted {
			filtered[uid] = claim
		}
	}

	var expectedDeviceNames []DeviceName
	for uid, cpclaim := range filtered {
		names, ok := cpclaim.GetHeldDevices()
		if !ok {
			// Everything not on this list is about to be destroyed.
			klog.Errorf("%s: skip teardown: cannot tell which devices claim %s holds", logpfx, PreparedClaimToString(&cpclaim, uid))
			return
		}
		expectedDeviceNames = append(expectedDeviceNames, names...)
	}

	klog.Infof("%s: enter teardown routine (%d expect devices: %s)", logpfx, len(expectedDeviceNames), expectedDeviceNames)

	// For now, let this be best-effort. Upon error, proceed with the program,
	// do not crash it. TODO: maybe this should be timeout-controlled.
	if err := s.nvdevlib.ObliterateStaleMIGDevices(expectedDeviceNames); err != nil {
		klog.Errorf("%s: ObliterateStaleMIGDevices failed: %s", logpfx, err)
	}

	klog.Infof("%s: done", logpfx)
}

// Unprepare returns true when cleanup removes a Dynamic MIG XID taint and the
// caller must republish the ResourceSlice.
// TODO: May be replace this bool with a general resource-change result if Unprepare
// starts reporting other changes that require republishing.
func (s *DeviceState) Unprepare(ctx context.Context, claimRef kubeletplugin.NamespacedObject) (bool, error) {
	s.Lock()
	// Deferred first so that it runs after Unlock: a taint cleared by
	// unprepareDevices is reported once, after Unprepare finishes, even when
	// a later step fails.
	defer s.notifyTaintsChanged()
	defer s.Unlock()
	klog.V(6).Infof("Unprepare() for claim '%s'", claimRef.String())

	checkpoint, err := s.getDeviceCheckpoint(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to get device checkpoint: %w", err)
	}

	claimUID := string(claimRef.UID)
	pc, exists := checkpoint.V3.PreparedClaims[claimUID]
	if !exists {
		// Not an error: if this claim UID is not in the checkpoint then this
		// device was never prepared or has already been unprepared (assume that
		// Prepare+Checkpoint are done transactionally). Note that
		// claimRef.String() contains namespace, name, UID.
		klog.V(2).Infof("Unprepare noop: claim not found in checkpoint data: %v", claimRef.String())
		return false, nil
	}

	var taintRemoved bool
	switch pc.CheckpointState {
	case ClaimCheckpointStatePrepareStarted:
		if err := s.unpreparePartiallyPreparedClaim(ctx, claimUID, pc, checkpoint); err != nil {
			return false, fmt.Errorf("failed to unprepare partially prepared claim %s: %w", claimRef.String(), err)
		}
	case ClaimCheckpointStatePrepareCompleted:
		taintRemoved, err = s.unprepareDevices(ctx, claimRef, &pc, checkpoint)
		if err != nil {
			return false, err
		}
	default:
		return false, fmt.Errorf("unsupported ClaimCheckpointState: %v", pc.CheckpointState)
	}

	// TODOMIG: we delete per-claim CDI spec files here in the happy path. In
	// regular operation, that means we don't leak files. However, upon program
	// start, or periodically, clean up CDI spec directory just in case we're
	// ever missing or failing to delete (a) file(s).
	if err := s.cdi.DeleteClaimSpecFile(claimUID); err != nil {
		// Just log an error -- if this fails, we still want to proceed
		// attempting to remove the claim from the checkpoint.
		klog.Errorf("unable to delete CDI spec file for claim %s: %s", claimRef.String(), err)
	}
	if err := s.localIPCManager.Remove(claimUID); err != nil {
		// Keep the checkpoint entry so kubelet can retry cleanup instead of
		// orphaning a writable claim directory.
		return false, fmt.Errorf("unable to remove local IPC directory for claim %s: %w", claimRef.String(), err)
	}

	// Mutate checkpoint reflecting that all devices for this claim have been
	// unprepared, by virtue of removing its entry (based on claim UID) from the
	// PreparedClaims map.
	err = s.deleteClaimFromDeviceCheckpoint(ctx, claimRef)
	if err != nil {
		return false, fmt.Errorf("error deleting claim from checkpoint: %w", err)
	}
	return taintRemoved, nil
}

// Rollback previously partially prepared claim.
//
// This is called when a previous Prepare() attempt was partially performed and
// failed. We rollback the partially prepared claim before re-attempting the
// prepare workflow.
//
// Note: We do not attempt rollback of VFIO devices during Prepare() as its
// device configuration is idempotent.
func (s *DeviceState) rollbackPartiallyPreparedClaim(ctx context.Context, cuid string, pc PreparedClaim, checkpoint *Checkpoint) error {
	// Attempt rollback of MIG devices if DynamicMIG is enabled.
	if featuregates.Enabled(featuregates.DynamicMIG) {
		allocDevsForClaim := s.getAllocatableDevicesForClaim(cuid, pc)
		migDevices := allocDevsForClaim.GetMigDynamicDevices()
		if len(migDevices) > 0 {
			klog.V(2).Infof("unprepare: MIG rollback for partially prepared claim %s (devices: %d)", PreparedClaimToString(&pc, cuid), len(migDevices))

			err := s.rollbackPartiallyPreparedMIGDevices(ctx, cuid, pc, checkpoint)
			if err != nil {
				return fmt.Errorf("failed to roll back partially prepared MIG devices: %w", err)
			}
		}
	}

	if err := s.localIPCManager.Remove(cuid); err != nil {
		return fmt.Errorf("failed to remove partially prepared local IPC directory: %w", err)
	}

	return nil
}

// Unprepare previously partially prepared claim.
//
// This is called during Unprepare() for a claim that is known to be stale (not in the API
// server or terminating). Here, the `checkpoint` data is fresh enough; there is no other
// that currently legitimately owns the device represented in `pc`. This usually happens
// when the Prepare() call failed or did not finish and we want to clean up the
// `PrepareStarted` claim.
func (s *DeviceState) unpreparePartiallyPreparedClaim(ctx context.Context, cuid string, pc PreparedClaim, checkpoint *Checkpoint) error {
	allocDevsForClaim := s.getAllocatableDevicesForClaim(cuid, pc)

	// Attempt rollback of MIG devices if DynamicMIG is enabled.
	if featuregates.Enabled(featuregates.DynamicMIG) {
		migDevices := allocDevsForClaim.GetMigDynamicDevices()
		if len(migDevices) > 0 {
			klog.V(2).Infof("unprepare: MIG rollback for partially prepared claim %s (devices: %d)", PreparedClaimToString(&pc, cuid), len(migDevices))

			err := s.rollbackPartiallyPreparedMIGDevices(ctx, cuid, pc, checkpoint)
			if err != nil {
				return fmt.Errorf("failed to roll back partially prepared MIG devices: %w", err)
			}
		}
	}

	// Attempt rollback of VFIO devices if passthrough is available on this node.
	if featuregates.Enabled(featuregates.PassthroughSupport) && s.nvdevlib.IsVfioEnabled() {
		vfioDevices := allocDevsForClaim.GetVfioDevices()
		if len(vfioDevices) > 0 {
			klog.V(2).Infof("unprepare: VFIO rollback for partially prepared claim %s (devices: %d)", PreparedClaimToString(&pc, cuid), len(vfioDevices))

			err := s.rollbackPartiallyPreparedVFIODevices(ctx, vfioDevices)
			if err != nil {
				return fmt.Errorf("failed to roll back partially prepared VFIO devices: %w", err)
			}
		}
	}

	if featuregates.Enabled(featuregates.VGPUSupport) {
		if err := s.cleanupUnreferencedVgpuDevices(checkpoint); err != nil {
			return fmt.Errorf("cleaning up vGPUs for partially prepared claim: %w", err)
		}
	}

	// If FM partitioning is enabled, then deactivate the partition
	// for the devices in the claim. At this point, the gpuInfo objects
	// for all devices in the claim are expected to have been discovered.
	// Note: This is only relevant for GPU/VFIO devices and the operation
	// itself is idempotent so even if the partitions were never
	// activated, its safe to call this function and it'll be a no-op.
	if s.fabricManagerPartitioningEnabled() {
		if err := s.deactivateFabricPartition(cuid, &pc, checkpoint); err != nil {
			return fmt.Errorf("error deactivating fabric partition: %w", err)
		}
	}

	return nil
}

// getAllocatableDevicesForClaim returns the allocatable devices for a given
// checkpointed claim.
func (s *DeviceState) getAllocatableDevicesForClaim(claimUID string, pc PreparedClaim) AllocatableDevices {
	allocDevsForClaim := make(AllocatableDevices)

	if pc.Status.Allocation == nil {
		return allocDevsForClaim
	}

	for _, r := range pc.Status.Allocation.Devices.Results {
		if r.Driver != DriverName {
			continue
		}
		device := s.perGPUAllocatable.GetAllocatableDevice(r.Device)
		if device == nil {
			// The allocatable may legitimately be absent, e.g. the sibling
			// GPU was already rediscovered by a previous rollback attempt.
			klog.V(4).Infof("Partial unprepare: allocatable not found for device %q (claim %s); skipping", r.Device, PreparedClaimToString(&pc, claimUID))
			continue
		}
		allocDevsForClaim[r.Device] = device
	}
	return allocDevsForClaim
}

// Revert previous and potentially partial MIG device creation (not acknowledged
// by transitioning the claim state to PrepareCompleted). Can we safely revert
// that based on the information in checkpoint? As we didn't pull through with
// the regular creation/prepare flow, we conceptually cannot use a specific MIG
// device UUID as input to this cleanup operation. The precise physical MIG
// device configuration however is known: it is encoded in the canonical device
// name. That is, we have the chance to reliably identify and tear down an
// orphaned MIG device (which was created by us, but never got user workload
// assigned). It is absolutely critical, however, that this cleanup method does
// not accidentally tear down the wrong device. At the time of writing, I
// believe that the correct way to achieve that is to verify that currently no
// other claim in the PrepareCompleted state refers to the same device.
//
// The information available to us here is sparse -- for example:
//
//	"checkpointState": "PrepareStarted", "status": {
//	  "allocation": {
//	    "devices": {
//	      "results": [
//	        {
//	          "request": "mig-1g",
//	          "driver": "gpu.nvidia.com",
//	          "pool": "gb-nvl-027-compute06",
//	          "device": "gpu-1-mig-2g47gb-14-0"
//	        }
//	      ]
//	    }
//
// Also note that a plugin restart would tear down such device as part of its
// `DestroyUnknownMIGDevices()` (which is executed before the driver accepts
// requests).
//
// Construct a list of those claims that, according to the current snapshot,
// have been properly prepared.
func (s *DeviceState) rollbackPartiallyPreparedMIGDevices(ctx context.Context, claimUID string, pc PreparedClaim, checkpoint *Checkpoint) error {
	if pc.Status.Allocation == nil {
		// A claim in this state has no PreparedDevices checkpointed yet, so
		// there is nothing left to derive a MIG device from.
		klog.V(4).Infof("Partial rollback: claim %s has no allocation in the checkpoint", PreparedClaimToString(&pc, claimUID))
		return nil
	}

	// When DynamicMIG is enabled, try to identify an orphaned MIG device
	// corresponding to `pc`. To that end, inspect which currently (completely)
	// prepared claims use which devices.
	completedClaims := make(PreparedClaimsByUID)
	for cuid, c := range checkpoint.V3.PreparedClaims {
		if c.CheckpointState == ClaimCheckpointStatePrepareCompleted {
			completedClaims[cuid] = c
		}
	}

	for _, r := range pc.Status.Allocation.Devices.Results {
		if r.Driver != DriverName {
			continue
		}
		devname := r.Device
		device := s.perGPUAllocatable.GetAllocatableDevice(devname)
		if device == nil {
			// An error would fail every retry while the name is in the checkpoint.
			klog.V(4).Infof("Partial rollback: allocatable not found for device %q (claim %s); skipping", devname, PreparedClaimToString(&pc, claimUID))
			continue
		}
		if device.Type() != MigDynamicDeviceType {
			klog.V(6).Infof("Device %s is not a dynamic MIG device, nothing to tear down", devname)
			continue
		}

		klog.V(6).Infof("Device %s is a MIG device, DynamicMIG mode: deleteMigDevIfExistsAndNotUsedByCompletedClaim()", devname)
		if err := s.deleteMigDevIfExistsAndNotUsedByCompletedClaim(device.MigDynamic.Tuple(), devname, completedClaims); err != nil {
			return fmt.Errorf("failed to delete unused MIG device %s (deleteMigDevIfExistsAndNotUsedByCompletedClaim): %w", devname, err)
		}
	}

	return nil
}

// Rollback VFIO passthrough side effects. A previous Prepare() attempt may
// have already bound one or more GPUs to vfio-pci (or variant). Unlike the
// PrepareCompleted state where we have checkpointed PreparedDevices, a
// partially prepared claim has no PreparedDevices checkpointed yet, so we
// retrieve the affected VFIO devices from the allocation results and mirror
// the completed-path teardown.
//
// Note: For VFIO devices in this state, it may be possible that a driver
// change operation has not completed during the past Prepare() call. In this
// case, rollback will fail until the driver change operation is unclogged.
func (s *DeviceState) rollbackPartiallyPreparedVFIODevices(ctx context.Context, vfioDevices []*AllocatableDevice) error {
	if len(vfioDevices) == 0 {
		return nil
	}

	var pciBusIDs []string
	if err := s.withNVMLHealthSuspended(func() error {
		for _, device := range vfioDevices {
			if device.Type() != VfioDeviceType {
				continue
			}

			info := device.Vfio
			pciBusIDs = append(pciBusIDs, info.PciBusID)
			// Unconfigure() is idempotent and is expected to revert any
			// changes from the past Configure() call.
			if err := s.vfioPciManager.Unconfigure(ctx, info); err != nil {
				return fmt.Errorf("error unconfiguring vfio device %q: %w", info.CanonicalName(), err)
			}
			// Rediscover all siblings of the VFIO device now that the GPU
			// is back on the nvidia driver.
			if err := s.discoverSiblingAllocatables(device); err != nil {
				return fmt.Errorf("error discovering sibling allocatables for vfio device %q: %w", info.CanonicalName(), err)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	// The GPU entries in the slice checkpoint is added while the claim is still in
	// the PrepareStarted state. This operation is idempotent, so we can safely
	// attempt to delete the GPU entry from the slice checkpoint.
	if err := s.deleteGPUsFromSliceCheckpoint(ctx, pciBusIDs...); err != nil {
		return fmt.Errorf("error deleting GPU from slice checkpoint: %w", err)
	}

	return nil
}

func (s *DeviceState) reconcileDeviceCheckpoint(ctx context.Context, checkpoints []string, currentBootID string) (*Checkpoint, error) {
	var found bool
	var needsRecreate bool
	var cp *Checkpoint
	for _, c := range checkpoints {
		if c != DriverPluginCheckpointFileBasename {
			continue
		}
		found = true
		var err error
		cp, err = s.getDeviceCheckpointForBoot(ctx, currentBootID)
		if err != nil {
			return nil, fmt.Errorf("unable to get device checkpoint: %w", err)
		}
		storedBootID := cp.GetNodeBootID()
		switch storedBootID {
		case "":
			// legacy checkpoint file does not contain a boot ID, inject current boot ID
			// note: this is a temporary workaround to ensure that the checkpoint file is always updated with the current boot ID
			// note: this will temporary break the assertion that its prepared devices are prepared by the same boot ID
			klog.V(4).Info("The existing device checkpoint file does not contain a boot ID, injecting current boot ID")
			err := s.updateDeviceCheckpoint(ctx, func(checkpoint *Checkpoint) {
				checkpoint.V3.NodeBootID = currentBootID
			})
			if err != nil {
				return nil, fmt.Errorf("unable to update device checkpoint: %w", err)
			}
			if err := s.reconcileDeviceCheckpointState(cp); err != nil {
				return nil, err
			}
		case currentBootID:
			if err := s.reconcileDeviceCheckpointState(cp); err != nil {
				return nil, err
			}
		default:
			klog.Infof("Invalidating device checkpoint: nodeBootID %q != current %q", storedBootID, currentBootID)
			needsRecreate = true
		}
	}

	if !found || needsRecreate {
		klog.Infof("Create empty device checkpoint")
		cp = &Checkpoint{V3: &CheckpointV3{NodeBootID: currentBootID}}
		if err := s.createDeviceCheckpoint(ctx, cp); err != nil {
			return nil, fmt.Errorf("unable to create fresh device checkpoint: %w", err)
		}
		if err := s.reconcileDeviceCheckpointState(cp); err != nil {
			return nil, err
		}
	}
	return cp, nil
}

func (s *DeviceState) reconcileDeviceCheckpointState(cp *Checkpoint) error {
	if err := s.localIPCManager.Reconcile(cp.V3.PreparedClaims); err != nil {
		return fmt.Errorf("unable to reconcile local IPC directories: %w", err)
	}
	syncPreparedDevicesGaugeFromCheckpoint(s.config.flags.nodeName, cp)
	return nil
}

func (s *DeviceState) createDeviceCheckpoint(ctx context.Context, cp *Checkpoint) error {
	klog.V(6).Info("acquire deviceCpLock (createDeviceCheckpoint)")
	release, err := s.deviceCpLock.Acquire(ctx, flock.WithTimeout(10*time.Second))
	if err != nil {
		return fmt.Errorf("error acquiring deviceCpLock: %w", err)
	}
	defer release()
	klog.V(7).Info("acquired deviceCpLock (createDeviceCheckpoint)")
	err = s.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFileBasename, cp)
	klog.V(7).Info("create device checkpoint: done")
	if err != nil {
		return err
	}
	return nil
}

func (s *DeviceState) getDeviceCheckpoint(ctx context.Context) (*Checkpoint, error) {
	return s.getDeviceCheckpointForBoot(ctx, "")
}

func (s *DeviceState) getDeviceCheckpointForBoot(ctx context.Context, currentBootID string) (*Checkpoint, error) {
	klog.V(7).Info("acquire cplock (getCheckpoint)")
	release, err := s.deviceCpLock.Acquire(ctx, flock.WithTimeout(10*time.Second))
	if err != nil {
		return nil, fmt.Errorf("error acquiring cplock: %w", err)
	}
	defer release()
	klog.V(7).Info("acquired cplock (getDeviceCheckpoint)")

	checkpoint := &startupCheckpoint{currentBootID: currentBootID}
	var reader checkpointmanager.Checkpoint = &checkpoint.Checkpoint
	if currentBootID != "" {
		reader = checkpoint
	}
	if err := s.checkpointManager.GetCheckpoint(DriverPluginCheckpointFileBasename, reader); err != nil {
		if errors.Is(err, errV3Checksum) {
			klog.Errorf("checkpoint failed checksum verification: %v", err)
		} else if errors.Is(err, cperrors.CorruptCheckpointError{}) {
			logDeviceCheckpointDiff(s.config.DriverPluginPath(), &checkpoint.Checkpoint)
		}
		return nil, err
	}

	klog.V(7).Info("device checkpoint read")
	cp, err := checkpoint.ToLatestVersion()
	if err != nil {
		return nil, fmt.Errorf("unable to convert checkpoint to latest version: %w", err)
	}
	return cp, nil
}

func (s *DeviceState) getPerGPUAllocatableDevicesFromCheckpoint(deviceCheckpoint *Checkpoint) (*PerGPUAllocatableDevices, error) {
	perGPUAllocatable := &PerGPUAllocatableDevices{
		allocatablesMap: make(map[PCIBusID]AllocatableDevices),
	}
	if deviceCheckpoint == nil {
		return perGPUAllocatable, nil
	}

	for _, preparedClaim := range deviceCheckpoint.V3.PreparedClaims {
		// Here we purposely only look at claims in the PrepareCompleted state.
		// Partially prepared claims do not have any device information stored.
		// So we do a best-effort alignment of the devices to the ones allocated
		// to the claim during regular device enumeration.
		if preparedClaim.CheckpointState != ClaimCheckpointStatePrepareCompleted {
			continue
		}
		for _, group := range preparedClaim.PreparedDevices {
			for _, preparedDevice := range group.Devices {
				switch preparedDevice.Type() {
				case GpuDeviceType:
					gpuDevName := preparedDevice.Gpu.Device.DeviceName
					glt := preparedDevice.Gpu.Info
					gst, err := NewGpuSpecTupleFromCanonicalName(gpuDevName)
					if err != nil {
						return nil, fmt.Errorf("failed to parse gpu device name %q: %w", gpuDevName, err)
					}
					allDevs := perGPUAllocatable.GetAllDevices()
					gpuDev := allDevs.GetGPUDeviceByUUID(glt.UUID)
					// Check if the GPU device is already discovered.
					// This can happen if there are a mix of admin and non-admin claims.
					if gpuDev == nil {
						allocatable, err := s.nvdevlib.DiscoverGpuDeviceByUUID(gst.Index, glt.UUID)
						if err != nil {
							return nil, fmt.Errorf("failed to discover gpu device (uuid: %q) %q: %w", glt.UUID, gpuDevName, err)
						}
						err = perGPUAllocatable.AddAllocatableDevice(allocatable)
						if err != nil {
							return nil, fmt.Errorf("failed to add allocatable for gpu device %q (uuid: %q): %w", gpuDevName, glt.UUID, err)
						}
					}
				case MigDynamicDeviceType, MigStaticDeviceType:
					migDevName := preparedDevice.Mig.Device.DeviceName
					mlt := preparedDevice.Mig.Concrete
					mst, err := NewMigSpecTupleFromCanonicalName(migDevName)
					if err != nil {
						return nil, fmt.Errorf("failed to parse mig device name %q: %w", migDevName, err)
					}
					allDevs := perGPUAllocatable.GetAllDevices()
					gpuDev := allDevs.GetGPUDeviceByUUID(mlt.ParentUUID)
					// Check if the parent GPU device is already discovered.
					// This can happen if there are a mix of admin and non-admin claims or
					// another MIG device on the same parent GPU exists.
					if gpuDev == nil {
						allocatable, err := s.nvdevlib.DiscoverGpuDeviceByUUID(mst.ParentIndex, mlt.ParentUUID)
						if err != nil {
							return nil, fmt.Errorf("failed to discover gpu device (uuid: %q) for mig %q: %w", mlt.ParentUUID, migDevName, err)
						}
						err = perGPUAllocatable.AddAllocatableDevice(allocatable)
						if err != nil {
							return nil, fmt.Errorf("failed to add allocatable for gpu device %q (uuid: %q): %w", allocatable.CanonicalName(), mlt.ParentUUID, err)
						}
					}
				case VfioDeviceType:
					vfioDevName := preparedDevice.Vfio.Device.DeviceName
					vlt := preparedDevice.Vfio.Info
					vst, err := NewVfioSpecTupleFromCanonicalName(vfioDevName)
					if err != nil {
						return nil, fmt.Errorf("failed to parse vfio device name %q: %w", vfioDevName, err)
					}
					allocatable, err := s.nvdevlib.discoverVfioDeviceByPciBusID(vst.Index, vlt.PciBusID)
					if err != nil {
						return nil, fmt.Errorf("failed to discover vfio device %q (pcibusid: %q): %w", vfioDevName, vlt.PciBusID, err)
					}
					err = perGPUAllocatable.AddAllocatableDevice(allocatable)
					if err != nil {
						return nil, fmt.Errorf("failed to add allocatable for vfio device %q (pciBusID: %q): %w", allocatable.CanonicalName(), vlt.PciBusID, err)
					}
				}
			}
		}
	}
	return perGPUAllocatable, nil
}

// logCheckpointDiff is invoked when GetCheckpoint returns
// CorruptCheckpointError: the on-disk JSON deserialized cleanly but the
// checksum recomputed at verification time disagrees with the one encoded in
// the file. The typical cause is a backward-incompatible field addition
// somewhere in the checkpoint type graph (see issue 1080). Emit a unified diff
// between the on-disk bytes and what the current binary would re-marshal, so an
// operator can spot the offending fields immediately.
func logDeviceCheckpointDiff(driverPluginPath string, deserialized *Checkpoint) {
	ondisk, rerr := os.ReadFile(filepath.Join(driverPluginPath, DriverPluginCheckpointFileBasename))
	remarshaled, merr := json.Marshal(deserialized)
	if rerr != nil || merr != nil {
		klog.Errorf("device checkpoint failed checksum verification; diagnostic dump unavailable (readErr=%v, marshalErr=%v)", rerr, merr)
		return
	}
	var a, b bytes.Buffer
	_ = json.Indent(&a, ondisk, "", "  ")
	_ = json.Indent(&b, remarshaled, "", "  ")
	diff, derr := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:        strings.SplitAfter(a.String(), "\n"),
		B:        strings.SplitAfter(b.String(), "\n"),
		FromFile: "on-disk",
		ToFile:   "re-marshaled",
		Context:  3,
	})
	if derr != nil {
		klog.Errorf("device checkpoint failed checksum verification; diff computation failed: %v. on-disk: %s. re-marshaled: %s", derr, ondisk, remarshaled)
		return
	}
	klog.Errorf("device checkpoint failed checksum verification; unified diff (on-disk vs re-marshaled by current binary):\n%s", diff)
}

// Read checkpoint from store, perform mutation, and write checkpoint back. Any
// mutation of the checkpoint must go through this function. Perform the
// read-mutate-write sequence under a dedicated lock: we must be conceptually
// certain that multiple read-mutate-write actions never overlap. Currently,
// this is also ensured by the global PU lock -- but this inner lock is
// explicit, tested, and can replace the global PU lock if desired.
func (s *DeviceState) updateDeviceCheckpoint(ctx context.Context, mutate func(*Checkpoint)) error {
	tucp0 := time.Now()
	klog.V(7).Info("acquire deviceCpLock (updateDeviceCheckpoint)")
	release, err := s.deviceCpLock.Acquire(ctx, flock.WithTimeout(10*time.Second))
	if err != nil {
		return fmt.Errorf("error acquiring deviceCpLock: %w", err)
	}
	defer release()
	klog.V(7).Info("acquired deviceCpLock (updateDeviceCheckpoint)")

	checkpoint := &Checkpoint{}
	if err := s.checkpointManager.GetCheckpoint(DriverPluginCheckpointFileBasename, checkpoint); err != nil {
		return fmt.Errorf("unable to get device checkpoint: %w", err)
	}

	// Potentially migrate to newest version. This also creates an empty
	// `PreparedClaims` map if that field is so far `nil` (so that insertion is
	// always safe). This is also called in the getCheckpoint() helper.
	cp, err := checkpoint.ToLatestVersion()
	if err != nil {
		return err
	}
	mutate(cp)

	err = s.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFileBasename, cp)
	if err != nil {
		return fmt.Errorf("unable to create device checkpoint: %w", err)
	}
	klog.V(6).Infof("t_device_checkpoint_update_total %.3f s", time.Since(tucp0).Seconds())
	syncPreparedDevicesGaugeFromCheckpoint(s.config.flags.nodeName, cp)
	return nil
}

func (s *DeviceState) deleteClaimFromDeviceCheckpoint(ctx context.Context, claimRef kubeletplugin.NamespacedObject) error {
	err := s.updateDeviceCheckpoint(ctx, func(cp *Checkpoint) {
		delete(cp.V3.PreparedClaims, string(claimRef.UID))
	})
	if err != nil {
		return fmt.Errorf("unable to update device checkpoint: %w", err)
	}
	klog.V(6).Infof("Deleted claim from device checkpoint: %s", claimRef.String())
	return nil
}

// validateAdminAccessRequest rejects admin-access requests that are incompatible
// with how this driver treats admin access. Admin access is meant for host-side
// monitoring/management of a full GPU, or of all GPUs through the admin device,
// so it must not be combined with:
//   - a device that is not a full GPU or the admin device (e.g. a VFIO
//     passthrough or MIG device), or
//   - any device configuration that applies to the admin-access request.
//
// It also rejects the admin device without admin access.
func (s *DeviceState) validateAdminAccessRequest(claim *resourceapi.ResourceClaim) error {
	if claim.Status.Allocation == nil {
		return nil
	}

	// Reject admin access on any device that is not a full GPU or the admin
	// device. The admin device is not an allocatable device.
	adminRequests := make(map[string]struct{})
	for _, r := range claim.Status.Allocation.Devices.Results {
		if r.Driver != DriverName {
			continue
		}
		if r.AdminAccess == nil || !*r.AdminAccess {
			// A DeviceClass cannot require admin access, so any claim can
			// get the admin device.
			if r.Device == AdminDeviceName {
				return fmt.Errorf("claim %s requests device %s without admin access, which is not supported", ResourceClaimToString(claim), r.Device)
			}
			continue
		}
		adminRequests[r.Request] = struct{}{}
		device := s.perGPUAllocatable.GetAllocatableDevice(r.Device)
		if device != nil && device.Type() != GpuDeviceType {
			return fmt.Errorf("claim %s requests admin access on a non-full-GPU device, which is not supported", ResourceClaimToString(claim))
		}
	}

	if len(adminRequests) == 0 {
		return nil
	}

	// Reject admin access combined with any device configuration for this driver
	// that applies to an admin-access request.
	for _, cfg := range claim.Status.Allocation.Devices.Config {
		if cfg.Opaque == nil || cfg.Opaque.Driver != DriverName {
			continue
		}
		// An empty Requests list means the config applies to every request in the
		// claim, including the admin-access ones.
		if len(cfg.Requests) == 0 {
			return fmt.Errorf("claim %s requests admin access with a device configuration, which is not supported", ResourceClaimToString(claim))
		}
		for _, req := range cfg.Requests {
			if _, ok := adminRequests[req]; ok {
				return fmt.Errorf("claim %s requests admin access with a device configuration, which is not supported", ResourceClaimToString(claim))
			}
		}
	}
	return nil
}

func (s *DeviceState) prepareDevices(ctx context.Context, claim *resourceapi.ResourceClaim, cp *Checkpoint) (PreparedDevices, error) {
	if claim.Status.Allocation == nil {
		return nil, fmt.Errorf("claim not yet allocated")
	}

	klog.V(6).Infof("Preparing devices for claim %s", ResourceClaimToString(claim))

	configResultsMap, err := s.getConfigResultsMap(claim.Status.Allocation)
	if err != nil {
		return nil, err
	}

	if featuregates.Enabled(featuregates.PassthroughSupport) && s.nvdevlib.IsVfioEnabled() {
		vfioGroups := 0
		for c := range configResultsMap {
			if _, ok := c.(*configapi.VfioDeviceConfig); ok {
				vfioGroups++
			}
		}
		if vfioGroups > 1 {
			return nil, fmt.Errorf("claim %s contains %d VFIO device groups, but at most one is supported per claim", ResourceClaimToString(claim), vfioGroups)
		}
	}

	if s.fabricManagerPartitioningEnabled() {
		if err := s.activateFabricPartition(claim); err != nil {
			return nil, err
		}
	}

	// Normalize, validate, and apply all configs associated with devices that
	// need to be prepared. Track device group configs generated from applying the
	// config to the set of device allocation results.
	preparedDeviceGroupConfigState := make(map[runtime.Object]*DeviceConfigState)
	for c, results := range configResultsMap {
		// Cast the opaque config to a configapi.Interface type, normalize it
		// (implied defaults), and validate it. Shared with the other paths
		// resolving per-device configs — keep the two from drifting on new
		// config kinds.
		config, err := normalizeAndValidateConfig(c)
		if err != nil {
			return nil, err
		}

		// Apply the config to the list of results associated with it. If this
		// applies to a DynamicMIG device then at this point the device has not
		// yet been created (i.e., the UUID of the MIG device is not yet known).
		configState, err := s.applyConfig(ctx, config, claim, results, cp)
		if err != nil {
			return nil, fmt.Errorf("error applying config: %w", err)
		}

		// Capture the prepared device group config in the map.
		preparedDeviceGroupConfigState[c] = configState
	}

	// Assemble the groups to prepare: one per opaque config, plus — since
	// vGPU partitions accept no config — one covering all allocated vGPU
	// partitions of this claim.
	type deviceGroup struct {
		configState *DeviceConfigState
		results     []*resourceapi.DeviceRequestAllocationResult
	}
	var groups []deviceGroup
	for c, results := range configResultsMap {
		groups = append(groups, deviceGroup{preparedDeviceGroupConfigState[c], results})
	}

	vgpuResults, err := s.getVgpuResults(claim.Status.Allocation)
	if err != nil {
		return nil, err
	}
	if len(vgpuResults) > 0 {
		if !featuregates.Enabled(featuregates.VGPUSupport) {
			return nil, fmt.Errorf("claim %s allocates vGPU devices but feature gate %s is disabled", ResourceClaimToString(claim), featuregates.VGPUSupport)
		}
		// The group exists only to carry the base container edits for
		// VM-consumed vGPU devices. CreateClaimSpecFile applies these edits
		// to each vGPU device while preserving common NVIDIA edits needed
		// by any full-GPU or MIG devices in the same claim.
		groups = append(groups, deviceGroup{
			configState: &DeviceConfigState{containerEdits: vgpuCommonEdits()},
			results:     vgpuResults,
		})
	}

	// Walk through each group and its associated device allocation results
	// and construct the list of prepared devices to return.
	var preparedDevices PreparedDevices
	for _, group := range groups {
		preparedDeviceGroup := PreparedDeviceGroup{
			ConfigState: *group.configState,
		}

		for _, result := range group.results {
			cdiDevices := []string{}
			allocatableDevice := s.perGPUAllocatable.GetAllocatableDevice(result.Device)
			if allocatableDevice == nil {
				return nil, fmt.Errorf("allocatable not found for device %q", result.Device)
			}
			// The claim-specific CDI spec (of kind `k8s.gpu.nvidia.com/claim`)
			// has not yet been generated. But we already know the name of a
			// ClaimDevice entry that it will enumerate (by convention).
			if d := s.cdi.GetClaimDeviceName(string(claim.UID), allocatableDevice, group.configState.containerEdits); d != "" {
				cdiDevices = append(cdiDevices, d)
			}

			device := &CheckpointedDevice{
				Requests:     []string{result.Request},
				PoolName:     result.Pool,
				DeviceName:   result.Device,
				CDIDeviceIDs: cdiDevices,
			}

			// KEP-5304: Add device metadata to the prepared devices.
			if featuregates.Enabled(featuregates.DeviceMetadata) {
				if allocatableDevice.Type() == VfioDeviceType {
					attrs := make(map[string]resourceapi.DeviceAttribute)
					for k, v := range allocatableDevice.Vfio.GetDevice().Attributes {
						attrs[string(k)] = v
					}
					device.Metadata = &kubeletplugin.DeviceMetadata{
						Attributes: attrs,
					}
				}
			}

			var preparedDevice PreparedDevice

			switch allocatableDevice.Type() {
			case GpuDeviceType:
				preparedDevice.Gpu = &PreparedGpu{
					Info:   allocatableDevice.Gpu.LiveTuple(),
					Device: device,
				}
			case MigStaticDeviceType:
				preparedDevice.Mig = &PreparedMigDevice{
					Concrete: allocatableDevice.MigStatic.LiveTuple(),
					Device:   device,
				}
			case MigDynamicDeviceType:
				migspec := allocatableDevice.MigDynamic
				if existingMig := s.getPreparedMigDevice(cp, device.DeviceName); existingMig != nil {
					preparedDevice.Mig = &PreparedMigDevice{
						Concrete: existingMig.Concrete,
						Device:   device,
					}
				} else {
					// Note: immediately after createMigDevice() returns, we could
					// persist data to disk that may be useful for cleaning up a
					// partial prepare more reliably (such as the MIG device UUID).
					tcmig0 := time.Now()
					migdev, err := s.nvdevlib.CreateMigDevice(migspec)
					klog.V(6).Infof("t_prep_create_mig_dev %.3f s (claim %s)", time.Since(tcmig0).Seconds(), ResourceClaimToString(claim))
					if err != nil {
						return nil, fmt.Errorf("error creating MIG device: %w", err)
					}
					preparedDevice.Mig = &PreparedMigDevice{
						Concrete: migdev.LiveTuple(),
						Device:   device,
					}
				}
			case VfioDeviceType:
				preparedDevice.Vfio = &PreparedVfioDevice{
					Info:   allocatableDevice.Vfio.LiveTuple(),
					Device: device,
				}
			case VgpuDeviceType:
				concrete, err := s.prepareVgpuDevice(allocatableDevice.Vgpu)
				if err != nil {
					return nil, fmt.Errorf("error creating vGPU device for %q: %w", device.DeviceName, err)
				}
				if featuregates.Enabled(featuregates.DeviceMetadata) {
					device.Metadata = &kubeletplugin.DeviceMetadata{
						Attributes: vgpuMetadataAttributes(allocatableDevice.Vgpu, concrete),
					}
				}
				preparedDevice.Vgpu = &PreparedVgpuDevice{
					Concrete: concrete,
					Device:   device,
				}
			default:
				return nil, fmt.Errorf("device %q has unexpected type %q", device.DeviceName, allocatableDevice.Type())
			}

			klog.V(6).Infof("Prepared device for claim '%s': %s", ResourceClaimToString(claim), device.DeviceName)
			// Here is a unique opportunity to update the checkpoint, reflecting
			// the current state of device preparation (still within
			// PrepareStarted state, but with more detail than before). There is
			// potential for crashes and early termination between here and
			// final claim preparation.
			preparedDeviceGroup.Devices = append(preparedDeviceGroup.Devices, preparedDevice)
		}

		preparedDevices = append(preparedDevices, &preparedDeviceGroup)
	}

	return preparedDevices, nil
}

func (s *DeviceState) unprepareDevices(ctx context.Context, claimRef kubeletplugin.NamespacedObject, pc *PreparedClaim, checkpoint *Checkpoint) (bool, error) {
	claimUID := string(claimRef.UID)
	devices := pc.PreparedDevices
	klog.V(6).Infof("Unpreparing claim '%s', previously prepared devices from checkpoint: %v", claimUID, devices.GetDeviceNames())
	vfioGroup := -1
	if s.nvmlHealthMonitor != nil && featuregates.Enabled(featuregates.PassthroughSupport) && s.nvdevlib.IsVfioEnabled() {
		vfioGroup = slices.IndexFunc(devices, func(group *PreparedDeviceGroup) bool {
			return len(group.Devices.VfioDevices()) > 0
		})
	}
	if vfioGroup < 0 {
		// Without a pause, process all groups in the first pass.
		vfioGroup = len(devices)
	}

	// Prepare allows one VFIO group, but a native group can come before it.
	// Keep monitoring those earlier GPUs until teardown reaches the switch.
	taintRemoved, err := s.unprepareDeviceGroups(ctx, claimUID, pc, devices[:vfioGroup], checkpoint)
	if err == nil && vfioGroup < len(devices) {
		// Keep monitoring paused through rediscovery without moving it ahead
		// of cleanup of the remaining groups.
		var removedWhilePaused bool
		var cleanupErr error
		err = s.withNVMLHealthSuspended(func() error {
			removedWhilePaused, cleanupErr = s.unprepareDeviceGroups(ctx, claimUID, pc, devices[vfioGroup:], checkpoint)
			return cleanupErr
		})
		if err != nil && cleanupErr == nil {
			err = fmt.Errorf("error unpreparing VFIO devices: %w", err)
		}
		taintRemoved = taintRemoved || removedWhilePaused
	}
	if err != nil {
		// Preserve the existing error format: add claim context to device
		// cleanup errors, but not to Fabric Manager errors.
		return false, fmt.Errorf("failed to unprepare devices for claim %s: %w", claimRef.String(), err)
	}

	// VFIO rediscovery has finished and monitoring can resume. The
	// partial rollback path already releases its own FM partition.
	if s.fabricManagerPartitioningEnabled() {
		if err := s.deactivateFabricPartition(claimUID, pc, checkpoint); err != nil {
			return false, fmt.Errorf("error deactivating fabric partition: %w", err)
		}
	}
	return taintRemoved, nil
}

func (s *DeviceState) unprepareDeviceGroups(ctx context.Context, claimUID string, pc *PreparedClaim, devices PreparedDevices, checkpoint *Checkpoint) (bool, error) {
	var taintRemoved bool
	var returnedVfioDevices PreparedDeviceList
	for _, group := range devices {
		// Unconfigure the vfio-pci devices.
		if featuregates.Enabled(featuregates.PassthroughSupport) && s.nvdevlib.IsVfioEnabled() {
			vfioDevices := group.Devices.VfioDevices()
			err := s.unprepareVfioDevices(ctx, vfioDevices)
			if err != nil {
				return false, fmt.Errorf("error unpreparing VFIO devices: %w", err)
			}
			returnedVfioDevices = append(returnedVfioDevices, vfioDevices...)
		}

		// Clean up checkpointed vGPUs even if new allocations have been
		// disabled since this claim was prepared.
		if err := s.unprepareVgpuDevices(group.Devices.VgpuDevices()); err != nil {
			return false, fmt.Errorf("error unpreparing vGPU devices: %w", err)
		}

		// TODOMIG: do this after MPS/TimeSlicing primitive teardown?
		for _, device := range group.Devices {
			switch device.Type() {
			case GpuDeviceType:
				klog.V(4).Infof("Unprepare: regular GPU: noop (GPU %s)", device.Gpu.Device.DeviceName)
			case PreparedMigDeviceType:
				if featuregates.Enabled(featuregates.DynamicMIG) {
					mig := device.Mig.Concrete
					if isConsumableSharesEnabled(s.config) && isMigDeviceInUseByOtherClaims(checkpoint, claimUID, mig.MigUUID, device.Mig.Device.DeviceName) {
						klog.V(4).Infof("Unprepare: dynamic MIG device %q still in use by other claims, skipping deletion", mig.MigUUID)
						continue
					}
					klog.V(4).Infof("Unprepare: tear down MIG device %q for claim '%s'", mig.MigUUID, claimUID)
					// Errors during MIG device deletion are generally rare but
					// have to be expected, and should fail the
					// NodeUnprepareResources() operation. This may for example
					// be 'error destroying GPU Instance: In use by another
					// client' and resolve itself soon; when the conflicting
					// party goes away. Log an explicit warning, in addition to
					// returning an error.
					err := s.nvdevlib.DeleteMigDevice(mig)
					if err != nil {
						klog.Warningf("Error deleting MIG device %s (UUID %s): %s", device.Mig.Device.DeviceName, mig.MigUUID, err)
						return false, fmt.Errorf("failed to delete MIG device %s (UUID %s): %w", device.Mig.Device.DeviceName, mig.MigUUID, err)
					}
					if s.clearDynamicMIGXIDTaint(device.Mig.Device.DeviceName) {
						taintRemoved = true
					}
				} else {
					klog.V(4).Infof("Unprepare: static MIG: noop (MIG %s)", device.Mig.Concrete.MigUUID)
				}
			}
		}

		// Stop any MPS control daemons started for each group of prepared devices.
		if featuregates.Enabled(featuregates.MPSSupport) {
			mpsControlDaemon := s.mpsManager.NewMpsControlDaemon(claimUID, group)
			if err := mpsControlDaemon.Stop(ctx); err != nil {
				return false, fmt.Errorf("error stopping MPS control daemon: %w", err)
			}
		}
		// Reset when time-slicing was applied at prepare (true), or when the
		// checkpoint predates timeSliceApplied (nil — legacy implicit time-slicing).
		// Claims prepared without time-slicing also leave the field nil, because
		// writing false would break the V2 checksum of releases that predate it.
		if featuregates.Enabled(featuregates.TimeSlicingSettings) &&
			ptr.Deref(group.ConfigState.TimeSliceApplied, true) {
			var gpuUUIDsToReset []string
			for _, device := range group.Devices.Gpus() {
				gpuUUID := device.Gpu.Info.UUID
				// Admin access cannot carry a config, so it never changed the GPU.
				if preparedClaimDeviceHasAdminAccess(pc, device.Gpu.Device.DeviceName) {
					klog.V(4).Infof("Unprepare: GPU %s held with admin access, skipping time-slice reset", gpuUUID)
					continue
				}
				// Without consumable shares a GPU is still shared when another
				// claim holds it alongside an admin-access claim.
				if isGpuUUIDInUseByOtherClaims(checkpoint, claimUID, gpuUUID) {
					klog.V(4).Infof("Unprepare: GPU %s still in use by other claims, skipping time-slice reset", gpuUUID)
					continue
				}
				gpuUUIDsToReset = append(gpuUUIDsToReset, gpuUUID)
			}
			if len(gpuUUIDsToReset) > 0 {
				defaultInterval := configapi.DefaultTimeSlice
				tsc := &configapi.TimeSlicingConfig{Interval: &defaultInterval}
				// Reset each GPU on its own so that a GPU which does not
				// support time-slicing does not stop the reset of the others.
				for _, gpuUUID := range gpuUUIDsToReset {
					if err := s.tsManager.SetTimeSlice([]string{gpuUUID}, tsc); err != nil {
						if errors.Is(err, nvml.ERROR_NOT_SUPPORTED) {
							klog.Warningf("Unprepare: skip resetting time-slice policy for GPU %s: %v", gpuUUID, err)
							continue
						}
						return false, fmt.Errorf("error setting timeslice for GPU %s: %w", gpuUUID, err)
					}
				}
			}
		}

	}

	for _, device := range returnedVfioDevices {
		name := device.Vfio.Device.DeviceName
		allocatableDevice := s.perGPUAllocatable.GetAllocatableDevice(name)
		if allocatableDevice == nil {
			klog.Warningf("allocatable not found for device: %v", name)
			continue
		}
		// Rediscover all sibling devices on the parent GPU of the unprepared device.
		// For a VFIO device this also repopulates its parent GpuInfo (now
		// back on the nvidia driver) with fresh Fabric Manager info.
		if err := s.discoverSiblingAllocatables(allocatableDevice); err != nil {
			return false, fmt.Errorf("error discovering sibling allocatables for vfio device %q: %w", name, err)
		}
	}

	return taintRemoved, nil
}

// unprepareVfioDevices rebinds each passthrough GPU from vfio-pci back to the
// nvidia driver. It intentionally does NOT deactivate the Fabric Manager
// partition: deactivation is deferred to the caller until after the parent
// GpuInfo has been repopulated (via discoverSiblingAllocatables) with a fresh
// gpuModuleID resolved from NVML now that the GPU is visible again.
func (s *DeviceState) unprepareVfioDevices(ctx context.Context, devices PreparedDeviceList) error {
	if len(devices) == 0 {
		return nil
	}
	var pciBusIDs []string
	for _, device := range devices {
		vfioAllocatable := s.perGPUAllocatable.GetAllocatableDevice(device.Vfio.Device.DeviceName)
		if vfioAllocatable == nil || vfioAllocatable.Vfio == nil {
			return fmt.Errorf("allocatable not found for vfio device %q", device.Vfio.Device.DeviceName)
		}
		info := vfioAllocatable.Vfio
		pciBusIDs = append(pciBusIDs, info.PciBusID)
		// Unconfigure() is idempotent and is expected to revert any
		// changes from the past Configure() call.
		if err := s.vfioPciManager.Unconfigure(ctx, info); err != nil {
			return fmt.Errorf("error unconfiguring vfio device %q: %w", info.CanonicalName(), err)
		}
	}
	// VFIO unprepare is idempotent, so as long as the prepared device entry exists in the checkpoint,
	// we can assume the GPU entry is still present in the slice checkpoint. This operation is also
	// idempotent.
	// The slice entry is written before the switch, so this also applies to rollback
	// of partially prepared claims.
	if err := s.deleteGPUsFromSliceCheckpoint(ctx, pciBusIDs...); err != nil {
		return fmt.Errorf("error deleting gpu entry from slice checkpoint: %w", err)
	}
	return nil
}

// Request Resume when the group exits, even if a PCI worker is still in the
// kernel. The monitor skips GPUs still switching and reopens in the background
// so the claim does not wait for NVML registration.
func (s *DeviceState) withNVMLHealthSuspended(runGroup func() error) error {
	if monitor := s.nvmlHealthMonitor; monitor != nil {
		if err := monitor.Suspend(); err != nil {
			return err
		}
		defer monitor.Resume()
	}
	return runGroup()
}

// Discover all sibling devices on the parent GPU of the given device.
//
// When a GPU is prepared in passthrough mode as a vfio device, the GPU may no longer be used on the nvidia driver,
// so MIGs and GPU devices are no longer available on the node. When the GPU is unprepared and put back on the nvidia driver,
// we need to rediscover the GPU as certain nvidia driver-specific attributes (such as device minors) may have changed.
// This function needs to be called to rediscover these attributes, if any.
// TODO: Support MIGs as part of the PartitionableDevices integration with the PassthroughSupport feature gate.
func (s *DeviceState) discoverSiblingAllocatables(device *AllocatableDevice) error {
	switch device.Type() {
	case GpuDeviceType, MigStaticDeviceType, MigDynamicDeviceType:
		// Native GPU and MIG teardown don't change the PCI driver binding.
		return nil
	case VfioDeviceType:
		busID := device.Vfio.PciBusID
		bindingChanged := s.vfioPciManager.driverBindingChanged(busID)
		if !bindingChanged && device.Vfio.parent != nil {
			// Treat this as a no-op when this process saw no binding
			// change and still has a cached parent. Reuse the records so
			// already-queued faults still target the live inventory.
			//
			// For example, WaitForGPUFree can fail before Prepare unbinds
			// a GPU with a fatal XID. Later Unprepare finds it still on
			// nvidia; a fresh record would drop its NoSchedule taint.
			//
			// TODO: Always call DiscoverGPUByPCIBusID after a successful
			// Unconfigure instead of trusting the cached parent. NVML can
			// confirm NVIDIA visibility; use sysfs if the actual binding
			// needs checking, since a failed lookup does not imply VFIO.
			// Revisit driverBindingChanges once rediscovery can preserve
			// recorded and queued faults on a no-op without carrying them
			// across a real rebind.
			return nil
		}

		allocatables := make(AllocatableDevices)
		parent, siblings, err := s.nvdevlib.DiscoverGPUByPCIBusID(device.Vfio.index, busID)
		if err != nil {
			return fmt.Errorf("error discovering gpu by pci bus id: %w", err)
		}
		vfio := *device.Vfio
		vfio.parent = parent
		allocatables[device.CanonicalName()] = &AllocatableDevice{Vfio: &vfio}
		for _, sibling := range siblings {
			allocatables[sibling.CanonicalName()] = sibling
		}
		// The GPU is back on the nvidia driver: its freshly discovered parent
		// GpuInfo already carries the gpuModuleID (resolved from NVML in
		// getGpuInfo). Attach the FM partition mapping before the GPU is
		// advertised, so that publishing never reads it while it changes.
		if err := s.attachFabricManagerPartitions(parent); err != nil {
			return fmt.Errorf("error attaching fabric manager partitions for gpu %q: %w", parent.CanonicalName(), err)
		}
		// Replace all existing allocatable devices for the PCI Bus ID.
		if err := s.replaceVfioAllocatables(busID, allocatables, bindingChanged); err != nil {
			return fmt.Errorf("error replacing allocatable devices: %w", err)
		}
		s.vfioPciManager.ackDriverBindingChange(busID)
		// Always invalidate after rebinding, even if the minor is unchanged.
		// getDeviceSpecsByUUIDAndMinor only refreshes entries with a mismatched
		// minor, so a same-minor cache entry could hide a stale host device node.
		s.cdi.InvalidateDeviceSpec(parent.UUID)
	}
	return nil
}

// A real rebind starts a fresh health record for this GPU. Copy the old
// faults only if no switch was observed, so a no-op retry doesn't clear them.
func (s *DeviceState) replaceVfioAllocatables(busID PCIBusID, devices AllocatableDevices, bindingChanged bool) error {
	s.taintsMu.Lock()
	defer s.taintsMu.Unlock()

	oldDevices := s.perGPUAllocatable.GetAllDevices(busID)
	if !bindingChanged {
		// Partial Prepare may never have switched this GPU at all.
		for name, device := range devices {
			if old := oldDevices[name]; old != nil {
				device.taints = slices.Clone(old.taints)
				device.parentXID = old.parentXID
			}
		}
	}
	if err := s.perGPUAllocatable.AddGPUAllocatables(busID, devices); err != nil {
		return err
	}
	if bindingChanged {
		for _, device := range oldDevices {
			if len(device.taints) > 0 || device.parentXID != nil {
				s.taintsChanged.Store(true)
				break
			}
		}
	}
	return nil
}

// validateClaimCDIDeviceNodes verifies that nvcdi can discover the common and
// per-GPU device nodes needed by a claim before prepareDevices mutates device
// state. MIG allocations use their physical parent GPU as the parent
// node is injected into the workload. VFIO allocations are skipped because
// they use /dev/vfio instead of NVIDIA device nodes.
func (s *DeviceState) validateClaimCDIDeviceNodes(claim *resourceapi.ResourceClaim) error {
	if claim.Status.Allocation == nil {
		return nil
	}

	gpus := make(map[string]struct{})
	for _, result := range claim.Status.Allocation.Devices.Results {
		// The admin device must work when all GPUs are bound to vfio-pci. Its
		// device nodes do not need to exist on the host (see getAdminDeviceSpec).
		if result.Driver != DriverName || result.Device == AdminDeviceName {
			continue
		}
		device := s.perGPUAllocatable.GetAllocatableDevice(result.Device)
		if device == nil {
			return fmt.Errorf("allocatable not found for device %q", result.Device)
		}
		switch device.Type() {
		case GpuDeviceType:
			gpus[device.Gpu.UUID] = struct{}{}
		case MigStaticDeviceType:
			gpus[device.MigStatic.ParentUUID] = struct{}{}
		case MigDynamicDeviceType:
			gpus[device.MigDynamic.Parent.UUID] = struct{}{}
		case VfioDeviceType:
			continue
		}
	}
	if len(gpus) == 0 {
		return nil
	}
	if _, err := s.cdi.GetCommonEditsCached(); err != nil {
		return fmt.Errorf("failed to validate CDI common device nodes: %w", err)
	}
	for uuid := range gpus {
		if _, err := s.cdi.GetDeviceSpecsByUUIDCached(uuid); err != nil {
			return fmt.Errorf("failed to validate CDI device node for GPU %q: %w", uuid, err)
		}
	}
	return nil
}

func (s *DeviceState) applyConfig(ctx context.Context, config configapi.Interface, claim *resourceapi.ResourceClaim, results []*resourceapi.DeviceRequestAllocationResult, cp *Checkpoint) (*DeviceConfigState, error) {
	switch castConfig := config.(type) {
	case *configapi.GpuConfig:
		klog.V(7).Infof("applySharingConfig() for GpuConfig")
		return s.applySharingConfig(ctx, castConfig.Sharing, claim, results, cp)
	case *configapi.MigDeviceConfig:
		klog.V(7).Infof("applySharingConfig() for MigDeviceConfig")
		return s.applySharingConfig(ctx, castConfig.Sharing, claim, results, cp)
	case *configapi.VfioDeviceConfig:
		klog.V(7).Infof("applySharingConfig() for VfioDeviceConfig")
		if !featuregates.Enabled(featuregates.PassthroughSupport) || !s.nvdevlib.IsVfioEnabled() {
			return nil, errors.New("VFIO is unavailable on this node")
		}
		return s.applyVfioDeviceConfig(ctx, castConfig, claim, results)
	default:
		return nil, fmt.Errorf("unknown config type: %T", castConfig)
	}
}

func (s *DeviceState) applySharingConfig(ctx context.Context, config configapi.Sharing, claim *resourceapi.ResourceClaim, results []*resourceapi.DeviceRequestAllocationResult, cp *Checkpoint) (*DeviceConfigState, error) {
	// Get the list of claim requests this config is being applied over.
	var requests []string
	for _, r := range results {
		requests = append(requests, r.Request)
	}

	// Get the list of allocatable devices this config is being applied over.
	requestedDevices := make(AllocatableDevices)
	for _, r := range results {
		device := s.perGPUAllocatable.GetAllocatableDevice(r.Device)
		if device == nil {
			return nil, fmt.Errorf("allocatable not found for device %q", r.Device)
		}
		requestedDevices[r.Device] = device
	}

	// Declare a device group state object to populate.
	var configState DeviceConfigState

	// Apply time-slicing settings (if available and feature gate enabled).
	if featuregates.Enabled(featuregates.TimeSlicingSettings) && config.IsTimeSlicing() {
		tsc, err := config.GetTimeSlicingConfig()
		if err != nil {
			return nil, fmt.Errorf("error getting timeslice config for requests '%v' in claim '%v': %w", requests, claim.UID, err)
		}
		if tsc != nil {
			// Get UUIDs of physical GPUs for which to change the timeslicing
			// settings. Do this only for any requested full GPUs. Note:
			// timeslicing settings cannot be set on MIG devices directly.
			// Hence, the API does not allow for setting `timeSlicingConfig` on
			// a `MigDeviceConfig`. TODO: should we do this for passthrough
			// devices?
			uuids := requestedDevices.GpuUUIDs()
			klog.V(6).Infof("SetTimeSlice() for full GPUs with UUIDs: %s", uuids)
			err = s.tsManager.SetTimeSlice(uuids, tsc)
			if err != nil {
				return nil, fmt.Errorf("error setting timeslice config for requests '%v' in claim '%v': %w", requests, claim.UID, err)
			}
			configState.TimeSliceApplied = ptr.To(true)
		}
	}

	// Apply MPS settings (if available and feature gate enabled).
	if featuregates.Enabled(featuregates.MPSSupport) && config.IsMps() {
		if isConsumableSharesEnabled(s.config) {
			return nil, fmt.Errorf("MPS sharing is not supported when consumable shares is enabled")
		}
		if len(requestedDevices.GetMigDynamicDevices()) > 0 {
			// TODO: create MIG device first, get its UUID, and then enable MPS
			// for that device -- probably based on a `PreparedDevicesList`, and
			// not based on `AllocatableDevices`.
			return nil, fmt.Errorf("MPS sharing is not supported for dynamic MIG devices (requests: %v)", requests)
		}
		mpsc, err := config.GetMpsConfig()
		if err != nil {
			return nil, fmt.Errorf("error getting MPS configuration: %w", err)
		}
		mpsControlDaemon := s.mpsManager.NewMpsControlDaemon(string(claim.UID), requestedDevices)
		if err := mpsControlDaemon.Start(ctx, mpsc); err != nil {
			return nil, fmt.Errorf("error starting MPS control daemon: %w", err)
		}
		if err := mpsControlDaemon.AssertReady(ctx); err != nil {
			return nil, fmt.Errorf("MPS control daemon is not yet ready: %w", err)
		}
		configState.MpsControlDaemonID = mpsControlDaemon.GetID()
		configState.containerEdits = mpsControlDaemon.GetCDIContainerEdits()
	}

	return &configState, nil
}

func (s *DeviceState) applyVfioDeviceConfig(ctx context.Context, config *configapi.VfioDeviceConfig, claim *resourceapi.ResourceClaim, results []*resourceapi.DeviceRequestAllocationResult) (*DeviceConfigState, error) {
	configState := DeviceConfigState{
		Config: config,
	}

	// Add common vfio device container edits to the group config. This is
	// configuring vfio devices only for a specific group. Its assumed that
	// there is only a single vfio device configuration applied in the
	// resourceclaim for all its requests. This means there's only a single
	// prepared devices group and these edits are never duplicated. This
	// implicitly assumptes that other device types are not present in the
	// resourceclaim allocation.
	commonEdits, err := s.cdi.vfiocdi.GetCommonEdits(config.Iommu.ShouldEnableAPIDevice(), config.Iommu.ShouldPreferIommuFD())
	if err != nil {
		return nil, fmt.Errorf("error getting common vfio device container edits: %w", err)
	}

	configState.containerEdits = commonEdits

	infos := make([]*VfioDeviceInfo, 0, len(results))
	for _, r := range results {
		device := s.perGPUAllocatable.GetAllocatableDevice(r.Device)
		if device == nil {
			return nil, fmt.Errorf("allocatable not found for vfio device %q", r.Device)
		}
		infos = append(infos, device.Vfio)
	}

	// Before doing any driver switches, update the slice checkpoint to preserve the
	// GPU resourceslices (in case of a plugin restart).
	// The saved device entries and their taints can be published until VFIO cleanup
	// removes the snapshot.
	if len(infos) == 0 {
		return &configState, nil
	}
	// Build the live snapshot outside the checkpoint update. Publication can
	// read the checkpoint while holding the taints lock.
	gpuSlices := make(map[PCIBusID]resourceslice.Slice, len(infos))
	s.RLockTaints()
	for _, device := range infos {
		gpuSlices[device.PciBusID] = s.generateSliceForGPU(nil, device.PciBusID)
	}
	s.RUnlockTaints()
	err = s.updateSliceCheckpoint(ctx, func(cp *SliceCheckpoint) {
		for busID, slice := range gpuSlices {
			cp.V1.SliceByPCIBusID[busID] = slice
		}
	})
	if err != nil {
		return nil, fmt.Errorf("error updating slice checkpoint: %w", err)
	}
	// The health monitor holds GPU handles through NVML. Release them
	// before Configure checks for other open clients in WaitForGPUFree.
	if err := s.withNVMLHealthSuspended(func() error {
		for i, r := range results {
			if err := s.vfioPciManager.Configure(ctx, config, infos[i]); err != nil {
				return fmt.Errorf("error configuring vfio device %q: %w", r.Device, err)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	return &configState, nil
}

// resolveFabricPartition matches the allocated GPUs to FM members by identity,
// then selects the partition with exactly that set of FM physical IDs.
func (s *DeviceState) resolveFabricPartition(gpus []*GpuInfo) (int, error) {
	physicalIDs := make([]int, 0, len(gpus))
	for _, gpu := range gpus {
		if gpu == nil {
			return 0, fmt.Errorf("fabric manager: missing physical GPU identity")
		}
		physicalID, found, err := s.fmManager.PhysicalIDForGPU(gpu.UUID, gpu.pciBusID, gpu.gpuModuleID)
		if err != nil {
			return 0, err
		}
		if !found {
			return 0, fmt.Errorf("fabric manager: no member for GPU UUID %q PCI %q (NVML module ID %d)", gpu.UUID, gpu.pciBusID, gpu.gpuModuleID)
		}
		physicalIDs = append(physicalIDs, physicalID)
	}
	partitionID, ok := s.fmManager.FindPartitionByPhysicalIDs(physicalIDs)
	if !ok {
		return 0, fmt.Errorf("fabric manager: GPU physical ID set %v does not match any FM partition", physicalIDs)
	}
	return partitionID, nil
}

// gpuInfosFromPreparedClaim maps a claim's device allocation results to the set of
// backing physical GPUs for full GPUs and VFIO devices.
func (s *DeviceState) gpuInfosFromPreparedClaim(results []resourceapi.DeviceRequestAllocationResult) []*GpuInfo {
	var gpus []*GpuInfo
	for _, r := range results {
		if r.Driver != DriverName {
			continue
		}
		device := s.perGPUAllocatable.GetAllocatableDevice(r.Device)
		if device == nil {
			klog.Warningf("allocatable not found for device %q", r.Device)
			continue
		}
		switch device.Type() {
		case GpuDeviceType:
			gpus = append(gpus, device.Gpu)
		case VfioDeviceType:
			gpus = append(gpus, device.Vfio.parent)
		default:
			klog.V(6).Infof("device %q has unsupported type %q; skipping for fabric partition", r.Device, device.Type())
		}
	}
	return gpus
}

// isFabricPartitionAttribute reports whether name is one of the partitionN
// attributes published for Fabric Manager partitions.
func isFabricPartitionAttribute(name resourceapi.FullyQualifiedName) bool {
	size, ok := strings.CutPrefix(string(name), DriverName+"/partition")
	if !ok {
		return false
	}
	n, err := strconv.Atoi(size)
	return err == nil && n > 0
}

// constraintAppliesToRequest reports whether constraint covers the request
// named in an allocation result. Results of subrequests are named
// <request>/<subrequest>, and a constraint naming only the main request
// applies to all of its subrequests.
func constraintAppliesToRequest(constraint resourceapi.DeviceConstraint, request string) bool {
	if len(constraint.Requests) == 0 {
		return true
	}
	mainRequest, _, _ := strings.Cut(request, "/")
	return slices.Contains(constraint.Requests, request) || slices.Contains(constraint.Requests, mainRequest)
}

// celFabricPartitionAttribute matches a CEL read of a partitionN attribute,
// as device.attributes["gpu.nvidia.com"].partitionN or
// device.attributes["gpu.nvidia.com"]["partitionN"].
var celFabricPartitionAttribute = `device\.attributes\[\s*["']` + regexp.QuoteMeta(DriverName) + `["']\s*\]` +
	`\s*(?:\.\s*partition[1-9]\d*\b|\[\s*["']partition[1-9]\d*["']\s*\])`

// celFabricPartitionPin loosely matches a CEL comparison that pins a device
// to one partition ID, such as device.attributes["gpu.nvidia.com"].partition2 == 6.
// It is a text match: the surrounding expression is not checked, so a
// comparison under || or ! also matches.
var celFabricPartitionPin = regexp.MustCompile(
	celFabricPartitionAttribute + `\s*==\s*\d+\b|\b\d+\s*==\s*` + celFabricPartitionAttribute)

// requestSelectors returns the selectors of the request named in an
// allocation result, which is <request> or <request>/<subrequest>.
func requestSelectors(claim *resourceapi.ResourceClaim, request string) []resourceapi.DeviceSelector {
	mainRequest, subRequest, isSubRequest := strings.Cut(request, "/")
	for _, r := range claim.Spec.Devices.Requests {
		if r.Name != mainRequest {
			continue
		}
		if !isSubRequest {
			if r.Exactly != nil {
				return r.Exactly.Selectors
			}
			return nil
		}
		for _, sub := range r.FirstAvailable {
			if sub.Name == subRequest {
				return sub.Selectors
			}
		}
	}
	return nil
}

// selectorsPinFabricPartition reports whether a CEL selector pins the
// request's devices to one partition ID.
func selectorsPinFabricPartition(selectors []resourceapi.DeviceSelector) bool {
	for _, selector := range selectors {
		if selector.CEL != nil && celFabricPartitionPin.MatchString(selector.CEL.Expression) {
			return true
		}
	}
	return false
}

// fabricPartitionRequested reports whether the claim constrains its full-GPU
// and VFIO allocation results to one Fabric Manager partition, either with a
// single partitionN matchAttribute constraint covering all of them, or with a
// CEL selector pinning each of their requests to a partition ID. Requesting a
// partition for only some of them is an error: the driver activates one
// partition per claim, which must contain every full GPU and VFIO device in
// the claim.
func (s *DeviceState) fabricPartitionRequested(claim *resourceapi.ResourceClaim) (bool, error) {
	var requests []string
	for _, r := range claim.Status.Allocation.Devices.Results {
		if r.Driver != DriverName {
			continue
		}
		device := s.perGPUAllocatable.GetAllocatableDevice(r.Device)
		if device == nil || (device.Type() != GpuDeviceType && device.Type() != VfioDeviceType) {
			continue
		}
		requests = append(requests, r.Request)
	}

	var partitionConstraints []resourceapi.DeviceConstraint
	for _, constraint := range claim.Spec.Devices.Constraints {
		if constraint.MatchAttribute != nil && isFabricPartitionAttribute(*constraint.MatchAttribute) {
			partitionConstraints = append(partitionConstraints, constraint)
		}
	}
	for _, constraint := range partitionConstraints {
		covered := 0
		for _, request := range requests {
			if constraintAppliesToRequest(constraint, request) {
				covered++
			}
		}
		if covered == len(requests) {
			return true, nil
		}
	}

	pinned, constrained := 0, 0
	for _, request := range requests {
		if selectorsPinFabricPartition(requestSelectors(claim, request)) {
			pinned++
		}
		if slices.ContainsFunc(partitionConstraints, func(c resourceapi.DeviceConstraint) bool {
			return constraintAppliesToRequest(c, request)
		}) {
			constrained++
		}
	}
	if pinned == len(requests) {
		return true, nil
	}
	if pinned > 0 || constrained > 0 {
		return false, fmt.Errorf("a Fabric Manager partition must be requested for every full-GPU and VFIO request in the claim, with one %s/partitionN matchAttribute constraint or a CEL selector pinning each request to a partitionN value", DriverName)
	}
	return false, nil
}

// deactivateFabricPartition releases the FM partition formed by the physical
// GPUs backing the claim's allocation results. It is a no-op when Fabric
// Manager partitioning is disabled or when the claim has no allocation.
// Callers that include VFIO devices must first rebind those GPUs to the nvidia
// driver and rediscover so each VFIO device's parent is repopulated.
func (s *DeviceState) deactivateFabricPartition(claimUID string, pc *PreparedClaim, checkpoint *Checkpoint) error {
	if !s.fabricManagerPartitioningEnabled() || pc.Status.Allocation == nil || isAdminAccess(pc.Status.Allocation.Devices.Results) {
		return nil
	}
	gpus := s.gpuInfosFromPreparedClaim(pc.Status.Allocation.Devices.Results)
	if len(gpus) == 0 {
		return nil
	}
	if isConsumableSharesEnabled(s.config) {
		for _, gpu := range gpus {
			if gpu != nil && isGpuUUIDInUseByOtherClaims(checkpoint, claimUID, gpu.UUID) {
				klog.V(4).Infof("Fabric Manager: GPU %s still in use by other claims, skipping partition deactivation", gpu.UUID)
				return nil
			}
		}
	}
	// The checkpoint does not record the claim's constraints, so release
	// whichever partition the allocated GPUs form. Claims without a partition
	// constraint usually form none.
	partitionID, err := s.resolveFabricPartition(gpus)
	if err != nil {
		klog.V(4).Infof("%v; skipping partition deactivation", err)
		return nil
	}
	// DeactivatePartition is idempotent: an already-inactive partition is a
	// no-op.
	klog.V(2).Infof("Fabric Manager: deactivating partition %d for %d-GPU claim %s/%s", partitionID, len(gpus), pc.Namespace, pc.Name)
	if err := s.fmManager.DeactivatePartition(partitionID); err != nil {
		return fmt.Errorf("deactivating fabric partition %d: %w", partitionID, err)
	}
	return nil
}

// attachFabricManagerPartitions populates partition attributes using the GPU's
// identity in FM. Keep the NVML module ID unchanged for the gpuModuleID attribute.
func (s *DeviceState) attachFabricManagerPartitions(gpu *GpuInfo) error {
	if !s.fabricManagerPartitioningEnabled() || gpu == nil {
		return nil
	}
	physicalID, found, err := s.fmManager.PhysicalIDForGPU(gpu.UUID, gpu.pciBusID, gpu.gpuModuleID)
	if err != nil {
		return err
	}
	if !found {
		klog.Warningf("GPU UUID %q PCI %q has no Fabric Manager member; skipping partition attributes", gpu.UUID, gpu.pciBusID)
		gpu.partitionsBySize = nil
		return nil
	}
	bySize, err := s.fmManager.GetPartitionsBySizeByPhysicalID(physicalID)
	if err != nil {
		return fmt.Errorf("getting partition-by-size mapping for physical ID %d: %w", physicalID, err)
	}
	klog.V(4).Infof("Fabric Manager: GPU UUID %s PCI %s NVML module ID %d maps to physical ID %d", gpu.UUID, gpu.pciBusID, gpu.gpuModuleID, physicalID)
	gpu.partitionsBySize = bySize
	return nil
}

func (s *DeviceState) fabricManagerPartitioningEnabled() bool {
	return featuregates.Enabled(featuregates.FabricManagerPartitioning) && s.fmManager != nil
}

// activateFabricPartition activates the FM partition formed by the physical
// GPUs backing the claim's allocation results, if the claim constrains those
// GPUs to one partition with a partitionN matchAttribute constraint. The
// caller must ensure fabricManagerPartitioningEnabled() is true and that the
// claim is allocated.
func (s *DeviceState) activateFabricPartition(claim *resourceapi.ResourceClaim) error {
	if isAdminAccess(claim.Status.Allocation.Devices.Results) {
		return nil
	}

	gpus := s.gpuInfosFromPreparedClaim(claim.Status.Allocation.Devices.Results)
	if len(gpus) == 0 {
		return nil
	}
	requested, err := s.fabricPartitionRequested(claim)
	if err != nil {
		return fmt.Errorf("claim %s: %w", ResourceClaimToString(claim), err)
	}
	if !requested {
		klog.V(4).Infof("Fabric Manager: claim %s has no partition constraint; skipping partition activation", ResourceClaimToString(claim))
		return nil
	}
	partitionID, err := s.resolveFabricPartition(gpus)
	if err != nil {
		return fmt.Errorf("failed to resolve fabric partition activation: %w", err)
	}
	// ActivatePartition is idempotent: a retried Prepare (e.g. after a later
	// step failed) that hits an already-active partition is a no-op rather than
	// an FM in-use error.
	klog.V(2).Infof("Fabric Manager: activating partition %d for %d-GPU claim %s", partitionID, len(gpus), ResourceClaimToString(claim))
	if err := s.fmManager.ActivatePartition(partitionID); err != nil {
		return fmt.Errorf("activating fabric partition %d: %w", partitionID, err)
	}
	return nil
}

// GetOpaqueDeviceConfigs returns an ordered list of the configs contained in possibleConfigs for this driver.
//
// Configs can either come from the resource claim itself or from the device
// class associated with the request. Configs coming directly from the resource
// claim take precedence over configs coming from the device class. Moreover,
// configs found later in the list of configs attached to its source take
// precedence over configs found earlier in the list for that source.
//
// All of the configs relevant to the driver from the list of possibleConfigs
// will be returned in order of precedence (from lowest to highest). If no
// configs are found, nil is returned.
func GetOpaqueDeviceConfigs(
	decoder runtime.Decoder,
	driverName string,
	possibleConfigs []resourceapi.DeviceAllocationConfiguration,
) ([]*OpaqueDeviceConfig, error) {
	// Collect all configs in order of reverse precedence.
	var classConfigs []resourceapi.DeviceAllocationConfiguration
	var claimConfigs []resourceapi.DeviceAllocationConfiguration
	var candidateConfigs []resourceapi.DeviceAllocationConfiguration
	for _, config := range possibleConfigs {
		switch config.Source {
		case resourceapi.AllocationConfigSourceClass:
			classConfigs = append(classConfigs, config)
		case resourceapi.AllocationConfigSourceClaim:
			claimConfigs = append(claimConfigs, config)
		default:
			return nil, fmt.Errorf("invalid config source: %v", config.Source)
		}
	}
	candidateConfigs = append(candidateConfigs, classConfigs...)
	candidateConfigs = append(candidateConfigs, claimConfigs...)

	// Decode all configs that are relevant for the driver.
	var resultConfigs []*OpaqueDeviceConfig
	for _, config := range candidateConfigs {
		// If this is nil, the driver doesn't support some future API extension
		// and needs to be updated.
		if config.Opaque == nil {
			return nil, fmt.Errorf("only opaque parameters are supported by this driver")
		}

		// Configs for different drivers may have been specified because a
		// single request can be satisfied by different drivers. This is not
		// an error -- drivers must skip over other driver's configs in order
		// to support this.
		if config.Opaque.Driver != driverName {
			continue
		}

		decodedConfig, err := runtime.Decode(decoder, config.Opaque.Parameters.Raw)
		if err != nil {
			return nil, fmt.Errorf("error decoding config parameters: %w", err)
		}

		resultConfig := &OpaqueDeviceConfig{
			Requests: config.Requests,
			Config:   decodedConfig,
		}

		resultConfigs = append(resultConfigs, resultConfig)
	}

	return resultConfigs, nil
}

// requestedNonAdminDevices returns the set of device names requested by the claim,
// excluding admin-access allocations.
func (s *DeviceState) requestedNonAdminDevices(claim *resourceapi.ResourceClaim) map[string]struct{} {
	requested := make(map[string]struct{}, len(claim.Status.Allocation.Devices.Results))

	for _, r := range claim.Status.Allocation.Devices.Results {
		if r.Driver != DriverName {
			continue
		}
		if r.AdminAccess != nil && *r.AdminAccess {
			continue
		}
		requested[r.Device] = struct{}{}
	}
	return requested
}

// validateMpsClaim rejects MPS configurations that cannot be prepared. Run it
// before the claim is checkpointed as PrepareStarted, so that a rejected claim
// is never recorded and starts no MPS daemon or Fabric Manager partition.
//
// Prepare starts one MPS daemon per MPS sharing config, serving only the
// devices that config applies to, and a CUDA process with the MPS settings can
// only use those devices. A dynamic MIG device gets its UUID only when it is
// created, after the MPS daemon must already be started for it.
//
// A claim with MPS sharing must put all of its non-admin devices in MPS
// groups, since a container receiving the whole claim could not use the others
// through CUDA. A claim with MIG devices must use a single MPS group. Claims
// with only full GPUs may still use several MPS groups, which only works if
// each container references the requests of one group. A node with Fabric
// Manager partitioning enabled rejects every MPS claim.
func (s *DeviceState) validateMpsClaim(claim *resourceapi.ResourceClaim) error {
	configResultsMap, err := s.getConfigResultsMap(claim.Status.Allocation)
	if err != nil {
		return err
	}

	var mpsGroups int
	var hasMig bool
	var mpsRequests, nonMpsRequests, dynMigRequests []string
	for c, results := range configResultsMap {
		isMps := isMpsConfig(c)
		if isMps {
			mpsGroups++
		}
		for _, r := range results {
			if ptr.Deref(r.AdminAccess, false) {
				continue
			}
			device := s.perGPUAllocatable.GetAllocatableDevice(r.Device)
			if device.IsStaticOrDynMigDevice() {
				hasMig = true
			}
			if !isMps {
				nonMpsRequests = append(nonMpsRequests, r.Request)
				continue
			}
			mpsRequests = append(mpsRequests, r.Request)
			if device.Type() == MigDynamicDeviceType {
				dynMigRequests = append(dynMigRequests, r.Request)
			}
		}
	}

	if mpsGroups == 0 {
		return nil
	}
	// In shared NVSwitch mode (FABRIC_MODE=1), a GPU completes NVLink fabric
	// registration only after a Fabric Manager partition containing it has been
	// activated, so GPUs outside every active partition stay In Progress. The
	// MPS control daemon runs privileged in the driver root, sees every GPU on
	// the node regardless of CUDA_VISIBLE_DEVICES, and its CUDA initialization
	// blocks on any GPU that has not registered. Activating the claim's own
	// partition therefore does not make the daemon ready: it stays blocked for
	// as long as any other GPU on the node is unregistered. Reject the claim
	// here, before Prepare activates a partition or starts a daemon.

	// TODO: remove this once MPS no longer blocks on GPUs outside CUDA_VISIBLE_DEVICES.
	if s.fabricManagerPartitioningEnabled() {
		return fmt.Errorf("MPS sharing is not supported when Fabric Manager partitioning is enabled (MPS requests: %v)", sortedUnique(mpsRequests))
	}
	if len(dynMigRequests) > 0 {
		return fmt.Errorf("MPS sharing is not supported for dynamic MIG devices (requests: %v)", sortedUnique(dynMigRequests))
	}
	if hasMig && mpsGroups > 1 {
		return fmt.Errorf("a claim with MIG devices can use at most one MPS sharing config (MPS requests: %v)", sortedUnique(mpsRequests))
	}
	if len(nonMpsRequests) > 0 {
		return fmt.Errorf("a claim with MPS sharing cannot contain devices that its MPS daemon does not serve (MPS requests: %v, other requests: %v)", sortedUnique(mpsRequests), sortedUnique(nonMpsRequests))
	}
	return nil
}

func sortedUnique(s []string) []string {
	slices.Sort(s)
	return slices.Compact(s)
}

func isMpsConfig(c runtime.Object) bool {
	switch config := c.(type) {
	case *configapi.GpuConfig:
		return config.Sharing.IsMps()
	case *configapi.MigDeviceConfig:
		return config.Sharing.IsMps()
	default:
		return false
	}
}

// validateNoOverlappingPreparedDevices checks whether the given claim requests any device that is
// already allocated (non-admin) to a different claim that has completed preparation.
func (s *DeviceState) validateNoOverlappingPreparedDevices(checkpoint *Checkpoint, claim *resourceapi.ResourceClaim) error {
	claimUID := string(claim.UID)

	// Get the set of requested non-admin devices for the current claim.
	requestedDevices := s.requestedNonAdminDevices(claim)
	if len(requestedDevices) == 0 {
		return nil
	}
	requestedDeviceAllocatables := make(AllocatableDevices)
	for device := range requestedDevices {
		dev := s.perGPUAllocatable.GetAllocatableDevice(device)
		if dev == nil {
			return fmt.Errorf("requested device %s not found in allocatable devices", device)
		}
		requestedDeviceAllocatables[device] = dev
	}

	for existingClaimUID, pc := range checkpoint.V3.PreparedClaims {
		// Skip the current claim.
		if existingClaimUID == claimUID {
			continue
		}
		// TODO: compare against PrepareStarted claims as well.
		if pc.CheckpointState != ClaimCheckpointStatePrepareCompleted {
			continue
		}

		// Get the non-admin devices from the prepared claim in the checkpoint.
		// We allow overlapping device allocations only if they are requested with admin access.
		preparedDevices := pc.GetNonAdminDevices()
		if len(preparedDevices) == 0 {
			continue
		}

		preparedDeviceAllocatables := make(AllocatableDevices)
		for device := range preparedDevices {
			dev := s.perGPUAllocatable.GetAllocatableDevice(device)
			// This is not expected to happen. During plugin startup, checkpointCleanupManager
			// ensures all stale checkpoints are cleaned up.
			if dev == nil {
				return fmt.Errorf("prepared device %s not found in allocatable devices", device)
			}
			preparedDeviceAllocatables[device] = dev
		}

		// Check for overlaps between requested devices from the current claim and others.
		for device, requestedDev := range requestedDeviceAllocatables {
			// Check if requested device is already allocated to a different claim.
			if _, found := preparedDeviceAllocatables[device]; found {
				// With consumable shares enabled, we allow multiple allocations of the same device to different claims.
				// Constraint is that they should share the same opaque configuration.
				if isConsumableSharesEnabled(s.config) {
					if requestedDev != nil && requestedDev.Type() != VfioDeviceType {
						existingConfig, err := s.getNormalizedDeviceConfig(pc.Status.Allocation, device)
						if err != nil {
							return fmt.Errorf("error resolving config for existing prepared claim %s on device %s: %w", existingClaimUID, device, err)
						}
						incomingConfig, err := s.getNormalizedDeviceConfig(claim.Status.Allocation, device)
						if err != nil {
							return fmt.Errorf("error resolving config for incoming claim %s on device %s: %w", claimUID, device, err)
						}
						if !reflect.DeepEqual(existingConfig, incomingConfig) {
							return fmt.Errorf("requested device %s has conflicting configuration with already prepared claim %s", device, existingClaimUID)
						}
						continue
					}
				}
				return fmt.Errorf(
					"requested device %s is already allocated to different claim %s",
					device, existingClaimUID,
				)
			}
			// Check if requested device shares the same parent PCI Bus ID as any of the prepared devices.
			for name, preparedDev := range preparedDeviceAllocatables {
				if requestedDev.GetGPUPCIBusID() != preparedDev.GetGPUPCIBusID() {
					continue
				}
				// Requested device and prepared device should not have the same type when they belong
				// to the same physical GPU. Eg: `gpu-0` and `gpu-0-mig-1g5gb-0-0` cannot both be requested.
				if requestedDev.Type() != preparedDev.Type() {
					return fmt.Errorf("requested device %s has conflicting configuration with device %s in already prepared claim %s", device, name, existingClaimUID)
				}
			}
		}
	}
	return nil
}

func (s *DeviceState) getNormalizedDeviceConfig(allocation *resourceapi.AllocationResult, deviceName string) (configapi.Interface, error) {
	configResultsMap, err := s.getConfigResultsMap(allocation)
	if err != nil {
		return nil, err
	}

	for configObj, results := range configResultsMap {
		for _, res := range results {
			if res.Device == deviceName {
				return normalizeAndValidateConfig(configObj)
			}
		}
	}

	return nil, nil
}

func (s *DeviceState) getConfigResultsMap(allocation *resourceapi.AllocationResult) (map[runtime.Object][]*resourceapi.DeviceRequestAllocationResult, error) {
	if allocation == nil {
		return nil, nil
	}

	configs, err := getDeviceConfigsWithDefaults(allocation.Devices.Config)
	if err != nil {
		return nil, err
	}

	// Look through the configs and figure out which one will be applied to
	// each device allocation result based on their order of precedence and type.
	configResultsMap := make(map[runtime.Object][]*resourceapi.DeviceRequestAllocationResult)
	for _, result := range allocation.Devices.Results {
		// The admin device has no configuration (validateAdminAccessRequest
		// rejects it) and nothing to prepare.
		if result.Driver != DriverName || result.Device == AdminDeviceName {
			continue
		}
		device := s.perGPUAllocatable.GetAllocatableDevice(result.Device)
		if device == nil {
			return nil, fmt.Errorf("allocatable not found for device %q", result.Device)
		}
		// vGPU partitions accept no opaque config; they are grouped on
		// their own in prepareDevices. Leaving them out here keeps them
		// from matching a config of another device type.
		if device.Type() == VgpuDeviceType {
			continue
		}
		for _, c := range slices.Backward(configs) {
			if slices.Contains(c.Requests, result.Request) {
				if err := validateDeviceConfigType(c.Config, device, &result); err != nil {
					return nil, err
				}
				configResultsMap[c.Config] = append(configResultsMap[c.Config], &result)
				break
			}
			if len(c.Requests) == 0 {
				if !matchesDeviceType(c.Config, device) {
					continue
				}
				configResultsMap[c.Config] = append(configResultsMap[c.Config], &result)
				break
			}
		}
	}

	return configResultsMap, nil
}

// getVgpuResults returns the allocated vGPU partition results of a claim.
// vGPU partitions take no opaque config, so they are not part of the
// config-keyed map above and are prepared as their own group.
func (s *DeviceState) getVgpuResults(allocation *resourceapi.AllocationResult) ([]*resourceapi.DeviceRequestAllocationResult, error) {
	if allocation == nil {
		return nil, nil
	}

	var results []*resourceapi.DeviceRequestAllocationResult
	for _, result := range allocation.Devices.Results {
		if result.Driver != DriverName || result.Device == AdminDeviceName {
			continue
		}
		device := s.perGPUAllocatable.GetAllocatableDevice(result.Device)
		if device == nil {
			return nil, fmt.Errorf("allocatable not found for device %q", result.Device)
		}
		if device.Type() == VgpuDeviceType {
			results = append(results, &result)
		}
	}

	return results, nil
}

func getDeviceConfigsWithDefaults(rawConfigs []resourceapi.DeviceAllocationConfiguration) ([]*OpaqueDeviceConfig, error) {
	// Retrieve the full set of device configs for the driver.
	configs, err := GetOpaqueDeviceConfigs(
		configapi.StrictDecoder,
		DriverName,
		rawConfigs,
	)
	if err != nil {
		return nil, fmt.Errorf("error getting opaque device configs: %w", err)
	}

	// Add the default GPU and MIG device Configs to the front of the config
	// list with the lowest precedence. This guarantees there will be at least
	// one of each config in the list with len(Requests) == 0 for the lookup below.
	defaults := []*OpaqueDeviceConfig{
		{Requests: []string{}, Config: configapi.DefaultGpuConfig()},
		{Requests: []string{}, Config: configapi.DefaultMigDeviceConfig()},
	}
	if featuregates.Enabled(featuregates.PassthroughSupport) {
		defaults = append(defaults, &OpaqueDeviceConfig{
			Requests: []string{},
			Config:   configapi.DefaultVfioDeviceConfig(),
		})
	}

	return append(defaults, configs...), nil
}

func validateDeviceConfigType(c runtime.Object, dev *AllocatableDevice, result *resourceapi.DeviceRequestAllocationResult) error {
	switch c.(type) {
	case *configapi.GpuConfig:
		if dev.Type() != GpuDeviceType {
			return fmt.Errorf("cannot apply GpuConfig to device %q of type %q (request: %v)", result.Device, dev.Type(), result.Request)
		}
	case *configapi.MigDeviceConfig:
		if !dev.IsStaticOrDynMigDevice() {
			return fmt.Errorf("cannot apply MigDeviceConfig to device %q of type %q (request: %v)", result.Device, dev.Type(), result.Request)
		}
	case *configapi.VfioDeviceConfig:
		if dev.Type() != VfioDeviceType {
			return fmt.Errorf("cannot apply VfioDeviceConfig to device %q of type %q (request: %v)", result.Device, dev.Type(), result.Request)
		}
	}
	return nil
}

func matchesDeviceType(c runtime.Object, dev *AllocatableDevice) bool {
	switch c.(type) {
	case *configapi.GpuConfig:
		return dev.Type() == GpuDeviceType
	case *configapi.MigDeviceConfig:
		return dev.IsStaticOrDynMigDevice()
	case *configapi.VfioDeviceConfig:
		return dev.Type() == VfioDeviceType
	default:
		return false
	}
}

func normalizeAndValidateConfig(c runtime.Object) (configapi.Interface, error) {
	cloned := c.DeepCopyObject()
	var config configapi.Interface
	switch castConfig := cloned.(type) {
	case *configapi.GpuConfig:
		config = castConfig
	case *configapi.MigDeviceConfig:
		config = castConfig
	case *configapi.VfioDeviceConfig:
		config = castConfig
	default:
		return nil, fmt.Errorf("runtime object is not a recognized configuration: %T", castConfig)
	}

	if err := config.Normalize(); err != nil {
		return nil, fmt.Errorf("error normalizing config: %w", err)
	}
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("error validating config: %w", err)
	}
	return config, nil
}

func (s *DeviceState) getPreparedMigDevice(checkpoint *Checkpoint, deviceName string) *PreparedMigDevice {
	if checkpoint == nil || checkpoint.V3 == nil {
		return nil
	}
	for _, pc := range checkpoint.V3.PreparedClaims {
		if pc.CheckpointState != ClaimCheckpointStatePrepareCompleted {
			continue
		}
		for _, group := range pc.PreparedDevices {
			for _, dev := range group.Devices {
				if dev.Type() == PreparedMigDeviceType && dev.Mig != nil && dev.Mig.Device != nil && dev.Mig.Device.DeviceName == deviceName {
					return dev.Mig
				}
			}
		}
	}
	return nil
}

func isMigDeviceInUseByOtherClaims(checkpoint *Checkpoint, claimUID string, migUUID string, deviceName string) bool {
	if checkpoint == nil || checkpoint.V3 == nil {
		return false
	}
	for otherUID, otherClaim := range checkpoint.V3.PreparedClaims {
		if otherUID == claimUID {
			continue
		}
		if otherClaim.CheckpointState != ClaimCheckpointStatePrepareCompleted {
			continue
		}
		for _, devName := range otherClaim.PreparedDevices.GetDeviceNames() {
			if devName == deviceName {
				return true
			}
		}
		for _, u := range otherClaim.PreparedDevices.MigDeviceUUIDs() {
			if u == migUUID {
				return true
			}
		}
	}
	return false
}

func isGpuUUIDInUseByOtherClaims(checkpoint *Checkpoint, claimUID string, gpuUUID string) bool {
	if checkpoint == nil || checkpoint.V3 == nil {
		return false
	}
	for otherUID, otherClaim := range checkpoint.V3.PreparedClaims {
		if otherUID == claimUID {
			continue
		}
		if otherClaim.CheckpointState != ClaimCheckpointStatePrepareCompleted {
			continue
		}
		for _, group := range otherClaim.PreparedDevices {
			for _, dev := range group.Devices {
				if dev.Gpu == nil || dev.Gpu.Info == nil || dev.Gpu.Device == nil {
					continue
				}
				if preparedClaimDeviceHasAdminAccess(&otherClaim, dev.Gpu.Device.DeviceName) {
					continue
				}
				if dev.Gpu.Info.UUID == gpuUUID {
					return true
				}
			}
		}
	}
	return false
}

func preparedClaimDeviceHasAdminAccess(claim *PreparedClaim, deviceName DeviceName) bool {
	if claim == nil || claim.Status.Allocation == nil {
		return false
	}
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != DriverName || result.Device != deviceName {
			continue
		}
		if result.AdminAccess != nil && *result.AdminAccess {
			return true
		}
	}
	return false
}

func (s *DeviceState) deleteMigDevIfExistsAndNotUsedByCompletedClaim(ms *MigSpecTuple, dname DeviceName, completelyPreparedClaims PreparedClaimsByUID) error {
	var notFound error
	for uid, claim := range completelyPreparedClaims {
		names, ok := claim.GetHeldDevices()
		if !ok {
			klog.Warningf("Keep device %s: cannot tell which devices claim %s holds", dname, PreparedClaimToString(&claim, uid))
			return nil
		}
		for _, name := range names {
			held := s.perGPUAllocatable.GetAllocatableDevice(name)
			if held == nil {
				// Report it after the scan, so a known holder wins in any order.
				if notFound == nil {
					notFound = fmt.Errorf("allocatable not found for device %q of completely prepared claim %s", name, PreparedClaimToString(&claim, uid))
				}
				continue
			}
			if held.Type() == MigDynamicDeviceType && *held.MigDynamic.Tuple() == *ms {
				klog.V(1).Infof("Device %s is in use by completely prepared claim %s", dname, PreparedClaimToString(&claim, uid))
				return nil
			}
		}
	}
	// Without resolving every held name, we cannot verify that the spec is unused.
	if notFound != nil {
		return notFound
	}

	klog.V(1).Infof("Device '%s' is not in use by any completely prepared claim, find corresponding actual MIG device", dname)
	mlt, err := s.nvdevlib.FindMigDevBySpec(ms)
	if err != nil {
		return fmt.Errorf("failed to find MIG device %s (FindMigDevBySpec): %w", dname, err)
	}
	if mlt == nil {
		klog.V(1).Infof("No live MIG device corresponding to name %s currently exists (nothing to clean up)", dname)
		return nil
	}

	klog.V(1).Infof("MIG device corresponding to name %s found with UUID %s -- attempt to tear down", dname, mlt.MigUUID)
	if err := s.nvdevlib.DeleteMigDevice(mlt); err != nil {
		return fmt.Errorf("failed to delete MIG device %s (deleteMigDevice): %w", dname, err)
	}

	return nil
}

func syncPreparedDevicesGaugeFromCheckpoint(nodeName string, cp *Checkpoint) {
	counts := make(map[string]int) // map of device type to count of devices of that type
	if cp == nil {
		return
	}
	lv, err := cp.ToLatestVersion()
	if err != nil {
		klog.Errorf("Unable to convert checkpoint for metrics: %v", err)
		return
	}
	if lv != nil && lv.V3 != nil {
		for _, pc := range lv.V3.PreparedClaims {
			if pc.CheckpointState != ClaimCheckpointStatePrepareCompleted {
				continue
			}
			for _, g := range pc.PreparedDevices {
				for _, dev := range g.Devices {
					if _, ok := counts[dev.Type()]; !ok {
						counts[dev.Type()] = 0
					}
					counts[dev.Type()]++
				}
			}
		}
	}

	for _, dt := range []string{GpuDeviceType, PreparedMigDeviceType, VfioDeviceType, UnknownDeviceType} {
		if count, ok := counts[dt]; !ok {
			drametrics.SetPreparedDevicesCounts(nodeName, DriverName, dt, 0)
		} else {
			drametrics.SetPreparedDevicesCounts(nodeName, DriverName, dt, count)
		}
	}
}

// AddDeviceTaint adds or updates a DRA device taint on the given device.
// Returns true if the taint set was actually modified. It does not wait for
// the DeviceState lock, so a Prepare or Unprepare that is stuck cannot keep a
// fault from being recorded.
func (s *DeviceState) AddDeviceTaint(d *AllocatableDevice, taint *resourceapi.DeviceTaint) bool {
	return s.addDeviceTaints([]*AllocatableDevice{d}, taint, false)
}

func (s *DeviceState) addDeviceTaints(devices []*AllocatableDevice, taint *resourceapi.DeviceTaint, parentXID bool) bool {
	s.taintsMu.Lock()
	var modified bool
	for _, device := range devices {
		if parentXID {
			modified = device.addParentXID(taint) || modified
		} else {
			modified = device.AddOrUpdateTaint(taint) || modified
		}
	}
	if modified {
		s.taintsChanged.Store(true)
	}
	s.taintsMu.Unlock()
	s.notifyTaintsChanged()
	return modified
}

// RLockTaints and RUnlockTaints bracket reads of device taints, such as
// building ResourceSlices or a device health report.
func (s *DeviceState) RLockTaints()   { s.taintsMu.RLock() }
func (s *DeviceState) RUnlockTaints() { s.taintsMu.RUnlock() }

// notifyTaintsChanged invokes onTaintsChanged once if any taint was modified
// since the previous call. It must be called without taintsMu held, so that
// the hook's consumers can take it to read the taints.
func (s *DeviceState) notifyTaintsChanged() {
	if s.taintsChanged.Swap(false) && s.onTaintsChanged != nil {
		s.onTaintsChanged()
	}
}

// Returns false on nodes where GPU hardware is not MIG capable (L4/Ada,T4/Turing)
// Used by the driver at startup to gate the DynamicMIG-specific code paths.
func (s *DeviceState) IsMigCapable() bool {
	for _, gpu := range s.nvdevlib.gpuInfosByUUID {
		if gpu.migCapable {
			return true
		}
	}
	return false
}

func isAdminAccess(results []resourceapi.DeviceRequestAllocationResult) bool {
	for _, r := range results {
		if r.Driver != DriverName {
			continue
		}
		if r.AdminAccess != nil && *r.AdminAccess {
			return true
		}
	}
	return false
}

// clearDynamicMIGXIDTaint clears health state that belongs to a concrete
// Dynamic MIG incarnation after that device no longer exists. Parent-scoped
// taints, such as GPU lost or an unavailable health monitor, remain intact.
// That includes a fatal XID from the parent GPU.
//
// NOTE: An XID event already queued before deletion could re-add the taint.
// This cleanup intentionally does not track concrete MIG
// incarnations; that race can be addressed separately if observed.
func (s *DeviceState) clearDynamicMIGXIDTaint(name DeviceName) bool {
	device := s.perGPUAllocatable.GetAllocatableDevice(name)
	if device == nil || device.Type() != MigDynamicDeviceType {
		return false
	}
	s.taintsMu.Lock()
	taint, removed := device.RemoveTaint(TaintKeyXID)
	s.taintsMu.Unlock()
	if removed {
		klog.V(4).Infof("Cleared health taint for destroyed Dynamic MIG device %s: key=%q, value=%q, effect=%s",
			name, taint.Key, taint.Value, taint.Effect)
		s.taintsChanged.Store(true)
		return true
	}
	return false
}
