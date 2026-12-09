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
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilcache "k8s.io/apimachinery/pkg/util/cache"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/component-base/featuregate"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/mount-utils"
	"k8s.io/utils/ptr"

	configapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/v1beta1"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/fabricmanager"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
	pkgflags "sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flags"
)

func TestPreparePreservesClaimIdentity(t *testing.T) {
	state := newCleanupTestDeviceState(t, &Checkpoint{V3: &CheckpointV3{}})
	state.config = &Config{flags: &Flags{nodeName: "node"}}
	state.nvdevlib = &deviceLib{}
	state.localIPCManager = NewLocalIPCManager(t.TempDir(), mount.NewFakeMounter(nil))
	state.perGPUAllocatable = &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
		"0000:01:00.0": {"gpu-0": {Gpu: &GpuInfo{UUID: "GPU-test"}}},
	}}
	cache := utilcache.NewExpiring()
	cache.Set("commonEdits", containerEdits(), time.Minute)
	cache.Set("GPU-test", deviceSpecs("/dev/nvidia0"), time.Minute)
	state.cdi = &CDIHandler{cdiRoot: t.TempDir(), driverRoot: "/", targetDriverRoot: "/", specCache: cache}
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "namespace", UID: "claim-uid"},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{
				Results: []resourceapi.DeviceRequestAllocationResult{{Request: "gpu", Driver: DriverName, Pool: "node", Device: "gpu-0"}},
			}},
		},
	}

	// Cached CDI edits exercise the complete state transition without GPU hardware.
	for range 2 {
		_, err := state.Prepare(t.Context(), claim)
		require.NoError(t, err)
		cp, err := state.getDeviceCheckpoint(t.Context())
		require.NoError(t, err)
		prepared := cp.V3.PreparedClaims[string(claim.UID)]
		require.Equal(t, ClaimCheckpointStatePrepareCompleted, prepared.CheckpointState)
		require.Equal(t, claim.Name, prepared.Name)
		require.Equal(t, claim.Namespace, prepared.Namespace)
	}
}

func TestValidateNoOverlappingPreparedDevices(t *testing.T) {
	perGPU := &PerGPUAllocatableDevices{
		allocatablesMap: map[PCIBusID]AllocatableDevices{
			"0000:00:00.0": {
				"gpu-0":  &AllocatableDevice{Gpu: &GpuInfo{index: 0, minor: 0}},
				"vfio-0": &AllocatableDevice{Vfio: &VfioDeviceInfo{index: 0}},
			},
		},
	}

	checkpoint := &Checkpoint{
		V3: &CheckpointV3{
			PreparedClaims: PreparedClaimsByUID{
				"claim-1": {
					CheckpointState: ClaimCheckpointStatePrepareCompleted,
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: DriverName, Device: "gpu-0"},
									{Driver: DriverName, Device: "vfio-0"},
								},
							},
						},
					},
				},
			},
		},
	}

	tests := []struct {
		name                 string
		featureGate          bool
		consumableSharesFlag string
		requestDevice        string
		expectErr            bool
	}{
		{
			name:                 "gpu overlap rejected when consumable shares disabled",
			featureGate:          false,
			consumableSharesFlag: "disabled",
			requestDevice:        "gpu-0",
			expectErr:            true,
		},
		{
			name:                 "gpu overlap allowed when consumable shares enabled and matching configs",
			featureGate:          true,
			consumableSharesFlag: "unlimited",
			requestDevice:        "gpu-0",
			expectErr:            false,
		},
		{
			name:                 "vfio overlap rejected even when consumable shares enabled",
			featureGate:          true,
			consumableSharesFlag: "unlimited",
			requestDevice:        "vfio-0",
			expectErr:            true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, featuregates.FeatureGates().SetFromMap(map[string]bool{
				string(featuregates.ConsumableShares): tc.featureGate,
			}))

			state := &DeviceState{
				config: &Config{
					flags: &Flags{
						consumableShares: tc.consumableSharesFlag,
					},
				},
				perGPUAllocatable: perGPU,
			}

			incomingClaim := &resourceapi.ResourceClaim{
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{
								{Driver: DriverName, Device: tc.requestDevice},
							},
						},
					},
				},
			}

			err := state.validateNoOverlappingPreparedDevices(checkpoint, incomingClaim)
			if tc.expectErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateNoOverlappingPreparedDevicesDeviceTypes(t *testing.T) {
	parent := &GpuInfo{index: 0, minor: 0, pciBusID: "0000:01:00.0"}
	otherParent := &GpuInfo{index: 1, minor: 1, pciBusID: "0000:02:00.0"}
	state := &DeviceState{
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				parent.pciBusID: {
					"gpu-0":         {Gpu: parent},
					"vfio-0":        {Vfio: &VfioDeviceInfo{PciBusID: parent.pciBusID}},
					"mig-dynamic-0": {MigDynamic: &MigSpec{Parent: parent}},
					"mig-dynamic-1": {MigDynamic: &MigSpec{Parent: parent}},
					"mig-static-0":  {MigStatic: &MigDeviceInfo{parent: parent}},
					"mig-static-1":  {MigStatic: &MigDeviceInfo{parent: parent}},
				},
				otherParent.pciBusID: {
					"gpu-1":  {Gpu: otherParent},
					"vfio-1": {Vfio: &VfioDeviceInfo{PciBusID: otherParent.pciBusID}},
				},
			},
		},
	}

	for name, tc := range map[string]struct {
		requestedDevice string
		preparedDevice  string
		prepareStarted  bool
		sameClaim       bool
		requestedAdmin  bool
		preparedAdmin   bool
		preparedDriver  string
		wantConflict    bool
	}{
		"GPU conflicts with prepared VFIO": {
			requestedDevice: "gpu-0", preparedDevice: "vfio-0", wantConflict: true,
		},
		"VFIO conflicts with prepared GPU": {
			requestedDevice: "vfio-0", preparedDevice: "gpu-0", wantConflict: true,
		},
		"GPU conflicts with prepared dynamic MIG": {
			requestedDevice: "gpu-0", preparedDevice: "mig-dynamic-0", wantConflict: true,
		},
		"dynamic MIG conflicts with prepared GPU": {
			requestedDevice: "mig-dynamic-0", preparedDevice: "gpu-0", wantConflict: true,
		},
		"GPU conflicts with prepared static MIG": {
			requestedDevice: "gpu-0", preparedDevice: "mig-static-0", wantConflict: true,
		},
		"static MIG conflicts with prepared GPU": {
			requestedDevice: "mig-static-0", preparedDevice: "gpu-0", wantConflict: true,
		},
		"GPU and VFIO on separate GPUs are allowed": {
			requestedDevice: "gpu-0", preparedDevice: "vfio-1",
		},
		"VFIO and GPU on separate GPUs are allowed": {
			requestedDevice: "vfio-0", preparedDevice: "gpu-1",
		},
		"distinct dynamic MIG devices on the same GPU are allowed": {
			requestedDevice: "mig-dynamic-0", preparedDevice: "mig-dynamic-1",
		},
		"distinct static MIG devices on the same GPU are allowed": {
			requestedDevice: "mig-static-0", preparedDevice: "mig-static-1",
		},
		"incomplete prepare is ignored": {
			requestedDevice: "vfio-0", preparedDevice: "gpu-0", prepareStarted: true,
		},
		"current claim is ignored": {
			requestedDevice: "vfio-0", preparedDevice: "gpu-0", sameClaim: true,
		},
		"requested GPU admin access is ignored": {
			requestedDevice: "gpu-0", preparedDevice: "vfio-0", requestedAdmin: true,
		},
		"prepared GPU admin access is ignored": {
			requestedDevice: "vfio-0", preparedDevice: "gpu-0", preparedAdmin: true,
		},
		"allocation for another driver is ignored": {
			requestedDevice: "vfio-0", preparedDevice: "gpu-0", preparedDriver: "other.driver.com",
		},
	} {
		t.Run(name, func(t *testing.T) {
			preparedDriver := DriverName
			if tc.preparedDriver != "" {
				preparedDriver = tc.preparedDriver
			}
			prepared := PreparedClaim{
				CheckpointState: ClaimCheckpointStatePrepareCompleted,
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{
								{Driver: preparedDriver, Device: tc.preparedDevice, AdminAccess: ptr.To(tc.preparedAdmin)},
							},
						},
					},
				},
			}
			if tc.prepareStarted {
				prepared.CheckpointState = ClaimCheckpointStatePrepareStarted
			}
			checkpoint := &Checkpoint{V3: &CheckpointV3{
				PreparedClaims: PreparedClaimsByUID{"existing-claim": prepared},
			}}
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{UID: "incoming-claim"},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{
								{Driver: DriverName, Device: tc.requestedDevice, AdminAccess: ptr.To(tc.requestedAdmin)},
							},
						},
					},
				},
			}
			if tc.sameClaim {
				claim.UID = "existing-claim"
			}

			err := state.validateNoOverlappingPreparedDevices(checkpoint, claim)
			if tc.wantConflict {
				require.EqualError(t, err, fmt.Sprintf(
					"requested device %s has conflicting configuration with device %s in already prepared claim existing-claim",
					tc.requestedDevice, tc.preparedDevice,
				))
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestGetAllocatableDevicesForClaim(t *testing.T) {
	gpu0 := &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-0000", index: 0, minor: 0}}
	vfio1 := &AllocatableDevice{Vfio: &VfioDeviceInfo{UUID: "VFIO-0001", index: 1}}
	mig2 := &AllocatableDevice{MigDynamic: &MigSpec{Parent: &GpuInfo{UUID: "GPU-0002", index: 2, minor: 2}}}
	claimStatus := func(results ...resourceapi.DeviceRequestAllocationResult) resourceapi.ResourceClaimStatus {
		return resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{Results: results},
			},
		}
	}
	state := &DeviceState{
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				"0000:00:00.0": {
					"gpu-0": gpu0,
				},
				"0000:00:01.0": {
					"vfio-1": vfio1,
				},
				"0000:00:02.0": {
					"gpu-2-mig-1g5gb-0-0": mig2,
				},
			},
		},
	}

	tests := []struct {
		name   string
		status resourceapi.ResourceClaimStatus
		want   AllocatableDevices
	}{
		{
			name:   "nil allocation",
			status: resourceapi.ResourceClaimStatus{},
			want:   AllocatableDevices{},
		},
		{
			name:   "empty allocation results",
			status: claimStatus(),
			want:   AllocatableDevices{},
		},
		{
			name: "returns GPU device",
			status: claimStatus(
				resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Device: "gpu-0"},
			),
			want: AllocatableDevices{
				"gpu-0": gpu0,
			},
		},
		{
			name: "returns VFIO device",
			status: claimStatus(
				resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Device: "vfio-1"},
			),
			want: AllocatableDevices{
				"vfio-1": vfio1,
			},
		},
		{
			name: "returns MIG device",
			status: claimStatus(
				resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Device: "gpu-2-mig-1g5gb-0-0"},
			),
			want: AllocatableDevices{
				"gpu-2-mig-1g5gb-0-0": mig2,
			},
		},
		{
			name: "ignores devices from other drivers",
			status: claimStatus(
				resourceapi.DeviceRequestAllocationResult{Driver: "other.example.com", Device: "gpu-0"},
			),
			want: AllocatableDevices{},
		},
		{
			name: "skips missing allocatable devices",
			status: claimStatus(
				resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Device: "missing"},
				resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Device: "gpu-0"},
			),
			want: AllocatableDevices{
				"gpu-0": gpu0,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pc := PreparedClaim{Status: tc.status}

			got := state.getAllocatableDevicesForClaim("claim-uid", pc)

			require.NotNil(t, got)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestApplySharingConfigMpsDisallowedWithConsumableShares(t *testing.T) {
	perGPU := &PerGPUAllocatableDevices{
		allocatablesMap: map[PCIBusID]AllocatableDevices{
			"0000:00:00.0": {
				"gpu-0": &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-0000", index: 0, minor: 0, cudaComputeCapability: "8.0"}},
				"gpu-1": &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-0001", index: 1, minor: 1, cudaComputeCapability: "8.0"}},
			},
		},
	}

	config := &configapi.GpuSharing{
		Strategy:  configapi.MpsStrategy,
		MpsConfig: &configapi.MpsConfig{},
	}

	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: "test-claim-uid"},
	}

	results := []*resourceapi.DeviceRequestAllocationResult{
		{Request: "req-0", Device: "gpu-0"},
		{Request: "req-1", Device: "gpu-1"},
	}

	t.Run("disallowed when consumable shares enabled", func(t *testing.T) {
		require.NoError(t, featuregates.FeatureGates().SetFromMap(map[string]bool{
			string(featuregates.MPSSupport):       true,
			string(featuregates.ConsumableShares): true,
		}))

		state := &DeviceState{
			config: &Config{
				flags: &Flags{
					consumableShares: "unlimited",
				},
			},
			perGPUAllocatable: perGPU,
		}

		_, err := state.applySharingConfig(context.Background(), config, claim, results, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "MPS sharing is not supported when consumable shares is enabled")
	})

	t.Run("allowed when consumable shares disabled", func(t *testing.T) {
		require.NoError(t, featuregates.FeatureGates().SetFromMap(map[string]bool{
			string(featuregates.MPSSupport):       true,
			string(featuregates.ConsumableShares): false,
		}))

		cfg := &Config{
			flags: &Flags{
				nodeName:         "node-a",
				namespace:        "default",
				consumableShares: "disabled",
			},
		}
		state := &DeviceState{
			config:            cfg,
			mpsManager:        NewMpsManager(cfg, nil, "/", "/templates/mps-control-daemon.tmpl.yaml"),
			perGPUAllocatable: perGPU,
		}

		// Verify that applySharingConfig passes the consumable shares check (and reaches MPS daemon start)
		defer func() {
			r := recover()
			// Panic happens on uninitialized clientset inside Start(), which proves it passed consumable shares check
			if r == nil {
				t.Log("applySharingConfig completed without panic")
			}
		}()

		_, err := state.applySharingConfig(context.Background(), config, claim, results, nil)
		if err != nil {
			require.NotContains(t, err.Error(), "MPS sharing is not supported when consumable shares is enabled")
		}
	})
}

func TestValidateMpsClaim(t *testing.T) {
	perGPU := &PerGPUAllocatableDevices{
		allocatablesMap: map[PCIBusID]AllocatableDevices{
			"0000:00:00.0": {
				"gpu-0": &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-0000", index: 0, minor: 0}},
			},
			"0000:00:01.0": {
				"gpu-1": &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-0001", index: 1, minor: 1}},
			},
			"0000:00:02.0": {
				"gpu-2-mig-dynamic-0": &AllocatableDevice{MigDynamic: &MigSpec{Parent: &GpuInfo{UUID: "GPU-0002", index: 2, minor: 2}}},
				"gpu-2-mig-dynamic-1": &AllocatableDevice{MigDynamic: &MigSpec{Parent: &GpuInfo{UUID: "GPU-0002", index: 2, minor: 2}}},
			},
			"0000:00:03.0": {
				"gpu-3-mig-static-0": &AllocatableDevice{MigStatic: &MigDeviceInfo{UUID: "MIG-0003-0"}},
				"gpu-3-mig-static-1": &AllocatableDevice{MigStatic: &MigDeviceInfo{UUID: "MIG-0003-1"}},
			},
		},
	}
	state := &DeviceState{perGPUAllocatable: perGPU}

	sharing := func(kind, strategy string, requests ...string) resourceapi.DeviceAllocationConfiguration {
		return resourceapi.DeviceAllocationConfiguration{
			Source:   resourceapi.AllocationConfigSourceClaim,
			Requests: requests,
			DeviceConfiguration: resourceapi.DeviceConfiguration{
				Opaque: &resourceapi.OpaqueDeviceConfiguration{
					Driver: DriverName,
					Parameters: runtime.RawExtension{Raw: []byte(fmt.Sprintf(`{
						"apiVersion": "resource.nvidia.com/v1beta1",
						"kind": %q,
						"sharing": {"strategy": %q}
					}`, kind, strategy))},
				},
			},
		}
	}
	gpuMps := func(requests ...string) resourceapi.DeviceAllocationConfiguration {
		return sharing(configapi.GpuConfigKind, string(configapi.MpsStrategy), requests...)
	}
	gpuTimeSlicing := func(requests ...string) resourceapi.DeviceAllocationConfiguration {
		return sharing(configapi.GpuConfigKind, string(configapi.TimeSlicingStrategy), requests...)
	}
	migMps := func(requests ...string) resourceapi.DeviceAllocationConfiguration {
		return sharing(configapi.MigDeviceConfigKind, string(configapi.MpsStrategy), requests...)
	}
	result := func(request, device string) resourceapi.DeviceRequestAllocationResult {
		return resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Pool: "node", Request: request, Device: device}
	}
	adminResult := func(request, device string) resourceapi.DeviceRequestAllocationResult {
		r := result(request, device)
		r.AdminAccess = ptr.To(true)
		return r
	}

	tests := map[string]struct {
		configs       []resourceapi.DeviceAllocationConfiguration
		results       []resourceapi.DeviceRequestAllocationResult
		expectedError string
	}{
		"MIG devices without MPS": {
			results: []resourceapi.DeviceRequestAllocationResult{
				result("dyn", "gpu-2-mig-dynamic-0"),
				result("static", "gpu-3-mig-static-0"),
			},
		},
		"MPS on full GPU": {
			configs: []resourceapi.DeviceAllocationConfiguration{gpuMps("gpu")},
			results: []resourceapi.DeviceRequestAllocationResult{result("gpu", "gpu-0")},
		},
		"MPS on full GPU with another full GPU": {
			configs: []resourceapi.DeviceAllocationConfiguration{gpuMps("mps")},
			results: []resourceapi.DeviceRequestAllocationResult{
				result("mps", "gpu-0"),
				result("plain", "gpu-1"),
			},
			expectedError: "a claim with MPS sharing cannot contain devices that its MPS daemon does not serve (MPS requests: [mps], other requests: [plain])",
		},
		"MPS on full GPU with time-sliced full GPU": {
			configs: []resourceapi.DeviceAllocationConfiguration{gpuMps("mps"), gpuTimeSlicing("ts")},
			results: []resourceapi.DeviceRequestAllocationResult{
				result("mps", "gpu-0"),
				result("ts", "gpu-1"),
			},
			expectedError: "a claim with MPS sharing cannot contain devices that its MPS daemon does not serve (MPS requests: [mps], other requests: [ts])",
		},
		"MPS on full GPU with admin access to another full GPU": {
			configs: []resourceapi.DeviceAllocationConfiguration{gpuMps("mps")},
			results: []resourceapi.DeviceRequestAllocationResult{
				result("mps", "gpu-0"),
				adminResult("admin", "gpu-1"),
			},
		},
		"MPS on full GPUs in two groups": {
			configs: []resourceapi.DeviceAllocationConfiguration{gpuMps("gpu-a"), gpuMps("gpu-b")},
			results: []resourceapi.DeviceRequestAllocationResult{
				result("gpu-a", "gpu-0"),
				result("gpu-b", "gpu-1"),
			},
		},
		"MPS on static MIG devices in one group": {
			configs: []resourceapi.DeviceAllocationConfiguration{migMps("mig")},
			results: []resourceapi.DeviceRequestAllocationResult{
				result("mig", "gpu-3-mig-static-0"),
				result("mig", "gpu-3-mig-static-1"),
			},
		},
		"MPS on static MIG device with admin access to a full GPU": {
			configs: []resourceapi.DeviceAllocationConfiguration{migMps("mig")},
			results: []resourceapi.DeviceRequestAllocationResult{
				result("mig", "gpu-3-mig-static-0"),
				adminResult("admin", "gpu-0"),
			},
		},
		"MPS on dynamic MIG": {
			configs: []resourceapi.DeviceAllocationConfiguration{migMps("mig")},
			results: []resourceapi.DeviceRequestAllocationResult{
				result("mig", "gpu-2-mig-dynamic-0"),
				result("mig", "gpu-2-mig-dynamic-1"),
			},
			expectedError: "MPS sharing is not supported for dynamic MIG devices (requests: [mig])",
		},
		"MPS on full GPU and on dynamic MIG": {
			configs: []resourceapi.DeviceAllocationConfiguration{gpuMps("gpu"), migMps("mig")},
			results: []resourceapi.DeviceRequestAllocationResult{
				result("gpu", "gpu-0"),
				result("mig", "gpu-2-mig-dynamic-0"),
			},
			expectedError: "MPS sharing is not supported for dynamic MIG devices (requests: [mig])",
		},
		"MPS on full GPU with dynamic MIG device": {
			configs: []resourceapi.DeviceAllocationConfiguration{gpuMps("gpu")},
			results: []resourceapi.DeviceRequestAllocationResult{
				result("gpu", "gpu-0"),
				result("mig", "gpu-2-mig-dynamic-0"),
			},
			expectedError: "a claim with MPS sharing cannot contain devices that its MPS daemon does not serve (MPS requests: [gpu], other requests: [mig])",
		},
		"MPS on full GPU with static MIG device": {
			configs: []resourceapi.DeviceAllocationConfiguration{gpuMps("gpu")},
			results: []resourceapi.DeviceRequestAllocationResult{
				result("gpu", "gpu-0"),
				result("mig", "gpu-3-mig-static-0"),
			},
			expectedError: "a claim with MPS sharing cannot contain devices that its MPS daemon does not serve (MPS requests: [gpu], other requests: [mig])",
		},
		"MPS on static MIG device with full GPU": {
			configs: []resourceapi.DeviceAllocationConfiguration{migMps("mig")},
			results: []resourceapi.DeviceRequestAllocationResult{
				result("mig", "gpu-3-mig-static-0"),
				result("gpu", "gpu-0"),
			},
			expectedError: "a claim with MPS sharing cannot contain devices that its MPS daemon does not serve (MPS requests: [mig], other requests: [gpu])",
		},
		"MPS on static MIG device with another static MIG device": {
			configs: []resourceapi.DeviceAllocationConfiguration{migMps("mps-mig")},
			results: []resourceapi.DeviceRequestAllocationResult{
				result("mps-mig", "gpu-3-mig-static-0"),
				result("plain-mig", "gpu-3-mig-static-1"),
			},
			expectedError: "a claim with MPS sharing cannot contain devices that its MPS daemon does not serve (MPS requests: [mps-mig], other requests: [plain-mig])",
		},
		"MPS on full GPU with MPS on static MIG device": {
			configs: []resourceapi.DeviceAllocationConfiguration{gpuMps("gpu"), migMps("mig")},
			results: []resourceapi.DeviceRequestAllocationResult{
				result("gpu", "gpu-0"),
				result("mig", "gpu-3-mig-static-0"),
			},
			expectedError: "a claim with MIG devices can use at most one MPS sharing config (MPS requests: [gpu mig])",
		},
		"MPS on static MIG devices in two groups": {
			configs: []resourceapi.DeviceAllocationConfiguration{migMps("mig-a"), migMps("mig-b")},
			results: []resourceapi.DeviceRequestAllocationResult{
				result("mig-a", "gpu-3-mig-static-0"),
				result("mig-b", "gpu-3-mig-static-1"),
			},
			expectedError: "a claim with MIG devices can use at most one MPS sharing config (MPS requests: [mig-a mig-b])",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			claim := &resourceapi.ResourceClaim{
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: tc.results,
							Config:  tc.configs,
						},
					},
				},
			}
			err := state.validateMpsClaim(claim)
			if tc.expectedError == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.expectedError)
		})
	}
}

func TestApplySharingConfigMpsWithDynamicMIG(t *testing.T) {
	gates := map[featuregate.Feature]bool{
		featuregates.DynamicMIG:       true,
		featuregates.MPSSupport:       true,
		featuregates.ConsumableShares: false,
	}
	previous := map[string]bool{}
	desired := map[string]bool{}
	for gate, enabled := range gates {
		previous[string(gate)] = featuregates.Enabled(gate)
		desired[string(gate)] = enabled
	}
	require.NoError(t, featuregates.FeatureGates().SetFromMap(desired))
	t.Cleanup(func() {
		require.NoError(t, featuregates.FeatureGates().SetFromMap(previous))
	})

	gpu := &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-0000", index: 0, minor: 0, cudaComputeCapability: "10.0"}}
	mig := &AllocatableDevice{MigDynamic: &MigSpec{Parent: &GpuInfo{UUID: "GPU-0001", index: 1, minor: 1}}}
	perGPU := &PerGPUAllocatableDevices{
		allocatablesMap: map[PCIBusID]AllocatableDevices{
			"0000:00:00.0": {"gpu-0": gpu},
			"0000:00:01.0": {"gpu-1-mig-0": mig},
		},
	}
	claim := &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{UID: "test-claim-uid"}}

	t.Run("MPS on dynamic MIG device is rejected", func(t *testing.T) {
		state := &DeviceState{perGPUAllocatable: perGPU}
		config := &configapi.MigDeviceSharing{Strategy: configapi.MpsStrategy, MpsConfig: &configapi.MpsConfig{}}
		results := []*resourceapi.DeviceRequestAllocationResult{{Request: "mig", Device: "gpu-1-mig-0"}}

		_, err := state.applySharingConfig(context.Background(), config, claim, results, nil)
		require.EqualError(t, err, "MPS sharing is not supported for dynamic MIG devices (requests: [mig])")
	})

	t.Run("MPS on full GPU is applied", func(t *testing.T) {
		const namespace = "dra-driver"
		cfg := &Config{
			flags: &Flags{nodeName: "node-a", namespace: namespace, consumableShares: "disabled"},
		}
		mpsManager := NewMpsManager(cfg, nil, "/", "/templates/mps-control-daemon.tmpl.yaml")
		id := mpsManager.GetMpsControlDaemonID(string(claim.UID), AllocatableDevices{"gpu-0": gpu})
		name := fmt.Sprintf(MpsControlDaemonNameFmt, id)
		podLabels := map[string]string{"app": name}

		// A ready daemon already exists, so Start() returns early and
		// AssertReady() succeeds without rendering the template or touching
		// the GPU.
		cfg.clientsets.Core = k8sfake.NewSimpleClientset(
			&appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				Spec:       appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: podLabels}},
				Status:     appsv1.DeploymentStatus{ReadyReplicas: 1},
			},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-pod", Namespace: namespace, Labels: podLabels},
				Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Ready: true}}},
			},
		)
		state := &DeviceState{config: cfg, mpsManager: mpsManager, perGPUAllocatable: perGPU}
		config := &configapi.GpuSharing{Strategy: configapi.MpsStrategy, MpsConfig: &configapi.MpsConfig{}}
		results := []*resourceapi.DeviceRequestAllocationResult{{Request: "gpu", Device: "gpu-0"}}

		configState, err := state.applySharingConfig(context.Background(), config, claim, results, nil)
		require.NoError(t, err)
		require.Equal(t, id, configState.MpsControlDaemonID)
		require.NotNil(t, configState.containerEdits)
	})
}

func TestSharingReferenceCountingHelpers(t *testing.T) {
	checkpoint := &Checkpoint{
		V3: &CheckpointV3{
			PreparedClaims: PreparedClaimsByUID{
				"claim-1": {
					CheckpointState: ClaimCheckpointStatePrepareCompleted,
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: DriverName, Device: "gpu-0"},
									{Driver: DriverName, Device: "mig-0"},
								},
							},
						},
					},
					PreparedDevices: PreparedDevices{
						{
							Devices: PreparedDeviceList{
								{
									Gpu: &PreparedGpu{
										Info: &GpuLiveTuple{UUID: "GPU-1111"},
										Device: &CheckpointedDevice{
											DeviceName: "gpu-0",
										},
									},
								},
								{
									Mig: &PreparedMigDevice{
										Concrete: &MigLiveTuple{MigUUID: "MIG-2222"},
										Device: &CheckpointedDevice{
											DeviceName: "mig-0",
										},
									},
								},
							},
						},
					},
				},
				"claim-admin": {
					CheckpointState: ClaimCheckpointStatePrepareCompleted,
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: DriverName, Device: "gpu-admin", AdminAccess: ptr.To(true)},
									{Driver: DriverName, Device: "gpu-non-admin"},
								},
							},
						},
					},
					PreparedDevices: PreparedDevices{
						{
							Devices: PreparedDeviceList{
								{
									Gpu: &PreparedGpu{
										Info: &GpuLiveTuple{UUID: "GPU-ADMIN"},
										Device: &CheckpointedDevice{
											DeviceName: "gpu-admin",
										},
									},
								},
								{
									Gpu: &PreparedGpu{
										Info: &GpuLiveTuple{UUID: "GPU-NON-ADMIN"},
										Device: &CheckpointedDevice{
											DeviceName: "gpu-non-admin",
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	// Active claim claim-1 uses GPU-1111 and mig-0 (MIG-2222).
	// Releasing claim-2 (a different claim) should detect that GPU-1111 and MIG-2222 are in use.
	require.True(t, isGpuUUIDInUseByOtherClaims(checkpoint, "claim-2", "GPU-1111"))
	require.False(t, isGpuUUIDInUseByOtherClaims(checkpoint, "claim-2", "GPU-9999"))

	// Releasing claim-1 should return false because claim-1 is being released.
	require.False(t, isGpuUUIDInUseByOtherClaims(checkpoint, "claim-1", "GPU-1111"))

	require.True(t, isMigDeviceInUseByOtherClaims(checkpoint, "claim-2", "MIG-2222", "mig-0"))
	require.False(t, isMigDeviceInUseByOtherClaims(checkpoint, "claim-2", "MIG-9999", "mig-9"))
	require.False(t, isMigDeviceInUseByOtherClaims(checkpoint, "claim-1", "MIG-2222", "mig-0"))

	require.False(t, isGpuUUIDInUseByOtherClaims(checkpoint, "claim-2", "GPU-ADMIN"))
	require.True(t, isGpuUUIDInUseByOtherClaims(checkpoint, "claim-2", "GPU-NON-ADMIN"))

	var cpNil *Checkpoint
	require.False(t, isGpuUUIDInUseByOtherClaims(cpNil, "claim-1", "GPU-1111"))
	require.False(t, isMigDeviceInUseByOtherClaims(cpNil, "claim-1", "MIG-2222", "mig-0"))
}

type testFMClient struct {
	partitions       []fabricmanager.Partition
	activatedIDs     []int
	deactivatedIDs   []int
	partitionQueries int
	onDeactivate     func() error
}

func (c *testFMClient) Init() error     { return nil }
func (c *testFMClient) Shutdown() error { return nil }
func (c *testFMClient) GetSupportedFabricPartitions() ([]fabricmanager.Partition, error) {
	c.partitionQueries++
	return c.partitions, nil
}
func (c *testFMClient) ActivateFabricPartition(id int) error {
	c.activatedIDs = append(c.activatedIDs, id)
	for i := range c.partitions {
		if c.partitions[i].ID == id {
			c.partitions[i].IsActive = true
		}
	}
	return nil
}
func (c *testFMClient) DeactivateFabricPartition(id int) error {
	c.deactivatedIDs = append(c.deactivatedIDs, id)
	if c.onDeactivate != nil {
		if err := c.onDeactivate(); err != nil {
			return err
		}
	}
	for i := range c.partitions {
		if c.partitions[i].ID == id {
			c.partitions[i].IsActive = false
		}
	}
	return nil
}
func (c *testFMClient) IsFabricPartitionActive(id int) (bool, error) {
	return false, nil
}

func TestUnprepareDeactivatesFabricPartitionOnce(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.FabricManagerPartitioning, true)
	setVfioTestFeatureGate(t, featuregates.PassthroughSupport, false)
	setVfioTestFeatureGate(t, featuregates.MPSSupport, false)
	setVfioTestFeatureGate(t, featuregates.TimeSlicingSettings, false)

	fmErr := errors.New("fabric manager unavailable")
	for name, tc := range map[string]struct {
		checkpointState ClaimCheckpointState
		deactivateErr   error
	}{
		"partial prepare":      {checkpointState: ClaimCheckpointStatePrepareStarted},
		"completed prepare":    {checkpointState: ClaimCheckpointStatePrepareCompleted},
		"fabric manager error": {checkpointState: ClaimCheckpointStatePrepareCompleted, deactivateErr: fmErr},
	} {
		t.Run(name, func(t *testing.T) {
			const (
				claimUID = "claim"
				gpuUUID  = "GPU-0000"
				pci      = "0000:01:00.0"
				name     = "gpu-0"
			)
			claim := PreparedClaim{
				CheckpointState: tc.checkpointState,
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{{Driver: DriverName, Device: name}},
						},
					},
				},
			}
			if tc.checkpointState == ClaimCheckpointStatePrepareCompleted {
				claim.PreparedDevices = PreparedDevices{{Devices: PreparedDeviceList{{Gpu: &PreparedGpu{
					Info:   &GpuLiveTuple{UUID: gpuUUID},
					Device: &CheckpointedDevice{DeviceName: name},
				}}}}}
			}
			state := newCleanupTestDeviceState(t, &Checkpoint{V3: &CheckpointV3{
				PreparedClaims: PreparedClaimsByUID{claimUID: claim},
			}})
			state.config = &Config{flags: &Flags{}}
			state.nvdevlib = &deviceLib{}
			state.cdi = &CDIHandler{cdiRoot: t.TempDir()}
			state.localIPCManager = NewLocalIPCManager(t.TempDir(), mount.NewFakeMounter(nil))
			state.perGPUAllocatable = &PerGPUAllocatableDevices{
				allocatablesMap: map[PCIBusID]AllocatableDevices{pci: {name: {Gpu: &GpuInfo{
					UUID: gpuUUID, pciBusID: pci, gpuModuleID: 1,
				}}}},
			}
			client := &testFMClient{
				partitions: []fabricmanager.Partition{{
					ID: 1, IsActive: true, GPUs: []fabricmanager.PartitionGPU{{PhysicalID: 1, UUID: gpuUUID}},
				}},
				onDeactivate: func() error { return tc.deactivateErr },
			}
			manager, err := fabricmanager.Open(client)
			require.NoError(t, err)
			state.fmManager = manager
			queriesBefore := client.partitionQueries

			_, err = state.Unprepare(t.Context(), kubeletplugin.NamespacedObject{
				NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim"},
				UID:            claimUID,
			})
			if tc.deactivateErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, fmErr)
				require.EqualError(t, err, "error deactivating fabric partition: deactivating fabric partition 1: "+
					"fabricmanager: fmDeactivateFabricPartition(1): fabric manager unavailable")
			}
			// Repeating deactivation wouldn't issue a second deactivation RPC
			// for an inactive partition, but would still query its state again.
			require.Equal(t, 1, client.partitionQueries-queriesBefore)
			require.Equal(t, []int{1}, client.deactivatedIDs)
		})
	}
}

func TestDeactivateFabricPartitionRefCounting(t *testing.T) {
	require.NoError(t, featuregates.FeatureGates().SetFromMap(map[string]bool{
		string(featuregates.FabricManagerPartitioning): true,
		string(featuregates.ConsumableShares):          true,
	}))

	checkpoint := &Checkpoint{
		V3: &CheckpointV3{
			PreparedClaims: PreparedClaimsByUID{
				"claim-1": {
					CheckpointState: ClaimCheckpointStatePrepareCompleted,
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: DriverName, Device: "gpu-0"},
								},
							},
						},
					},
					PreparedDevices: PreparedDevices{
						{
							Devices: PreparedDeviceList{
								{
									Gpu: &PreparedGpu{
										Info: &GpuLiveTuple{UUID: "GPU-0000"},
										Device: &CheckpointedDevice{
											DeviceName: "gpu-0",
										},
									},
								},
							},
						},
					},
				},
				"claim-2": {
					CheckpointState: ClaimCheckpointStatePrepareCompleted,
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: DriverName, Device: "gpu-0"},
								},
							},
						},
					},
					PreparedDevices: PreparedDevices{
						{
							Devices: PreparedDeviceList{
								{
									Gpu: &PreparedGpu{
										Info: &GpuLiveTuple{UUID: "GPU-0000"},
										Device: &CheckpointedDevice{
											DeviceName: "gpu-0",
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	fmClient := &testFMClient{
		partitions: []fabricmanager.Partition{
			{
				ID:       1,
				IsActive: true,
				GPUs: []fabricmanager.PartitionGPU{
					{PhysicalID: 1, UUID: "GPU-0000"},
				},
			},
		},
	}
	fmManager, err := fabricmanager.Open(fmClient)
	require.NoError(t, err)

	state := &DeviceState{
		config: &Config{
			flags: &Flags{
				consumableShares: "unlimited",
			},
		},
		fmManager: fmManager,
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				"0000:00:00.0": {
					"gpu-0": &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-0000", index: 0, minor: 0, gpuModuleID: 1}},
				},
			},
		},
	}

	pc1 := checkpoint.V3.PreparedClaims["claim-1"]

	// Case 1: Unpreparing claim-1 while claim-2 is still active on GPU-0000.
	// isGpuUUIDInUseByOtherClaims returns true -> deactivateFabricPartition returns nil early without calling FM DeactivatePartition.
	err = state.deactivateFabricPartition("claim-1", &pc1, checkpoint)
	require.NoError(t, err)
	require.Empty(t, fmClient.deactivatedIDs, "FM partition deactivation MUST NOT be called while claim-2 is active")

	// Case 2: Remove claim-2 from checkpoint so claim-1 is the sole claim.
	// Now deactivateFabricPartition calls FM DeactivatePartition(1).
	delete(checkpoint.V3.PreparedClaims, "claim-2")

	err = state.deactivateFabricPartition("claim-1", &pc1, checkpoint)
	require.NoError(t, err)
	require.Equal(t, []int{1}, fmClient.deactivatedIDs, "FM partition deactivation MUST be called when no active claims remain")
}

func TestValidateAdminAccessRequest(t *testing.T) {
	state := &DeviceState{
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				"0000:00:00.0": {
					"gpu-0":                &AllocatableDevice{Gpu: &GpuInfo{index: 0, minor: 0}},
					"vfio-0":               &AllocatableDevice{Vfio: &VfioDeviceInfo{index: 0}},
					"gpu-2-mig-1g10gb-0-0": &AllocatableDevice{MigStatic: &MigDeviceInfo{UUID: "MIG-2222", ParentMinor: 2, parent: &GpuInfo{index: 2, minor: 2}}},
				},
			},
		},
	}

	// driverConfig builds a config for this driver applying to the given requests
	// (empty requests means it applies to every request in the claim).
	driverConfig := func(requests ...string) resourceapi.DeviceAllocationConfiguration {
		return resourceapi.DeviceAllocationConfiguration{
			Source:   resourceapi.AllocationConfigSourceClaim,
			Requests: requests,
			DeviceConfiguration: resourceapi.DeviceConfiguration{
				Opaque: &resourceapi.OpaqueDeviceConfiguration{Driver: DriverName},
			},
		}
	}
	otherDriverConfig := func(requests ...string) resourceapi.DeviceAllocationConfiguration {
		c := driverConfig(requests...)
		c.Opaque.Driver = "other.driver.com"
		return c
	}

	adminGpu := resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Request: "gpu", Device: "gpu-0", AdminAccess: ptr.To(true)}
	nonAdminGpu := resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Request: "gpu", Device: "gpu-0"}
	adminVfio := resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Request: "gpu", Device: "vfio-0", AdminAccess: ptr.To(true)}
	adminMig := resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Request: "gpu", Device: "gpu-2-mig-1g10gb-0-0", AdminAccess: ptr.To(true)}
	adminAdminDevice := resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Request: "admin", Device: AdminDeviceName, AdminAccess: ptr.To(true)}
	nonAdminAdminDevice := resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Request: "admin", Device: AdminDeviceName}

	tests := []struct {
		name    string
		noAlloc bool
		results []resourceapi.DeviceRequestAllocationResult
		configs []resourceapi.DeviceAllocationConfiguration
		wantErr bool
	}{
		{
			name:    "no allocation",
			noAlloc: true,
		},
		{
			name:    "vfio without admin access",
			results: []resourceapi.DeviceRequestAllocationResult{{Driver: DriverName, Request: "gpu", Device: "vfio-0"}},
		},
		{
			name:    "vfio with admin access rejected",
			results: []resourceapi.DeviceRequestAllocationResult{adminVfio},
			wantErr: true,
		},
		{
			name:    "gpu with admin access, no config, allowed",
			results: []resourceapi.DeviceRequestAllocationResult{adminGpu},
		},
		{
			name:    "mig with admin access rejected",
			results: []resourceapi.DeviceRequestAllocationResult{adminMig},
			wantErr: true,
		},
		{
			name:    "mixed: gpu plus admin-access vfio rejected",
			results: []resourceapi.DeviceRequestAllocationResult{nonAdminGpu, adminVfio},
			wantErr: true,
		},
		{
			name:    "admin-access vfio for other driver ignored",
			results: []resourceapi.DeviceRequestAllocationResult{{Driver: "other.driver.com", Request: "gpu", Device: "vfio-0", AdminAccess: ptr.To(true)}},
		},
		{
			name:    "gpu admin access with config targeting the request rejected",
			results: []resourceapi.DeviceRequestAllocationResult{adminGpu},
			configs: []resourceapi.DeviceAllocationConfiguration{driverConfig("gpu")},
			wantErr: true,
		},
		{
			name:    "gpu admin access with claim-wide config rejected",
			results: []resourceapi.DeviceRequestAllocationResult{adminGpu},
			configs: []resourceapi.DeviceAllocationConfiguration{driverConfig()},
			wantErr: true,
		},
		{
			name:    "gpu admin access with config for another request allowed",
			results: []resourceapi.DeviceRequestAllocationResult{adminGpu},
			configs: []resourceapi.DeviceAllocationConfiguration{driverConfig("other")},
		},
		{
			name:    "non-admin gpu with config allowed",
			results: []resourceapi.DeviceRequestAllocationResult{nonAdminGpu},
			configs: []resourceapi.DeviceAllocationConfiguration{driverConfig("gpu")},
		},
		{
			name:    "gpu admin access with config for another driver allowed",
			results: []resourceapi.DeviceRequestAllocationResult{adminGpu},
			configs: []resourceapi.DeviceAllocationConfiguration{otherDriverConfig("gpu")},
		},
		{
			name:    "admin device with admin access allowed",
			results: []resourceapi.DeviceRequestAllocationResult{adminAdminDevice},
		},
		{
			name:    "admin device without admin access rejected",
			results: []resourceapi.DeviceRequestAllocationResult{nonAdminAdminDevice},
			wantErr: true,
		},
		{
			name:    "admin device with config rejected",
			results: []resourceapi.DeviceRequestAllocationResult{adminAdminDevice},
			configs: []resourceapi.DeviceAllocationConfiguration{driverConfig("admin")},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			claim := &resourceapi.ResourceClaim{}
			if !tc.noAlloc {
				claim.Status.Allocation = &resourceapi.AllocationResult{
					Devices: resourceapi.DeviceAllocationResult{
						Results: tc.results,
						Config:  tc.configs,
					},
				}
			}
			err := state.validateAdminAccessRequest(claim)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestIsAdminAccessIgnoresOtherDrivers(t *testing.T) {
	results := []resourceapi.DeviceRequestAllocationResult{
		{Driver: "other.driver.com", AdminAccess: ptr.To(true)},
		{Driver: DriverName},
	}

	require.False(t, isAdminAccess(results))

	results = append(results, resourceapi.DeviceRequestAllocationResult{
		Driver:      DriverName,
		AdminAccess: ptr.To(true),
	})

	require.True(t, isAdminAccess(results))
}

func TestRequestedNonAdminDevices(t *testing.T) {
	state := &DeviceState{}

	claim := &resourceapi.ResourceClaim{
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{
						{Driver: DriverName, Device: "gpu-0"},
						{Driver: DriverName, Device: "gpu-admin", AdminAccess: ptr.To(true)},
						{Driver: DriverName, Device: "gpu-explicit-nonadmin", AdminAccess: ptr.To(false)},
						{Driver: "other.driver.com", Device: "gpu-other"},
					},
				},
			},
		},
	}

	got := state.requestedNonAdminDevices(claim)

	require.Equal(t, map[string]struct{}{
		"gpu-0":                 {},
		"gpu-explicit-nonadmin": {},
	}, got)
}

func TestGetPreparedMigDevice(t *testing.T) {
	migDev := &PreparedMigDevice{
		Concrete: &MigLiveTuple{MigUUID: "MIG-2222"},
		Device:   &CheckpointedDevice{DeviceName: "mig-0"},
	}
	checkpoint := &Checkpoint{
		V3: &CheckpointV3{
			PreparedClaims: PreparedClaimsByUID{
				"claim-completed": {
					CheckpointState: ClaimCheckpointStatePrepareCompleted,
					PreparedDevices: PreparedDevices{
						{Devices: PreparedDeviceList{{Mig: migDev}}},
					},
				},
				"claim-pending": {
					CheckpointState: "Prepared", // not PrepareCompleted -> skipped
					PreparedDevices: PreparedDevices{
						{Devices: PreparedDeviceList{{Mig: &PreparedMigDevice{
							Concrete: &MigLiveTuple{MigUUID: "MIG-PENDING"},
							Device:   &CheckpointedDevice{DeviceName: "mig-pending"},
						}}}},
					},
				},
			},
		},
	}

	state := &DeviceState{}

	require.Same(t, migDev, state.getPreparedMigDevice(checkpoint, "mig-0"))
	require.Nil(t, state.getPreparedMigDevice(checkpoint, "mig-unknown"))
	// Device belongs to a non-completed claim, so it must not be returned.
	require.Nil(t, state.getPreparedMigDevice(checkpoint, "mig-pending"))
	require.Nil(t, state.getPreparedMigDevice(nil, "mig-0"))
	require.Nil(t, state.getPreparedMigDevice(&Checkpoint{}, "mig-0"))
}

func TestRollbackPartiallyPreparedMIGDevices(t *testing.T) {
	enableDynamicMIGForTest(t)

	const rolledBack = "gpu-0-mig-3g20gb-9-4"

	newState := func() (*DeviceState, *[]string) {
		var events []string
		gi := &fakeNVMLGpuInstance{
			info:   nvml.GpuInstanceInfo{Id: 3, ProfileId: 9, Placement: nvml.GpuInstancePlacement{Start: 4, Size: 3}},
			ci:     &fakeNVMLComputeInstance{events: &events},
			events: &events,
		}
		gpu := &fakeNVMLGPU{migDevice: &fakeNVMLMigDevice{giID: 3}, gi: gi, events: &events}
		parent := &GpuInfo{UUID: "GPU-0", minor: 0, pciBusID: "0000:01:00.0"}
		state := &DeviceState{
			nvdevlib: &deviceLib{
				gpuInfosByUUID:    map[string]*GpuInfo{parent.UUID: parent},
				gpuUUIDbyPCIBusID: map[PCIBusID]string{parent.pciBusID: parent.UUID},
				nvmllib:           &mockNVMLLibrary{devices: map[string]nvml.Device{parent.UUID: gpu}},
			},
			perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
				parent.pciBusID: {
					rolledBack:              {MigDynamic: newMigSpec(0, 0, 9, 4, parent.pciBusID)},
					"gpu-0-mig-3g20gb-9-0":  {MigDynamic: newMigSpec(0, 0, 9, 0, parent.pciBusID)},
					"gpu-0-mig-2g10gb-14-4": {MigDynamic: newMigSpec(0, 0, 14, 4, parent.pciBusID)},
					// Discovery names each spec once; this alias only tests the tuple compare.
					"gpu-0-mig-3g40gb-9-4": {MigDynamic: newMigSpec(0, 0, 9, 4, parent.pciBusID)},
				},
				"0000:02:00.0": {
					"gpu-1":                {Gpu: &GpuInfo{}},
					"gpu-1-mig-3g20gb-9-4": {MigDynamic: newMigSpec(1, 1, 9, 4, "0000:02:00.0")},
				},
				"0000:03:00.0": {
					"gpu-2-mig-1g5gb-19-0": {MigStatic: &MigDeviceInfo{}},
				},
			}},
		}
		return state, &events
	}

	claimWith := func(results ...resourceapi.DeviceRequestAllocationResult) PreparedClaim {
		return PreparedClaim{Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{
			Devices: resourceapi.DeviceAllocationResult{Results: results},
		}}}
	}
	completedWith := func(results ...resourceapi.DeviceRequestAllocationResult) PreparedClaimsByUID {
		completed := claimWith(results...)
		completed.CheckpointState = ClaimCheckpointStatePrepareCompleted
		return PreparedClaimsByUID{"completed": completed}
	}
	ours := func(device string) resourceapi.DeviceRequestAllocationResult {
		return resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Device: device}
	}

	tests := map[string]struct {
		device       DeviceName
		claims       PreparedClaimsByUID
		wantErr      bool
		wantTeardown bool
	}{
		"no completed claim": {
			wantTeardown: true,
		},
		"completed claim holds the device": {
			claims: completedWith(ours("gpu-1"), ours(rolledBack)),
		},
		"completed claim holds the device under another name": {
			claims: completedWith(ours("gpu-0-mig-3g40gb-9-4")),
		},
		"completed claim holds another placement": {
			claims:       completedWith(ours("gpu-0-mig-3g20gb-9-0")),
			wantTeardown: true,
		},
		"completed claim holds another GI profile": {
			claims:       completedWith(ours("gpu-0-mig-2g10gb-14-4")),
			wantTeardown: true,
		},
		"completed claim holds the same placement on another GPU": {
			claims:       completedWith(ours("gpu-1-mig-3g20gb-9-4")),
			wantTeardown: true,
		},
		"completed claim holds a device that is not allocatable": {
			claims:  completedWith(ours("gpu-1"), ours("gpu-3-mig-3g20gb-9-4")),
			wantErr: true,
		},
		"completed claim holds the device after a name that is not allocatable": {
			claims: completedWith(ours("gpu-3-mig-3g20gb-9-4"), ours(rolledBack)),
		},
		"completed claim holds the device before a name that is not allocatable": {
			claims: completedWith(ours(rolledBack), ours("gpu-3-mig-3g20gb-9-4")),
		},
		"rolled back device is not allocatable": {
			device: "gpu-3-mig-3g20gb-9-4",
		},
		"full GPU": {
			device: "gpu-1",
		},
		"static MIG device": {
			device: "gpu-2-mig-1g5gb-19-0",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			state, events := newState()
			pc := claimWith(ours(cmp.Or(tc.device, rolledBack)))

			err := state.rollbackPartiallyPreparedMIGDevices(t.Context(), "claim-uid", pc,
				&Checkpoint{V3: &CheckpointV3{PreparedClaims: tc.claims}})
			if tc.wantErr {
				require.ErrorContains(t, err, "allocatable not found")
			} else {
				require.NoError(t, err)
			}
			if tc.wantTeardown {
				require.Contains(t, *events, "destroy-gi")
			} else {
				require.Empty(t, *events, "the device MUST NOT be torn down")
			}
		})
	}
}

func TestPreparedClaimDeviceHasAdminAccess(t *testing.T) {
	claim := &PreparedClaim{
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{
						{Driver: DriverName, Device: "gpu-admin", AdminAccess: ptr.To(true)},
						{Driver: DriverName, Device: "gpu-plain"},
						{Driver: "other.driver.com", Device: "gpu-other", AdminAccess: ptr.To(true)},
					},
				},
			},
		},
	}

	require.True(t, preparedClaimDeviceHasAdminAccess(claim, "gpu-admin"))
	require.False(t, preparedClaimDeviceHasAdminAccess(claim, "gpu-plain"))
	// Admin access on another driver's result must not count for this driver.
	require.False(t, preparedClaimDeviceHasAdminAccess(claim, "gpu-other"))
	require.False(t, preparedClaimDeviceHasAdminAccess(claim, "gpu-missing"))
	require.False(t, preparedClaimDeviceHasAdminAccess(nil, "gpu-admin"))
	require.False(t, preparedClaimDeviceHasAdminAccess(&PreparedClaim{}, "gpu-admin"))
}

func TestGpuInfosFromPreparedClaim(t *testing.T) {
	gpuInfo := &GpuInfo{UUID: "GPU-A", index: 0, minor: 0}
	vfioParent := &GpuInfo{UUID: "GPU-B", index: 1, minor: 1}

	state := &DeviceState{
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				"0000:00:00.0": {
					"gpu-0":                &AllocatableDevice{Gpu: gpuInfo},
					"vfio-0":               &AllocatableDevice{Vfio: &VfioDeviceInfo{parent: vfioParent}},
					"gpu-2-mig-1g10gb-0-0": &AllocatableDevice{MigStatic: &MigDeviceInfo{UUID: "MIG-2222", ParentMinor: 2, parent: &GpuInfo{index: 2, minor: 2}}},
				},
			},
		},
	}

	results := []resourceapi.DeviceRequestAllocationResult{
		{Driver: DriverName, Device: "gpu-0"},
		{Driver: DriverName, Device: "vfio-0"},
		{Driver: DriverName, Device: "gpu-2-mig-1g10gb-0-0"}, // MIG -> unsupported for fabric partition, skipped
		{Driver: DriverName, Device: "ghost"},                // not allocatable, skipped
		{Driver: "other.driver.com", Device: "gpu-0"},        // other driver, skipped
	}

	got := state.gpuInfosFromPreparedClaim(results)

	require.Equal(t, []*GpuInfo{gpuInfo, vfioParent}, got)
}

func TestCELFabricPartitionPin(t *testing.T) {
	for expression, want := range map[string]bool{
		`device.attributes["gpu.nvidia.com"].partition2 == 6`:                                                      true,
		`device.attributes["gpu.nvidia.com"].type == "gpu" && device.attributes["gpu.nvidia.com"].partition2 == 6`: true,
		`device.attributes['gpu.nvidia.com'].partition8==1`:                                                        true,
		`device.attributes["gpu.nvidia.com"]["partition4"] == 2`:                                                   true,
		`6 == device.attributes["gpu.nvidia.com"].partition2`:                                                      true,
		"device.attributes[\"gpu.nvidia.com\"]\n  .partition2 == 6":                                                true,
		`device.attributes["gpu.nvidia.com"].partition2 != 6`:                                                      false,
		`device.attributes["gpu.nvidia.com"].partition2 >= 6`:                                                      false,
		`device.attributes["gpu.nvidia.com"].partition0 == 6`:                                                      false,
		`device.attributes["gpu.nvidia.com"].partition2x == 6`:                                                     false,
		`device.attributes["gpu.nvidia.com"].partition == 6`:                                                       false,
		`device.attributes["other.driver.com"].partition2 == 6`:                                                    false,
		`device.attributes["gpu.nvidia.com"].gpuModuleID in [6, 8]`:                                                false,
		`device.attributes["gpu.nvidia.com"].partition2 == device.attributes["gpu.nvidia.com"].partition4`:         false,
	} {
		t.Run(expression, func(t *testing.T) {
			require.Equal(t, want, celFabricPartitionPin.MatchString(expression))
		})
	}
}

func TestFabricPartitionRequested(t *testing.T) {
	partition2 := resourceapi.FullyQualifiedName(DriverName + "/partition2")
	pinSelectors := []resourceapi.DeviceSelector{
		{CEL: &resourceapi.CELDeviceSelector{Expression: `device.attributes["gpu.nvidia.com"].type == "gpu"`}},
		{CEL: &resourceapi.CELDeviceSelector{Expression: `device.attributes["gpu.nvidia.com"].partition2 == 6`}},
	}
	exactly := func(name string, selectors []resourceapi.DeviceSelector) resourceapi.DeviceRequest {
		return resourceapi.DeviceRequest{Name: name, Exactly: &resourceapi.ExactDeviceRequest{Selectors: selectors}}
	}
	for name, tc := range map[string]struct {
		constraints    []resourceapi.DeviceConstraint
		deviceRequests []resourceapi.DeviceRequest
		// requests names the request of each full-GPU or VFIO result.
		requests     []string
		extraResults bool
		want         bool
		wantError    bool
	}{
		"CEL selector pins request": {
			deviceRequests: []resourceapi.DeviceRequest{exactly("gpus", pinSelectors)},
			requests:       []string{"gpus", "gpus"},
			want:           true,
		},
		"CEL selector pins every request": {
			deviceRequests: []resourceapi.DeviceRequest{exactly("a", pinSelectors), exactly("b", pinSelectors)},
			requests:       []string{"a", "b"},
			want:           true,
		},
		"CEL selector pins subrequest": {
			deviceRequests: []resourceapi.DeviceRequest{{
				Name: "gpus",
				FirstAvailable: []resourceapi.DeviceSubRequest{
					{Name: "small", Selectors: pinSelectors[:1]},
					{Name: "large", Selectors: pinSelectors},
				},
			}},
			requests: []string{"gpus/large", "gpus/large"},
			want:     true,
		},
		"CEL selector pins other subrequest": {
			deviceRequests: []resourceapi.DeviceRequest{{
				Name: "gpus",
				FirstAvailable: []resourceapi.DeviceSubRequest{
					{Name: "small", Selectors: pinSelectors[:1]},
					{Name: "large", Selectors: pinSelectors},
				},
			}},
			requests: []string{"gpus/small"},
		},
		"CEL selector without partition pin": {
			deviceRequests: []resourceapi.DeviceRequest{exactly("gpus", pinSelectors[:1])},
			requests:       []string{"gpus"},
		},
		"CEL selector pins some requests": {
			deviceRequests: []resourceapi.DeviceRequest{exactly("a", pinSelectors), exactly("b", pinSelectors[:1])},
			requests:       []string{"a", "b"},
			wantError:      true,
		},
		"constraint and CEL selector on different requests": {
			constraints:    []resourceapi.DeviceConstraint{{Requests: []string{"a"}, MatchAttribute: &partition2}},
			deviceRequests: []resourceapi.DeviceRequest{exactly("a", nil), exactly("b", pinSelectors)},
			requests:       []string{"a", "b"},
			wantError:      true,
		},
		"no constraints": {
			requests: []string{"gpus"},
		},
		"non-partition matchAttribute": {
			constraints: []resourceapi.DeviceConstraint{{MatchAttribute: ptr.To(resourceapi.FullyQualifiedName(DriverName + "/productName"))}},
			requests:    []string{"gpus"},
		},
		"partition attribute of another driver": {
			constraints: []resourceapi.DeviceConstraint{{MatchAttribute: ptr.To(resourceapi.FullyQualifiedName("other.driver.com/partition2"))}},
			requests:    []string{"gpus"},
		},
		"partition prefix without size": {
			constraints: []resourceapi.DeviceConstraint{{MatchAttribute: ptr.To(resourceapi.FullyQualifiedName(DriverName + "/partition"))}},
			requests:    []string{"gpus"},
		},
		"distinctAttribute on partition": {
			constraints: []resourceapi.DeviceConstraint{{DistinctAttribute: &partition2}},
			requests:    []string{"gpus"},
		},
		"partition constraint on named request": {
			constraints: []resourceapi.DeviceConstraint{{Requests: []string{"gpus"}, MatchAttribute: &partition2}},
			requests:    []string{"gpus", "gpus"},
			want:        true,
		},
		"partition constraint on all requests": {
			constraints: []resourceapi.DeviceConstraint{{MatchAttribute: &partition2}},
			requests:    []string{"a", "b"},
			want:        true,
		},
		"main request covers subrequest": {
			constraints: []resourceapi.DeviceConstraint{{Requests: []string{"gpus"}, MatchAttribute: &partition2}},
			requests:    []string{"gpus/large", "gpus/large"},
			want:        true,
		},
		"named subrequest": {
			constraints: []resourceapi.DeviceConstraint{{Requests: []string{"gpus/large"}, MatchAttribute: &partition2}},
			requests:    []string{"gpus/large"},
			want:        true,
		},
		"other subrequest not covered": {
			constraints: []resourceapi.DeviceConstraint{{Requests: []string{"gpus/large"}, MatchAttribute: &partition2}},
			requests:    []string{"gpus/small"},
		},
		"partition constraint on another request only": {
			constraints: []resourceapi.DeviceConstraint{{Requests: []string{"other"}, MatchAttribute: &partition2}},
			requests:    []string{"gpus"},
		},
		"partition constraint covers some requests": {
			constraints: []resourceapi.DeviceConstraint{{Requests: []string{"a"}, MatchAttribute: &partition2}},
			requests:    []string{"a", "b"},
			wantError:   true,
		},
		"one constraint covers all despite a partial one": {
			constraints: []resourceapi.DeviceConstraint{
				{Requests: []string{"a"}, MatchAttribute: &partition2},
				{Requests: []string{"a", "b"}, MatchAttribute: ptr.To(resourceapi.FullyQualifiedName(DriverName + "/partition4"))},
			},
			requests: []string{"a", "b"},
			want:     true,
		},
		"unconstrained MIG and other driver results are ignored": {
			constraints:  []resourceapi.DeviceConstraint{{Requests: []string{"gpus"}, MatchAttribute: &partition2}},
			requests:     []string{"gpus"},
			extraResults: true,
			want:         true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			allocatables := AllocatableDevices{"mig-0": &AllocatableDevice{MigStatic: &MigDeviceInfo{}}}
			var results []resourceapi.DeviceRequestAllocationResult
			for i, request := range tc.requests {
				device := fmt.Sprintf("gpu-%d", i)
				if i%2 == 1 {
					device = fmt.Sprintf("vfio-%d", i)
					allocatables[device] = &AllocatableDevice{Vfio: &VfioDeviceInfo{parent: &GpuInfo{}}}
				} else {
					allocatables[device] = &AllocatableDevice{Gpu: &GpuInfo{}}
				}
				results = append(results, resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Request: request, Device: device})
			}
			if tc.extraResults {
				results = append(results,
					resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Request: "mig", Device: "mig-0"},
					resourceapi.DeviceRequestAllocationResult{Driver: "other.driver.com", Request: "other", Device: "gpu-0"},
				)
			}
			state := &DeviceState{perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{"0000:00:00.0": allocatables}}}
			claim := &resourceapi.ResourceClaim{
				Spec:   resourceapi.ResourceClaimSpec{Devices: resourceapi.DeviceClaim{Requests: tc.deviceRequests, Constraints: tc.constraints}},
				Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{Results: results}}},
			}
			got, err := state.fabricPartitionRequested(claim)
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestMatchesDeviceType(t *testing.T) {
	gpu := &AllocatableDevice{Gpu: &GpuInfo{}}
	mig := &AllocatableDevice{MigStatic: &MigDeviceInfo{}}
	vfio := &AllocatableDevice{Vfio: &VfioDeviceInfo{}}

	require.True(t, matchesDeviceType(&configapi.GpuConfig{}, gpu))
	require.False(t, matchesDeviceType(&configapi.GpuConfig{}, mig))

	require.True(t, matchesDeviceType(&configapi.MigDeviceConfig{}, mig))
	require.False(t, matchesDeviceType(&configapi.MigDeviceConfig{}, gpu))

	require.True(t, matchesDeviceType(&configapi.VfioDeviceConfig{}, vfio))
	require.False(t, matchesDeviceType(&configapi.VfioDeviceConfig{}, gpu))

	// Unrecognized config type never matches.
	require.False(t, matchesDeviceType(&resourceapi.ResourceClaim{}, gpu))
}

func TestValidateDeviceConfigType(t *testing.T) {
	gpu := &AllocatableDevice{Gpu: &GpuInfo{}}
	mig := &AllocatableDevice{MigStatic: &MigDeviceInfo{}}
	vfio := &AllocatableDevice{Vfio: &VfioDeviceInfo{}}
	result := &resourceapi.DeviceRequestAllocationResult{}

	tests := []struct {
		name    string
		config  runtime.Object
		dev     *AllocatableDevice
		wantErr bool
	}{
		{name: "gpu config on gpu", config: &configapi.GpuConfig{}, dev: gpu},
		{name: "gpu config on mig", config: &configapi.GpuConfig{}, dev: mig, wantErr: true},
		{name: "mig config on mig", config: &configapi.MigDeviceConfig{}, dev: mig},
		{name: "mig config on gpu", config: &configapi.MigDeviceConfig{}, dev: gpu, wantErr: true},
		{name: "vfio config on vfio", config: &configapi.VfioDeviceConfig{}, dev: vfio},
		{name: "vfio config on gpu", config: &configapi.VfioDeviceConfig{}, dev: gpu, wantErr: true},
		// Unknown config types are not type-checked here.
		{name: "unknown config type", config: &resourceapi.ResourceClaim{}, dev: gpu},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateDeviceConfigType(tc.config, tc.dev, result)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestNormalizeAndValidateConfig(t *testing.T) {
	cfg, err := normalizeAndValidateConfig(configapi.DefaultGpuConfig())
	require.NoError(t, err)
	require.NotNil(t, cfg)

	_, err = normalizeAndValidateConfig(&resourceapi.ResourceClaim{})
	require.Error(t, err)
}

// Prepare() checkpoints the claim status whole, so a mixed-driver claim leaves
// results here that this driver did not place.
func TestRollbackPartiallyPreparedMIGDevicesIgnoresOtherDrivers(t *testing.T) {
	enableDynamicMIGForTest(t)

	const ownedMIG = "gpu-0-mig-1g10gb-19-0"
	parent := &GpuInfo{UUID: "GPU-0", index: 0, minor: 1, pciBusID: "0000:01:00.0"}

	// The parent lookup is the first NVML call MIG teardown makes, so its count
	// tells which results got that far. The parent holds one MIG device, on a
	// placement no case names.
	newState := func() (*DeviceState, *mockNVMLLibrary) {
		gpu := &fakeNVMLGPU{
			minor:     1,
			migDevice: &fakeNVMLMigDevice{giID: 3},
			gi:        &fakeNVMLGpuInstance{info: nvml.GpuInstanceInfo{Id: 3, ProfileId: 9, Placement: nvml.GpuInstancePlacement{Start: 4, Size: 3}}},
		}
		nvmllib := &mockNVMLLibrary{devices: map[string]nvml.Device{parent.UUID: gpu}}
		state := &DeviceState{nvdevlib: &deviceLib{
			nvmllib:           nvmllib,
			gpuInfosByUUID:    map[string]*GpuInfo{parent.UUID: parent},
			gpuUUIDbyPCIBusID: map[PCIBusID]string{parent.pciBusID: parent.UUID},
		}, perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
			parent.pciBusID: {
				ownedMIG:                {MigDynamic: newMigSpec(0, 1, 19, 0, parent.pciBusID)},
				"gpu-0-mig-2g20gb-14-0": {MigDynamic: newMigSpec(0, 1, 14, 0, parent.pciBusID)},
			},
		}}}
		return state, nvmllib
	}

	claimWith := func(results ...resourceapi.DeviceRequestAllocationResult) PreparedClaim {
		return PreparedClaim{Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{Results: results},
			},
		}}
	}

	completedWith := func(results ...resourceapi.DeviceRequestAllocationResult) *Checkpoint {
		completed := claimWith(results...)
		completed.CheckpointState = ClaimCheckpointStatePrepareCompleted
		return &Checkpoint{V3: &CheckpointV3{PreparedClaims: PreparedClaimsByUID{"completed": completed}}}
	}

	// A device name is unique only within the driver's pool. This one is also
	// allocatable here, so only the driver check keeps it out.
	t.Run("another driver's MIG-shaped name", func(t *testing.T) {
		state, nvmllib := newState()

		pc := claimWith(
			resourceapi.DeviceRequestAllocationResult{Driver: "other.driver.com", Device: "gpu-0-mig-2g20gb-14-0"},
			resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Device: ownedMIG},
		)

		err := state.rollbackPartiallyPreparedMIGDevices(context.Background(), "claim-uid", pc,
			completedWith(resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Device: ownedMIG}))

		require.NoError(t, err)
		require.Zero(t, nvmllib.deviceGetHandleByUUIDCalls, "another driver's result must not reach MIG teardown")
	})

	// Without this the case above would also pass if the loop skipped everything.
	t.Run("our own MIG name", func(t *testing.T) {
		state, nvmllib := newState()

		pc := claimWith(resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Device: ownedMIG})

		err := state.rollbackPartiallyPreparedMIGDevices(context.Background(), "claim-uid", pc,
			&Checkpoint{V3: &CheckpointV3{PreparedClaims: PreparedClaimsByUID{}}})

		require.NoError(t, err)
		require.Equal(t, 1, nvmllib.deviceGetHandleByUUIDCalls, "our own result must still reach MIG teardown")
	})

	// The completed claim is what keeps ownedMIG out of the first case.
	t.Run("our own MIG name held by a completed claim", func(t *testing.T) {
		state, nvmllib := newState()

		pc := claimWith(resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Device: ownedMIG})

		err := state.rollbackPartiallyPreparedMIGDevices(context.Background(), "claim-uid", pc,
			completedWith(resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Device: ownedMIG}))

		require.NoError(t, err)
		require.Zero(t, nvmllib.deviceGetHandleByUUIDCalls, "a device held by a completed claim must not reach MIG teardown")
	})

	// Same name, but the completed claim got it from another driver.
	t.Run("our own MIG name in another driver's result of a completed claim", func(t *testing.T) {
		state, nvmllib := newState()

		pc := claimWith(resourceapi.DeviceRequestAllocationResult{Driver: DriverName, Device: ownedMIG})

		err := state.rollbackPartiallyPreparedMIGDevices(t.Context(), "claim-uid", pc,
			completedWith(resourceapi.DeviceRequestAllocationResult{Driver: "other.driver.com", Device: ownedMIG}))

		require.NoError(t, err)
		require.Equal(t, 1, nvmllib.deviceGetHandleByUUIDCalls, "another driver's result must not keep our device")
	})
}

// The startup keep-list, walked over a GPU that holds one MIG device.
func TestDestroyUnknownMIGDevicesIgnoresOtherDrivers(t *testing.T) {
	enableDynamicMIGForTest(t)

	const live = "gpu-2-mig-1g5gb-19-2"

	tests := map[string]struct {
		driver       string
		wantTeardown bool
	}{
		"a completed claim of ours holds the device": {
			driver: DriverName,
		},
		"another driver's result names the device": {
			driver:       "other.driver.com",
			wantTeardown: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var events []string
			gi := &fakeNVMLGpuInstance{
				info:      nvml.GpuInstanceInfo{Id: 3, ProfileId: 19, Placement: nvml.GpuInstancePlacement{Start: 2, Size: 1}},
				ci:        &fakeNVMLComputeInstance{info: nvml.ComputeInstanceInfo{Id: 4, ProfileId: 7}, events: &events},
				ciProfile: nvml.ComputeInstanceProfileInfo{Id: 7},
				events:    &events,
			}
			gpu := &fakeNVMLGPU{
				minor:     1,
				migDevice: &fakeNVMLMigDevice{giID: 3, ciID: 4, uuid: "MIG-0"},
				gi:        gi,
				giProfile: nvml.GpuInstanceProfileInfo{Id: 19},
				events:    &events,
			}
			parent := &GpuInfo{UUID: "GPU-0", index: 0, minor: 1, migEnabled: true, migProfiles: []*MigProfileInfo{{profile: testMigProfile()}}}

			state := newCleanupTestDeviceState(t, &Checkpoint{V3: &CheckpointV3{PreparedClaims: PreparedClaimsByUID{
				"completed": {
					CheckpointState: ClaimCheckpointStatePrepareCompleted,
					Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{
							{Driver: DriverName, Device: "gpu-1"},
							{Driver: tc.driver, Device: live},
						}},
					}},
				},
			}}})
			device := fakeNVDevice{uuid: parent.UUID, migEnabled: true}
			pciBusID, err := device.GetPCIBusID()
			require.NoError(t, err)
			indexer := NewGPUIndexer(maxIndices)
			// The checkpoint uses the reserved index even when NVML visits this GPU first.
			require.Equal(t, 2, indexer.Reserve(2, pciBusID))
			state.nvdevlib = &deviceLib{
				Interface:      fakeNVMLDeviceLib{device: device},
				nvmllib:        &mockNVMLLibrary{devices: map[string]nvml.Device{parent.UUID: gpu}},
				gpuInfosByUUID: map[string]*GpuInfo{parent.UUID: parent},
				gpuIndexer:     indexer,
			}

			state.DestroyUnknownMIGDevices(t.Context())

			if tc.wantTeardown {
				require.Equal(t, []string{"destroy-ci", "destroy-gi"}, events)
			} else {
				require.Empty(t, events)
			}
		})
	}
}

// Startup garbage collection must also reach a GI left without a CI (and so
// without a MIG device handle), e.g. after the plugin crashed between GI and
// CI creation.
func TestDestroyUnknownMIGDevicesGPUInstanceWithoutComputeInstance(t *testing.T) {
	enableDynamicMIGForTest(t)

	const live = "gpu-0-mig-1g5gb-19-2"

	tests := map[string]struct {
		hasCI       bool
		checkpoint  *Checkpoint
		wantDestroy bool
	}{
		"orphan GI with no CI and an empty checkpoint is destroyed": {
			checkpoint:  &Checkpoint{V3: &CheckpointV3{PreparedClaims: PreparedClaimsByUID{}}},
			wantDestroy: true,
		},
		"GI with a CI held by a completed claim is kept": {
			hasCI: true,
			checkpoint: &Checkpoint{V3: &CheckpointV3{PreparedClaims: PreparedClaimsByUID{
				"completed": {
					CheckpointState: ClaimCheckpointStatePrepareCompleted,
					Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{
							{Driver: DriverName, Device: live},
						}},
					}},
				},
			}}},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var events []string
			gi := &fakeNVMLGpuInstance{
				info:                  nvml.GpuInstanceInfo{Id: 3, ProfileId: 19, Placement: nvml.GpuInstancePlacement{Start: 2, Size: 1}},
				ciProfile:             nvml.ComputeInstanceProfileInfo{Id: 7},
				getComputeInstanceRet: nvml.ERROR_NOT_FOUND,
				events:                &events,
			}
			gpu := &fakeNVMLGPU{
				gi:        gi,
				giProfile: nvml.GpuInstanceProfileInfo{Id: 19},
				events:    &events,
			}
			if tc.hasCI {
				ci := &fakeNVMLComputeInstance{info: nvml.ComputeInstanceInfo{Id: 4, ProfileId: 7}, events: &events}
				gi.ci = ci
				gi.getComputeInstanceRet = nvml.SUCCESS
				gi.computeInstances = map[uint32][]nvml.ComputeInstance{7: {ci}}
				gpu.migDevice = &fakeNVMLMigDevice{giID: 3, ciID: 4, uuid: "MIG-0"}
			}
			parent := &GpuInfo{UUID: "GPU-0", migEnabled: true, migProfiles: []*MigProfileInfo{{profile: testMigProfile()}}}

			state := newCleanupTestDeviceState(t, tc.checkpoint)
			device := fakeNVDevice{uuid: parent.UUID, migEnabled: true}
			pciBusID, err := device.GetPCIBusID()
			require.NoError(t, err)
			indexer := NewGPUIndexer(maxIndices)
			require.Equal(t, 0, indexer.Reserve(0, pciBusID))
			state.nvdevlib = &deviceLib{
				Interface:      fakeNVMLDeviceLib{device: device},
				nvmllib:        &mockNVMLLibrary{devices: map[string]nvml.Device{parent.UUID: gpu}},
				gpuInfosByUUID: map[string]*GpuInfo{parent.UUID: parent},
				gpuIndexer:     indexer,
			}

			state.DestroyUnknownMIGDevices(t.Context())

			require.NotEmpty(t, gi.ciProfileCalls, "cleanup must inspect the GPU instance even when it is kept")
			if tc.wantDestroy {
				require.Equal(t, []string{"destroy-gi"}, events)
			} else {
				require.Empty(t, events)
			}
		})
	}
}

// A completed claim whose allocation is missing from the checkpoint still
// holds whatever it was prepared with, so nothing may be torn down on its
// behalf until that can be told apart from holding nothing.
func TestCheckpointedClaimThatCannotBeAccountedFor(t *testing.T) {
	enableDynamicMIGForTest(t)

	const owned = "gpu-0-mig-1g10gb-19-0"
	preparedWith := func(name DeviceName) PreparedDevices {
		return PreparedDevices{{Devices: PreparedDeviceList{newPreparedMigDevice(name, "MIG-0000")}}}
	}
	completed := func(claim PreparedClaim) PreparedClaimsByUID {
		claim.CheckpointState = ClaimCheckpointStatePrepareCompleted
		return PreparedClaimsByUID{"completed": claim}
	}

	// The device under test sits on GPU-0, whose parent resolves by PCI bus ID
	// as well as by minor. The UUID that reaches NVML is then the evidence for
	// how far the scan got, and it is a specific one.
	target := &MigSpecTuple{ParentMinor: 0, ParentPCIBusID: "0000:01:00.0", ProfileID: 19}
	lookingUp := func() (*DeviceState, *mockNVMLLibrary) {
		nvmllib := &mockNVMLLibrary{deviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) {
			return nil, nvml.ERROR_NOT_FOUND
		}}
		return &DeviceState{nvdevlib: &deviceLib{
			nvmllib: nvmllib,
			gpuInfosByUUID: map[string]*GpuInfo{
				"GPU-0": {UUID: "GPU-0", index: 0, minor: 0, pciBusID: "0000:01:00.0"},
				"GPU-1": {UUID: "GPU-1", index: 1, minor: 1, pciBusID: "0000:02:00.0"},
			},
			gpuUUIDbyPCIBusID: map[PCIBusID]string{"0000:01:00.0": "GPU-0", "0000:02:00.0": "GPU-1"},
		}, perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
			"0000:01:00.0": {owned: {MigDynamic: newMigSpec(0, 0, 19, 0, "0000:01:00.0")}},
			"0000:02:00.0": {"gpu-1-mig-1g10gb-19-0": {MigDynamic: newMigSpec(1, 1, 19, 0, "0000:02:00.0")}},
		}}}, nvmllib
	}

	t.Run("the teardown routine leaves the GPUs alone", func(t *testing.T) {
		visited := 0
		state := newCleanupTestDeviceState(t, &Checkpoint{V3: &CheckpointV3{
			PreparedClaims: completed(PreparedClaim{}),
		}})
		state.nvdevlib = &deviceLib{Interface: fakeNVMLDeviceLib{visited: &visited}}

		state.DestroyUnknownMIGDevices(t.Context())

		require.Zero(t, visited, "a keep-list that cannot be completed MUST NOT reach the device walk")
	})

	t.Run("the device stays when the claim holding it cannot be read", func(t *testing.T) {
		state, nvmllib := lookingUp()

		err := state.deleteMigDevIfExistsAndNotUsedByCompletedClaim(target, owned, completed(PreparedClaim{}))

		require.NoError(t, err)
		require.Empty(t, nvmllib.deviceGetHandleByUUIDArgs, "teardown MUST NOT be attempted")
	})

	t.Run("prepared devices answer for a claim with no allocation", func(t *testing.T) {
		state, nvmllib := lookingUp()

		err := state.deleteMigDevIfExistsAndNotUsedByCompletedClaim(
			target, owned, completed(PreparedClaim{PreparedDevices: preparedWith(owned)}))

		require.NoError(t, err)
		require.Empty(t, nvmllib.deviceGetHandleByUUIDArgs, "the device is in use, teardown MUST NOT be attempted")
	})

	// Without this the two cases above would pass just as well if the scan
	// never told the two apart and kept every device.
	t.Run("a device no prepared claim names reaches the teardown lookup", func(t *testing.T) {
		state, nvmllib := lookingUp()

		err := state.deleteMigDevIfExistsAndNotUsedByCompletedClaim(
			target, owned, completed(PreparedClaim{PreparedDevices: preparedWith("gpu-1-mig-1g10gb-19-0")}))

		require.Error(t, err, "the lookup is attempted and the stubbed NVML refuses it")
		require.Equal(t, []string{"GPU-0"}, nvmllib.deviceGetHandleByUUIDArgs, "the parent of the device under test")
	})

	// Reading a prepared device through CanonicalName() would panic on an entry
	// this malformed, and the readable device beside it is what let a partial
	// keep-list pass for a complete one.
	t.Run("a readable device beside an unreadable one", func(t *testing.T) {
		visited := 0
		// Legacy checkpoints may contain malformed devices. Their recovery path
		// must still refuse destructive teardown; V3 rejects these on read/write.
		state := newCleanupTestDeviceState(t, nil)
		v2, err := convertCheckpoint[CheckpointV2]((&CheckpointV3{
			PreparedClaims: completed(PreparedClaim{PreparedDevices: PreparedDevices{
				{Devices: PreparedDeviceList{newPreparedMigDevice(owned, "MIG-0000"), {}, {Mig: &PreparedMigDevice{}}}},
			}}),
		}).payload())
		require.NoError(t, err)
		legacy := &Checkpoint{V2: &v2, V1: v2.ToV1()}
		require.NoError(t, legacy.SetChecksumV1())
		require.NoError(t, legacy.SetChecksumV2())
		require.NoError(t, state.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFileBasename, legacyCheckpointForTest{legacy}))
		state.nvdevlib = &deviceLib{Interface: fakeNVMLDeviceLib{visited: &visited}}

		require.NotPanics(t, func() { state.DestroyUnknownMIGDevices(t.Context()) })
		require.Zero(t, visited, "a claim we still cannot read MUST NOT reach the device walk")
	})

	// Without this the teardown cases above would pass if the routine never ran.
	t.Run("prepared devices let the teardown routine run", func(t *testing.T) {
		visited := 0
		state := newCleanupTestDeviceState(t, &Checkpoint{V3: &CheckpointV3{
			PreparedClaims: completed(PreparedClaim{PreparedDevices: preparedWith(owned)}),
		}})
		state.nvdevlib = &deviceLib{
			Interface: fakeNVMLDeviceLib{visited: &visited},
			nvmllib:   &mockNVMLLibrary{},
		}

		state.DestroyUnknownMIGDevices(t.Context())

		require.Equal(t, 1, visited, "a claim its prepared devices answer for MUST reach the device walk")
	})

	t.Run("partial rollback has nothing left to derive", func(t *testing.T) {
		state := &DeviceState{}

		err := state.rollbackPartiallyPreparedMIGDevices(t.Context(), "claim-uid", PreparedClaim{},
			&Checkpoint{V3: &CheckpointV3{PreparedClaims: PreparedClaimsByUID{}}})

		require.NoError(t, err)
	})
}

func TestUnprepareDevicesTimeSliceReset(t *testing.T) {
	gates := map[string]bool{
		string(featuregates.TimeSlicingSettings): true,
		string(featuregates.MPSSupport):          false,
		string(featuregates.PassthroughSupport):  false,
	}
	original := map[string]bool{}
	for gate := range gates {
		original[gate] = featuregates.Enabled(featuregate.Feature(gate))
	}
	require.NoError(t, featuregates.FeatureGates().SetFromMap(gates))
	t.Cleanup(func() {
		require.NoError(t, featuregates.FeatureGates().SetFromMap(original))
	})

	newState := func(smi fakeSMI) *DeviceState {
		l := &deviceLib{nvidiaSMIPath: smi.path, driverLibraryPath: smi.libPath}
		return &DeviceState{nvdevlib: l, tsManager: NewTimeSlicingManager(l)}
	}
	devices := PreparedDevices{
		&PreparedDeviceGroup{Devices: PreparedDeviceList{newPreparedGpu("gpu-0", "GPU-0000")}},
	}
	claim := &PreparedClaim{PreparedDevices: devices}

	// newClaim returns a completed claim on gpu-0. Admin-access claims carry no
	// config, so their timeSliceApplied stays nil like a legacy checkpoint.
	newClaim := func(adminAccess bool, timeSliceApplied *bool) PreparedClaim {
		return PreparedClaim{
			CheckpointState: ClaimCheckpointStatePrepareCompleted,
			Status: resourceapi.ResourceClaimStatus{
				Allocation: &resourceapi.AllocationResult{
					Devices: resourceapi.DeviceAllocationResult{
						Results: []resourceapi.DeviceRequestAllocationResult{
							{Driver: DriverName, Device: "gpu-0", AdminAccess: ptr.To(adminAccess)},
						},
					},
				},
			},
			PreparedDevices: PreparedDevices{
				&PreparedDeviceGroup{
					Devices:     PreparedDeviceList{newPreparedGpu("gpu-0", "GPU-0000")},
					ConfigState: DeviceConfigState{TimeSliceApplied: timeSliceApplied},
				},
			},
		}
	}

	t.Run("resets the GPU to the default time slice", func(t *testing.T) {
		smi := newFakeSMI(t, 0)

		_, err := newState(smi).unprepareDevices(context.Background(), kubeletplugin.NamespacedObject{UID: "claim-uid"}, claim, &Checkpoint{})
		require.NoError(t, err)

		invocations := smi.invocations(t)
		require.Len(t, invocations, 2)
		require.Contains(t, invocations[1], "compute-policy -i GPU-0000 --set-timeslice 0")
	})

	t.Run("an admin-access claim does not reset a GPU a workload claim still holds", func(t *testing.T) {
		smi := newFakeSMI(t, 0)
		admin := newClaim(true, nil)
		checkpoint := &Checkpoint{V3: &CheckpointV3{PreparedClaims: PreparedClaimsByUID{
			"claim-admin":    admin,
			"claim-workload": newClaim(false, ptr.To(true)),
		}}}

		_, err := newState(smi).unprepareDevices(context.Background(), kubeletplugin.NamespacedObject{UID: "claim-admin"}, &admin, checkpoint)
		require.NoError(t, err)

		require.Empty(t, smi.invocations(t))
	})

	t.Run("an admin-access claim alone does not reset the GPU", func(t *testing.T) {
		smi := newFakeSMI(t, 0)
		admin := newClaim(true, nil)
		checkpoint := &Checkpoint{V3: &CheckpointV3{PreparedClaims: PreparedClaimsByUID{"claim-admin": admin}}}

		_, err := newState(smi).unprepareDevices(context.Background(), kubeletplugin.NamespacedObject{UID: "claim-admin"}, &admin, checkpoint)
		require.NoError(t, err)

		require.Empty(t, smi.invocations(t))
	})

	t.Run("a GPU another claim still holds is not reset without consumable shares", func(t *testing.T) {
		smi := newFakeSMI(t, 0)
		legacy := newClaim(false, nil)
		checkpoint := &Checkpoint{V3: &CheckpointV3{PreparedClaims: PreparedClaimsByUID{
			"claim-legacy":   legacy,
			"claim-workload": newClaim(false, ptr.To(true)),
		}}}

		_, err := newState(smi).unprepareDevices(context.Background(), kubeletplugin.NamespacedObject{UID: "claim-legacy"}, &legacy, checkpoint)
		require.NoError(t, err)

		require.Empty(t, smi.invocations(t))
	})

	t.Run("a workload claim resets the GPU while an admin-access claim holds it", func(t *testing.T) {
		smi := newFakeSMI(t, 0)
		workload := newClaim(false, ptr.To(true))
		checkpoint := &Checkpoint{V3: &CheckpointV3{PreparedClaims: PreparedClaimsByUID{
			"claim-admin":    newClaim(true, nil),
			"claim-workload": workload,
		}}}

		_, err := newState(smi).unprepareDevices(context.Background(), kubeletplugin.NamespacedObject{UID: "claim-workload"}, &workload, checkpoint)
		require.NoError(t, err)

		invocations := smi.invocations(t)
		require.Len(t, invocations, 2)
		require.Contains(t, invocations[1], "compute-policy -i GPU-0000 --set-timeslice 0")
	})

	t.Run("an unsupported time-slice reset does not fail unprepare", func(t *testing.T) {
		// nvidia-smi exits with 3 when the operation is not available on the
		// target device.
		smi := newFakeSMI(t, 3)

		_, err := newState(smi).unprepareDevices(context.Background(), kubeletplugin.NamespacedObject{UID: "claim-uid"}, claim, &Checkpoint{})
		require.NoError(t, err)
	})

	t.Run("an unsupported GPU does not stop the reset of the other GPUs", func(t *testing.T) {
		// The stub exits with 3 only for the time-slice call on GPU-0000.
		smi := newFakeSMI(t, 0)
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s|%%s\\n' \"$LD_PRELOAD\" \"$*\" >> %q\ncase \"$*\" in *\"-i GPU-0000 --set-timeslice\"*) exit 3;; esac\nexit 0\n", smi.logPath)
		require.NoError(t, os.WriteFile(smi.path, []byte(script), 0o755))
		group := PreparedDevices{
			&PreparedDeviceGroup{Devices: PreparedDeviceList{
				newPreparedGpu("gpu-0", "GPU-0000"),
				newPreparedGpu("gpu-1", "GPU-0001"),
			}},
		}

		_, err := newState(smi).unprepareDevices(context.Background(), kubeletplugin.NamespacedObject{UID: "claim-uid"}, &PreparedClaim{PreparedDevices: group}, &Checkpoint{})
		require.NoError(t, err)

		invocations := strings.Join(smi.invocations(t), "\n")
		require.Contains(t, invocations, "compute-policy -i GPU-0000 --set-timeslice 0")
		require.Contains(t, invocations, "compute-policy -i GPU-0001 --set-timeslice 0")
	})

	t.Run("a failure on a later GPU still fails unprepare", func(t *testing.T) {
		// GPU-0000 is unsupported; GPU-0001 fails with a different error.
		smi := newFakeSMI(t, 0)
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s|%%s\\n' \"$LD_PRELOAD\" \"$*\" >> %q\ncase \"$*\" in *\"-i GPU-0000 --set-timeslice\"*) exit 3;; *\"-i GPU-0001 --set-timeslice\"*) exit 4;; esac\nexit 0\n", smi.logPath)
		require.NoError(t, os.WriteFile(smi.path, []byte(script), 0o755))
		group := PreparedDevices{
			&PreparedDeviceGroup{Devices: PreparedDeviceList{
				newPreparedGpu("gpu-0", "GPU-0000"),
				newPreparedGpu("gpu-1", "GPU-0001"),
			}},
		}

		_, err := newState(smi).unprepareDevices(context.Background(), kubeletplugin.NamespacedObject{UID: "claim-uid"}, &PreparedClaim{PreparedDevices: group}, &Checkpoint{})
		require.Error(t, err)
	})

	t.Run("other nvidia-smi failures still fail unprepare", func(t *testing.T) {
		smi := newFakeSMI(t, 4)

		_, err := newState(smi).unprepareDevices(context.Background(), kubeletplugin.NamespacedObject{UID: "claim-uid"}, claim, &Checkpoint{})
		require.Error(t, err)
	})
}

type testCompletedUnprepareMonitor struct {
	events     *[]string
	suspendErr error
}

func (m testCompletedUnprepareMonitor) Suspend() error {
	*m.events = append(*m.events, "suspend")
	return m.suspendErr
}

func (m testCompletedUnprepareMonitor) Resume() {
	*m.events = append(*m.events, "resume")
}

func TestCompletedUnprepareRediscoversVfioAfterNativeCleanup(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.PassthroughSupport, true)
	setVfioTestFeatureGate(t, featuregates.DynamicMIG, true)
	setVfioTestFeatureGate(t, featuregates.MPSSupport, false)
	setVfioTestFeatureGate(t, featuregates.TimeSlicingSettings, false)
	setVfioTestFeatureGate(t, featuregates.FabricManagerPartitioning, true)
	// An address that cannot exist in host sysfs keeps the bind mock independent of hardware.
	const pci = "test-completed-unprepare"
	const migParent = "GPU-mig-parent"

	for name, tc := range map[string]struct {
		monitor          bool
		fabricManager    bool
		migLookupOK      bool
		nativeFirst      bool
		nativeOnly       bool
		failPersistence  bool
		suspendErr       error
		wantErr          error
		wantTaintRemoved bool
		keepCheckpoint   bool
		steps            string
	}{
		"monitor enabled": {monitor: true, migLookupOK: true, steps: "suspend rebind restore-persistence destroy-ci destroy-gi set-mig-mode rediscover resume"},
		"monitor disabled": {
			fabricManager: true, migLookupOK: true,
			steps: "rebind restore-persistence destroy-ci destroy-gi set-mig-mode rediscover deactivate-fm",
		},
		"native cleanup failure after VFIO": {
			monitor: true, wantErr: nvml.ERROR_NOT_FOUND, steps: "suspend rebind restore-persistence resume",
		},
		"native cleanup before VFIO": {
			monitor: true, fabricManager: true, migLookupOK: true, nativeFirst: true, wantTaintRemoved: true,
			steps: "destroy-ci destroy-gi set-mig-mode suspend rebind restore-persistence rediscover resume deactivate-fm",
		},
		"native cleanup failure before VFIO": {
			monitor: true, nativeFirst: true, wantErr: nvml.ERROR_NOT_FOUND, keepCheckpoint: true,
		},
		"suspend failure after native cleanup": {
			monitor: true, migLookupOK: true, nativeFirst: true, suspendErr: nvml.ERROR_UNKNOWN,
			wantErr: nvml.ERROR_UNKNOWN, keepCheckpoint: true, steps: "destroy-ci destroy-gi set-mig-mode suspend",
		},
		"persistence failure after rebind": {
			monitor: true, fabricManager: true, migLookupOK: true, failPersistence: true, wantErr: nvml.ERROR_UNKNOWN,
			keepCheckpoint: true, steps: "suspend rebind restore-persistence resume",
		},
		"native-only claim": {
			monitor: true, migLookupOK: true, nativeOnly: true, keepCheckpoint: true, steps: "destroy-ci destroy-gi set-mig-mode",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			var events []string
			state := newSliceCheckpointTestState(t)
			require.NoError(t, state.createSliceCheckpoint(ctx, &SliceCheckpoint{V1: &SliceCheckpointV1{
				SliceByPCIBusID: ResourceSliceByPCIBusIDV1{pci: {}},
			}}))

			returned := fakeNVDevice{uuid: "GPU-returned"}
			nvmlLib := &mockNVMLLibrary{}
			nvmlLib.deviceGetHandleByPciBusIdFunc = func(address string) (nvml.Device, nvml.Return) {
				require.Equal(t, pci, address)
				checkpoint, err := state.getSliceCheckpoint(ctx)
				require.NoError(t, err)
				if nvmlLib.deviceGetHandleByPciBusIdCalls == 1 {
					require.Contains(t, checkpoint.V1.SliceByPCIBusID, pci)
					events = append(events, "restore-persistence")
					if tc.failPersistence {
						return nil, nvml.ERROR_UNKNOWN
					}
					return &persistenceTestGPU{mode: nvml.FEATURE_ENABLED}, nvml.SUCCESS
				}
				require.NotContains(t, checkpoint.V1.SliceByPCIBusID, pci)
				events = append(events, "rediscover")
				return returned, nvml.SUCCESS
			}
			if tc.migLookupOK {
				nvmlLib.devices = map[string]nvml.Device{migParent: &fakeNVMLGPU{
					gi: &fakeNVMLGpuInstance{
						ci:     &fakeNVMLComputeInstance{events: &events},
						events: &events,
					},
					events: &events,
				}}
			}
			lib := &deviceLib{
				Interface: fakeNVMLDeviceLib{device: returned},
				nvmllib:   nvmlLib,
				nvpasst: bindingTestPassthrough{bind: func(_, _ string) error {
					events = append(events, "rebind")
					return nil
				}},
				gpuInfosByUUID:    map[string]*GpuInfo{migParent: {UUID: migParent}},
				gpuUUIDbyPCIBusID: make(map[PCIBusID]string),
				vfioEnabled:       true,
			}
			vfio := &AllocatableDevice{Vfio: &VfioDeviceInfo{PciBusID: pci}}
			state.nvdevlib = lib
			state.vfioPciManager = NewVfioPciManager("", "", lib, true)
			state.cdi = &CDIHandler{specCache: utilcache.NewExpiring()}
			if tc.monitor {
				state.nvmlHealthMonitor = testCompletedUnprepareMonitor{events: &events, suspendErr: tc.suspendErr}
			}
			state.perGPUAllocatable = &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
				pci: {vfio.CanonicalName(): vfio},
			}}
			if tc.wantTaintRemoved {
				state.perGPUAllocatable.allocatablesMap["test-mig-parent"] = AllocatableDevices{
					"mig-1": {
						MigDynamic: &MigSpec{},
						taints:     []resourceapi.DeviceTaint{{Key: TaintKeyXID, Value: "48", Effect: resourceapi.DeviceTaintEffectNoSchedule}},
					},
				}
			}
			devices := PreparedDevices{
				{Devices: PreparedDeviceList{{Vfio: &PreparedVfioDevice{Device: &CheckpointedDevice{DeviceName: vfio.CanonicalName()}}}}},
				{Devices: PreparedDeviceList{{Mig: &PreparedMigDevice{
					Concrete: &MigLiveTuple{ParentUUID: migParent, MigUUID: "MIG-1"},
					Device:   &CheckpointedDevice{DeviceName: "mig-1"},
				}}}},
			}
			if tc.nativeFirst {
				devices[0], devices[1] = devices[1], devices[0]
			}
			if tc.nativeOnly {
				devices = devices[1:]
			}
			claim := &PreparedClaim{PreparedDevices: devices}
			if tc.fabricManager {
				client := &testFMClient{
					partitions: []fabricmanager.Partition{{
						ID: 1, IsActive: true, GPUs: []fabricmanager.PartitionGPU{{PhysicalID: 1, UUID: returned.uuid}},
					}},
					onDeactivate: func() error {
						events = append(events, "deactivate-fm")
						return nil
					},
				}
				manager, err := fabricmanager.Open(client)
				require.NoError(t, err)
				state.fmManager = manager
				claim.Status.Allocation = &resourceapi.AllocationResult{
					Devices: resourceapi.DeviceAllocationResult{
						Results: []resourceapi.DeviceRequestAllocationResult{{Driver: DriverName, Device: vfio.CanonicalName()}},
					},
				}
			}
			claimRef := kubeletplugin.NamespacedObject{
				NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim"},
				UID:            "completed-claim",
			}
			taintRemoved, err := state.unprepareDevices(ctx, claimRef, claim, &Checkpoint{})
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.wantErr)
				require.ErrorContains(t, err, "failed to unprepare devices for claim default/claim:completed-claim: ")
			}
			require.Equal(t, tc.wantTaintRemoved, taintRemoved)
			require.Equal(t, strings.Join(strings.Fields(tc.steps), " "), strings.Join(events, " "))
			if tc.keepCheckpoint {
				checkpoint, err := state.getSliceCheckpoint(ctx)
				require.NoError(t, err)
				require.Contains(t, checkpoint.V1.SliceByPCIBusID, pci)
			}
		})
	}
}

// A claim whose MPS control daemon never became ready stays in PrepareStarted.
// Unpreparing it must still stop the daemon that Prepare() started.
func TestUnpreparePartiallyPreparedClaimStopsMpsControlDaemon(t *testing.T) {
	gates := map[string]bool{
		string(featuregates.MPSSupport):         true,
		string(featuregates.PassthroughSupport): false,
		string(featuregates.DynamicMIG):         false,
	}
	original := map[string]bool{}
	for gate := range gates {
		original[gate] = featuregates.Enabled(featuregate.Feature(gate))
	}
	require.NoError(t, featuregates.FeatureGates().SetFromMap(gates))
	t.Cleanup(func() {
		require.NoError(t, featuregates.FeatureGates().SetFromMap(original))
	})

	cases := map[string]struct {
		started      bool
		dynamicMIG   bool
		failFirstSMI bool
		// otherClaim adds a completed claim on the same GPU, with an MPS
		// daemon if otherMps.
		otherClaim   bool
		otherMps     bool
		wantSMICalls int
	}{
		"stops started daemon": {
			started:      true,
			wantSMICalls: 1,
		},
		"noop when daemon was never started": {
			started:      false,
			wantSMICalls: 0,
		},
		"skips dynamic MIG group without panicking": {
			dynamicMIG:   true,
			wantSMICalls: 0,
		},
		"retries cleanup after compute mode reset failure": {
			started:      true,
			failFirstSMI: true,
			wantSMICalls: 1,
		},
		"keeps compute mode of GPU used by another MPS claim": {
			started:      true,
			otherClaim:   true,
			otherMps:     true,
			wantSMICalls: 0,
		},
		"resets compute mode of GPU used by another non-MPS claim": {
			started:      true,
			otherClaim:   true,
			wantSMICalls: 1,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			const claimUID = "claim-uid"
			deviceName := "gpu-0"
			dev := &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-0000"}}
			rawConfig := `{"apiVersion":"resource.nvidia.com/v1beta1","kind":"GpuConfig","sharing":{"strategy":"MPS"}}`
			if tc.dynamicMIG {
				deviceName = "gpu-0-mig-1g5gb-0-0"
				dev = &AllocatableDevice{MigDynamic: &MigSpec{}}
				rawConfig = `{"apiVersion":"resource.nvidia.com/v1beta1","kind":"MigDeviceConfig","sharing":{"strategy":"MPS"}}`
			}

			clientset := k8sfake.NewSimpleClientset()
			smiExit := 0
			if tc.failFirstSMI {
				smiExit = 1
			}
			smi := newFakeSMI(t, smiExit)
			cfg := &Config{
				flags: &Flags{
					nodeName:                    "node-a",
					namespace:                   "dra-driver",
					kubeletPluginsDirectoryPath: t.TempDir(),
				},
				clientsets: pkgflags.ClientSets{Core: clientset},
			}
			nvdevlib := &deviceLib{nvidiaSMIPath: smi.path, driverLibraryPath: smi.libPath}
			state := &DeviceState{
				config:     cfg,
				nvdevlib:   nvdevlib,
				mpsManager: NewMpsManager(cfg, nvdevlib, "/", MpsControlDaemonTemplatePath),
				perGPUAllocatable: &PerGPUAllocatableDevices{
					allocatablesMap: map[PCIBusID]AllocatableDevices{"0000:01:00.0": {deviceName: dev}},
				},
			}

			var daemon *MpsControlDaemon
			if tc.started {
				daemon = state.mpsManager.NewMpsControlDaemon(claimUID, AllocatableDevices{deviceName: dev})
				require.NoError(t, os.MkdirAll(daemon.shmDir, 0o755))
				_, err := clientset.AppsV1().Deployments(daemon.namespace).Create(
					context.Background(),
					&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: daemon.name, Namespace: daemon.namespace}},
					metav1.CreateOptions{},
				)
				require.NoError(t, err)
			}

			pc := PreparedClaim{
				CheckpointState: ClaimCheckpointStatePrepareStarted,
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{
								{Request: "mps-dev", Driver: DriverName, Device: deviceName},
							},
							Config: []resourceapi.DeviceAllocationConfiguration{{
								Source:   resourceapi.AllocationConfigSourceClaim,
								Requests: []string{"mps-dev"},
								DeviceConfiguration: resourceapi.DeviceConfiguration{
									Opaque: &resourceapi.OpaqueDeviceConfiguration{
										Driver:     DriverName,
										Parameters: runtime.RawExtension{Raw: []byte(rawConfig)},
									},
								},
							}},
						},
					},
				},
			}

			var checkpoint *Checkpoint
			if tc.otherClaim {
				otherGroup := &PreparedDeviceGroup{
					Devices: PreparedDeviceList{{Gpu: &PreparedGpu{Info: &GpuLiveTuple{UUID: "GPU-0000"}}}},
				}
				if tc.otherMps {
					otherGroup.ConfigState.MpsControlDaemonID = "other-claim-uid-abcde"
				}
				checkpoint = &Checkpoint{V3: &CheckpointV3{PreparedClaims: PreparedClaimsByUID{
					"other-claim-uid": {
						CheckpointState: ClaimCheckpointStatePrepareCompleted,
						PreparedDevices: PreparedDevices{otherGroup},
					},
				}}}
			}

			if tc.failFirstSMI {
				require.Error(t, state.unpreparePartiallyPreparedClaim(context.Background(), claimUID, pc, checkpoint))
				require.DirExists(t, daemon.rootDir)
				smi = newFakeSMI(t, 0)
				nvdevlib.nvidiaSMIPath = smi.path
			}

			require.NoError(t, state.unpreparePartiallyPreparedClaim(context.Background(), claimUID, pc, checkpoint))

			if daemon != nil {
				_, err := clientset.AppsV1().Deployments(daemon.namespace).Get(context.Background(), daemon.name, metav1.GetOptions{})
				require.True(t, apierrors.IsNotFound(err), "MPS control daemon deployment should be deleted, got err=%v", err)
				require.NoDirExists(t, daemon.rootDir)
			}
			require.Len(t, smi.invocations(t), tc.wantSMICalls)
			if tc.wantSMICalls > 0 {
				require.Contains(t, smi.invocations(t)[0], "-i GPU-0000 -c DEFAULT")
			}
		})
	}
}
