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
	"errors"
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
// GPU_LOST events batch affected devices so the consumer can publish one
// ResourceSlice update instead of one per device.
type DeviceHealthEvent struct {
	Devices   []*AllocatableDevice
	EventType DeviceHealthEventType
	// inspired by NVML Event type and only meaningful for xid errors.
	// may have to create a custom type based on future device-api
	EventData uint64
	// Compute the scheduling impact while the event's NVML session is open.
	nonFatal bool
}

// healthEventToTaint maps a DeviceHealthEvent to the corresponding DRA
// DeviceTaint using the Option A taint key schema: one key per health
// dimension under the gpu.nvidia.com domain.
func healthEventToTaint(event *DeviceHealthEvent) *resourceapi.DeviceTaint {
	switch event.EventType {
	case HealthEventXID:
		effect := resourceapi.DeviceTaintEffectNoSchedule
		if event.nonFatal {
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
		return unmonitoredDeviceTaint()
	default:
		klog.Errorf("Unknown health event type %q, defaulting to unmonitored taint", event.EventType)
		return unmonitoredDeviceTaint()
	}
}

func unmonitoredDeviceTaint() *resourceapi.DeviceTaint {
	return &resourceapi.DeviceTaint{
		Key:    TaintKeyUnmonitored,
		Effect: resourceapi.DeviceTaintEffectNone,
	}
}

type nvmlDeviceHealthMonitor struct {
	nvmllib           nvml.Interface
	eventSet          nvml.EventSet
	nvmlInitialized   bool
	unhealthy         chan *DeviceHealthEvent
	monitoringChanged chan struct{}
	state             *DeviceState
	perGPUAllocatable *PerGPUAllocatableDevices
	gpuInfosByUUID    map[string]*GpuInfo
	skippedXids       map[uint64]bool
	// Serialize event reads (including XID classification) with tearing down
	// the NVML session. Never hold this lock while delivering an event.
	sessionMu     sync.Mutex
	suspended     map[PCIBusID]bool // Non-nil only on passthrough-capable nodes.
	vfioBusByUUID map[string]PCIBusID
	registered    map[PCIBusID]bool
	idle          bool
	cancel        context.CancelFunc
	stopped       bool
	wg            sync.WaitGroup
	// heartbeat is when NVML last answered the event wait, in Unix
	// nanoseconds; see LastHeartbeat.
	heartbeat atomic.Int64
}

func newNvmlDeviceHealthMonitor(config *Config, state *DeviceState) (*nvmlDeviceHealthMonitor, error) {
	if state.nvdevlib.nvmllib == nil {
		return nil, fmt.Errorf("nvml library is nil")
	}
	if state.perGPUAllocatable == nil {
		return nil, fmt.Errorf("perGPUAllocatable is nil")
	}
	all := state.perGPUAllocatable.GetAllDevices()
	m := &nvmlDeviceHealthMonitor{
		nvmllib:           state.nvdevlib.nvmllib,
		unhealthy:         make(chan *DeviceHealthEvent, len(all)),
		monitoringChanged: make(chan struct{}, 1),
		state:             state,
		perGPUAllocatable: state.perGPUAllocatable,
		gpuInfosByUUID:    state.nvdevlib.gpuInfosByUUID,
		skippedXids:       xidsToSkip(config.flags.additionalXidsToIgnore),
	}
	if state.vfioPciManager != nil {
		m.suspended = make(map[PCIBusID]bool)
		m.vfioBusByUUID = make(map[string]PCIBusID)
		m.registered = make(map[PCIBusID]bool)
		for pciBusID, devices := range m.perGPUAllocatable.allocatablesMap {
			// A GPU still bound to VFIO after restart has no NVIDIA
			// representation. A static MIG GPU may lack the full-GPU
			// representation, but its MIG devices still need monitoring.
			if len(devices) > 0 && len(devices.GetVfioDevices()) == len(devices) {
				m.suspended[pciBusID] = true
			}
		}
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

// RegisterEvents opens the initial NVML event session before serving kubelet
// requests. Runtime rebuilds call it under sessionMu after closing the set.
func (m *nvmlDeviceHealthMonitor) RegisterEvents() error {
	busIDs := m.gpuBusIDs()
	clear(m.vfioBusByUUID)
	clear(m.registered)
	m.idle = m.suspended != nil && len(m.suspended) == len(busIDs)
	if m.idle {
		// There need not be an NVML-visible device (or a working event
		// set) for the plugin to recover claims on a VFIO-only node.
		for _, pciBusID := range busIDs {
			m.setMonitored(pciBusID, false)
		}
		return nil
	}
	if !m.nvmlInitialized {
		flags := uint32(nvml.INIT_FLAG_NO_GPUS)
		if m.suspended != nil {
			// A timed-out kernel switch may still be running. Do not
			// implicitly attach to devices excluded from registration.
			flags |= nvml.INIT_FLAG_NO_ATTACH
		}
		if ret := m.nvmllib.InitWithFlags(flags); ret != nvml.SUCCESS {
			return fmt.Errorf("failed to initialize NVML: %w", ret)
		}
		m.nvmlInitialized = true
	}

	return m.registerEventsForDevices(busIDs)
}

// Start launches the NVML event wait loop after RegisterEvents has completed.
func (m *nvmlDeviceHealthMonitor) Start(ctx context.Context) error {
	if m.eventSet == nil && !m.idle {
		return fmt.Errorf("NVML events have not been registered")
	}
	ctx, m.cancel = context.WithCancel(ctx)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.run(ctx)
	}()

	klog.V(4).Info("started device health monitoring")
	return nil
}

func (m *nvmlDeviceHealthMonitor) registerEventsForDevices(busIDs []PCIBusID) error {
	// A bad registration must not poison the event set used by other
	// GPUs. NVML documents ERROR_UNKNOWN from RegisterEvents as leaving
	// the set undefined. Free it and retry without the failing GPU.
	failed := make(map[PCIBusID]bool)
	for {
		set, ret := m.nvmllib.EventSetCreate()
		if ret != nvml.SUCCESS {
			return fmt.Errorf("failed to create event set: %w", ret)
		}
		registered := make(map[PCIBusID]bool, len(busIDs))
		clear(m.vfioBusByUUID)
		invalid := false
		for _, pciBusID := range busIDs {
			if m.suspended[pciBusID] || failed[pciBusID] {
				continue
			}
			err := m.registerGPU(pciBusID, set)
			if err == nil {
				registered[pciBusID] = true
				continue
			}
			klog.Warningf("Unable to monitor GPU %s with NVML: %v", pciBusID, err)
			failed[pciBusID] = true
			if errors.Is(err, errInvalidEventSet) {
				invalid = true
				break
			}
		}
		if invalid {
			if ret := set.Free(); ret != nvml.SUCCESS {
				klog.Warningf("Failed to free invalid NVML event set: %v", ret)
			}
			continue
		}
		m.eventSet = set
		m.registered = registered
		for _, pciBusID := range busIDs {
			m.setMonitored(pciBusID, registered[pciBusID])
		}
		return nil
	}
}

var errInvalidEventSet = errors.New("NVML event set invalidated")

func (m *nvmlDeviceHealthMonitor) registerGPU(pciBusID PCIBusID, set nvml.EventSet) error {
	eventMask := uint64(nvml.EventTypeXidCriticalError | nvml.EventTypeDoubleBitEccError | nvml.EventTypeSingleBitEccError)
	gpu, ret := m.nvmllib.DeviceGetHandleByPciBusId(pciBusID)
	if ret != nvml.SUCCESS {
		return fmt.Errorf("get device handle: %w", ret)
	}
	supported, ret := gpu.GetSupportedEventTypes()
	if ret != nvml.SUCCESS {
		return fmt.Errorf("get supported events: %w", ret)
	}
	if supported&nvml.EventTypeXidCriticalError == 0 {
		return fmt.Errorf("XID events are not supported")
	}
	var uuid string
	if m.suspended != nil {
		uuid, ret = gpu.GetUUID()
		if ret != nvml.SUCCESS {
			return fmt.Errorf("get GPU UUID: %w", ret)
		}
	}
	if ret := gpu.RegisterEvents(eventMask&supported, set); ret == nvml.ERROR_UNKNOWN {
		return fmt.Errorf("%w: %w", errInvalidEventSet, ret)
	} else if ret != nvml.SUCCESS {
		return fmt.Errorf("register events: %w", ret)
	}
	if m.suspended != nil {
		m.vfioBusByUUID[uuid] = pciBusID
	}
	return nil
}

func (m *nvmlDeviceHealthMonitor) gpuBusIDs() []PCIBusID {
	m.state.RLockTaints()
	defer m.state.RUnlockTaints()
	return slices.Sorted(maps.Keys(m.perGPUAllocatable.allocatablesMap))
}

func (m *nvmlDeviceHealthMonitor) setMonitored(pciBusID PCIBusID, monitored bool) {
	if m.state.setGPUHealthMonitored(pciBusID, monitored) {
		m.notifyMonitoringChanged()
	}
}

// Rebuild from the current inventory when the signal is consumed; several
// taint and inventory changes can share one publication.
func (m *nvmlDeviceHealthMonitor) notifyMonitoringChanged() {
	select {
	case m.monitoringChanged <- struct{}{}:
	default:
	}
}

func (m *nvmlDeviceHealthMonitor) closeSession() error {
	if m.eventSet != nil {
		if ret := m.eventSet.Free(); ret != nvml.SUCCESS {
			klog.Warningf("Failed to free NVML event set: %v", ret)
		}
		m.eventSet = nil
	}
	if m.nvmlInitialized {
		if ret := m.nvmllib.Shutdown(); ret != nvml.SUCCESS && ret != nvml.ERROR_UNINITIALIZED {
			return fmt.Errorf("failed to shut down NVML: %w", ret)
		}
		m.nvmlInitialized = false
	}
	return nil
}

// vfioTransition releases NVML's device handles before the kernel driver
// switch. NVML can only unregister events by freeing the entire event set, and
// the device handles themselves are released at the final NVML shutdown.
// transition reports whether it is safe to attach to the target again.
func (m *nvmlDeviceHealthMonitor) vfioTransition(pciBusID PCIBusID, transition func() (bool, error)) error {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if m.stopped {
		return context.Canceled
	}
	if err := m.closeSession(); err != nil {
		return err
	}

	m.suspended[pciBusID] = true
	// Report the interruption to kubelet immediately. Wait to publish
	// this taint change until the switch attempt returns.
	changed := m.state.setGPUHealthMonitored(pciBusID, false)
	onNvidia, err := transition()
	if onNvidia {
		delete(m.suspended, pciBusID)
	}
	m.restartSession()
	if changed {
		m.notifyMonitoringChanged()
	}
	return err
}

func (m *nvmlDeviceHealthMonitor) restartSession() {
	if err := m.RegisterEvents(); err != nil {
		// An initialization or event-set creation failure leaves no live
		// subscriptions. Individual registration failures are scoped to
		// the affected GPUs and do not reach this path.
		klog.Warningf("Unable to restart NVML health monitoring: %v", err)
		for _, pciBusID := range m.gpuBusIDs() {
			m.setMonitored(pciBusID, false)
		}
	}
}

func (m *nvmlDeviceHealthMonitor) Stop() {
	if m.cancel != nil {
		m.cancel()
	}
	m.wg.Wait()
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	m.stopped = true
	if err := m.closeSession(); err != nil {
		klog.Warningf("Failed to stop NVML health monitoring: %v", err)
	}
	close(m.unhealthy)
}

func (m *nvmlDeviceHealthMonitor) run(ctx context.Context) {
	for ctx.Err() == nil {
		event, backoff := m.pollEvent(ctx)
		if backoff {
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
		}
		if event != nil {
			select {
			case <-ctx.Done():
				return
			case m.unhealthy <- event:
			}
			// The send blocks while the event channel is full, i.e. while
			// the driver is still handling earlier events; the monitor is
			// working again once it returns.
			m.markHeartbeat()
		}
	}
}

func (m *nvmlDeviceHealthMonitor) pollEvent(ctx context.Context) (*DeviceHealthEvent, bool) {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if ctx.Err() != nil {
		return nil, false
	}
	if m.eventSet == nil {
		if !m.idle {
			m.restartSession()
		}
		return nil, true
	}
	timeout := uint32(5000)
	if m.suspended != nil {
		// Bound how long a VFIO request can wait to release the handles.
		timeout = 250
	}
	event, ret := m.eventSet.Wait(timeout)
	if ret == nvml.SUCCESS || ret == nvml.ERROR_TIMEOUT || ret == nvml.ERROR_GPU_IS_LOST {
		m.markHeartbeat()
	}
	switch ret {
	case nvml.ERROR_TIMEOUT:
		return nil, false
	case nvml.ERROR_GPU_IS_LOST:
		klog.Warningf("GPU is lost error: %v; tainting monitored GPUs with %s", ret, TaintKeyGPULost)
		m.sendHealthEventForAllDevices(HealthEventGPULost)
		return nil, false
	case nvml.SUCCESS:
	default:
		klog.V(6).Infof("Error waiting for NVML event: %v. Retrying...", ret)
		// Some error paths return immediately. Avoid a tight NVML retry
		// loop while the monitor is unable to make progress.
		return nil, true
	}

	if event.EventType != nvml.EventTypeXidCriticalError {
		return nil, false
	}
	uuid, ret := event.Device.GetUUID()
	if ret != nvml.SUCCESS {
		klog.Warningf("Failed to determine UUID for event %v: %v; tainting monitored GPUs with %s", event, ret, TaintKeyGPULost)
		m.sendHealthEventForAllDevices(HealthEventGPULost)
		return nil, false
	}
	device, err := m.resolveDeviceByEventAddress(uuid, event.Device, event.GpuInstanceId, event.ComputeInstanceId)
	if err != nil {
		klog.Warningf("Unable to resolve XID=%d event for GPU %s: %v", event.EventData, uuid, err)
	}
	if device == nil {
		return nil, false
	}
	healthEvent := &DeviceHealthEvent{
		Devices:   []*AllocatableDevice{device},
		EventType: HealthEventXID,
		EventData: event.EventData,
	}
	healthEvent.nonFatal = m.isEventNonFatal(healthEvent)
	return healthEvent, false
}

func (m *nvmlDeviceHealthMonitor) Unhealthy() <-chan *DeviceHealthEvent {
	return m.unhealthy
}

// sendHealthEventForAllDevices batches the devices whose NVML registration
// could have reported a fault. A VFIO-bound or otherwise unmonitored GPU
// cannot be the source of the error.
func (m *nvmlDeviceHealthMonitor) sendHealthEventForAllDevices(eventType DeviceHealthEventType) {
	if m.state != nil {
		m.state.RLockTaints()
		defer m.state.RUnlockTaints()
	}
	var affected []*AllocatableDevice
	for pciBusID, devices := range m.perGPUAllocatable.allocatablesMap {
		if m.registered == nil || m.registered[pciBusID] {
			affected = append(affected, devices.List()...)
		}
	}
	m.sendBatchedHealthEvent(affected, eventType)
}

// NVML identifies a MIG-scoped event by the tuple (parent UUID, GPU instance
// ID, compute instance ID). A full-GPU event reports FullGPUInstanceID for both
// the GPU instance ID and compute instance ID.
//
// resolveDeviceByEventAddress maps this address, extracted from an NVML event,
// to an advertised allocatable device.
func (m *nvmlDeviceHealthMonitor) resolveDeviceByEventAddress(parentUUID string, eventDevice nvml.Device, gi, ci uint32) (*AllocatableDevice, error) {
	// Only passthrough can change the inventory. Dynamic MIG resolves
	// live instances via NVML and must not hold the taint lock doing so.
	if m.suspended != nil {
		m.state.RLockTaints()
		defer m.state.RUnlockTaints()
	}
	if busID, ok := m.vfioBusByUUID[parentUUID]; ok && gi == FullGPUInstanceID && ci == FullGPUInstanceID {
		devices := m.perGPUAllocatable.allocatablesMap[busID]
		if device := devices.GetGPUDeviceByUUID(parentUUID); device != nil {
			return device, nil
		}
		// Events may arrive after rebinding to NVIDIA and before
		// the full-GPU representation has been rediscovered.
		if vfio := devices.GetVfioDevices(); len(vfio) > 0 {
			return vfio[0], nil
		}
	}
	parent, ok := m.gpuInfosByUUID[parentUUID]
	if !ok {
		return nil, fmt.Errorf("failed to find parent GPU UUID %s in the discovered GPU inventory", parentUUID)
	}
	if m.suspended[parent.pciBusID] {
		return nil, nil
	}

	devices, ok := m.perGPUAllocatable.allocatablesMap[parent.pciBusID]
	if !ok {
		return nil, fmt.Errorf("failed to find PCI Bus ID %s for parent GPU UUID %s in the allocatable inventory", parent.pciBusID, parent.UUID)
	}

	switch {
	case gi == FullGPUInstanceID && ci == FullGPUInstanceID:
		return devices.GetGPUDeviceByUUID(parentUUID), nil

	case gi != FullGPUInstanceID && ci != FullGPUInstanceID:
		if featuregates.Enabled(featuregates.DynamicMIG) {
			spec, err := resolveMigEvent(eventDevice, parent, gi, ci)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve Dynamic MIG device for parent %s, GI=%d, CI=%d: %w", parentUUID, gi, ci, err)
			}
			return devices.GetMigDynamicDeviceByTuple(spec), nil
		}

		return devices.GetMigStaticDeviceByLiveTuple(&MigLiveTuple{
			ParentUUID: parentUUID,
			GIID:       int(gi),
			CIID:       int(ci),
		}), nil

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
		return nil, nil
	}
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

// isEventNonFatal classifies an XID using the parent GPU's current recovery
// action. Its to identify the device’s current scheduling impact more accurately—
// whether the XID should be informational or result in a `NoSchedule` taint.
// The general recommendation is to look up the reported XID in the NVIDIA XID Catalog:
// https://docs.nvidia.com/deploy/xid-errors/analyzing-xid-catalog.html) for diagnosis and recovery guidance.
// An administrator-configured XID remains non-fatal, but the recovery
// action is still queried and logged.
func (m *nvmlDeviceHealthMonitor) isEventNonFatal(event *DeviceHealthEvent) bool {
	if event.EventType != HealthEventXID {
		return false
	}

	xid := event.EventData
	ignored := m.skippedXids[xid]

	pciBusID := event.Devices[0].GetGPUPCIBusID()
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
