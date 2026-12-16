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
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/NVIDIA/go-nvlib/pkg/nvpci"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilcache "k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/utils/ptr"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

func adminResult(request string) resourceapi.DeviceRequestAllocationResult {
	return resourceapi.DeviceRequestAllocationResult{
		Driver: DriverName, Request: request, Pool: "node-a", Device: AdminDeviceName, AdminAccess: ptr.To(true),
	}
}

func allocation(results ...resourceapi.DeviceRequestAllocationResult) *resourceapi.AllocationResult {
	return &resourceapi.AllocationResult{
		Devices: resourceapi.DeviceAllocationResult{Results: results},
	}
}

func TestGetAdminDevices(t *testing.T) {
	t.Run("admin device next to a GPU", func(t *testing.T) {
		gpu := resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Request: "gpu", Device: "gpu-0"}
		devices := getAdminDevices("uid", allocation(gpu, adminResult("admin")))
		require.Equal(t, []kubeletplugin.Device{{
			Requests:     []string{"admin"},
			PoolName:     "node-a",
			DeviceName:   AdminDeviceName,
			CDIDeviceIDs: []string{"k8s.gpu.nvidia.com/claim=uid-gpu-admin"},
		}}, devices)
	})

	t.Run("no admin device", func(t *testing.T) {
		gpu := resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Request: "gpu", Device: "gpu-0"}
		require.Empty(t, getAdminDevices("uid", allocation(gpu)))
		require.Empty(t, getAdminDevices("uid", nil))
	})
}

// The checkpoint must not store the admin device, so that its format does not
// change.
func TestPrepareDevicesSkipsAdminDevice(t *testing.T) {
	state := &DeviceState{
		perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{}},
	}
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: "uid"},
		Status:     resourceapi.ResourceClaimStatus{Allocation: allocation(adminResult("admin"))},
	}

	devices, err := state.prepareDevices(context.Background(), claim, &Checkpoint{})
	require.NoError(t, err)
	require.Empty(t, devices)
}

func fakeNvpci(gpus int) *nvpci.InterfaceMock {
	return &nvpci.InterfaceMock{
		GetGPUsFunc: func() ([]*nvpci.NvidiaPCIDevice, error) {
			return make([]*nvpci.NvidiaPCIDevice, gpus), nil
		},
	}
}

func readClaimSpec(t *testing.T, cdiRoot string) *cdiapi.Spec {
	t.Helper()
	specName := cdiapi.GenerateTransientSpecName(cdiVendor, cdiClaimClass, "claim")
	spec, err := cdiapi.ReadSpec(filepath.Join(cdiRoot, specName+".yaml"), 0)
	require.NoError(t, err)
	return spec
}

func adminDeviceNode(minor int64, path string) *cdispec.DeviceNode {
	return &cdispec.DeviceNode{
		Path:     path,
		HostPath: "/run/nvidia/driver" + path,
		Type:     "c",
		Major:    195,
		Minor:    minor,
		FileMode: ptr.To(os.FileMode(0o666)),
	}
}

func TestCreateClaimSpecFileAdminDevice(t *testing.T) {
	adminDevices := []kubeletplugin.Device{{DeviceName: AdminDeviceName}}

	t.Run("admin device gets a device node for each GPU and the spec gets the common edits", func(t *testing.T) {
		common := containerEdits("/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools")
		common.Env = []string{"NVIDIA_TEST_LIBRARIES=1"}
		fake := &fakeNVCDI{getCommonEdits: func() (*cdiapi.ContainerEdits, error) { return common, nil }}
		cdiRoot := t.TempDir()
		handler := &CDIHandler{
			nvcdiClaim: fake,
			nvpci:      fakeNvpci(3),
			devRoot:    "/run/nvidia/driver",
			specCache:  utilcache.NewExpiring(),
			cdiRoot:    cdiRoot,
		}

		err := handler.CreateClaimSpecFile("claim", nil, nil, adminDevices)
		require.NoError(t, err)

		spec := readClaimSpec(t, cdiRoot)
		require.Len(t, spec.Devices, 1)
		require.Equal(t, "claim-gpu-admin", spec.Devices[0].Name)
		require.Equal(t, []*cdispec.DeviceNode{
			adminDeviceNode(0, "/dev/nvidia0"),
			adminDeviceNode(1, "/dev/nvidia1"),
			adminDeviceNode(2, "/dev/nvidia2"),
		}, spec.Devices[0].ContainerEdits.DeviceNodes)
		require.Empty(t, spec.Devices[0].ContainerEdits.Env)
		require.Contains(t, spec.ContainerEdits.Env, "NVIDIA_TEST_LIBRARIES=1")
		require.Len(t, spec.ContainerEdits.DeviceNodes, 3)
		require.Zero(t, fake.deviceSpecCalls)
	})

	t.Run("admin device fails when a control device node is missing", func(t *testing.T) {
		fake := &fakeNVCDI{getCommonEdits: func() (*cdiapi.ContainerEdits, error) {
			return containerEdits("/dev/nvidiactl", "/dev/nvidia-uvm"), nil
		}}
		handler := &CDIHandler{nvcdiClaim: fake, nvpci: fakeNvpci(1), specCache: utilcache.NewExpiring(), cdiRoot: t.TempDir()}

		err := handler.CreateClaimSpecFile("claim", nil, nil, adminDevices)
		require.ErrorContains(t, err, "missing required device nodes /dev/nvidia-uvm-tools")
	})

	t.Run("full GPU in the same claim adds the common edits once", func(t *testing.T) {
		fake := &fakeNVCDI{
			getCommonEdits: func() (*cdiapi.ContainerEdits, error) {
				return containerEdits("/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools"), nil
			},
			getDeviceSpecs: func(...string) ([]cdispec.Device, error) {
				return deviceSpecs("/dev/nvidia0"), nil
			},
		}
		cdiRoot := t.TempDir()
		handler := &CDIHandler{nvcdiClaim: fake, nvpci: fakeNvpci(2), specCache: utilcache.NewExpiring(), cdiRoot: cdiRoot}
		gpu := PreparedDevice{Gpu: &PreparedGpu{
			Info:   &GpuLiveTuple{UUID: "GPU-0", Minor: ptr.To(0)},
			Device: &CheckpointedDevice{DeviceName: "gpu-0"},
		}}

		err := handler.CreateClaimSpecFile("claim", PreparedDevices{{Devices: PreparedDeviceList{gpu}}}, nil, adminDevices)
		require.NoError(t, err)

		spec := readClaimSpec(t, cdiRoot)
		require.Len(t, spec.ContainerEdits.DeviceNodes, 3)
		require.Len(t, spec.Devices, 2)
		require.Equal(t, "claim-gpu-admin", spec.Devices[1].Name)
		require.Len(t, spec.Devices[1].ContainerEdits.DeviceNodes, 2)
		require.Empty(t, spec.Devices[1].ContainerEdits.Env)
		require.Equal(t, 1, fake.commonEditCalls)
	})
}
