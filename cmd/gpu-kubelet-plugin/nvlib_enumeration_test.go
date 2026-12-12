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
	"maps"
	"slices"
	"testing"

	nvdev "github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvlib/pkg/nvpassthrough"
	"github.com/NVIDIA/go-nvlib/pkg/nvpci"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
)

type enumerationGPU struct {
	fakeNVDevice
	busID string
	minor int
}

func (g enumerationGPU) GetPCIBusID() (string, error)       { return g.busID, nil }
func (g enumerationGPU) GetMinorNumber() (int, nvml.Return) { return g.minor, nvml.SUCCESS }

type enumerationDevices struct {
	fakeNVMLDeviceLib
	gpus []enumerationGPU
}

func (d enumerationDevices) VisitDevices(visit func(int, nvdev.Device) error) error {
	for index, gpu := range d.gpus {
		if err := visit(index, gpu); err != nil {
			return err
		}
	}
	return nil
}

type enumerationPassthrough struct{ nvpassthrough.Interface }

func (enumerationPassthrough) FindBestVFIOVariant(string) (string, error) { return "vfio-pci", nil }

func newEnumerationLib(t *testing.T, pciOrder []string, gpus ...enumerationGPU) *deviceLib {
	t.Helper()
	setVfioTestFeatureGate(t, featuregates.DynamicMIG, false)
	setVfioTestFeatureGate(t, featuregates.PassthroughSupport, len(pciOrder) > 0)
	root := t.TempDir()
	t.Setenv(sysfsRootEnvvar, root)
	return &deviceLib{
		Interface:         enumerationDevices{gpus: gpus},
		nvmllib:           &mockNVMLLibrary{},
		gpuIndexer:        NewGPUIndexer(maxIndices),
		gpuInfosByUUID:    make(map[string]*GpuInfo),
		gpuUUIDbyPCIBusID: make(map[PCIBusID]string),
		sysfsRoot:         root,
		hostRoot:          root,
		vfioEnabled:       len(pciOrder) > 0,
		nvpasst:           enumerationPassthrough{},
		nvpci: &nvpci.InterfaceMock{GetGPUsFunc: func() ([]*nvpci.NvidiaPCIDevice, error) {
			var devices []*nvpci.NvidiaPCIDevice
			for _, busID := range pciOrder {
				devices = append(devices, &nvpci.NvidiaPCIDevice{Address: busID})
			}
			return devices, nil
		}},
	}
}

func requireEnumeratedDevices(t *testing.T, lib *deviceLib, known *PerGPUAllocatableDevices, want map[PCIBusID][]string) *PerGPUAllocatableDevices {
	t.Helper()
	got, err := lib.enumerateAllPossibleDevices(known)
	require.NoError(t, err)
	require.ElementsMatch(t, slices.Collect(maps.Keys(want)), got.GetPCIBusIDs())
	for busID, names := range want {
		devices := got.GetAllDevices(busID)
		require.ElementsMatch(t, names, slices.Collect(maps.Keys(devices)), "PCI bus ID %s", busID)
		for name, device := range devices {
			require.Equal(t, busID, device.GetGPUPCIBusID(), "device %s", name)
		}
	}
	return got
}

func TestEnumerateAllPossibleDevices(t *testing.T) {
	const (
		busA = "0000:01:00.0"
		busB = "0000:02:00.0"
	)
	gpuA := func(minor int) enumerationGPU {
		return enumerationGPU{fakeNVDevice: fakeNVDevice{uuid: "GPU-A"}, minor: minor, busID: busA}
	}
	gpuB := func(minor int) enumerationGPU {
		return enumerationGPU{fakeNVDevice: fakeNVDevice{uuid: "GPU-B"}, minor: minor, busID: busB}
	}

	for name, known := range map[string]*PerGPUAllocatableDevices{
		"nil known allocatables":   nil,
		"empty known allocatables": {},
	} {
		t.Run(name, func(t *testing.T) {
			lib := newEnumerationLib(t, nil, gpuA(5), gpuB(2))
			requireEnumeratedDevices(t, lib, known, map[PCIBusID][]string{busA: {"gpu-5"}, busB: {"gpu-2"}})
			require.Equal(t, 5, lib.gpuIndexer.Get(busA))
			require.Equal(t, 2, lib.gpuIndexer.Get(busB))
		})
	}

	for name, order := range map[string][]enumerationGPU{
		"known GPU visited first": {gpuA(7), gpuB(3)},
		"known GPU visited last":  {gpuB(3), gpuA(7)},
	} {
		t.Run(name, func(t *testing.T) {
			lib := newEnumerationLib(t, nil, order...)
			require.Equal(t, 3, lib.gpuIndexer.Reserve(3, busA))
			known := &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
				busA: {"gpu-3": {Gpu: &GpuInfo{UUID: "GPU-A", index: 3, minor: 3, pciBusID: busA}}},
			}}
			got := requireEnumeratedDevices(t, lib, known, map[PCIBusID][]string{busA: {"gpu-3"}, busB: {"gpu-0"}})
			require.Equal(t, 7, got.GetAllocatableDevice("gpu-3").Gpu.minor)
			require.Equal(t, 3, got.GetAllocatableDevice("gpu-0").Gpu.minor)
			require.Equal(t, 3, lib.gpuIndexer.Get(busA))
			require.Equal(t, 0, lib.gpuIndexer.Get(busB))
		})
	}

	t.Run("known GPU and static MIG device", func(t *testing.T) {
		const migName = "gpu-3-mig-1g5gb-19-0"
		gpu := gpuA(7)
		gpu.migEnabled = true
		gpu.giProfile = nvml.GpuInstanceProfileInfo{Id: 19}
		lib := newEnumerationLib(t, nil, gpu)
		lib.nvmllib = &mockNVMLLibrary{devices: map[string]nvml.Device{
			"GPU-A": &fakeNVMLGPU{
				migDevice: &fakeNVMLMigDevice{uuid: "MIG-A", giID: 1, ciID: 2},
				giProfile: gpu.giProfile,
				gi: &fakeNVMLGpuInstance{
					info: nvml.GpuInstanceInfo{Id: 1, ProfileId: 19, Placement: nvml.GpuInstancePlacement{Size: 1}},
					ci:   &fakeNVMLComputeInstance{info: nvml.ComputeInstanceInfo{Id: 2}},
				},
			},
		}}
		require.Equal(t, 3, lib.gpuIndexer.Reserve(3, busA))
		parent := &GpuInfo{UUID: "GPU-A", index: 3, minor: 3, pciBusID: busA}
		known := &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
			busA: {
				"gpu-3": {Gpu: parent},
				migName: {MigStatic: &MigDeviceInfo{
					UUID: "MIG-A", Profile: "1g.5gb", GiProfileID: 19,
					parent: parent, ParentMinor: 3, ParentUUID: parent.UUID,
				}},
			},
		}}

		got := requireEnumeratedDevices(t, lib, known, map[PCIBusID][]string{busA: {migName}})
		mig := got.GetAllocatableDevice(migName).MigStatic
		require.NotNil(t, mig)
		require.Equal(t, "MIG-A", mig.UUID)
		require.Equal(t, "GPU-A", mig.ParentUUID)
		require.Equal(t, 7, mig.ParentMinor)
		require.Equal(t, 3, mig.parent.index)
		require.Equal(t, 3, lib.gpuIndexer.Get(busA))
	})

	for name, tc := range map[string]struct {
		gpus []enumerationGPU
		want []string
	}{
		"known VFIO device bound to VFIO":   {want: []string{"gpu-vfio-4"}},
		"known VFIO device visible in NVML": {gpus: []enumerationGPU{gpuA(7)}, want: []string{"gpu-4", "gpu-vfio-4"}},
	} {
		t.Run(name, func(t *testing.T) {
			lib := newEnumerationLib(t, []string{busA}, tc.gpus...)
			require.Equal(t, 4, lib.gpuIndexer.Reserve(4, busA))
			known := &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
				busA: {"gpu-vfio-4": {Vfio: &VfioDeviceInfo{index: 4, PciBusID: busA}}},
			}}
			got := requireEnumeratedDevices(t, lib, known, map[PCIBusID][]string{busA: tc.want})
			require.Equal(t, 4, lib.gpuIndexer.Get(busA))
			parent := got.GetAllocatableDevice("gpu-vfio-4").Vfio.parent
			if len(tc.gpus) == 0 {
				require.Nil(t, parent)
			} else {
				require.Same(t, got.GetAllocatableDevice("gpu-4").Gpu, parent)
				require.Equal(t, "GPU-A", parent.UUID)
				require.Equal(t, 7, parent.minor)
			}
		})
	}

	for name, tc := range map[string]struct {
		minor int
		want  string
	}{
		"reserved minor differs from NVML index zero": {minor: 5, want: "gpu-5"},
		"reserved minor equals NVML index zero":       {minor: 0, want: "gpu-0"},
	} {
		t.Run(name, func(t *testing.T) {
			lib := newEnumerationLib(t, nil, gpuA(tc.minor))
			require.Equal(t, tc.minor, lib.gpuIndexer.Reserve(tc.minor, busA))
			got := requireEnumeratedDevices(t, lib, nil, map[PCIBusID][]string{busA: {tc.want}})
			require.Equal(t, tc.minor, got.GetAllocatableDevice(tc.want).Gpu.minor)
			require.Equal(t, tc.minor, lib.gpuIndexer.Get(busA))
		})
	}

	t.Run("VFIO enumeration order differs from reserved GPU indices", func(t *testing.T) {
		lib := newEnumerationLib(t, []string{busA, busB}, gpuB(0), gpuA(1))
		require.Equal(t, 1, lib.gpuIndexer.Reserve(1, busA))
		require.Equal(t, 0, lib.gpuIndexer.Reserve(0, busB))
		got := requireEnumeratedDevices(t, lib, nil, map[PCIBusID][]string{
			busA: {"gpu-1", "gpu-vfio-1"},
			busB: {"gpu-0", "gpu-vfio-0"},
		})
		require.Equal(t, "GPU-A", got.GetAllocatableDevice("gpu-vfio-1").Vfio.parent.UUID)
		require.Equal(t, "GPU-B", got.GetAllocatableDevice("gpu-vfio-0").Vfio.parent.UUID)
		require.Equal(t, 1, lib.gpuIndexer.Get(busA))
		require.Equal(t, 0, lib.gpuIndexer.Get(busB))
	})
}
