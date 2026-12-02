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
	"fmt"
	"maps"
	"slices"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdiparser "tags.cncf.io/container-device-interface/pkg/parser"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

// AdminDeviceName is the name of the admin device. Each node advertises one
// admin device for admin-access claims of management and monitoring
// components, such as DCGM Exporter. The admin device gives access to all GPUs
// on the node. It has no counters, so allocated MIG devices or GPUs bound to
// vfio-pci do not block it.
const AdminDeviceName = "gpu-admin"

// adminDevice returns the admin device for the ResourceSlice. Its type is not
// "gpu" or "mig", so the gpu.nvidia.com and mig.nvidia.com DeviceClasses do
// not select it.
func adminDevice() resourceapi.Device {
	return resourceapi.Device{
		Name: AdminDeviceName,
		Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			"type": {StringValue: ptr.To(AdminDeviceType)},
		},
	}
}

// prepareAdminDevice returns the prepared admin device of the claim, or nil if
// the claim does not use the admin device. If more than one request of the
// claim gets the admin device, one prepared device serves all of them.
func (s *DeviceState) prepareAdminDevice(claim *resourceapi.ResourceClaim) *PreparedDeviceGroup {
	var device *CheckpointedDevice
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != DriverName || result.Device != AdminDeviceName {
			continue
		}
		if device != nil {
			device.Requests = append(device.Requests, result.Request)
			continue
		}
		device = &CheckpointedDevice{
			Requests:     []string{result.Request},
			PoolName:     result.Pool,
			DeviceName:   result.Device,
			CDIDeviceIDs: []string{cdiparser.QualifiedName(cdiVendor, cdiClaimClass, fmt.Sprintf("%s-%s", claim.UID, AdminDeviceName))},
		}
	}
	if device == nil {
		return nil
	}
	admin := &PreparedAdminDevice{
		GpuUUIDs: slices.Sorted(maps.Keys(s.nvdevlib.gpuInfosByUUID)),
		Device:   device,
	}
	return &PreparedDeviceGroup{Devices: PreparedDeviceList{{Admin: admin}}}
}

// getAdminDeviceSpec returns the CDI device of the admin device. It contains
// the edits of each GPU that has a device node now. A GPU bound to vfio-pci has
// no device node, so it is left out.
//
// If withCommonEdits is true, the device also contains the common edits (driver
// libraries and control device nodes). These are not validated, because the
// control device nodes do not exist when no GPU is bound to the nvidia driver.
func (cdi *CDIHandler) getAdminDeviceSpec(gpuUUIDs []string, withCommonEdits bool) (cdispec.Device, error) {
	edits := &cdiapi.ContainerEdits{ContainerEdits: &cdispec.ContainerEdits{}}
	if withCommonEdits {
		common, err := cdi.nvcdiClaim.GetCommonEdits()
		if err != nil {
			return cdispec.Device{}, fmt.Errorf("failed to get common CDI spec edits: %w", err)
		}
		edits = edits.Append(common)
	}
	// Do not use the device spec cache: it can contain the spec of a GPU that
	// was bound to vfio-pci after the spec was cached.
	for _, uuid := range gpuUUIDs {
		devices, err := cdi.nvcdiClaim.GetDeviceSpecsByID(uuid)
		if err == nil {
			err = validateGPUDeviceNodes(uuid, devices)
		}
		if err != nil {
			klog.V(2).Infof("Admin device: leave out GPU %s: %v", uuid, err)
			continue
		}
		edits = edits.Append(&cdiapi.ContainerEdits{ContainerEdits: &devices[0].ContainerEdits})
	}
	return cdispec.Device{ContainerEdits: *edits.ContainerEdits}, nil
}
