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
	"fmt"
	"maps"
	"slices"
	"sync"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/klog/v2"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
)

// The device name is the canonical device name announced by us a DRA
// ResourceSlice). It must be a (node-local) unambiguous device identifier. It's
// exposed to users in error messages. It's played back to us upon a
// NodePrepareResources request, which is when we look it up in the
// `AllocatableDevices` map. Conceptually, this the same as
// kubeletplugin.Device.DeviceName (documented with 'DeviceName identifies the
// device inside that pool').
type DeviceName = string

// Represents the PCI address (BDF format) of a physical GPU device.
type PCIBusID = string

type AllocatableDevices map[DeviceName]*AllocatableDevice
type PerGPUAllocatableDevices struct {
	sync.Mutex
	allocatablesMap map[PCIBusID]AllocatableDevices
}

// AllocatableDevice represents an individual device that can be allocated.
// Use pointer receivers to avoid copying the device during taint updates.
type AllocatableDevice struct {
	Gpu        *GpuInfo
	MigDynamic *MigSpec
	MigStatic  *MigDeviceInfo
	Vfio       *VfioDeviceInfo

	// taints holds DRA device taints set by the health monitor. Published
	// as part of the device's ResourceSlice entry so the scheduler and
	// kubelet honour them per KEP-5055.
	taints []resourceapi.DeviceTaint
	// parentXID holds the first fatal XID from the whole GPU. Keep it
	// separate so clearing an instance-local XID during Dynamic MIG
	// teardown does not clear the parent fault.
	parentXID *resourceapi.DeviceTaint
}

func (d *AllocatableDevice) Type() string {
	if d.Gpu != nil {
		return GpuDeviceType
	}
	if d.MigDynamic != nil {
		return MigDynamicDeviceType
	}
	if d.MigStatic != nil {
		return MigStaticDeviceType
	}
	if d.Vfio != nil {
		return VfioDeviceType
	}
	return UnknownDeviceType
}

func (d *AllocatableDevice) IsStaticOrDynMigDevice() bool {
	switch d.Type() {
	case MigStaticDeviceType, MigDynamicDeviceType:
		return true
	default:
		return false
	}
}

func (d *AllocatableDevice) CanonicalName() string {
	switch d.Type() {
	case GpuDeviceType:
		return d.Gpu.CanonicalName()
	case MigStaticDeviceType:
		return d.MigStatic.CanonicalName()
	case MigDynamicDeviceType:
		return d.MigDynamic.CanonicalName()
	case VfioDeviceType:
		return d.Vfio.CanonicalName()
	}
	panic("unexpected type for AllocatableDevice")
}

func (d *AllocatableDevice) GetDevice(config *Config) resourceapi.Device {
	var dev resourceapi.Device
	switch d.Type() {
	case GpuDeviceType:
		dev = d.Gpu.GetDevice()
		applyConsumableShares(&dev, config)
	case MigStaticDeviceType:
		dev = d.MigStatic.GetDevice()
		applyConsumableShares(&dev, config)
	case MigDynamicDeviceType:
		panic("GetDevice() must currently not be called for MigDynamicDeviceType")
	case VfioDeviceType:
		// VFIO passthrough devices do not support consumable shares.
		dev = d.Vfio.GetDevice()
	default:
		panic("unexpected type for AllocatableDevice")
	}
	dev.Taints = d.Taints()
	return dev
}

// UUID() is here for `AllocatableDevices` to implement the `UUIDProvider`
// interface. Conceptually, at least since introduction of DynamicMIG, some
// allocatable devices are abstract devices that do not have a UUID before
// actualization -- hence, the idea of `AllocatableDevices` implementing
// UUIDProvider is brittle.
func (d *AllocatableDevice) UUID() string {
	if d.Gpu != nil {
		return d.Gpu.UUID
	}
	if d.MigStatic != nil {
		return d.MigStatic.UUID
	}
	if d.MigDynamic != nil {
		// For now, the caller must sure to never call UUID() on such a device.
		// This method for now exists because when the DynamicMIG feature gate
		// is disabled, `AllocatableDevices` _can_ implement UUIDProvider; and
		// that feature is used throughout the code base. This needs
		// restructuring and cleanup.
		panic("unexpected UUID() call for AllocatableDevice of type MigDynamic")
	}
	if d.Vfio != nil {
		return d.Vfio.UUID
	}
	panic("unexpected type for AllocatableDevice")
}

func (d *AllocatableDevice) GetGPUPCIBusID() string {
	switch d.Type() {
	case GpuDeviceType:
		return d.Gpu.pciBusID
	case MigStaticDeviceType:
		return d.MigStatic.parent.pciBusID
	case MigDynamicDeviceType:
		return d.MigDynamic.Parent.pciBusID
	case VfioDeviceType:
		return d.Vfio.PciBusID
	}
	panic("unexpected type for AllocatableDevice")
}

func (d AllocatableDevices) GetGPUs() []*AllocatableDevice {
	var devices []*AllocatableDevice
	for _, device := range d {
		if device.Type() == GpuDeviceType {
			devices = append(devices, device)
		}
	}
	return devices
}

func (d AllocatableDevices) GetMigStaticDevices() []*AllocatableDevice {
	var devices []*AllocatableDevice
	for _, device := range d {
		if device.Type() == MigStaticDeviceType {
			devices = append(devices, device)
		}
	}
	return devices
}

func (d AllocatableDevices) GetMigDynamicDevices() []*AllocatableDevice {
	var devices []*AllocatableDevice
	for _, device := range d {
		if device.Type() == MigDynamicDeviceType {
			devices = append(devices, device)
		}
	}
	return devices
}

func (d AllocatableDevices) GetVfioDevices() []*AllocatableDevice {
	var devices []*AllocatableDevice
	for _, device := range d {
		if device.Type() == VfioDeviceType {
			devices = append(devices, device)
		}
	}
	return devices
}

// Required for implementing UUIDProvider. Meant to return (only) full GPU UUIDs.
func (d AllocatableDevices) GpuUUIDs() []string {
	var uuids []string
	for _, dev := range d {
		if dev.Type() == GpuDeviceType {
			uuids = append(uuids, dev.UUID())
		}
	}
	slices.Sort(uuids)
	return uuids
}

// Required for implementing UUIDProvider. Meant to return MIG device UUIDs.
// Must not be called when the DynamicMIG featuregate is enabled.
func (d AllocatableDevices) MigDeviceUUIDs() []string {
	if featuregates.Enabled(featuregates.DynamicMIG) {
		panic("MigDeviceUUIDs() unexpectedly called (DynamicMIG is enabled)")
	}
	var uuids []string
	for _, dev := range d {
		if dev.Type() == MigStaticDeviceType {
			uuids = append(uuids, dev.UUID())
		}
	}
	slices.Sort(uuids)
	return uuids
}

func (d AllocatableDevices) VfioDeviceUUIDs() []string {
	var uuids []string
	for _, device := range d {
		if device.Type() == VfioDeviceType {
			uuids = append(uuids, device.Vfio.UUID)
		}
	}
	slices.Sort(uuids)
	return uuids
}

// Required for implementing UUIDProvider. Meant to return full GPU UUIDs and
// MIG device UUIDs. Must not be used when the DynamicMIG featuregate is
// enabled. Unsure what it's supposed to return for VFIO devices.
func (d AllocatableDevices) UUIDs() []string {
	var uuids []string
	for _, dev := range d {
		uuids = append(uuids, dev.UUID())
	}
	slices.Sort(uuids)
	return uuids
}

func (d *PerGPUAllocatableDevices) AddGPUAllocatables(pciBusID string, allocatables AllocatableDevices) error {
	d.Lock()
	defer d.Unlock()
	if allocatables == nil {
		return fmt.Errorf("allocatables is nil")
	}
	if _, ok := d.allocatablesMap[pciBusID]; !ok {
		d.allocatablesMap[pciBusID] = make(AllocatableDevices)
	}
	klog.Infof("Adding allocatables for PCI bus ID: %s", pciBusID)
	delete(d.allocatablesMap, pciBusID)
	d.allocatablesMap[pciBusID] = allocatables
	return nil
}

func (d *PerGPUAllocatableDevices) AddAllocatableDevice(allocatable *AllocatableDevice) error {
	d.Lock()
	defer d.Unlock()
	if allocatable == nil {
		return fmt.Errorf("allocatable is nil")
	}
	pciBusID := allocatable.GetGPUPCIBusID()
	if _, ok := d.allocatablesMap[pciBusID]; !ok {
		d.allocatablesMap[pciBusID] = make(AllocatableDevices)
	}
	klog.V(4).Infof("Adding allocatable device %q for PCI bus ID: %s", allocatable.CanonicalName(), pciBusID)
	d.allocatablesMap[pciBusID][allocatable.CanonicalName()] = allocatable
	return nil
}

func (d *PerGPUAllocatableDevices) GetAllocatableDevice(deviceName DeviceName) *AllocatableDevice {
	d.Lock()
	defer d.Unlock()
	for _, devices := range d.allocatablesMap {
		if device, ok := devices[deviceName]; ok {
			return device
		}
	}
	return nil
}

func (d *PerGPUAllocatableDevices) GetAllDevices(pciBusIDs ...string) AllocatableDevices {
	d.Lock()
	defer d.Unlock()
	all := make(AllocatableDevices)
	if len(pciBusIDs) == 0 {
		for _, devices := range d.allocatablesMap {
			maps.Copy(all, devices)
		}
		return all
	}
	for _, pciBusID := range pciBusIDs {
		if devices, ok := d.allocatablesMap[pciBusID]; ok {
			maps.Copy(all, devices)
		}
	}
	return all
}

// gpuPCIBusIDByUUID finds the PCI address of a physical GPU from its full-GPU
// entry or its MIG devices. VFIO entries alone do not identify an NVIDIA device
// in the live inventory.
func (d *PerGPUAllocatableDevices) gpuPCIBusIDByUUID(uuid string) (PCIBusID, bool) {
	if uuid == "" {
		return "", false
	}
	d.Lock()
	defer d.Unlock()
	for pciBusID, devices := range d.allocatablesMap {
		for _, device := range devices {
			var parentUUID string
			switch device.Type() {
			case GpuDeviceType:
				parentUUID = device.Gpu.UUID
			case MigStaticDeviceType:
				parentUUID = device.MigStatic.ParentUUID
			case MigDynamicDeviceType:
				if device.MigDynamic.Parent != nil {
					parentUUID = device.MigDynamic.Parent.UUID
				}
			}
			if parentUUID == uuid {
				return pciBusID, true
			}
		}
	}
	return "", false
}

func (d *PerGPUAllocatableDevices) GetPCIBusIDs() []string {
	d.Lock()
	defer d.Unlock()
	pciBusIDs := make([]string, 0, len(d.allocatablesMap))
	// Iterate through `perGPUAllocatable` map in predictable order.
	pciBusIDs = append(pciBusIDs, slices.Sorted(maps.Keys(d.allocatablesMap))...)
	return pciBusIDs
}

// Taints returns a copy of the device's taints to prevent data races
// when being read concurrently by the ResourceSlice builder.
func (d *AllocatableDevice) Taints() []resourceapi.DeviceTaint {
	taints := slices.Clone(d.taints)
	if d.parentXID == nil {
		return taints
	}
	for i, taint := range taints {
		if taint.Key == TaintKeyXID {
			// Preserve the first NoSchedule XID until the fault that set
			// it is cleared. Expose only one taint for the XID key.
			if taint.Effect != resourceapi.DeviceTaintEffectNoSchedule {
				taints[i] = *d.parentXID
			}
			return taints
		}
	}
	return append(taints, *d.parentXID)
}

func (d *AllocatableDevice) addParentXID(taint *resourceapi.DeviceTaint) bool {
	// Each fatal whole-GPU XID targets every advertised native device on
	// that physical GPU, including MIG devices. As in AddOrUpdateTaint,
	// keep the first NoSchedule taint for the key. For example, if the
	// first parent fault publishes gpu.nvidia.com/xid=63 with NoSchedule,
	// a later fatal parent XID 48 has the same key. The taint stays at 63,
	// so a claim that tolerates 63 doesn't see a separate taint for 48.
	//
	// Later events are still processed, but this taint is not a fault history.
	// TODO: Revisit whether later fatal XIDs should be reported for diagnosis
	// or affect scheduling. Keep the NoSchedule fault until recovery.
	if d.parentXID != nil {
		return false
	}
	// Keep the parent fault even if the device already has a NoSchedule XID.
	// In that case the exposed taint hasn't changed, so no republish is needed.
	d.parentXID = taint.DeepCopy()
	return !slices.ContainsFunc(d.taints, func(taint resourceapi.DeviceTaint) bool {
		return taint.Key == TaintKeyXID && taint.Effect == resourceapi.DeviceTaintEffectNoSchedule
	})
}

// AddOrUpdateTaint adds a new taint or updates an existing one with the same
// key. NoSchedule taints are sticky and remain unchanged until explicit
// recovery removes them.
// Returns true if the taint set was modified.
func (d *AllocatableDevice) AddOrUpdateTaint(taint *resourceapi.DeviceTaint) bool {
	if taint.Key == TaintKeyXID && d.parentXID != nil {
		return false
	}
	for i, existing := range d.taints {
		if existing.Key == taint.Key {
			// 1. If nothing actually changed, exit early to avoid API calls
			if existing.Value == taint.Value && existing.Effect == taint.Effect {
				return false
			}

			// Keep the NoSchedule taint until recovery explicitly removes the taint.
			if existing.Effect == resourceapi.DeviceTaintEffectNoSchedule {
				return false
			}

			// 2. Otherwise, update the fields and the timestamp
			d.taints[i].Value = taint.Value
			d.taints[i].Effect = taint.Effect
			d.taints[i].TimeAdded = nil // reset timestamp for the API server
			return true
		}
	}

	// 3. Key doesn't exist yet, append the dereferenced struct
	d.taints = append(d.taints, *taint)
	return true
}

// hasFatalXID reports whether the device carries a NoSchedule XID taint,
// either from a fatal whole-GPU XID or from its own fatal XID.
func (d *AllocatableDevice) hasFatalXID() bool {
	if d.parentXID != nil {
		return true
	}
	return slices.ContainsFunc(d.taints, func(taint resourceapi.DeviceTaint) bool {
		return taint.Key == TaintKeyXID && taint.Effect == resourceapi.DeviceTaintEffectNoSchedule
	})
}

// clearXID removes the device's XID health state, including a parent fault,
// after the GPU has recovered. Taints for other keys, such as GPU lost or
// unmonitored, remain. It returns the XID taint that was published before
// the removal and whether anything was removed.
func (d *AllocatableDevice) clearXID() (resourceapi.DeviceTaint, bool) {
	var published resourceapi.DeviceTaint
	for _, taint := range d.Taints() {
		if taint.Key == TaintKeyXID {
			published = taint
			break
		}
	}
	removed := d.parentXID != nil
	d.parentXID = nil
	if _, ok := d.RemoveTaint(TaintKeyXID); ok {
		removed = true
	}
	return published, removed
}

// RemoveTaint removes the taint with the specified key. It returns true when a
// taint was removed.
func (d *AllocatableDevice) RemoveTaint(key string) (resourceapi.DeviceTaint, bool) {
	for i, taint := range d.taints {
		if taint.Key == key {
			d.taints = slices.Delete(d.taints, i, i+1)
			return taint, true
		}
	}
	return resourceapi.DeviceTaint{}, false
}

func (d AllocatableDevices) GetGPUDeviceByUUID(uuid string) *AllocatableDevice {
	for _, device := range d {
		if device.Type() == GpuDeviceType &&
			device.Gpu.UUID == uuid {
			return device
		}
	}

	return nil
}

func (d AllocatableDevices) GetMigStaticDeviceByLiveTuple(tuple *MigLiveTuple) *AllocatableDevice {
	if tuple == nil {
		return nil
	}
	for _, device := range d {
		if device.Type() != MigStaticDeviceType {
			continue
		}
		migTuple := device.MigStatic.LiveTuple()
		if migTuple.ParentUUID == tuple.ParentUUID &&
			migTuple.GIID == tuple.GIID &&
			migTuple.CIID == tuple.CIID {
			return device
		}
	}

	return nil
}

func (d AllocatableDevices) GetMigDynamicDeviceByTuple(tuple *MigSpecTuple) *AllocatableDevice {
	if tuple == nil {
		return nil
	}
	for _, device := range d {
		if device.Type() != MigDynamicDeviceType {
			continue
		}
		migTuple := device.MigDynamic.Tuple()
		if migTuple.ParentPCIBusID == tuple.ParentPCIBusID &&
			migTuple.ProfileID == tuple.ProfileID &&
			migTuple.PlacementStart == tuple.PlacementStart {
			return device
		}
	}
	return nil
}

func (d AllocatableDevices) List() []*AllocatableDevice {
	deviceList := make([]*AllocatableDevice, 0, len(d))
	for _, device := range d {
		deviceList = append(deviceList, device)
	}
	return deviceList
}
