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
	"os"
	"path/filepath"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/utils/ptr"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdiparser "tags.cncf.io/container-device-interface/pkg/parser"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

// AdminDeviceName is the name of the device that each node advertises for
// admin-access claims, such as those of DCGM Exporter. The device gives access
// to all GPUs on the node.
const AdminDeviceName = "gpu-admin"

// nvidiaGPUDeviceMajor is the major number of the /dev/nvidia<minor> device
// nodes. The NVIDIA kernel driver does not change it.
const nvidiaGPUDeviceMajor = 195

// adminDevice returns the admin device for the ResourceSlice. It has no
// counters, so allocated MIG devices or GPUs bound to vfio-pci do not block it.
// Its type is not "gpu" or "mig", so the gpu.nvidia.com and mig.nvidia.com
// DeviceClasses do not select it.
func adminDevice() resourceapi.Device {
	return resourceapi.Device{
		Name: AdminDeviceName,
		Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			"type": {StringValue: ptr.To(AdminDeviceType)},
		},
	}
}

// getAdminDevices returns the admin device of the claim, or no device if the
// claim does not use it. The checkpoint does not store the admin device,
// because it has nothing to tear down. Prepare gets it again from the
// allocation. If more than one request of the claim gets the admin device, one
// device serves all of them.
func getAdminDevices(claimUID string, allocation *resourceapi.AllocationResult) []kubeletplugin.Device {
	if allocation == nil {
		return nil
	}
	var devices []kubeletplugin.Device
	for _, result := range allocation.Devices.Results {
		if result.Driver != DriverName || result.Device != AdminDeviceName {
			continue
		}
		if len(devices) == 0 {
			devices = append(devices, kubeletplugin.Device{
				PoolName:     result.Pool,
				DeviceName:   result.Device,
				CDIDeviceIDs: []string{cdiparser.QualifiedName(cdiVendor, cdiClaimClass, fmt.Sprintf("%s-%s", claimUID, AdminDeviceName))},
			})
		}
		devices[0].Requests = append(devices[0].Requests, result.Request)
	}
	return devices
}

// getAdminDeviceSpec returns the CDI device of the admin device. It has one
// device node for each minor number that a GPU on the node can get. The kernel
// driver gives a GPU the lowest free minor number, so the minor numbers are
// less than the number of GPUs. nvpci counts the GPUs on all kernel drivers.
//
// The device nodes have a type and a major number, so the container runtime
// does not need them on the host. Thus the container also gets the device node
// of a GPU that is bound to vfio-pci, and can use that GPU when it is bound to
// the nvidia driver again.
//
// If withCommonEdits is true, the device also gets the common edits (driver
// libraries and control device nodes). These are not validated, because the
// control device nodes do not exist when no GPU is bound to the nvidia driver.
func (cdi *CDIHandler) getAdminDeviceSpec(withCommonEdits bool) (cdispec.Device, error) {
	edits := &cdiapi.ContainerEdits{ContainerEdits: &cdispec.ContainerEdits{}}
	if withCommonEdits {
		common, err := cdi.nvcdiClaim.GetCommonEdits()
		if err != nil {
			return cdispec.Device{}, fmt.Errorf("failed to get common CDI spec edits: %w", err)
		}
		edits = edits.Append(common)
	}
	gpus, err := cdi.nvpci.GetGPUs()
	if err != nil {
		return cdispec.Device{}, fmt.Errorf("failed to get GPU PCI devices: %w", err)
	}
	for minor := range len(gpus) {
		path := fmt.Sprintf("/dev/nvidia%d", minor)
		edits.DeviceNodes = append(edits.DeviceNodes, &cdispec.DeviceNode{
			Path:     path,
			HostPath: filepath.Join(cdi.devRoot, path),
			Type:     "c",
			Major:    nvidiaGPUDeviceMajor,
			Minor:    int64(minor),
			FileMode: ptr.To(os.FileMode(0o666)),
		})
	}
	return cdispec.Device{ContainerEdits: *edits.ContainerEdits}, nil
}
