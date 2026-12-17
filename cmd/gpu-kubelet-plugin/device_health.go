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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/klog/v2"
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
// Devices is a batch: for GPU_LOST and unmonitored events where all affected devices
// are aggregated into a single event so the consumer applies one ResourceSlice
// update instead of N.
// A fatal whole-GPU XID also batches all affected native devices.
type DeviceHealthEvent struct {
	Devices   []*AllocatableDevice
	EventType DeviceHealthEventType
	// inspired by NVML Event type and only meaningful for xid errors.
	// may have to create a custom type based on future device-api
	EventData uint64
	// NonFatal is determined while NVML is available, before queuing an XID.
	NonFatal bool
	// ParentXID distinguishes a fatal full-GPU fault from a fault that
	// can be cleared when a concrete Dynamic MIG device is destroyed.
	ParentXID bool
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

type nvmlDeviceHealthMonitor struct {
	nvmllib           nvml.Interface
	unhealthy         chan *DeviceHealthEvent
	perGPUAllocatable *PerGPUAllocatableDevices
	skippedXids       map[uint64]bool
	wg                sync.WaitGroup
	// heartbeat is when NVML last answered the event wait, in Unix
	// nanoseconds; see LastHeartbeat.
	heartbeat atomic.Int64

	// Suspend must not free the event set or shut down NVML while the
	// poller is waiting for or classifying an XID. Neither event delivery
	// nor a PCI switch holds sessionMu.
	//
	// TODO: Evaluate one NVML event set per physical GPU. Today, if GPU B's
	// registration invalidates the shared set, GPU A has to register again.
	//
	// Save each set's PCI address at registration. An XID delivered on B's
	// set can then be attributed to B even if GetUUID fails. Verify that
	// ERROR_GPU_IS_LOST from waiting on B's set also refers to B before
	// replacing the shared-set fallback.
	//
	// Before narrowing the VFIO pause, test that freeing B's set lets B
	// rebind while A stays monitored. Freeing the set may not release B's
	// NVML attachment.
	sessionMu sync.Mutex
	eventSet  nvml.EventSet // When nil, park unless a reopen has been requested.

	// Init can succeed even if EventSetCreate fails. The monitor still
	// owes NVML a Shutdown even though it has no event set.
	nvmlInitialized bool

	// Start requires RegisterEvents to succeed, but that can leave the
	// event set nil if all GPUs are already bound to VFIO.
	registrationComplete bool

	// Stop drops sessionMu while joining the poller. Set this first to
	// prevent a concurrent Resume or a second attempt to close the channel.
	shutdownStarted bool

	// A new VFIO group can suspend before the poller sees the previous
	// group's resume signal. Suspend clears the request so that stale
	// signal cannot reopen NVML during the new group's switch.
	reopenRequested bool

	// Stop must let the poller exit even if the event consumer is not reading.
	cancelEventLoop context.CancelFunc
	resumeSignal    chan struct{} // Wakes the poller; it does not authorize a reopen on its own.

	// On a VFIO-capable node the inventory can still list NVIDIA siblings
	// for a GPU on VFIO. Check its current binding and in-flight switch
	// state before opening a handle.
	shouldRegisterGPU func(PCIBusID) bool

	// An eligible GPU can still fail registration. Use the successful
	// subscriptions to avoid reporting it Healthy, without making the
	// kubelet health report wait for sessionMu or changing device taints.
	registeredGPUs atomic.Pointer[map[PCIBusID]bool]
}

func newNvmlDeviceHealthMonitor(config *Config, perGPUAllocatable *PerGPUAllocatableDevices, nvdevlib *deviceLib) (*nvmlDeviceHealthMonitor, error) {
	if nvdevlib.nvmllib == nil {
		return nil, fmt.Errorf("nvml library is nil")
	}
	if perGPUAllocatable == nil {
		return nil, fmt.Errorf("perGPUAllocatable is nil")
	}
	all := perGPUAllocatable.GetAllDevices()
	m := &nvmlDeviceHealthMonitor{
		nvmllib:           nvdevlib.nvmllib,
		unhealthy:         make(chan *DeviceHealthEvent, len(all)),
		perGPUAllocatable: perGPUAllocatable,
		skippedXids:       xidsToSkip(config.flags.additionalXidsToIgnore),
		resumeSignal:      make(chan struct{}, 1),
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

// waitForHealthEvent resolves the event while the caller still holds the NVML session.
// Classify XIDs here because a VFIO switch may have closed NVML by the time
// the driver consumes the event.
func (m *nvmlDeviceHealthMonitor) waitForHealthEvent(timeoutMS uint32) *DeviceHealthEvent {
	// See the return codes for nvmlEventSetWait_v2:
	// https://docs.nvidia.com/deploy/nvml-api/latest/api/group__nvmlEvents.html
	event, ret := m.eventSet.Wait(timeoutMS)
	switch ret {
	case nvml.SUCCESS:
		m.markHeartbeat()
	case nvml.ERROR_TIMEOUT:
		m.markHeartbeat()
		return nil
	case nvml.ERROR_GPU_IS_LOST:
		m.markHeartbeat()
		klog.Warningf("GPU lost while waiting for NVML events: %v", ret)
		return m.gpuLostEvent()
	default:
		klog.V(6).Infof("Error waiting for NVML event: %v. Retrying...", ret)
		return nil
	}

	// TODO: check why other supported types are not considered?
	if event.EventType != nvml.EventTypeXidCriticalError {
		klog.V(6).Infof("Skipping non-XID NVML event: Data=%d, Type=%d", event.EventData, event.EventType)
		return nil
	}
	uuid, ret := event.Device.GetUUID()
	if ret != nvml.SUCCESS {
		// A GPU might fall off the PCIe bus after NVML queues its XID.
		// A failed UUID lookup leaves us without a target, so skip the
		// XID instead of marking unrelated GPUs as lost.
		klog.Warningf("Ignoring XID=%d because the GPU UUID could not be read: %v", event.EventData, ret)
		return nil
	}
	// Use the live inventory, not another NVML query on a faulting GPU.
	// Routing is best effort: a GPU that returns from VFIO before its
	// NVIDIA devices are rediscovered may not have an XID target yet.
	//
	// TODO: After successful VFIO Unconfigure, refresh the returned GPU
	// from NVML by PCI address instead of trusting a cached parent.
	// See discoverSiblingAllocatables for preserving recorded and queued
	// faults when no driver switch happened.
	pciBusID, ok := m.perGPUAllocatable.gpuPCIBusIDByUUID(uuid)
	if !ok || !m.IsMonitored(pciBusID) {
		klog.V(6).Infof("Ignoring XID from GPU UUID %s without a monitored NVIDIA device", uuid)
		return nil
	}
	healthEvent, err := m.xidHealthEvent(pciBusID, uuid, event.Device, event.GpuInstanceId, event.ComputeInstanceId, event.EventData)
	if err != nil {
		klog.Warningf("Unable to resolve XID=%d event for UUID:%s, GI:%d, CI:%d: %v", event.EventData, uuid, event.GpuInstanceId, event.ComputeInstanceId, err)
	} else if healthEvent == nil {
		klog.V(6).Infof("Ignoring event for unexpected device (UUID:%s, GI:%d, CI:%d)", uuid, event.GpuInstanceId, event.ComputeInstanceId)
	}
	return healthEvent
}

func (m *nvmlDeviceHealthMonitor) Unhealthy() <-chan *DeviceHealthEvent {
	return m.unhealthy
}

// gpuLostEvent is the fallback when the NVML wait reports a lost GPU without
// identifying the affected device.
func (m *nvmlDeviceHealthMonitor) gpuLostEvent() *DeviceHealthEvent {
	devices := m.perGPUAllocatable.GetAllDevices().List()
	if m.shouldRegisterGPU != nil {
		// NVML cannot report a fault for a PCI device that this session
		// deliberately did not attach to.
		var monitored []*AllocatableDevice
		for _, device := range devices {
			if device.Vfio == nil && m.IsMonitored(device.GetGPUPCIBusID()) {
				monitored = append(monitored, device)
			}
		}
		devices = monitored
	}
	return &DeviceHealthEvent{Devices: devices, EventType: HealthEventGPULost}
}

// NVML identifies a MIG-scoped event by the tuple (parent UUID, GPU instance
// ID, compute instance ID). A full-GPU event reports FullGPUInstanceID for both
// the GPU instance ID and compute instance ID.
//
// xidHealthEvent resolves the affected devices and classifies the XID once
// even if the physical GPU has no advertised full-GPU device.
func (m *nvmlDeviceHealthMonitor) xidHealthEvent(pciBusID PCIBusID, parentUUID string, eventDevice nvml.Device, gi, ci uint32, xid uint64) (*DeviceHealthEvent, error) {
	devices := m.perGPUAllocatable.GetAllDevices(pciBusID)
	if len(devices) == 0 {
		return nil, fmt.Errorf("failed to find PCI Bus ID %s for parent GPU UUID %s in the allocatable inventory", pciBusID, parentUUID)
	}

	healthEvent := &DeviceHealthEvent{EventType: HealthEventXID, EventData: xid}
	switch {
	case gi == FullGPUInstanceID && ci == FullGPUInstanceID:
		healthEvent.NonFatal = m.isXIDNonFatal(pciBusID, xid)
		// GPU-wide recovery can require draining the entire GPU, even if
		// some MIG workloads are unaffected.
		healthEvent.ParentXID = !healthEvent.NonFatal
		for _, device := range devices {
			switch device.Type() {
			case GpuDeviceType:
				if device.Gpu.UUID != parentUUID {
					continue
				}
			case MigStaticDeviceType, MigDynamicDeviceType:
				if !healthEvent.ParentXID {
					continue
				}
			default:
				// XIDs are errors of the nvidia driver, which a
				// passthrough device does not use.
				continue
			}
			healthEvent.Devices = append(healthEvent.Devices, device)
		}

	case gi != FullGPUInstanceID && ci != FullGPUInstanceID:
		// Match what this GPU advertises. DynamicMIG can be enabled even
		// when an individual GPU still advertises static MIG instances.
		device := devices.GetMigStaticDeviceByLiveTuple(&MigLiveTuple{
			ParentUUID: parentUUID,
			GIID:       int(gi),
			CIID:       int(ci),
		})
		// One Dynamic MIG sibling supplies the physical parent. Resolve
		// the live GI/CI IDs once, then search all siblings for the
		// resulting profile and placement. A second candidate from
		// that parent would repeat the same NVML lookup.
		for _, candidate := range devices {
			if device != nil {
				break
			}
			if candidate.MigDynamic == nil || candidate.MigDynamic.Parent.UUID != parentUUID {
				continue
			}
			parent := candidate.MigDynamic.Parent
			spec, err := resolveMigEvent(eventDevice, parent, gi, ci)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve Dynamic MIG device for parent %s, GI=%d, CI=%d: %w", parentUUID, gi, ci, err)
			}
			device = devices.GetMigDynamicDeviceByTuple(spec)
			break
		}

		if device == nil {
			return nil, fmt.Errorf("no allocatable MIG device for parent GPU %s, GI=%d, CI=%d", parentUUID, gi, ci)
		}
		healthEvent.Devices = []*AllocatableDevice{device}
		healthEvent.NonFatal = m.isXIDNonFatal(pciBusID, xid)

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
	}
	if len(healthEvent.Devices) == 0 {
		return nil, nil
	}
	return healthEvent, nil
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

// isXIDNonFatal classifies an XID using the parent GPU's current recovery
// action to determine its scheduling impact: whether the XID should be
// informational or result in a `NoSchedule` taint.
// The general recommendation is to look up the reported XID in the NVIDIA XID Catalog:
// https://docs.nvidia.com/deploy/xid-errors/analyzing-xid-catalog.html) for diagnosis and recovery guidance.
// An administrator-configured XID remains non-fatal, but the recovery
// action is still queried and logged.
func (m *nvmlDeviceHealthMonitor) isXIDNonFatal(pciBusID PCIBusID, xid uint64) bool {
	ignored := m.skippedXids[xid]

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
