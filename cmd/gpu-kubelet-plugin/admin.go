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

// adminDevice returns the admin device for the ResourceSlice. It does not
// consume counters.
func adminDevice() resourceapi.Device {
	return resourceapi.Device{
		Name: AdminDeviceName,
		Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			"type": {StringValue: ptr.To(AdminDeviceType)},
		},
	}
}

// getAdminDevices returns the admin device of the claim, or no device if the
// claim does not use it. The checkpoint does not store the admin device, so
// Prepare can build it again from the allocation. The scheduler gives a device
// to at most one request of a claim.
func getAdminDevices(claimUID string, allocation *resourceapi.AllocationResult) []kubeletplugin.Device {
	if allocation == nil {
		return nil
	}
	for _, result := range allocation.Devices.Results {
		if result.Driver == DriverName && result.Device == AdminDeviceName {
			return []kubeletplugin.Device{{
				Requests:     []string{result.Request},
				PoolName:     result.Pool,
				DeviceName:   result.Device,
				CDIDeviceIDs: []string{cdiparser.QualifiedName(cdiVendor, cdiClaimClass, fmt.Sprintf("%s-%s", claimUID, AdminDeviceName))},
			}}
		}
	}
	return nil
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
func (cdi *CDIHandler) getAdminDeviceSpec() (cdispec.Device, error) {
	gpus, err := cdi.nvpci.GetGPUs()
	if err != nil {
		return cdispec.Device{}, fmt.Errorf("failed to get GPU PCI devices: %w", err)
	}
	var dspec cdispec.Device
	for minor := range len(gpus) {
		path := fmt.Sprintf("/dev/nvidia%d", minor)
		dspec.ContainerEdits.DeviceNodes = append(dspec.ContainerEdits.DeviceNodes, &cdispec.DeviceNode{
			Path:     path,
			HostPath: filepath.Join(cdi.devRoot, path),
			Type:     "c",
			Major:    nvidiaGPUDeviceMajor,
			Minor:    int64(minor),
			FileMode: ptr.To(os.FileMode(0o666)),
		})
	}
	return dspec, nil
}
