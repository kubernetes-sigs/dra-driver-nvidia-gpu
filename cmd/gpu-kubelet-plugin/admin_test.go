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
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilcache "k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/utils/ptr"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

func TestPrepareDevicesAdminDevice(t *testing.T) {
	state := &DeviceState{
		nvdevlib: &deviceLib{gpuInfosByUUID: map[string]*GpuInfo{
			"GPU-1": {UUID: "GPU-1"},
			"GPU-0": {UUID: "GPU-0"},
		}},
		perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{}},
	}
	claim := func(results ...resourceapi.DeviceRequestAllocationResult) *resourceapi.ResourceClaim {
		return &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{UID: "uid"},
			Status: resourceapi.ResourceClaimStatus{
				Allocation: &resourceapi.AllocationResult{
					Devices: resourceapi.DeviceAllocationResult{Results: results},
				},
			},
		}
	}
	adminResult := func(request string) resourceapi.DeviceRequestAllocationResult {
		return resourceapi.DeviceRequestAllocationResult{
			Driver: DriverName, Request: request, Pool: "node-a", Device: AdminDeviceName, AdminAccess: ptr.To(true),
		}
	}

	t.Run("one prepared device for all requests", func(t *testing.T) {
		devices, err := state.prepareDevices(context.Background(), claim(adminResult("admin"), adminResult("admin-2")), &Checkpoint{})
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Len(t, devices[0].Devices, 1)

		admin := devices[0].Devices[0].Admin
		require.NotNil(t, admin)
		require.Equal(t, &CheckpointedDevice{
			Requests:     []string{"admin", "admin-2"},
			PoolName:     "node-a",
			DeviceName:   AdminDeviceName,
			CDIDeviceIDs: []string{"k8s.gpu.nvidia.com/claim=uid-gpu-admin"},
		}, admin.Device)
		require.Equal(t, []string{"GPU-0", "GPU-1"}, admin.GpuUUIDs)
	})

	t.Run("no admin device", func(t *testing.T) {
		devices, err := state.prepareDevices(context.Background(), claim(), &Checkpoint{})
		require.NoError(t, err)
		require.Empty(t, devices)
	})
}

// fakeAdminNVCDI returns a device node for GPU-0 and GPU-2. GPU-1 is bound to
// vfio-pci, so nvcdi cannot find it.
func fakeAdminNVCDI(common *cdiapi.ContainerEdits) *fakeNVCDI {
	return &fakeNVCDI{
		getCommonEdits: func() (*cdiapi.ContainerEdits, error) {
			return common, nil
		},
		getDeviceSpecs: func(ids ...string) ([]cdispec.Device, error) {
			switch ids[0] {
			case "GPU-0":
				return deviceSpecs("/dev/nvidia0"), nil
			case "GPU-2":
				return deviceSpecs("/dev/nvidia2"), nil
			}
			return nil, errors.New("failed to get device handle from UUID: ERROR_NOT_FOUND")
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

func deviceNodePaths(edits cdispec.ContainerEdits) []string {
	var paths []string
	for _, node := range edits.DeviceNodes {
		paths = append(paths, node.Path)
	}
	return paths
}

func TestCreateClaimSpecFileAdminDevice(t *testing.T) {
	adminDevice := PreparedDevice{Admin: &PreparedAdminDevice{
		GpuUUIDs: []string{"GPU-0", "GPU-1", "GPU-2"},
		Device:   &CheckpointedDevice{DeviceName: AdminDeviceName},
	}}
	// The driver libraries, without the control device nodes, as when no GPU
	// is bound to the nvidia driver.
	libraries := &cdiapi.ContainerEdits{ContainerEdits: &cdispec.ContainerEdits{
		Env: []string{"NVIDIA_TEST_LIBRARIES=1"},
	}}

	t.Run("admin device gets the existing device nodes and the common edits", func(t *testing.T) {
		fake := fakeAdminNVCDI(libraries)
		cdiRoot := t.TempDir()
		handler := &CDIHandler{nvcdiClaim: fake, specCache: utilcache.NewExpiring(), cdiRoot: cdiRoot}

		err := handler.CreateClaimSpecFile("claim", PreparedDevices{{Devices: PreparedDeviceList{adminDevice}}}, nil)
		require.NoError(t, err)

		spec := readClaimSpec(t, cdiRoot)
		require.Len(t, spec.Devices, 1)
		require.Equal(t, "claim-gpu-admin", spec.Devices[0].Name)
		require.Equal(t, []string{"/dev/nvidia0", "/dev/nvidia2"}, deviceNodePaths(spec.Devices[0].ContainerEdits))
		require.Contains(t, spec.Devices[0].ContainerEdits.Env, "NVIDIA_TEST_LIBRARIES=1")
		require.Empty(t, spec.ContainerEdits.DeviceNodes)
		require.Equal(t, 3, fake.deviceSpecCalls)
	})

	t.Run("admin device without any GPU device node", func(t *testing.T) {
		fake := fakeAdminNVCDI(libraries)
		cdiRoot := t.TempDir()
		handler := &CDIHandler{nvcdiClaim: fake, specCache: utilcache.NewExpiring(), cdiRoot: cdiRoot}
		noNodes := PreparedDevice{Admin: &PreparedAdminDevice{
			GpuUUIDs: []string{"GPU-1"},
			Device:   &CheckpointedDevice{DeviceName: AdminDeviceName},
		}}

		err := handler.CreateClaimSpecFile("claim", PreparedDevices{{Devices: PreparedDeviceList{noNodes}}}, nil)
		require.NoError(t, err)

		spec := readClaimSpec(t, cdiRoot)
		require.Len(t, spec.Devices, 1)
		require.Empty(t, spec.Devices[0].ContainerEdits.DeviceNodes)
		require.Contains(t, spec.Devices[0].ContainerEdits.Env, "NVIDIA_TEST_LIBRARIES=1")
	})

	t.Run("full GPU in the same claim adds the common edits once", func(t *testing.T) {
		fake := fakeAdminNVCDI(containerEdits("/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools"))
		cdiRoot := t.TempDir()
		handler := &CDIHandler{nvcdiClaim: fake, specCache: utilcache.NewExpiring(), cdiRoot: cdiRoot}
		gpu := PreparedDevice{Gpu: &PreparedGpu{
			Info:   &GpuInfo{UUID: "GPU-0", minor: 0},
			Device: &CheckpointedDevice{DeviceName: "gpu-0"},
		}}

		err := handler.CreateClaimSpecFile("claim", PreparedDevices{
			{Devices: PreparedDeviceList{gpu}},
			{Devices: PreparedDeviceList{adminDevice}},
		}, nil)
		require.NoError(t, err)

		spec := readClaimSpec(t, cdiRoot)
		require.Len(t, spec.ContainerEdits.DeviceNodes, 3)
		require.Len(t, spec.Devices, 2)
		require.Equal(t, "claim-gpu-admin", spec.Devices[1].Name)
		require.Equal(t, []string{"/dev/nvidia0", "/dev/nvidia2"}, deviceNodePaths(spec.Devices[1].ContainerEdits))
		require.Equal(t, 1, fake.commonEditCalls)
	})
}

func TestPreparedAdminDeviceCheckpoint(t *testing.T) {
	device := newPreparedAdminDevice()
	device.Admin.GpuUUIDs = []string{"GPU-0"}

	data, err := json.Marshal(device)
	require.NoError(t, err)
	require.NotContains(t, string(data), "GPU-0", "GPU UUIDs must not be checkpointed")

	var got PreparedDevice
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, AdminDeviceType, got.Type())
	require.Equal(t, device.Admin.Device, got.Admin.Device)

	// Other devices must serialize as before, so that their checkpoint
	// checksums do not change.
	data, err = json.Marshal(newPreparedGpu("gpu-0", "GPU-0"))
	require.NoError(t, err)
	require.NotContains(t, string(data), `"admin"`)
}
