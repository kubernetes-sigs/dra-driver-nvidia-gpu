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
	"fmt"
	"maps"
	"slices"
	"testing"

	nvdev "github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvlib/pkg/nvpassthrough"
	"github.com/NVIDIA/go-nvlib/pkg/nvpci"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/vgpuprofiles"
)

type enumerationGPU struct {
	fakeNVDevice
	busID              string
	minor              int
	virtualizationMode nvml.GpuVirtualizationMode
	virtualizationRet  nvml.Return
	vgpuTypes          []nvml.VgpuTypeId
}

func (g enumerationGPU) GetVirtualizationMode() (nvml.GpuVirtualizationMode, nvml.Return) {
	return g.virtualizationMode, g.virtualizationRet
}

func (g enumerationGPU) GetSupportedVgpus() ([]nvml.VgpuTypeId, nvml.Return) {
	return g.vgpuTypes, nvml.SUCCESS
}

// A busy GPU can have no immediately creatable types while still supporting
// the policy-selected profiles. Advertisement must remain stable in that case.
func (g enumerationGPU) GetCreatableVgpus() ([]nvml.VgpuTypeId, nvml.Return) {
	return nil, nvml.SUCCESS
}

func (g enumerationGPU) GetHostVgpuMode() (nvml.HostVgpuMode, nvml.Return) {
	return nvml.HOST_VGPU_MODE_NON_SRIOV, nvml.SUCCESS
}

func (g enumerationGPU) GetEccMode() (nvml.EnableState, nvml.EnableState, nvml.Return) {
	return nvml.FEATURE_ENABLED, nvml.FEATURE_ENABLED, nvml.SUCCESS
}

type enumerationVgpuType struct{ nvml.VgpuTypeId }

func (enumerationVgpuType) GetName() (string, nvml.Return)                 { return "GRID A100-4C", nvml.SUCCESS }
func (enumerationVgpuType) GetID() uint32                                  { return 468 }
func (enumerationVgpuType) GetFramebufferSize() (uint64, nvml.Return)      { return 4 << 30, nvml.SUCCESS }
func (enumerationVgpuType) GetMaxInstances(nvml.Device) (int, nvml.Return) { return 10, nvml.SUCCESS }

func (g enumerationGPU) GetPCIBusID() (string, error)       { return g.busID, nil }
func (g enumerationGPU) GetMinorNumber() (int, nvml.Return) { return g.minor, nvml.SUCCESS }

func (g enumerationGPU) GetMemoryInfo() (nvml.Memory, nvml.Return) {
	return nvml.Memory{Total: 40 << 30}, nvml.SUCCESS
}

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

func TestEnumerateHostVgpuDevices(t *testing.T) {
	const bus = "0000:01:00.0"
	for name, tc := range map[string]struct {
		gate, policy, mig, dynamicMIG, passthrough bool
		emptyPolicy, noSupportedTypes              bool
		profileName                                string
		mode                                       nvml.GpuVirtualizationMode
		ret                                        nvml.Return
		wantGPU, wantVgpu, wantError               bool
	}{
		"host advertises only vGPU":                                   {gate: true, policy: true, mode: nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU, wantVgpu: true},
		"host without policy does not fall back":                      {gate: true, mode: nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU},
		"host with empty policy does not fall back":                   {gate: true, policy: true, emptyPolicy: true, mode: nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU},
		"host without supported types does not fall back":             {gate: true, policy: true, noSupportedTypes: true, mode: nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU},
		"host with unmatched policy does not fall back":               {gate: true, policy: true, profileName: "NVIDIA L40S-12Q", mode: nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU},
		"host takes precedence over DynamicMIG and passthrough":       {gate: true, policy: true, dynamicMIG: true, passthrough: true, mode: nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU, wantVgpu: true},
		"MIG-backed host does not fall back":                          {gate: true, policy: true, mig: true, dynamicMIG: true, mode: nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU},
		"disabled gate preserves full GPU":                            {mode: nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU, wantGPU: true},
		"nonhost preserves full GPU":                                  {gate: true, mode: nvml.GPU_VIRTUALIZATION_MODE_NONE, wantGPU: true},
		"nonhost with selected profiles preserves only full GPU":      {gate: true, policy: true, mode: nvml.GPU_VIRTUALIZATION_MODE_NONE, wantGPU: true},
		"guest with selected profiles preserves only full GPU":        {gate: true, policy: true, mode: nvml.GPU_VIRTUALIZATION_MODE_VGPU, wantGPU: true},
		"unsupported mode query does not enumerate selected profiles": {gate: true, policy: true, ret: nvml.ERROR_NOT_SUPPORTED, wantGPU: true},
		"guest preserves full GPU":                                    {gate: true, mode: nvml.GPU_VIRTUALIZATION_MODE_VGPU, wantGPU: true},
		"unsupported query preserves full GPU":                        {gate: true, ret: nvml.ERROR_NOT_SUPPORTED, wantGPU: true},
		"query failure is reported":                                   {gate: true, ret: nvml.ERROR_UNKNOWN, wantError: true},
	} {
		t.Run(name, func(t *testing.T) {
			gpu := enumerationGPU{
				fakeNVDevice: fakeNVDevice{uuid: "GPU-A", migEnabled: tc.mig},
				busID:        bus, virtualizationMode: tc.mode, virtualizationRet: tc.ret,
				vgpuTypes: []nvml.VgpuTypeId{enumerationVgpuType{}},
			}
			if tc.noSupportedTypes {
				gpu.vgpuTypes = nil
			}
			var pciOrder []string
			if tc.passthrough {
				pciOrder = []string{bus}
			}
			lib := newEnumerationLib(t, pciOrder, gpu)
			setVfioTestFeatureGate(t, featuregates.VGPUSupport, tc.gate)
			setVfioTestFeatureGate(t, featuregates.DynamicMIG, tc.dynamicMIG)
			if tc.policy {
				profileName := tc.profileName
				if profileName == "" {
					profileName = "GRID A100-4C"
				}
				lib.vgpuPolicy = &vgpuprofiles.Policy{Rules: vgpuprofiles.Rules{Profiles: []vgpuprofiles.Profile{{Name: profileName}}}}
				if tc.emptyPolicy {
					lib.vgpuPolicy.Rules.Profiles = nil
				}
			}
			// Previously advertised siblings must not survive rediscovery.
			known := &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
				bus: {"gpu-0": {Gpu: &GpuInfo{UUID: "GPU-A", pciBusID: bus}}},
			}}
			if tc.passthrough {
				known.allocatablesMap[bus]["gpu-vfio-0"] = &AllocatableDevice{Vfio: &VfioDeviceInfo{PciBusID: bus}}
			}
			got, err := lib.enumerateAllPossibleDevices(known)
			if tc.wantError {
				require.ErrorContains(t, err, "error getting virtualization mode")
				return
			}
			require.NoError(t, err)
			devices := got.GetAllDevices(bus)
			switch {
			case tc.wantGPU:
				require.Len(t, devices, 1)
				require.NotNil(t, devices["gpu-0"])
			case tc.wantVgpu:
				require.Len(t, devices, 10)
				for _, device := range devices {
					require.Equal(t, VgpuDeviceType, device.Type())
				}
			default:
				require.Empty(t, devices)
			}
		})
	}
}

func TestHostVgpuResourceSlices(t *testing.T) {
	for _, split := range []bool{false, true} {
		for name, tc := range map[string]struct{ mixed, passthrough bool }{
			"host-vGPU GPUs":                           {},
			"mixed GPU modes":                          {mixed: true},
			"host-vGPU GPUs with passthrough enabled":  {passthrough: true},
			"mixed GPU modes with passthrough enabled": {mixed: true, passthrough: true},
		} {
			t.Run(fmt.Sprintf("split=%t/%s", split, name), func(t *testing.T) {
				const hostBus = "0000:01:00.0"
				const otherBus = "0000:02:00.0"
				otherMode := nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU
				if tc.mixed {
					otherMode = nvml.GPU_VIRTUALIZATION_MODE_NONE
				}
				var pciOrder []string
				if tc.passthrough {
					pciOrder = []string{hostBus, otherBus}
				}
				lib := newEnumerationLib(t, pciOrder,
					enumerationGPU{fakeNVDevice: fakeNVDevice{uuid: "GPU-A"}, busID: hostBus, virtualizationMode: nvml.GPU_VIRTUALIZATION_MODE_HOST_VGPU, vgpuTypes: []nvml.VgpuTypeId{enumerationVgpuType{}}},
					enumerationGPU{fakeNVDevice: fakeNVDevice{uuid: "GPU-B"}, busID: otherBus, minor: 1, virtualizationMode: otherMode, vgpuTypes: []nvml.VgpuTypeId{enumerationVgpuType{}}},
				)
				setVfioTestFeatureGate(t, featuregates.VGPUSupport, true)
				lib.vgpuPolicy = &vgpuprofiles.Policy{Rules: vgpuprofiles.Rules{Profiles: []vgpuprofiles.Profile{{Name: "GRID A100-4C"}}}}
				inventory, err := lib.enumerateAllPossibleDevices(nil)
				require.NoError(t, err)
				// The enumeration mocks omit versions; full-GPU publication
				// requires valid semver attributes, unlike vGPU publication.
				versions := newTestGpuInfo(nil)
				for _, gpu := range lib.gpuInfosByUUID {
					gpu.driverVersion = versions.driverVersion
					gpu.cudaDriverVersion = versions.cudaDriverVersion
					gpu.cudaComputeCapability = versions.cudaComputeCapability
				}
				state := newSliceCheckpointTestState(t)
				state.perGPUAllocatable = inventory
				_, err = state.reconcileSliceCheckpoint(t.Context(), nil, "boot-test")
				require.NoError(t, err)
				d := &driver{useSplitResourceSlices: split, state: state}
				pool := d.GenerateDriverResources(context.Background(), "node-a").Pools["node-a"]
				wantSlices := 3
				if split {
					wantSlices++
				}
				require.Len(t, pool.Slices, wantSlices)
				counters := map[string]resourceapi.CounterSet{}
				var devices []resourceapi.Device
				for _, slice := range pool.Slices {
					for _, counter := range slice.SharedCounters {
						require.NotContains(t, counters, counter.Name)
						counters[counter.Name] = counter
					}
					devices = append(devices, slice.Devices...)
				}
				wantCounters := 2
				if tc.mixed && !tc.passthrough {
					wantCounters = 1
				}
				require.Len(t, counters, wantCounters)
				counts := map[string]int{}
				for _, device := range devices {
					deviceType := *device.Attributes["type"].StringValue
					counts[deviceType]++
					switch deviceType {
					case AdminDeviceType:
						require.Equal(t, AdminDeviceName, device.Name)
						require.Empty(t, device.ConsumesCounters)
					case GpuDeviceType:
						require.True(t, tc.mixed)
						require.Equal(t, "gpu-1", device.Name)
						if !tc.passthrough {
							require.Empty(t, device.ConsumesCounters)
						}
					case VfioDeviceType:
						require.True(t, tc.mixed && tc.passthrough)
						require.Equal(t, "gpu-vfio-1", device.Name)
					default:
						require.Equal(t, VgpuDeviceType, deviceType)
						require.Len(t, device.ConsumesCounters, 1)
						if tc.mixed {
							require.Equal(t, "GPU-A", *device.Attributes["uuid"].StringValue)
						}
					}
					// Validate both the counter-set reference and every consumed counter,
					// including VFIO's gpu-share counter when both gates are enabled.
					for _, consumption := range device.ConsumesCounters {
						require.Contains(t, counters, consumption.CounterSet)
						for counter := range consumption.Counters {
							require.Contains(t, counters[consumption.CounterSet].Counters, counter)
						}
					}
				}
				require.Equal(t, 1, counts[AdminDeviceType])
				if tc.mixed {
					require.Equal(t, 10, counts[VgpuDeviceType])
					require.Equal(t, 1, counts[GpuDeviceType])
					if tc.passthrough {
						require.Equal(t, 1, counts[VfioDeviceType])
					} else {
						require.Zero(t, counts[VfioDeviceType])
					}
				} else {
					require.Equal(t, 20, counts[VgpuDeviceType])
					require.Zero(t, counts[GpuDeviceType])
					require.Zero(t, counts[VfioDeviceType])
				}
			})
		}
	}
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
