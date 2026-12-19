/*
Copyright The Kubernetes Authors

Licensed under the Apache License, Version 2.0 (the "License")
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
	"maps"
	"slices"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"k8s.io/klog/v2"
)

// defaultGPURecoveryCheckInterval is how often the driver re-checks GPUs that
// carry a NoSchedule XID taint.
const defaultGPURecoveryCheckInterval = 30 * time.Second

// Automatic recovery
//
// A fatal XID adds a sticky NoSchedule taint. Recovery operations, such as
// a GPU reset, a node reboot or draining workloads, remain external. The
// driver only observes their outcome: it periodically re-queries the parent
// GPU's recovery action and clears the XID taint once NVML reports NONE and
// the device still validates.
//
// The check runs in the health-event consumer so that a recovered GPU's
// taint cannot be cleared between a new fatal XID being consumed and the
// republish that follows it. A fatal XID raised after the check is still
// queued, and the consumer re-applies it after the clear.
//
// Query failures, validation failures and any recovery action other than
// NONE keep the taint in place. RECOVER_IMEX_DOMAIN is not treated as
// recovered here: it never sets a NoSchedule taint on its own, so a GPU
// reporting it still has to finish the recovery that set the taint.

// RecoveredDevices returns the candidates whose parent GPU NVML now reports
// as recovered, after validating that each device still matches the GPU or
// MIG device that was advertised. It holds the NVML session so that a VFIO
// switch cannot close NVML during the queries. If the session is closed or
// the GPU is not monitored, nothing is reported as recovered.
func (m *nvmlDeviceHealthMonitor) RecoveredDevices(candidates []*AllocatableDevice) []*AllocatableDevice {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if m.shutdownStarted || !m.nvmlInitialized || m.eventSet == nil {
		klog.V(6).Info("Skipping GPU recovery check: NVML health monitoring is not active")
		return nil
	}

	byGPU := make(map[PCIBusID][]*AllocatableDevice)
	for _, device := range candidates {
		if device.Type() == VfioDeviceType {
			// A passthrough device does not use the nvidia driver.
			continue
		}
		busID := device.GetGPUPCIBusID()
		byGPU[busID] = append(byGPU[busID], device)
	}

	var recovered []*AllocatableDevice
	for _, busID := range slices.Sorted(maps.Keys(byGPU)) {
		if !m.IsMonitored(busID) {
			klog.V(6).Infof("Keeping XID taints on GPU %s: GPU is not monitored by NVML", busID)
			continue
		}
		parent, parentUUID, err := m.recoveredParentGPU(busID)
		if err != nil {
			klog.V(4).Infof("Keeping XID taints on GPU %s: %v", busID, err)
			continue
		}
		for _, device := range byGPU[busID] {
			if err := m.validateRecoveredDevice(parent, parentUUID, device); err != nil {
				klog.V(4).Infof("Keeping XID taint on device %s: %v", device.CanonicalName(), err)
				continue
			}
			recovered = append(recovered, device)
		}
	}
	return recovered
}

// recoveredParentGPU returns the parent GPU's handle and UUID if NVML reports
// that no recovery action is pending.
func (m *nvmlDeviceHealthMonitor) recoveredParentGPU(busID PCIBusID) (nvml.Device, string, error) {
	gpu, ret := m.nvmllib.DeviceGetHandleByPciBusId(busID)
	if ret != nvml.SUCCESS {
		return nil, "", fmt.Errorf("failed to get GPU handle: %w", ret)
	}
	action, err := queryGPURecoveryAction(gpu)
	if err != nil {
		return nil, "", err
	}
	if action != nvml.GPU_RECOVERY_ACTION_NONE {
		return nil, "", fmt.Errorf("NVML reports GPU recovery action=%q", gpuRecoveryActionString(action))
	}
	uuid, ret := gpu.GetUUID()
	if ret != nvml.SUCCESS {
		return nil, "", fmt.Errorf("failed to read GPU UUID: %w", ret)
	}
	return gpu, uuid, nil
}

// validateRecoveredDevice checks that the recovered GPU is still the parent
// the device was advertised for and, for a static MIG device, that its
// GPU and compute instances still exist with the same IDs. A GPU reset can
// destroy MIG instances, so a static MIG device that no longer exists keeps
// its taint. A Dynamic MIG device is abstract until it is prepared, so only
// its parent is validated.
func (m *nvmlDeviceHealthMonitor) validateRecoveredDevice(parent nvml.Device, parentUUID string, device *AllocatableDevice) error {
	var expected string
	switch device.Type() {
	case GpuDeviceType:
		expected = device.Gpu.UUID
	case MigStaticDeviceType:
		expected = device.MigStatic.ParentUUID
	case MigDynamicDeviceType:
		expected = device.MigDynamic.Parent.UUID
	default:
		return fmt.Errorf("unsupported device type %q", device.Type())
	}
	if expected != parentUUID {
		return fmt.Errorf("parent GPU UUID changed from %s to %s", expected, parentUUID)
	}
	if device.Type() != MigStaticDeviceType {
		return nil
	}

	mig := device.MigStatic
	gi, ret := parent.GetGpuInstanceById(mig.GIID)
	if ret != nvml.SUCCESS {
		return fmt.Errorf("failed to get GPU instance %d: %w", mig.GIID, ret)
	}
	ci, ret := gi.GetComputeInstanceById(mig.CIID)
	if ret != nvml.SUCCESS {
		return fmt.Errorf("failed to get compute instance %d in GPU instance %d: %w", mig.CIID, mig.GIID, ret)
	}
	if _, ret := ci.GetInfo(); ret != nvml.SUCCESS {
		return fmt.Errorf("failed to get info for compute instance %d in GPU instance %d: %w", mig.CIID, mig.GIID, ret)
	}
	return nil
}

// recoverDeviceTaints clears the XID taints of devices whose GPU has
// recovered and republishes the ResourceSlices. It runs in the health-event
// consumer, see "Automatic recovery" above.
func (d *driver) recoverDeviceTaints(ctx context.Context) {
	if !d.clearRecoveredTaints() {
		return
	}
	// As with a new taint, a failed publish is logged but not retried. The
	// stale slice keeps the device unschedulable until the next publish.
	if err := d.publishResources(ctx, d.state.config); err != nil {
		klog.Errorf("Failed to publish resources after clearing recovered taints: %v", err)
	}
}

// clearRecoveredTaints asks the health monitor which devices with a fatal
// XID have recovered and clears their XID taints. Returns true if a
// published taint changed and the ResourceSlices need to be republished.
func (d *driver) clearRecoveredTaints() bool {
	candidates := d.state.fatalXIDDevices()
	if len(candidates) == 0 {
		return false
	}
	recovered := d.deviceHealthMonitor.RecoveredDevices(candidates)
	if !d.state.clearRecoveredXIDTaints(recovered) {
		return false
	}
	klog.V(4).Infof("Republishing ResourceSlice: cleared XID taint from %d recovered device(s)", len(recovered))
	return true
}
