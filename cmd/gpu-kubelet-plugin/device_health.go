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
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/klog/v2"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
)

const (
	FullGPUInstanceID uint32 = 0xFFFFFFFF
)

const (
	TaintKeyXID         = DriverName + "/xid"
	TaintKeyGPULost     = DriverName + "/gpu-lost"
	TaintKeyUnmonitored = DriverName + "/unmonitored"
)

// DeviceHealthEventType classifies the category of health event detected by
// the NVML health monitor.
type DeviceHealthEventType string

const (
	HealthEventXID         DeviceHealthEventType = "xid"
	HealthEventGPULost     DeviceHealthEventType = "gpu-lost"
	HealthEventUnmonitored DeviceHealthEventType = "unmonitored"
)

// DeviceHealthEvent carries a typed health notification from the NVML health
// monitor to the driver's event handler, enabling the driver to set the
// appropriate DRA device taint per the Option A schema (KEP-5055).
// GPU_LOST batches all affected devices into one ResourceSlice update.
// An XID names at most one advertised device.
type DeviceHealthEvent struct {
	Devices   []*AllocatableDevice
	EventType DeviceHealthEventType
	// inspired by NVML Event type and only meaningful for xid errors.
	// may have to create a custom type based on future device-api
	EventData uint64
	// GPUPCIBusID is set only for full-GPU XIDs. It identifies the GPU even
	// when only MIG devices are advertised and Devices is empty.
	GPUPCIBusID PCIBusID
	// NonFatal is the classification of an XID, which the monitor makes while
	// NVML is available. A non-fatal XID only produces an informational taint.
	NonFatal bool
}

// healthEventToTaint maps a DeviceHealthEvent to the corresponding DRA
// DeviceTaint using the Option A taint key schema: one key per health
// dimension under the gpu.nvidia.com domain.
func healthEventToTaint(event *DeviceHealthEvent) *resourceapi.DeviceTaint {
	switch event.EventType {
	case HealthEventXID:
		effect := resourceapi.DeviceTaintEffectNoSchedule
		if event.NonFatal {
			effect = resourceapi.DeviceTaintEffectNone
		}
		return &resourceapi.DeviceTaint{
			Key:    TaintKeyXID,
			Value:  strconv.FormatUint(event.EventData, 10),
			Effect: effect,
		}
	case HealthEventGPULost:
		return &resourceapi.DeviceTaint{
			Key:    TaintKeyGPULost,
			Effect: resourceapi.DeviceTaintEffectNoSchedule,
		}
	case HealthEventUnmonitored:
		return &resourceapi.DeviceTaint{
			Key:    TaintKeyUnmonitored,
			Effect: resourceapi.DeviceTaintEffectNone,
		}
	default:
		klog.Errorf("Unknown health event type %q, defaulting to unmonitored taint", event.EventType)
		return &resourceapi.DeviceTaint{
			Key:    TaintKeyUnmonitored,
			Effect: resourceapi.DeviceTaintEffectNone,
		}
	}
}

const (
	// eventWaitTimeout bounds one NVML event wait, in milliseconds.
	eventWaitTimeout uint32 = 5000
	// passthroughEventWaitTimeout is shorter, because a driver switch waits
	// for the current event wait to return before it can close NVML.
	passthroughEventWaitTimeout uint32 = 1000
	// sessionRetryInterval is how long the monitor waits before it tries
	// again to open an NVML session that it could not open.
	sessionRetryInterval = 5 * time.Second
)

type nvmlDeviceHealthMonitor struct {
	nvmllib        nvml.Interface
	eventSet       nvml.EventSet
	unhealthy      chan *DeviceHealthEvent
	state          *DeviceState
	gpuInfosByUUID map[string]*GpuInfo
	skippedXids    map[uint64]bool
	wg             sync.WaitGroup
	// heartbeat is when NVML last answered the event wait, in Unix
	// nanoseconds; see LastHeartbeat.
	heartbeat atomic.Int64

	// sessionMu guards eventSet and paused. It keeps NVML loaded while the
	// monitor waits for and classifies events. Without it, a VFIO switch on
	// GPU 0 could shut down NVML after the monitor receives an XID on GPU 1
	// but before it queries GPU 1's recovery action.
	sessionMu        sync.Mutex
	eventsRegistered bool
	// paused counts switches and inventory updates that must finish before
	// we reopen NVML. A timed-out switch can outlive its Prepare call.
	paused int
	// sessionChanged wakes the event loop to open a new session.
	sessionChanged chan struct{}
	// monitoringChanged signals that devices became monitored or
	// unmonitored, so that the driver republishes its ResourceSlices.
	monitoringChanged chan struct{}
	waitTimeout       uint32
}

func newNvmlDeviceHealthMonitor(config *Config, state *DeviceState) (*nvmlDeviceHealthMonitor, error) {
	nvdevlib := state.nvdevlib
	if nvdevlib.nvmllib == nil {
		return nil, fmt.Errorf("nvml library is nil")
	}
	if state.perGPUAllocatable == nil {
		return nil, fmt.Errorf("perGPUAllocatable is nil")
	}
	all := state.perGPUAllocatable.GetAllDevices()
	waitTimeout := eventWaitTimeout
	if state.vfioPciManager != nil {
		waitTimeout = passthroughEventWaitTimeout
	}
	m := &nvmlDeviceHealthMonitor{
		nvmllib:           nvdevlib.nvmllib,
		unhealthy:         make(chan *DeviceHealthEvent, len(all)),
		state:             state,
		gpuInfosByUUID:    nvdevlib.gpuInfosByUUID,
		skippedXids:       xidsToSkip(config.flags.additionalXidsToIgnore),
		sessionChanged:    make(chan struct{}, 1),
		monitoringChanged: make(chan struct{}, 1),
		waitTimeout:       waitTimeout,
	}
	m.markHeartbeat()
	return m, nil
}

// LastHeartbeat returns when NVML last answered the monitor's event wait,
// with an event, a timeout or a lost GPU. A monitor whose wait hangs or keeps
// failing stops advancing it, and so does one blocked handing over an event.
func (m *nvmlDeviceHealthMonitor) LastHeartbeat() time.Time {
	return time.Unix(0, m.heartbeat.Load())
}

func (m *nvmlDeviceHealthMonitor) markHeartbeat() {
	m.heartbeat.Store(time.Now().UnixNano())
}

// RegisterEvents creates the NVML event set and starts recording events for
// every physical parent GPU before the kubelet server accepts requests.
func (m *nvmlDeviceHealthMonitor) RegisterEvents() error {
	if err := m.openSession(); err != nil {
		return err
	}
	m.eventsRegistered = true
	return nil
}

// openSession initializes NVML, creates the event set and registers the events
// of every GPU that NVML finds. Only RegisterEvents can call it without
// sessionMu, before the monitor is shared.
func (m *nvmlDeviceHealthMonitor) openSession() error {
	// Init does not fail when no GPU is bound to the nvidia driver, for
	// example when all of them are bound to vfio-pci.
	if err := m.state.nvdevlib.Init(); err != nil {
		return err
	}

	klog.V(4).Info("creating NVML events for device health monitor")
	eventSet, ret := m.nvmllib.EventSetCreate()
	if ret != nvml.SUCCESS {
		_ = m.nvmllib.Shutdown()
		return fmt.Errorf("failed to create event set: %w", ret)
	}

	m.eventSet = eventSet

	klog.V(4).Info("registering NVML events for device health monitor")
	m.registerEventsForDevices()
	return nil
}

// closeSession frees the event set and shuts NVML down, which releases the
// monitor's handles to all GPUs. The caller holds sessionMu.
func (m *nvmlDeviceHealthMonitor) closeSession() error {
	if m.eventSet == nil {
		return nil
	}
	if ret := m.eventSet.Free(); ret != nvml.SUCCESS {
		klog.Warningf("failed to unset events: %v", ret)
	}
	m.eventSet = nil
	if ret := m.nvmllib.Shutdown(); ret != nvml.SUCCESS {
		return fmt.Errorf("failed to shut down NVML: %w", ret)
	}
	return nil
}

// Start launches the NVML event wait loop after RegisterEvents has completed.
func (m *nvmlDeviceHealthMonitor) Start(ctx context.Context) error {
	if !m.eventsRegistered {
		return fmt.Errorf("NVML events have not been registered")
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.run(ctx)
	}()

	klog.V(4).Info("started device health monitoring")
	return nil
}

// registerEventsForDevices marks GPU and MIG devices unmonitored if NVML
// cannot register their GPU.
// Per-GPU registration failures are retried only when a new session opens.
func (m *nvmlDeviceHealthMonitor) registerEventsForDevices() {
	eventMask := uint64(nvml.EventTypeXidCriticalError | nvml.EventTypeDoubleBitEccError | nvml.EventTypeSingleBitEccError)

	// PCI bus IDs are fixed at startup. Driver switches only change
	// the allocatable devices within each PCI entry.
	for pciBusID := range m.state.perGPUAllocatable.allocatablesMap {
		gpu, ret := m.nvmllib.DeviceGetHandleByPciBusId(string(pciBusID))
		if ret != nvml.SUCCESS {
			klog.Warningf("Unable to get device handle from PCI Bus ID[%s]: %v; marking devices as unmonitored", pciBusID, ret)
			m.setMonitored(pciBusID, false)
			continue
		}

		supportedEvents, ret := gpu.GetSupportedEventTypes()
		if ret != nvml.SUCCESS {
			klog.Warningf("unable to determine the supported events for %s: %v; marking devices as unmonitored", pciBusID, ret)
			m.setMonitored(pciBusID, false)
			continue
		}

		ret = gpu.RegisterEvents(eventMask&supportedEvents, m.eventSet)
		switch ret {
		case nvml.SUCCESS:
			m.setMonitored(pciBusID, true)
		case nvml.ERROR_NOT_SUPPORTED:
			klog.Warningf("Device %v is too old to support healthchecking.", pciBusID)
			m.setMonitored(pciBusID, false)
		default:
			klog.Warningf("unable to register events for %s: %v; marking devices as unmonitored", pciBusID, ret)
			m.setMonitored(pciBusID, false)
		}
	}
}

// setMonitored signals the driver to republish if a monitoring taint changed.
func (m *nvmlDeviceHealthMonitor) setMonitored(pciBusID PCIBusID, monitored bool) {
	if m.state.addOrRemoveUnmonitoringTaint(pciBusID, monitored) {
		select {
		case m.monitoringChanged <- struct{}{}:
		default:
		}
	}
}

func (m *nvmlDeviceHealthMonitor) Stop() {
	if m == nil {
		return
	}
	klog.V(6).Info("stopping health monitor")

	m.wg.Wait()

	m.sessionMu.Lock()
	if err := m.closeSession(); err != nil {
		klog.Warningf("Failed to close health monitor session: %v", err)
	}
	m.sessionMu.Unlock()
	close(m.unhealthy)
}

func (m *nvmlDeviceHealthMonitor) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			klog.V(6).Info("Stopping event-driven GPU health monitor...")
			return
		default:
		}
		healthEvent, sessionReady := m.checkSessionAndWaitForEvent()
		if !sessionReady {
			// NVML stays closed while a driver switch needs it closed, or
			// after the monitor failed to open it again.
			select {
			case <-ctx.Done():
			case <-m.sessionChanged:
			case <-time.After(sessionRetryInterval):
			}
			continue
		}
		if healthEvent == nil {
			continue
		}
		m.unhealthy <- healthEvent
		// The send blocks while the event channel is full, i.e. while
		// the driver is still handling earlier events; the monitor is
		// working again once it returns.
		m.markHeartbeat()
	}
}

// checkSessionAndWaitForEvent returns (nil, true) on timeout.
// Only an unavailable session needs a retry delay.
func (m *nvmlDeviceHealthMonitor) checkSessionAndWaitForEvent() (healthEvent *DeviceHealthEvent, sessionReady bool) {
	// Prevent Suspend from closing NVML during the wait or XID classification.
	// Release the lock before sending the event, which can block.
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()

	if m.eventSet == nil {
		// Reopening NVML during an unbind can attach to the GPU and stall it.
		if m.paused > 0 {
			return nil, false
		}
		klog.V(4).Info("Opening a new NVML session for the device health monitor")
		if err := m.openSession(); err != nil {
			klog.Warningf("Unable to resume NVML health monitoring: %v; marking devices as unmonitored", err)
			for pciBusID := range m.state.perGPUAllocatable.allocatablesMap {
				m.setMonitored(pciBusID, false)
			}
			return nil, false
		}
	}

	event, ret := m.eventSet.Wait(m.waitTimeout)
	if ret == nvml.SUCCESS || ret == nvml.ERROR_TIMEOUT || ret == nvml.ERROR_GPU_IS_LOST {
		m.markHeartbeat()
	}
	if ret == nvml.ERROR_TIMEOUT {
		return nil, true
	}
	// not all return errors are handled as currently there is no proper way to process these errors other than marking all devices healthy.
	// Ref doc: [https://docs.nvidia.com/deploy/nvml-api/group__nvmlEvents.html#group__nvmlEvents_1g9714b0ca9a34c7a7780f87fee16b205c].
	if ret != nvml.SUCCESS {
		if ret == nvml.ERROR_GPU_IS_LOST {
			klog.Warningf("NVML reported %v; tainting GPU and MIG devices with %s", ret, TaintKeyGPULost)
			m.sendHealthEventForAllDevices(HealthEventGPULost)
			return nil, true
		}
		klog.V(6).Infof("Error waiting for NVML event: %v. Retrying...", ret)
		return nil, true
	}

	// TODO: check why other supported types are not considered?
	eType := event.EventType
	xid := event.EventData
	gi := event.GpuInstanceId
	ci := event.ComputeInstanceId
	if eType != nvml.EventTypeXidCriticalError {
		klog.V(6).Infof("Skipping non-nvmlEventTypeXidCriticalError event: Data=%d, Type=%d, GI=%d, CI=%d", xid, eType, gi, ci)
		return nil, true
	}

	klog.V(4).Infof("Processing event XID=%d event", xid)
	// this seems an extreme action.
	// should we just log the error and proceed anyway.
	// TODO: look into how to properly handle this error.
	eventUUID, ret := event.Device.GetUUID()
	if ret != nvml.SUCCESS {
		klog.Warningf("Failed to determine UUID for event %v: %v; tainting GPU and MIG devices with %s", event, ret, TaintKeyGPULost)
		m.sendHealthEventForAllDevices(HealthEventGPULost)
		return nil, true
	}
	healthEvent, err := m.xidHealthEvent(eventUUID, event.Device, gi, ci, xid)
	// An error indicates inconsistent UUID/PCI inventory. A nil event
	// without an error means the event's GI/CI is not available.
	if err != nil {
		klog.Warningf("Unable to resolve XID=%d event for UUID:%s, GI:%d, CI:%d: %v", xid, eventUUID, gi, ci, err)
		return nil, true
	}
	if healthEvent == nil {
		klog.V(6).Infof("Ignoring event for unexpected device (UUID:%s, GI:%d, CI:%d)", eventUUID, gi, ci)
		return nil, true
	}
	// Classify the XID now: a driver switch may close NVML before the driver
	// handles the event.
	healthEvent.NonFatal = m.IsEventNonFatal(healthEvent)

	klog.V(4).Infof("Sending XID=%d health event (UUID:%s, GI:%d, CI:%d)", xid, eventUUID, gi, ci)
	return healthEvent, true
}

// DelayResume prevents NVML from reopening without interrupting an open session.
func (m *nvmlDeviceHealthMonitor) DelayResume() {
	m.sessionMu.Lock()
	m.paused++
	m.sessionMu.Unlock()
}

// Suspend closes NVML for all GPUs until the returned function is called.
// NVML holds GPUs open, blocking unbind, and only discovers rebound GPUs
// when it initializes again.
func (m *nvmlDeviceHealthMonitor) Suspend(pciBusID PCIBusID) (func(), error) {
	m.sessionMu.Lock()
	if err := m.closeSession(); err != nil {
		m.sessionMu.Unlock()
		return nil, fmt.Errorf("failed to pause health monitoring for GPU %q: %w", pciBusID, err)
	}
	m.paused++
	m.sessionMu.Unlock()
	klog.V(4).Infof("Paused NVML health monitoring for a driver switch of GPU %s", pciBusID)
	return sync.OnceFunc(m.Resume), nil
}

// Resume releases one hold. The last release lets the event loop reopen NVML.
func (m *nvmlDeviceHealthMonitor) Resume() {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	m.paused--
	if m.paused != 0 || m.eventSet != nil {
		return
	}
	select {
	case m.sessionChanged <- struct{}{}:
	default:
	}
}

func (m *nvmlDeviceHealthMonitor) Unhealthy() <-chan *DeviceHealthEvent {
	return m.unhealthy
}

// sendHealthEventForAllDevices batches the affected devices across GPUs so
// the consumer makes one ResourceSlice update.
func (m *nvmlDeviceHealthMonitor) sendHealthEventForAllDevices(eventType DeviceHealthEventType) {
	m.state.RLockTaints()
	devices := m.state.perGPUAllocatable.GetAllDevices().List()
	m.state.RUnlockTaints()
	if eventType == HealthEventGPULost {
		// NVML cannot monitor a GPU bound to vfio-pci. An unattributed
		// NVML failure is not evidence that a passthrough device was lost.
		devices = slices.DeleteFunc(devices, func(device *AllocatableDevice) bool {
			return device.Type() == VfioDeviceType
		})
	}
	m.sendBatchedHealthEvent(devices, eventType)
}

// NVML identifies a MIG-scoped event by the tuple (parent UUID, GPU instance
// ID, compute instance ID). A full-GPU event reports FullGPUInstanceID for both
// the GPU instance ID and compute instance ID.
//
// resolveDeviceByEventAddress returns the advertised device, if any. Only
// full-GPU events also return the PCI bus ID, even if the GPU is not advertised.
func (m *nvmlDeviceHealthMonitor) resolveDeviceByEventAddress(parentUUID string, eventDevice nvml.Device, gi, ci uint32) (*AllocatableDevice, PCIBusID, error) {
	parent, devices, err := m.getParentGPUInventorySnapshot(parentUUID)
	if err != nil {
		return nil, "", err
	}

	switch {
	case gi == FullGPUInstanceID && ci == FullGPUInstanceID:
		return devices.GetGPUDeviceByUUID(parentUUID), parent.pciBusID, nil

	case gi != FullGPUInstanceID && ci != FullGPUInstanceID:
		if featuregates.Enabled(featuregates.DynamicMIG) {
			spec, err := resolveMigEvent(eventDevice, parent, gi, ci)
			if err != nil {
				return nil, "", fmt.Errorf("failed to resolve Dynamic MIG device for parent %s, GI=%d, CI=%d: %w", parentUUID, gi, ci, err)
			}
			return devices.GetMigDynamicDeviceByTuple(spec), "", nil
		}

		return devices.GetMigStaticDeviceByLiveTuple(&MigLiveTuple{
			ParentUUID: parentUUID,
			GIID:       int(gi),
			CIID:       int(ci),
		}), "", nil

	default:
		// A GI can exist without a CI, but it does not represent a usable,
		// allocatable MIG device. Similar to device plugin, treat an event
		// as MIG-scoped only when both GI and CI are present.
		//
		// See:
		// https://github.com/NVIDIA/k8s-device-plugin/blob/main/internal/rm/health.go#L160
		// https://docs.nvidia.com/deploy/nvml-api/structnvmlEventData__t.html
		// https://docs.nvidia.com/datacenter/tesla/mig-user-guide/latest/getting-started-with-mig.html#creating-gpu-instances
		klog.V(6).Infof("Ignoring NVML event with inconsistent instance address for parent UUID %s: GI=%d, CI=%d", parentUUID, gi, ci)
		return nil, "", nil
	}
}

// getParentGPUInventorySnapshot returns the parent GPU and a shallow copy of its device map.
// With passthrough, Prepare and Unprepare change both while the monitor runs,
// so they are read under the taint lock, which guards the inventory.
func (m *nvmlDeviceHealthMonitor) getParentGPUInventorySnapshot(parentUUID string) (*GpuInfo, AllocatableDevices, error) {
	m.state.RLockTaints()
	defer m.state.RUnlockTaints()
	parent, ok := m.gpuInfosByUUID[parentUUID]
	if !ok {
		return nil, nil, fmt.Errorf("failed to find parent GPU UUID %s in the discovered GPU inventory", parentUUID)
	}

	devices, ok := m.state.perGPUAllocatable.allocatablesMap[parent.pciBusID]
	if !ok {
		return nil, nil, fmt.Errorf("failed to find PCI Bus ID %s for parent GPU UUID %s in the allocatable inventory", parent.pciBusID, parent.UUID)
	}
	return parent, maps.Clone(devices), nil
}

// xidHealthEvent keeps full-GPU XIDs even when only MIG devices are advertised.
func (m *nvmlDeviceHealthMonitor) xidHealthEvent(parentUUID string, eventDevice nvml.Device, gi, ci uint32, xid uint64) (*DeviceHealthEvent, error) {
	device, pciBusID, err := m.resolveDeviceByEventAddress(parentUUID, eventDevice, gi, ci)
	if err != nil {
		return nil, err
	}
	if device == nil && pciBusID == "" {
		return nil, nil
	}
	event := &DeviceHealthEvent{
		EventType:   HealthEventXID,
		EventData:   xid,
		GPUPCIBusID: pciBusID,
	}
	if device != nil {
		event.Devices = []*AllocatableDevice{device}
	}
	return event, nil
}

// resolveMigEvent translates the live GI/CI address reported by NVML into the
// abstract profile and placement used to advertise a Dynamic MIG device.
func resolveMigEvent(device nvml.Device, parent *GpuInfo, giID, ciID uint32) (*MigSpecTuple, error) {
	gi, ret := device.GetGpuInstanceById(int(giID))
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("failed to get GPU instance %d: %w", giID, ret)
	}
	giInfo, ret := gi.GetInfo()
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("failed to get info for GPU instance %d: %w", giID, ret)
	}

	_, ret = gi.GetComputeInstanceById(int(ciID))
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("failed to get compute instance %d in GPU instance %d: %w", ciID, giID, ret)
	}

	klog.V(6).Infof(
		"Resolved Dynamic MIG event (UUID:%s, GI:%d, CI:%d) to profile ID %d, placement start %d",
		parent.UUID, giID, ciID, giInfo.ProfileId, giInfo.Placement.Start,
	)
	return &MigSpecTuple{
		ParentMinor:    parent.minor,
		ParentPCIBusID: parent.pciBusID,
		ProfileID:      int(giInfo.ProfileId),
		PlacementStart: int(giInfo.Placement.Start),
	}, nil
}

// sendBatchedHealthEvent sends a single DeviceHealthEvent containing all
// affected devices. Uses a non-blocking send to protect the monitor goroutine
// from deadlocks when the channel is full.
func (m *nvmlDeviceHealthMonitor) sendBatchedHealthEvent(devices []*AllocatableDevice, eventType DeviceHealthEventType) {
	if len(devices) == 0 {
		return
	}
	event := &DeviceHealthEvent{
		Devices:   devices,
		EventType: eventType,
	}
	select {
	case m.unhealthy <- event:
		klog.V(6).Infof("Sent batched %s health event for %d device(s)", eventType, len(devices))
	default:
		klog.Errorf("Health event channel full; dropping batched %s event for %d device(s)", eventType, len(devices))
	}
}

// xidsToSkip returns the XIDs explicitly configured by the administrator.
//
// Earlier versions also treated the following XIDs as non-fatal by default.
// The NVIDIA XID Catalog documents their immediate actions as:
//
//   - XID 13, Graphics Engine Exception: RESTART_APP.
//   - XID 31, GPU memory page fault: RESTART_APP.
//   - XID 43, GPU stopped processing: IGNORE.
//   - XID 45, Preemptive cleanup due to previous errors: WORKFLOW_XID_45.
//   - XID 68, NVDEC0 Exception: RESTART_APP.
//   - XID 109, Context Switch Timeout Error: RESET_GPU.
//
// The built-in list is no longer used for classification. The parent GPU's
// current recovery action determines the scheduling impact. This configured
// list remains as an explicit administrator override.
//
// See:
// https://docs.nvidia.com/deploy/xid-errors/latest/analyzing-xid-catalog.html
func xidsToSkip(input string) map[uint64]bool {
	skippedXids := make(map[uint64]bool)
	if input == "" {
		return skippedXids
	}

	klog.V(6).Infof("Creating a list of XIDs to ignore: [%s]", input)

	for _, value := range strings.Split(input, ",") {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}

		xid, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			klog.V(6).Infof("Ignoring malformed XID value %q: %v", value, err)
			continue
		}

		skippedXids[xid] = true
	}

	return skippedXids
}

// queryGPURecoveryAction reads the current recovery action reported by NVML.
func queryGPURecoveryAction(device nvml.Device) (nvml.DeviceGpuRecoveryAction, error) {
	values := []nvml.FieldValue{{
		FieldId: nvml.FI_DEV_GET_GPU_RECOVERY_ACTION,
	}}

	if ret := device.GetFieldValues(values); ret != nvml.SUCCESS {
		return nvml.GPU_RECOVERY_ACTION_NONE, fmt.Errorf("failed to query GPU recovery action: %w", ret)
	}

	value := values[0]
	if ret := nvml.Return(value.NvmlReturn); ret != nvml.SUCCESS {
		return nvml.GPU_RECOVERY_ACTION_NONE, fmt.Errorf("failed to read GPU recovery action field: %w", ret)
	}
	if nvml.ValueType(value.ValueType) != nvml.VALUE_TYPE_UNSIGNED_INT {
		return nvml.GPU_RECOVERY_ACTION_NONE, fmt.Errorf("failed to decode GPU recovery action: unexpected value type %d", value.ValueType)
	}

	// NVML stores this unsigned-int field in the first four bytes of its 8-byte
	// value union using host byte order.
	return nvml.DeviceGpuRecoveryAction(binary.NativeEndian.Uint32(value.Value[:4])), nil
}

func gpuRecoveryActionString(action nvml.DeviceGpuRecoveryAction) string {
	switch action {
	case nvml.GPU_RECOVERY_ACTION_NONE:
		return "NONE"
	case nvml.GPU_RECOVERY_ACTION_GPU_RESET:
		return "GPU RESET"
	case nvml.GPU_RECOVERY_ACTION_NODE_REBOOT:
		return "NODE REBOOT"
	case nvml.GPU_RECOVERY_ACTION_DRAIN_P2P:
		return "DRAIN P2P"
	case nvml.GPU_RECOVERY_ACTION_DRAIN_AND_RESET:
		return "DRAIN AND RESET"
	case nvml.GPU_RECOVERY_ACTION_RECOVER_IMEX_DOMAIN:
		return "RECOVER IMEX DOMAIN"
	default:
		return fmt.Sprintf("Unknown (%d)", action)
	}
}

// IsEventNonFatal classifies an XID using the parent GPU's current recovery
// action. Its to identify the device’s current scheduling impact more accurately—
// whether the XID should be informational or result in a `NoSchedule` taint.
// The general recommendation is to look up the reported XID in the NVIDIA XID Catalog:
// https://docs.nvidia.com/deploy/xid-errors/analyzing-xid-catalog.html) for diagnosis and recovery guidance.
// An administrator-configured XID remains non-fatal, but the recovery
// action is still queried and logged. The caller keeps the NVML session open.
func (m *nvmlDeviceHealthMonitor) IsEventNonFatal(event *DeviceHealthEvent) bool {
	if event.EventType != HealthEventXID {
		return false
	}

	xid := event.EventData
	ignored := m.skippedXids[xid]

	pciBusID := event.GPUPCIBusID
	if pciBusID == "" {
		pciBusID = event.Devices[0].GetGPUPCIBusID()
	}
	device, ret := m.nvmllib.DeviceGetHandleByPciBusId(pciBusID)
	if ret != nvml.SUCCESS {
		klog.Warningf("Failed to get parent GPU handle for PCI bus ID %s while processing XID=%d: %v", pciBusID, xid, ret)
		return ignored
	}

	action, err := queryGPURecoveryAction(device)
	if err != nil {
		klog.Warningf("Failed to query GPU recovery action while processing XID=%d: %v", xid, err)
		return ignored
	}

	if ignored {
		klog.V(4).Infof("XID=%d on GPU=%q: NVML reported GPU recovery action=%q; treating the event as non-fatal because the XID is configured via --additional-xids-to-ignore", xid, pciBusID, gpuRecoveryActionString(action))
		return true
	}

	switch action {
	case nvml.GPU_RECOVERY_ACTION_NONE:
		klog.V(4).Infof("XID=%d on GPU=%q: NVML reported GPU recovery action=%q; treating the event as non-fatal", xid, pciBusID, gpuRecoveryActionString(action))
		return true

	case nvml.GPU_RECOVERY_ACTION_RECOVER_IMEX_DOMAIN:
		// RECOVER_IMEX_DOMAIN requests recovery of the IMEX domain rather than
		// recovery of the local GPU device. Keep the XID informational for GPU
		// scheduling and surface the recovery requirement in the log.
		klog.V(4).Infof("XID=%d on GPU=%q: NVML reports GPU recovery action=%q; the action is scoped to IMEX-domain recovery, so treating the event as non-fatal for GPU scheduling", xid, pciBusID, gpuRecoveryActionString(action))
		return true

	default:
		klog.V(4).Infof("XID=%d on GPU=%q: NVML reported GPU recovery action=%q; treating the event as fatal", xid, pciBusID, gpuRecoveryActionString(action))
		return false
	}
}
