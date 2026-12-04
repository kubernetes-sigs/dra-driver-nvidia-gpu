/*
Copyright The Kubernetes Authors.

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

package main

import (
	"slices"

	"k8s.io/dynamic-resource-allocation/kubeletplugin"
)

// Reflects a prepared MIG device, regardless of its origin (static MIG, or
// dynamic MIG). This string may(?) be exposed in the API (is it, though?).
// Before the dynamic MIG capability, we used "mig", so keep using it for now.
// May just be an implementation detail.
const PreparedMigDeviceType = "mig"

type PreparedDeviceList []PreparedDevice
type PreparedDevices []*PreparedDeviceGroup

type PreparedDevice struct {
	// Represents a prepared full GPU.
	Gpu *PreparedGpu `json:"gpu"`
	// Represents a prepared MIG device, regardless of whether this was created
	// via the 'dynamic MIG' flow or if it is a pre-created (static) MIG device.
	Mig   *PreparedMigDevice   `json:"mig"`
	Vfio  *PreparedVfioDevice  `json:"vfio,omitempty"`
	Admin *PreparedAdminDevice `json:"admin,omitempty"`
}

type PreparedGpu struct {
	Info   *GpuInfo            `json:"info"`
	Device *CheckpointedDevice `json:"device"`
}

type PreparedMigDevice struct {
	// Specifc, created device. Detail needed for deletion and book-keeping.
	// Note that this is either created via the 'static MIG' flow or the
	// 'dynamic MIG' flow -- in any case, it represents a MIG device that
	// currently exists (incarnated, concrete).
	Concrete *MigLiveTuple       `json:"concrete"`
	Device   *CheckpointedDevice `json:"device"`
}

type PreparedVfioDevice struct {
	Info   *VfioDeviceInfo     `json:"info"`
	Device *CheckpointedDevice `json:"device"`
}

// PreparedAdminDevice represents the prepared admin device (AdminDeviceName).
type PreparedAdminDevice struct {
	// GpuUUIDs lists the GPUs that the plugin knows. The CDI spec of the claim
	// contains the device nodes of those that are bound to the nvidia driver.
	// Only CreateClaimSpecFile uses it, so it is not checkpointed.
	GpuUUIDs []string            `json:"-"`
	Device   *CheckpointedDevice `json:"device"`
}

type PreparedDeviceGroup struct {
	Devices     PreparedDeviceList `json:"devices"`
	ConfigState DeviceConfigState  `json:"configState"`
}

func (d PreparedDevice) Type() string {
	if d.Gpu != nil {
		return GpuDeviceType
	}
	if d.Mig != nil {
		return PreparedMigDeviceType
	}
	if d.Vfio != nil {
		return VfioDeviceType
	}
	if d.Admin != nil {
		return AdminDeviceType
	}
	return UnknownDeviceType
}

func (d *PreparedDevice) CanonicalName() string {
	switch d.Type() {
	case GpuDeviceType:
		return d.Gpu.Device.DeviceName
	case PreparedMigDeviceType:
		return d.Mig.Device.DeviceName
	case VfioDeviceType:
		return d.Vfio.Device.DeviceName
	case AdminDeviceType:
		return d.Admin.Device.DeviceName
	}
	panic("unexpected type for AllocatableDevice")
}

// CheckpointedName is CanonicalName for a device read back from a checkpoint,
// where an entry may name no device at all: CanonicalName panics on one that
// sets no kind, and Type reports the first kind it finds, so an entry that sets
// two would answer for only one of the devices it holds.
func (d PreparedDevice) CheckpointedName() (DeviceName, bool) {
	var device *CheckpointedDevice
	kinds := 0
	if d.Gpu != nil {
		device = d.Gpu.Device
		kinds++
	}
	if d.Mig != nil {
		device = d.Mig.Device
		kinds++
	}
	if d.Vfio != nil {
		device = d.Vfio.Device
		kinds++
	}
	if d.Admin != nil {
		device = d.Admin.Device
		kinds++
	}
	if kinds != 1 || device == nil || device.DeviceName == "" {
		return "", false
	}
	return device.DeviceName, true
}

// Return only devices representing full, physical GPUs.
func (l PreparedDeviceList) Gpus() PreparedDeviceList {
	var devices PreparedDeviceList
	for _, device := range l {
		if device.Type() == GpuDeviceType {
			devices = append(devices, device)
		}
	}
	return devices
}

func (l PreparedDeviceList) MigDevices() PreparedDeviceList {
	var devices PreparedDeviceList
	for _, device := range l {
		if device.Type() == PreparedMigDeviceType {
			devices = append(devices, device)
		}
	}
	return devices
}

func (l PreparedDeviceList) VfioDevices() PreparedDeviceList {
	var devices PreparedDeviceList
	for _, device := range l {
		if device.Type() == VfioDeviceType {
			devices = append(devices, device)
		}
	}
	return devices
}

func (d PreparedDevices) GetDevices() []kubeletplugin.Device {
	var devices []kubeletplugin.Device
	for _, group := range d {
		devices = append(devices, group.GetDevices()...)
	}
	return devices
}

func (d PreparedDevices) GetDeviceNames() []DeviceName {
	var names []DeviceName
	for _, group := range d {
		names = append(names, group.GetDeviceNames()...)
	}
	return names
}

func (g *PreparedDeviceGroup) GetDevices() []kubeletplugin.Device {
	var devices []kubeletplugin.Device
	for _, device := range g.Devices {
		switch device.Type() {
		case GpuDeviceType:
			devices = append(devices, kubeletplugin.Device(*device.Gpu.Device))
		case PreparedMigDeviceType:
			devices = append(devices, kubeletplugin.Device(*device.Mig.Device))
		case VfioDeviceType:
			devices = append(devices, kubeletplugin.Device(*device.Vfio.Device))
		case AdminDeviceType:
			devices = append(devices, kubeletplugin.Device(*device.Admin.Device))
		}
	}
	return devices
}

func (g *PreparedDeviceGroup) GetDeviceNames() []DeviceName {
	var names []DeviceName
	for _, device := range g.Devices {
		names = append(names, device.CanonicalName())
	}
	return names
}

// UUIDs for full GPUs, MIG devices, and Vfio devices.
func (l PreparedDeviceList) UUIDs() []string {
	uuids := append(l.GpuUUIDs(), l.MigDeviceUUIDs()...)
	uuids = append(uuids, l.VfioDeviceUUIDs()...)
	slices.Sort(uuids)
	return uuids
}

// UUIDs for full GPUs, MIG devices, and Vfio devices.
func (g *PreparedDeviceGroup) UUIDs() []string {
	uuids := append(g.GpuUUIDs(), g.MigDeviceUUIDs()...)
	uuids = append(uuids, g.VfioDeviceUUIDs()...)
	slices.Sort(uuids)
	return uuids
}

// UUIDs for full GPUs, MIG devices, and Vfio devices.
func (d PreparedDevices) UUIDs() []string {
	uuids := append(d.GpuUUIDs(), d.MigDeviceUUIDs()...)
	uuids = append(uuids, d.VfioDeviceUUIDs()...)
	slices.Sort(uuids)
	return uuids
}

// UUIDs only for full GPUs.
func (l PreparedDeviceList) GpuUUIDs() []string {
	var uuids []string
	for _, device := range l.Gpus() {
		uuids = append(uuids, device.Gpu.Info.UUID)
	}
	slices.Sort(uuids)
	return uuids
}

func (g *PreparedDeviceGroup) GpuUUIDs() []string {
	return g.Devices.Gpus().UUIDs()
}

func (d PreparedDevices) GpuUUIDs() []string {
	var uuids []string
	for _, group := range d {
		uuids = append(uuids, group.GpuUUIDs()...)
	}
	slices.Sort(uuids)
	return uuids
}

func (l PreparedDeviceList) MigDeviceUUIDs() []string {
	var uuids []string
	for _, device := range l.MigDevices() {
		uuids = append(uuids, device.Mig.Concrete.MigUUID)
	}
	slices.Sort(uuids)
	return uuids
}

func (g *PreparedDeviceGroup) MigDeviceUUIDs() []string {
	return g.Devices.MigDevices().UUIDs()
}

func (d PreparedDevices) MigDeviceUUIDs() []string {
	var uuids []string
	for _, group := range d {
		uuids = append(uuids, group.MigDeviceUUIDs()...)
	}
	slices.Sort(uuids)
	return uuids
}

func (g *PreparedDeviceGroup) VfioDeviceUUIDs() []string {
	return g.Devices.VfioDevices().UUIDs()
}

func (l PreparedDeviceList) VfioDeviceUUIDs() []string {
	var uuids []string
	for _, device := range l.VfioDevices() {
		uuids = append(uuids, device.Vfio.Info.UUID)
	}
	slices.Sort(uuids)
	return uuids
}

func (d PreparedDevices) VfioDeviceUUIDs() []string {
	var uuids []string
	for _, group := range d {
		uuids = append(uuids, group.VfioDeviceUUIDs()...)
	}
	slices.Sort(uuids)
	return uuids
}

// GetNonAdminDevices returns a map of device names that were requested
// without admin access in the prepared claim.
func (c *PreparedClaim) GetNonAdminDevices() map[string]struct{} {
	if c.Status.Allocation == nil {
		return map[string]struct{}{}
	}

	requested := make(map[string]struct{}, len(c.Status.Allocation.Devices.Results))

	for _, r := range c.Status.Allocation.Devices.Results {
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

// GetHeldDevices returns the devices the claim holds, and whether that could be
// determined at all. An allocation missing from a checkpointed claim does not
// make it a claim that holds nothing: it was prepared with devices of its own.
// An entry among those that names no device leaves the whole claim unaccounted
// for, because a caller tears down whatever the list it gets leaves out.
func (c *PreparedClaim) GetHeldDevices() ([]DeviceName, bool) {
	if c.Status.Allocation != nil {
		results := c.Status.Allocation.Devices.Results
		names := make([]DeviceName, 0, len(results))
		for _, r := range results {
			if r.Driver != DriverName {
				continue
			}
			names = append(names, r.Device)
		}
		return names, true
	}

	var names []DeviceName
	for _, group := range c.PreparedDevices {
		if group == nil {
			return nil, false
		}
		for _, device := range group.Devices {
			name, ok := device.CheckpointedName()
			if !ok {
				return nil, false
			}
			names = append(names, name)
		}
	}
	return names, len(names) > 0
}
