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
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	nvdev "github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvlib/pkg/nvpci"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/component-base/featuregate"

	pluginconfigapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/config/v1alpha1"
	configapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/v1beta1"
	"sigs.k8s.io/dra-driver-nvidia-gpu/internal/lookup/root"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
)

func TestNewDeviceLibVfioCapability(t *testing.T) {
	for _, gate := range []bool{false, true} {
		for _, mode := range []string{"missing", "empty", "populated", "read error"} {
			t.Run(fmt.Sprintf("gate=%t/%s", gate, mode), func(t *testing.T) {
				setVfioTestFeatureGate(t, featuregates.PassthroughSupport, gate)
				setVfioTestFeatureGate(t, featuregates.DynamicMIG, false)
				hostRoot := t.TempDir()
				path := filepath.Join(hostRoot, kernelIommuGroupPath)
				switch mode {
				case "empty":
					require.NoError(t, os.MkdirAll(path, 0o755))
				case "populated":
					require.NoError(t, os.MkdirAll(filepath.Join(path, "0"), 0o755))
				case "read error":
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
					require.NoError(t, os.WriteFile(path, nil, 0o644))
				}
				// Construction locates these files but does not load NVML with DynamicMIG disabled.
				for _, name := range []string{"libnvidia-ml.so.1", "nvidia-smi"} {
					require.NoError(t, os.WriteFile(filepath.Join(hostRoot, name), nil, 0o644))
				}
				lib, err := newDeviceLib(root.New(root.WithDriverRoot(hostRoot)), hostRoot, false)
				if gate && mode == "read error" {
					require.ErrorContains(t, err, "error checking if IOMMU is enabled")
					var pathErr *os.PathError
					require.ErrorAs(t, err, &pathErr)
					require.Nil(t, lib)
					return
				}
				require.NoError(t, err)
				require.Equal(t, gate && mode == "populated", lib.IsVfioEnabled())
			})
		}
	}
}

// Embed the interfaces so unexpected hardware calls fail in these CPU-only tests.
type emptyVfioTestNVML struct{ nvml.Interface }

func (emptyVfioTestNVML) InitWithFlags(uint32) nvml.Return              { return nvml.SUCCESS }
func (emptyVfioTestNVML) Init() nvml.Return                             { return nvml.SUCCESS }
func (emptyVfioTestNVML) SystemGetDriverVersion() (string, nvml.Return) { return "550.0", nvml.SUCCESS }
func (emptyVfioTestNVML) Shutdown() nvml.Return                         { return nvml.SUCCESS }

type emptyVfioTestDevices struct{ nvdev.Interface }

func (emptyVfioTestDevices) VisitDevices(func(int, nvdev.Device) error) error { return nil }

func TestDeviceStateVfioCapability(t *testing.T) {
	for _, gate := range []bool{false, true} {
		for _, capable := range []bool{false, true} {
			t.Run(fmt.Sprintf("gate=%t/capable=%t", gate, capable), func(t *testing.T) {
				setVfioTestFeatureGate(t, featuregates.PassthroughSupport, gate)
				setVfioTestFeatureGate(t, featuregates.DynamicMIG, false)
				pci := &nvpci.InterfaceMock{GetGPUsFunc: func() ([]*nvpci.NvidiaPCIDevice, error) { return nil, nil }}
				lib := &deviceLib{vfioEnabled: capable, nvmllib: emptyVfioTestNVML{}, Interface: emptyVfioTestDevices{}, nvpci: pci}
				perGPUAllocatable, err := lib.enumerateAllPossibleDevices(nil)
				require.NoError(t, err)
				require.Equal(t, capable, lib.IsVfioEnabled())
				if gate && capable {
					require.Len(t, pci.GetGPUsCalls(), 1)
				} else {
					require.Empty(t, pci.GetGPUsCalls())
					require.Empty(t, perGPUAllocatable.GetAllDevices().GetVfioDevices())
					state := &DeviceState{nvdevlib: lib, perGPUAllocatable: perGPUAllocatable}
					result, err := state.applyConfig(context.Background(), configapi.DefaultVfioDeviceConfig(), nil, nil, nil)
					require.ErrorContains(t, err, "VFIO is unavailable on this node")
					require.Nil(t, result)
				}
			})
		}
	}
}

func TestEnumerateAllPossibleDevicesDriverConfig(t *testing.T) {
	tests := map[string]struct {
		driverConfig *DriverConfig
		wantProbe    bool
	}{
		"no profile probes VFIO": {
			wantProbe: true,
		},
		"profile without vfio skips VFIO probing": {
			driverConfig: &DriverConfig{Resources: pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised}},
		},
		"profile with vfio probes VFIO": {
			driverConfig: &DriverConfig{Resources: pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised, Vfio: vfioAdvertised}},
			wantProbe:    true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			setVfioTestFeatureGate(t, featuregates.PassthroughSupport, true)
			setVfioTestFeatureGate(t, featuregates.DynamicMIG, false)
			pci := &nvpci.InterfaceMock{GetGPUsFunc: func() ([]*nvpci.NvidiaPCIDevice, error) { return nil, nil }}
			lib := &deviceLib{vfioEnabled: true, nvmllib: emptyVfioTestNVML{}, Interface: emptyVfioTestDevices{}, nvpci: pci}

			_, err := lib.enumerateAllPossibleDevices(tc.driverConfig)

			require.NoError(t, err)
			if tc.wantProbe {
				require.Len(t, pci.GetGPUsCalls(), 1)
			} else {
				require.Empty(t, pci.GetGPUsCalls())
			}
		})
	}
}

// staticMigTestNVML fails every device handle lookup, so static MIG discovery
// on a GPU with MIG mode enabled fails.
type staticMigTestNVML struct {
	emptyVfioTestNVML
	handleLookups *int
}

func (staticMigTestNVML) SystemGetCudaDriverVersion() (int, nvml.Return) { return 12000, nvml.SUCCESS }
func (n staticMigTestNVML) DeviceGetHandleByUUID(string) (nvml.Device, nvml.Return) {
	*n.handleLookups++
	return nil, nvml.ERROR_UNKNOWN
}

type staticMigTestGPU struct {
	nvdev.Device
	migEnabled bool
}

func (staticMigTestGPU) GetMinorNumber() (int, nvml.Return) { return 0, nvml.SUCCESS }
func (staticMigTestGPU) GetUUID() (string, nvml.Return)     { return "GPU-0000", nvml.SUCCESS }
func (staticMigTestGPU) IsMigCapable() (bool, error)        { return true, nil }
func (d staticMigTestGPU) IsMigEnabled() (bool, error)      { return d.migEnabled, nil }
func (staticMigTestGPU) GetMemoryInfo() (nvml.Memory, nvml.Return) {
	return nvml.Memory{}, nvml.SUCCESS
}
func (staticMigTestGPU) GetName() (string, nvml.Return)           { return "NVIDIA Test GPU", nvml.SUCCESS }
func (staticMigTestGPU) GetArchitectureAsString() (string, error) { return "Ampere", nil }
func (staticMigTestGPU) GetBrandAsString() (string, error)        { return "Test", nil }
func (staticMigTestGPU) GetCudaComputeCapabilityAsString() (string, error) {
	return "8.0", nil
}
func (staticMigTestGPU) GetPCIBusID() (string, error)               { return "0000:00:00.0", nil }
func (staticMigTestGPU) GetAddressingModeAsString() (string, error) { return "", nil }
func (staticMigTestGPU) GetGpuInstanceProfileInfo(int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
	return nvml.GpuInstanceProfileInfo{}, nvml.ERROR_NOT_SUPPORTED
}
func (staticMigTestGPU) GetVirtualizationMode() (nvml.GpuVirtualizationMode, nvml.Return) {
	return nvml.GPU_VIRTUALIZATION_MODE_NONE, nvml.SUCCESS
}
func (staticMigTestGPU) GetArchitecture() (nvml.DeviceArchitecture, nvml.Return) {
	return nvml.DEVICE_ARCH_AMPERE, nvml.SUCCESS
}
func (staticMigTestGPU) VisitMigProfiles(func(nvdev.MigProfile) error) error { return nil }

type staticMigTestDevices struct {
	nvdev.Interface
	gpu nvdev.Device
}

func (d staticMigTestDevices) VisitDevices(visit func(int, nvdev.Device) error) error {
	return visit(0, d.gpu)
}

func TestEnumerateStaticMigDiscoveryDriverConfig(t *testing.T) {
	fullGpuOnly := &DriverConfig{Resources: pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised, Mig: noMigAdvertised}}
	tests := map[string]struct {
		driverConfig *DriverConfig
		dynamicMIG   bool
		migEnabled   bool
		wantDiscover bool
		wantDynamic  bool
		wantFullGPU  bool
		wantVfioGPU  bool
	}{
		"explicit static config with DynamicMIG enabled uses static discovery": {
			driverConfig: &DriverConfig{Resources: pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised, Mig: staticMigAdvertised}},
			dynamicMIG:   true,
			migEnabled:   true,
			wantDiscover: true,
		},
		"explicit dynamic config with DynamicMIG disabled uses dynamic discovery": {
			driverConfig: &DriverConfig{Resources: pluginconfigapi.GpuResourceConfig{Mig: dynamicMigAdvertised}},
			migEnabled:   true,
			wantDynamic:  true,
		},
		"no config with DynamicMIG enabled uses dynamic discovery": {
			dynamicMIG:  true,
			migEnabled:  true,
			wantDynamic: true,
		},
		"full-GPU-only config skips discovery on a MIG-enabled GPU": {
			driverConfig: fullGpuOnly,
			migEnabled:   true,
		},
		"full-GPU-only config publishes a GPU without MIG mode": {
			driverConfig: fullGpuOnly,
			wantFullGPU:  true,
		},
		"static MIG config discovers MIG devices": {
			driverConfig: &DriverConfig{Resources: pluginconfigapi.GpuResourceConfig{Mig: staticMigAdvertised}},
			migEnabled:   true,
			wantDiscover: true,
		},
		"VFIO config discovers MIG devices to decide passthrough eligibility": {
			driverConfig: &DriverConfig{Resources: pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised, Mig: noMigAdvertised, Vfio: vfioAdvertised}},
			migEnabled:   true,
			wantDiscover: true,
		},
		"VFIO config marks a GPU without MIG devices as passthrough-eligible": {
			driverConfig: &DriverConfig{Resources: pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised, Mig: noMigAdvertised, Vfio: vfioAdvertised}},
			wantFullGPU:  true,
			wantVfioGPU:  true,
		},
		"no config discovers MIG devices": {
			migEnabled:   true,
			wantDiscover: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			setVfioTestFeatureGate(t, featuregates.PassthroughSupport, !tc.dynamicMIG)
			setVfioTestFeatureGate(t, featuregates.DynamicMIG, tc.dynamicMIG)
			setVfioTestFeatureGate(t, featuregates.FabricManagerPartitioning, false)
			var handleLookups int
			lib := &deviceLib{
				// As in NewDeviceState, the effective mode selects the implementation.
				dynamicMIG:        tc.driverConfig.dynamicMIG(),
				Interface:         staticMigTestDevices{gpu: staticMigTestGPU{migEnabled: tc.migEnabled}},
				nvmllib:           staticMigTestNVML{handleLookups: &handleLookups},
				nvpci:             &nvpci.InterfaceMock{GetGPUsFunc: func() ([]*nvpci.NvidiaPCIDevice, error) { return nil, nil }},
				vfioEnabled:       true,
				gpuInfosByUUID:    make(map[string]*GpuInfo),
				gpuUUIDbyPCIBusID: make(map[PCIBusID]string),
			}

			perGPUAllocatable, err := lib.enumerateAllPossibleDevices(tc.driverConfig)

			if tc.wantDynamic {
				// The dynamic path warms the handle cache best-effort and never
				// runs static MIG discovery, which would fail here.
				require.NoError(t, err)
				require.Equal(t, 1, handleLookups)
				require.Empty(t, perGPUAllocatable.GetAllDevices(), "an Ampere GPU in MIG mode publishes only MIG profiles")
				return
			}
			if tc.wantDiscover {
				require.ErrorContains(t, err, "error discovering MIG devices")
				require.Equal(t, 1, handleLookups)
				return
			}
			require.NoError(t, err)
			require.Zero(t, handleLookups)
			if tc.wantFullGPU {
				require.NotNil(t, perGPUAllocatable.GetAllocatableDevice("gpu-0"))
				require.Equal(t, tc.wantVfioGPU, lib.gpuInfosByUUID["GPU-0000"].vfioEnabled)
			} else {
				require.Empty(t, perGPUAllocatable.GetAllDevices())
			}
		})
	}
}

func TestVfioUnavailableResourceGeneration(t *testing.T) {
	for _, gate := range []bool{false, true} {
		for _, capable := range []bool{false, true} {
			if gate && capable {
				continue
			}
			for _, split := range []bool{false, true} {
				t.Run(fmt.Sprintf("gate=%t/capable=%t/split=%t", gate, capable, split), func(t *testing.T) {
					setVfioTestFeatureGate(t, featuregates.PassthroughSupport, gate)
					setVfioTestFeatureGate(t, featuregates.DynamicMIG, true)
					gpu := &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-0000", productName: "NVIDIA Test GPU", brand: "Test", architecture: "Test", cudaComputeCapability: "8.0", driverVersion: "550.0", cudaDriverVersion: "12.0", pciBusID: "0000:00:00.0", vfioEnabled: true}}
					state := &DeviceState{nvdevlib: &deviceLib{vfioEnabled: capable}, perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{gpu.Gpu.pciBusID: {gpu.CanonicalName(): gpu}}}}
					// GPU-local eligibility must not override the feature gate or node capability.
					require.NoError(t, state.discoverSiblingAllocatables(gpu))
					require.Empty(t, state.perGPUAllocatable.GetAllDevices().GetVfioDevices())
					resources := (&driver{state: state, useSplitResourceSlices: split}).GenerateDriverResources("test-node")
					slices := resources.Pools["test-node"].Slices
					expectedSlices := 1
					if split {
						expectedSlices = 2
					}
					require.Len(t, slices, expectedSlices)
					var devices []resourceapi.Device
					for _, slice := range slices {
						devices = append(devices, slice.Devices...)
					}
					require.Len(t, devices, 1)
					require.Equal(t, GpuDeviceType, *devices[0].Attributes["type"].StringValue)
				})
			}
		}
	}
}

func setVfioTestFeatureGate(t *testing.T, gate featuregate.Feature, enabled bool) {
	t.Helper()
	previous := featuregates.Enabled(gate)
	t.Cleanup(func() {
		require.NoError(t, featuregates.FeatureGates().SetFromMap(map[string]bool{string(gate): previous}))
	})
	require.NoError(t, featuregates.FeatureGates().SetFromMap(map[string]bool{string(gate): enabled}))
}
