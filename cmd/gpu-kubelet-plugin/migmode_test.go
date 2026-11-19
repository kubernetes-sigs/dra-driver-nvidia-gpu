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
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"

	pluginconfigapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/config/v1alpha1"
	configapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/v1beta1"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
)

// migModeCases cover an explicit mode that disagrees with the DynamicMIG gate
// in both directions, and the gate-derived default.
var migModeCases = map[string]struct {
	driverConfig *DriverConfig
	dynamicMIG   bool
	wantDynamic  bool
}{
	"explicit static with DynamicMIG on": {
		driverConfig: migModeDriverConfig(pluginconfigapi.MigModeStatic),
		dynamicMIG:   true,
	},
	"explicit dynamic with DynamicMIG off": {
		driverConfig: migModeDriverConfig(pluginconfigapi.MigModeDynamic),
		wantDynamic:  true,
	},
	"explicit none with DynamicMIG on": {
		driverConfig: migModeDriverConfig(pluginconfigapi.MigModeNone),
		dynamicMIG:   true,
	},
	"unset mode with DynamicMIG on": {
		dynamicMIG:  true,
		wantDynamic: true,
	},
	"unset mode with DynamicMIG off": {},
}

func setMigModeTestGates(t *testing.T, dynamicMIG bool) {
	t.Helper()
	setVfioTestFeatureGate(t, featuregates.DynamicMIG, dynamicMIG)
	setVfioTestFeatureGate(t, featuregates.PassthroughSupport, false)
	setVfioTestFeatureGate(t, featuregates.MPSSupport, false)
	setVfioTestFeatureGate(t, featuregates.TimeSlicingSettings, false)
	setVfioTestFeatureGate(t, featuregates.FabricManagerPartitioning, false)
	setVfioTestFeatureGate(t, featuregates.ConsumableShares, false)
}

// Unprepare of a checkpointed MIG device after a plugin restart destroys it
// only in dynamic MIG mode. In static mode the device belongs to the admin and
// must survive, even when the DynamicMIG gate is on.
func TestUnprepareMigTeardownFollowsEffectiveMode(t *testing.T) {
	for name, tc := range migModeCases {
		t.Run(name, func(t *testing.T) {
			setMigModeTestGates(t, tc.dynamicMIG)
			var events []string
			gpu := &fakeNVMLGPU{gi: &fakeNVMLGpuInstance{ci: &fakeNVMLComputeInstance{events: &events}, events: &events}, events: &events}
			parent := &GpuInfo{UUID: "GPU-1", minor: 1}
			config := &Config{driverConfig: tc.driverConfig}
			state := &DeviceState{
				config: config,
				nvdevlib: &deviceLib{
					dynamicMIG:      config.driverConfig.dynamicMIG(),
					nvmllib:         &mockNVMLLibrary{},
					devhandleByUUID: map[string]nvml.Device{parent.UUID: gpu},
					gpuInfosByUUID:  map[string]*GpuInfo{parent.UUID: parent},
				},
				perGPUAllocatable: newPerGPU(),
			}
			devices := PreparedDevices{{Devices: PreparedDeviceList{{Mig: &PreparedMigDevice{
				Concrete: &MigLiveTuple{ParentUUID: parent.UUID, GIID: 3, CIID: 4, MigUUID: "MIG-1"},
				Device:   &CheckpointedDevice{DeviceName: "gpu-1-mig-1g5gb-19-2"},
			}}}}}
			checkpoint := &Checkpoint{V2: &CheckpointV2{PreparedClaims: PreparedClaimsByUID{}}}

			_, err := state.unprepareDevices(context.Background(), "claim-uid", devices, checkpoint)
			require.NoError(t, err)
			if tc.wantDynamic {
				require.Equal(t, []string{"destroy-ci", "destroy-gi", "set-mig-mode"}, events)
			} else {
				require.Empty(t, events, "a static MIG device must not be destroyed")
			}
		})
	}
}

// Rolling back a partially prepared claim, as on retried Prepare or stale-claim
// cleanup after a restart, tears down MIG devices only in dynamic MIG mode.
func TestPartialUnprepareMigRollbackFollowsEffectiveMode(t *testing.T) {
	for name, tc := range migModeCases {
		t.Run(name, func(t *testing.T) {
			setMigModeTestGates(t, tc.dynamicMIG)
			parent := &GpuInfo{UUID: "GPU-0", minor: 0, pciBusID: "0000:01:00.0"}
			const deviceName = "gpu-0-mig-1g10gb-19-0"
			nvmllib := &mockNVMLLibrary{
				deviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) {
					return &fakeNVMLGPU{migDevice: &fakeNVMLMigDevice{giID: 3}, gi: &fakeNVMLGpuInstance{info: nvml.GpuInstanceInfo{Id: 3, ProfileId: 9, Placement: nvml.GpuInstancePlacement{Start: 4, Size: 3}}}}, nvml.SUCCESS
				},
			}
			config := &Config{driverConfig: tc.driverConfig}
			state := &DeviceState{
				config: config,
				nvdevlib: &deviceLib{
					dynamicMIG:        config.driverConfig.dynamicMIG(),
					nvmllib:           nvmllib,
					gpuInfosByUUID:    map[string]*GpuInfo{parent.UUID: parent},
					gpuUUIDbyPCIBusID: map[PCIBusID]string{parent.pciBusID: parent.UUID},
					devhandleByUUID:   map[string]nvml.Device{},
				},
				perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
					parent.pciBusID: {deviceName: {MigDynamic: &MigSpec{Parent: parent}}},
				}},
			}
			pc := PreparedClaim{
				CheckpointState: ClaimCheckpointStatePrepareStarted,
				Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{
					Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{
						{Driver: DriverName, Device: deviceName},
					}},
				}},
			}
			checkpoint := &Checkpoint{V2: &CheckpointV2{PreparedClaims: PreparedClaimsByUID{"claim-uid": pc}}}

			require.NoError(t, state.unpreparePartiallyPreparedClaim(context.Background(), "claim-uid", pc, checkpoint))
			if tc.wantDynamic {
				require.Equal(t, 1, nvmllib.deviceGetHandleByUUIDCalls, "dynamic MIG rollback must reach MIG teardown")
			} else {
				require.Zero(t, nvmllib.deviceGetHandleByUUIDCalls, "MIG rollback must not run outside dynamic MIG mode")
			}
		})
	}
}

// MIG health events resolve against the inventory of the node's effective
// mode, not the DynamicMIG gate.
func TestHealthEventResolutionFollowsEffectiveMode(t *testing.T) {
	setMigModeTestGates(t, true)
	parent := &GpuInfo{UUID: "GPU-parent-1", minor: 0, pciBusID: "0000:01:00.0"}
	staticMIG := &AllocatableDevice{MigStatic: &MigDeviceInfo{ParentUUID: parent.UUID, GIID: 2, CIID: 3, parent: parent}}
	monitor := &nvmlDeviceHealthMonitor{
		dynamicMIG: migModeDriverConfig(pluginconfigapi.MigModeStatic).dynamicMIG(),
		perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
			parent.pciBusID: {"static": staticMIG},
		}},
		gpuInfosByUUID: map[string]*GpuInfo{parent.UUID: parent},
	}

	got, err := monitor.resolveDeviceByEventAddress(parent.UUID, nil, 2, 3)
	require.NoError(t, err)
	require.Equal(t, staticMIG, got)
}

func TestMpsRejectedOnlyOnDynamicMIGNodes(t *testing.T) {
	setMigModeTestGates(t, false)
	setVfioTestFeatureGate(t, featuregates.MPSSupport, true)
	state := &DeviceState{
		config:            &Config{driverConfig: migModeDriverConfig(pluginconfigapi.MigModeDynamic)},
		perGPUAllocatable: newPerGPU(),
	}
	mps := &configapi.GpuSharing{Strategy: configapi.MpsStrategy}

	_, err := state.applySharingConfig(context.Background(), mps, &resourceapi.ResourceClaim{}, nil, nil)
	require.ErrorContains(t, err, "MPS is not yet supported on nodes that use dynamic MIG")
}
