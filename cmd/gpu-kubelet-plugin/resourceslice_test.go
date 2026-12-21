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
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
	cperrors "k8s.io/kubernetes/pkg/kubelet/checkpointmanager/errors"

	configapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/v1beta1"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flock"
)

func TestGenerateSliceForGPU(t *testing.T) {
	const pci = "0000:01:00.0"
	gpu := &AllocatableDevice{Gpu: newPartTestGpu(PartCapacityMap{
		"memory":          intcap(int64(20) << 30),
		"multiprocessors": intcap(56),
	}, 2)}
	mig := &AllocatableDevice{MigDynamic: newPartTestMigSpec(gpu.Gpu, 0, 1)}
	gpuName, migName := gpu.CanonicalName(), mig.CanonicalName()
	live := AllocatableDevices{migName: mig, gpuName: gpu}
	checkpointed := resourceslice.Slice{
		Devices:        []resourceapi.Device{{Name: "gpu-vfio-0"}},
		SharedCounters: []resourceapi.CounterSet{{Name: "stored-counters"}},
	}
	stored := map[string]resourceslice.Slice{pci: checkpointed}
	otherGPU := map[string]resourceslice.Slice{"0000:02:00.0": checkpointed}
	setVfioTestFeatureGate(t, featuregates.PassthroughSupport, false)
	wantLive := resourceslice.Slice{
		Devices:        []resourceapi.Device{gpu.PartGetDevice(nil), mig.PartGetDevice(nil)},
		SharedCounters: gpu.Gpu.PartSharedCounterSets(),
	}
	wantPassthroughLive := wantLive.DeepCopy()
	fullShare := resourceapi.Counter{Value: intcap(100).Value}
	wantPassthroughLive.SharedCounters[0].Counters["gpu-share"] = fullShare
	wantPassthroughLive.Devices[0].ConsumesCounters[0].Counters["gpu-share"] = fullShare
	// The 10 GiB MIG partition consumes half of its parent's 20 GiB.
	wantPassthroughLive.Devices[1].ConsumesCounters[0].Counters["gpu-share"] = resourceapi.Counter{Value: intcap(50).Value}

	for name, tc := range map[string]struct {
		passthrough bool
		checkpoint  map[string]resourceslice.Slice
		devices     AllocatableDevices
		want        resourceslice.Slice
	}{
		"passthrough prefers the stored slice":                       {true, stored, live, checkpointed},
		"stored slice without live devices":                          {true, stored, nil, checkpointed},
		"disabled passthrough ignores the stored slice":              {false, stored, live, wantLive},
		"another GPU's checkpoint leaves live devices in name order": {true, otherGPU, live, *wantPassthroughLive},
		"unknown PCI bus ID":                                         {true, otherGPU, nil, resourceslice.Slice{}},
		"MIG-only GPU publishes its parent's counters": {
			devices: AllocatableDevices{migName: mig},
			want: resourceslice.Slice{
				Devices:        []resourceapi.Device{mig.PartGetDevice(nil)},
				SharedCounters: gpu.Gpu.PartSharedCounterSets(),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			setVfioTestFeatureGate(t, featuregates.DynamicMIG, true)
			setVfioTestFeatureGate(t, featuregates.PassthroughSupport, tc.passthrough)
			inventory := map[PCIBusID]AllocatableDevices{}
			if tc.devices != nil {
				inventory[pci] = tc.devices
			}
			state := &DeviceState{perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: inventory}}
			require.Equal(t, tc.want, state.generateSliceForGPU(tc.checkpoint, pci))
		})
	}

	t.Run("It publishes static MIG devices without partition counters", func(t *testing.T) {
		setVfioTestFeatureGate(t, featuregates.DynamicMIG, false)
		setVfioTestFeatureGate(t, featuregates.PassthroughSupport, true)
		parent := newTestGpuInfo(nil)
		parent.migEnabled = true
		parent.pciBusID = pci
		devices := AllocatableDevices{}
		uuids := []string{"MIG-a", "MIG-b"}
		for start, uuid := range uuids {
			device := &AllocatableDevice{MigStatic: &MigDeviceInfo{
				parent:         parent,
				ParentUUID:     parent.UUID,
				UUID:           uuid,
				Profile:        "1g.10gb",
				GiProfileID:    19,
				PlacementStart: start,
				PlacementSize:  1,
				giProfileInfo:  &nvml.GpuInstanceProfileInfo{MemorySizeMB: 10240},
			}}
			devices[device.CanonicalName()] = device
		}
		state := &DeviceState{perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{pci: devices},
		}}

		slice := state.generateSliceForGPU(nil, pci)
		require.Empty(t, slice.SharedCounters)
		require.Len(t, slice.Devices, len(uuids))
		for start, device := range slice.Devices {
			require.Equal(t, fmt.Sprintf("gpu-0-mig-1g10gb-19-%d", start), device.Name)
			require.Equal(t, &uuids[start], device.Attributes["uuid"].StringValue)
			placement := resourceapi.QualifiedName(fmt.Sprintf("memorySlice%d", start))
			require.Equal(t, int64(1), capValue(t, device.Capacity, placement))
			require.Empty(t, device.ConsumesCounters)
		}
	})
}

func TestCheckpointedSliceTaints(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.PassthroughSupport, true)
	const pci = "0000:01:00.0"
	const bootID = "same-boot"
	saved := resourceslice.Slice{
		Devices:        []resourceapi.Device{{Name: "gpu-0"}, {Name: "gpu-0-mig-1g10gb-19-0"}, {Name: "gpu-vfio-0"}},
		SharedCounters: []resourceapi.CounterSet{{Name: "stored-counters"}},
	}
	saved.Devices[0].Taints = []resourceapi.DeviceTaint{{Key: TaintKeyXID, Value: "48", Effect: resourceapi.DeviceTaintEffectNoSchedule}}
	saved.Devices[1].Taints = []resourceapi.DeviceTaint{{Key: TaintKeyUnmonitored, Effect: resourceapi.DeviceTaintEffectNone}}
	liveTaint := resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "79", Effect: resourceapi.DeviceTaintEffectNoSchedule}

	for name, tc := range map[string]struct {
		healthEnabled  bool
		liveGPU        bool
		liveGPUTainted bool
	}{
		"saved taints survive restart":            {healthEnabled: true},
		"live GPU does not replace saved XID":     {healthEnabled: true, liveGPU: true, liveGPUTainted: true},
		"fresh GPU does not clear saved XID":      {healthEnabled: true, liveGPU: true},
		"health disabled still uses saved taints": {},
	} {
		t.Run(name, func(t *testing.T) {
			setVfioTestFeatureGate(t, featuregates.NVMLDeviceHealthCheck, tc.healthEnabled)
			state := newSliceCheckpointTestState(t)
			vfio := &AllocatableDevice{Vfio: newPartTestVfio(nil)}
			devices := AllocatableDevices{vfio.CanonicalName(): vfio}
			if tc.liveGPU {
				gpu := &AllocatableDevice{Gpu: newTestGpuInfo(nil)}
				devices[gpu.CanonicalName()] = gpu
				if tc.liveGPUTainted {
					require.True(t, state.AddDeviceTaint(gpu, &liveTaint))
				}
			}
			state.perGPUAllocatable = &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{pci: devices}}

			require.NoError(t, state.checkpointManager.CreateCheckpoint(DriverPluginSliceCheckpointFileBasename,
				&SliceCheckpoint{V1: &SliceCheckpointV1{NodeBootID: bootID, SliceByPCIBusID: ResourceSliceByPCIBusIDV1{pci: saved}}}))
			cp, err := state.reconcileSliceCheckpoint(t.Context(), []string{DriverPluginSliceCheckpointFileBasename}, bootID)
			require.NoError(t, err)

			state.RLockTaints()
			got := state.generateSliceForGPU(cp.V1.SliceByPCIBusID, pci)
			state.RUnlockTaints()
			require.Equal(t, saved, got)
			require.Equal(t, saved, cp.V1.SliceByPCIBusID[pci])
		})
	}
}

func TestGenerateVgpuOnlySlice(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.VGPUSupport, true)
	setVfioTestFeatureGate(t, featuregates.PassthroughSupport, true)
	profile := newVgpuTestProfile("GRID A100-4C", 468, 4<<30, 10)
	parent := newVgpuTestGpu(profile)
	vgpu := &AllocatableDevice{Vgpu: &VgpuPartitionInfo{Parent: parent, Profile: profile}}
	stored := map[string]resourceslice.Slice{parent.pciBusID: {Devices: []resourceapi.Device{{Name: "gpu-0"}}}}
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty=%t", empty), func(t *testing.T) {
			devices := AllocatableDevices{}
			if !empty {
				devices[vgpu.CanonicalName()] = vgpu
			}
			state := &DeviceState{perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{parent.pciBusID: devices}}}
			slice := state.generateSliceForGPU(stored, parent.pciBusID)
			if empty {
				require.Empty(t, slice.Devices)
				require.Empty(t, slice.SharedCounters)
				return
			}
			require.Equal(t, []resourceapi.Device{vgpu.PartGetDevice(nil)}, slice.Devices)
			require.NotEmpty(t, slice.SharedCounters)
			require.Equal(t, parent.PartSharedCounterSets(), slice.SharedCounters)
			require.Equal(t, slice.SharedCounters[0].Name, slice.Devices[0].ConsumesCounters[0].CounterSet)
		})
	}
}

type checkpointTestHealthMonitor struct{}

func (checkpointTestHealthMonitor) Suspend() error { return nvml.ERROR_UNKNOWN }
func (checkpointTestHealthMonitor) Resume()        {}

func TestVfioSliceCheckpointCapturesTaintsAtSave(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.DynamicMIG, true)
	setVfioTestFeatureGate(t, featuregates.PassthroughSupport, true)
	setVfioTestFeatureGate(t, featuregates.NVMLDeviceHealthCheck, true)

	state := newSliceCheckpointTestState(t)
	gpu := &AllocatableDevice{Gpu: newPartTestGpu(PartCapacityMap{"memory": intcap(int64(20) << 30)}, 2)}
	mig := &AllocatableDevice{MigDynamic: newPartTestMigSpec(gpu.Gpu, 0, 1)}
	vfio := &AllocatableDevice{Vfio: newPartTestVfio(gpu.Gpu)}
	pci := gpu.Gpu.pciBusID
	state.perGPUAllocatable = &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{pci: {
		gpu.CanonicalName(): gpu, mig.CanonicalName(): mig, vfio.CanonicalName(): vfio,
	}}}
	state.cdi = &CDIHandler{vfiocdi: &vfioCDIHandler{}}
	state.nvmlHealthMonitor = checkpointTestHealthMonitor{}

	taint := resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "79", Effect: resourceapi.DeviceTaintEffectNoSchedule}
	require.True(t, state.AddDeviceTaint(gpu, &taint))
	state.RLockTaints()
	want := state.generateSliceForGPU(nil, pci)
	state.RUnlockTaints()
	require.Len(t, want.Devices, 3)
	require.NotEmpty(t, want.SharedCounters)

	const peerPCI = "0000:02:00.0"
	ctx := t.Context()
	require.NoError(t, state.checkpointManager.CreateCheckpoint(DriverPluginSliceCheckpointFileBasename,
		&SliceCheckpoint{V1: &SliceCheckpointV1{SliceByPCIBusID: ResourceSliceByPCIBusIDV1{peerPCI: {
			Devices: []resourceapi.Device{{Name: "gpu-1", Taints: []resourceapi.DeviceTaint{taint}}},
		}}}}))

	// Stop after saving the snapshot and before touching any hardware.
	_, err := state.applyVfioDeviceConfig(ctx, configapi.DefaultVfioDeviceConfig(), nil,
		[]*resourceapi.DeviceRequestAllocationResult{{Device: vfio.CanonicalName()}})
	require.ErrorIs(t, err, nvml.ERROR_UNKNOWN)
	cp, err := state.getSliceCheckpoint(ctx)
	require.NoError(t, err)
	got := cp.V1.SliceByPCIBusID[pci]
	require.True(t, apiequality.Semantic.DeepEqual(want, got), "expected checkpoint to preserve devices and taints as saved, got %+v", got)
	require.Equal(t, []resourceapi.Device{{Name: "gpu-1", Taints: []resourceapi.DeviceTaint{taint}}}, cp.V1.SliceByPCIBusID[peerPCI].Devices)

	// Prepare never switched drivers. A later XID updates the live MIG
	// record, but publication uses the snapshot until cleanup removes it.
	lateTaint := resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "48", Effect: resourceapi.DeviceTaintEffectNoSchedule}
	require.True(t, state.AddDeviceTaint(mig, &lateTaint))
	state.RLockTaints()
	published := state.generateSliceForGPU(cp.V1.SliceByPCIBusID, pci)
	state.RUnlockTaints()
	require.Equal(t, got, published)

	require.NoError(t, state.deleteGPUsFromSliceCheckpoint(ctx, pci))
	cp, err = state.getSliceCheckpoint(ctx)
	require.NoError(t, err)
	require.NotContains(t, cp.V1.SliceByPCIBusID, pci)
	state.RLockTaints()
	published = state.generateSliceForGPU(cp.V1.SliceByPCIBusID, pci)
	state.RUnlockTaints()
	wantPublished := want.DeepCopy()
	for i := range wantPublished.Devices {
		if wantPublished.Devices[i].Name == mig.CanonicalName() {
			wantPublished.Devices[i].Taints = []resourceapi.DeviceTaint{lateTaint}
		}
	}
	require.Equal(t, *wantPublished, published)
}

func newSliceCheckpointTestState(t *testing.T) *DeviceState {
	t.Helper()
	config := &Config{flags: &Flags{kubeletPluginsDirectoryPath: t.TempDir()}}
	dir := config.DriverPluginPath()
	manager, err := checkpointmanager.NewCheckpointManager(dir)
	require.NoError(t, err)
	return &DeviceState{
		config:            config,
		checkpointManager: manager,
		sliceCpLock:       flock.NewFlock(filepath.Join(dir, "slice-cp.lock")),
	}
}

func TestVerifySliceCheckpoint(t *testing.T) {
	const currentBoot = "current-boot"
	storedSlices := ResourceSliceByPCIBusIDV1{"0000:01:00.0": {Devices: []resourceapi.Device{{Name: "gpu-0"}}}}
	for name, tc := range map[string]struct {
		exists     bool
		storedBoot string
		wantSlices ResourceSliceByPCIBusIDV1
	}{
		"first startup":                   {wantSlices: ResourceSliceByPCIBusIDV1{}},
		"plugin restart on the same boot": {true, currentBoot, storedSlices},
		"node reboot":                     {true, "previous-boot", ResourceSliceByPCIBusIDV1{}},
		"unknown previous boot":           {true, "", ResourceSliceByPCIBusIDV1{}},
	} {
		t.Run(name, func(t *testing.T) {
			state := newSliceCheckpointTestState(t)
			files := []string{DriverPluginCheckpointFileBasename}
			if tc.exists {
				cp := &SliceCheckpoint{V1: &SliceCheckpointV1{NodeBootID: tc.storedBoot, SliceByPCIBusID: storedSlices}}
				require.NoError(t, state.createSliceCheckpoint(t.Context(), cp))
				files = append(files, DriverPluginSliceCheckpointFileBasename)
			}

			cp, err := state.reconcileSliceCheckpoint(t.Context(), files, currentBoot)
			require.NoError(t, err)
			require.NotNil(t, cp)
			require.Equal(t, currentBoot, cp.GetNodeBootID())
			require.Equal(t, tc.wantSlices, cp.V1.SliceByPCIBusID)

			persisted, err := state.getSliceCheckpoint(t.Context())
			require.NoError(t, err)
			require.Equal(t, currentBoot, persisted.GetNodeBootID())
			require.Equal(t, tc.wantSlices, persisted.V1.SliceByPCIBusID)
		})
	}
}

func TestSliceCheckpointOperations(t *testing.T) {
	t.Run("It preserves the other GPU when deletion is retried", func(t *testing.T) {
		state := newSliceCheckpointTestState(t)
		ctx := t.Context()
		const keep = "0000:02:00.0"
		const remove = "0000:01:00.0"
		slice := resourceslice.Slice{Devices: []resourceapi.Device{{Name: "gpu-1"}}}
		cp := &SliceCheckpoint{V1: &SliceCheckpointV1{NodeBootID: "boot", SliceByPCIBusID: ResourceSliceByPCIBusIDV1{keep: slice}}}
		require.NoError(t, state.createSliceCheckpoint(ctx, cp))
		require.NoError(t, state.updateSliceCheckpoint(ctx, func(cp *SliceCheckpoint) {
			cp.V1.SliceByPCIBusID[remove] = resourceslice.Slice{Devices: []resourceapi.Device{{Name: "gpu-0"}}}
		}))
		updated, err := state.getSliceCheckpoint(ctx)
		require.NoError(t, err)
		require.Contains(t, updated.V1.SliceByPCIBusID, remove)

		require.NoError(t, state.deleteGPUsFromSliceCheckpoint(ctx, remove))
		require.NoError(t, state.deleteGPUsFromSliceCheckpoint(ctx, remove))
		persisted, err := state.getSliceCheckpoint(ctx)
		require.NoError(t, err)
		require.Equal(t, "boot", persisted.GetNodeBootID())
		require.Equal(t, ResourceSliceByPCIBusIDV1{keep: slice}, persisted.V1.SliceByPCIBusID)
	})

	t.Run("It returns the store error when the checkpoint is missing", func(t *testing.T) {
		state := newSliceCheckpointTestState(t)
		err := state.updateSliceCheckpoint(t.Context(), func(*SliceCheckpoint) {
			t.Fatal("mutation ran without a checkpoint")
		})
		require.ErrorIs(t, err, cperrors.ErrCheckpointNotFound)
		require.ErrorIs(t, state.deleteGPUsFromSliceCheckpoint(t.Context(), "0000:01:00.0"), cperrors.ErrCheckpointNotFound)
	})

	t.Run("It preserves a corrupt checkpoint for diagnosis", func(t *testing.T) {
		state := newSliceCheckpointTestState(t)
		path := filepath.Join(state.config.DriverPluginPath(), DriverPluginSliceCheckpointFileBasename)
		data := []byte(`{"v1":{"checksum":0,"slices":{},"nodeBootID":"previous-boot"}}`)
		require.NoError(t, os.WriteFile(path, data, 0o600))

		var logs bytes.Buffer
		t.Cleanup(klog.CaptureState().Restore)
		klog.LogToStderr(false)
		klog.SetOutput(&logs)

		cp, err := state.reconcileSliceCheckpoint(t.Context(), []string{DriverPluginSliceCheckpointFileBasename}, "current-boot")
		require.ErrorIs(t, err, cperrors.CorruptCheckpointError{})
		require.Nil(t, cp)
		klog.Flush()
		require.Contains(t, logs.String(), "slice checkpoint failed checksum verification: expected 0, got ")
		require.NotContains(t, logs.String(), "unified diff")
		persisted, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, data, persisted)
	})

	t.Run("It respects cancellation while another process holds the slice lock", func(t *testing.T) {
		state := newSliceCheckpointTestState(t)
		release, err := state.sliceCpLock.Acquire(t.Context())
		require.NoError(t, err)
		defer release()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		require.ErrorIs(t, state.createSliceCheckpoint(ctx, &SliceCheckpoint{}), context.Canceled)
		cp, err := state.getSliceCheckpoint(ctx)
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, cp)
		err = state.updateSliceCheckpoint(ctx, func(*SliceCheckpoint) {
			t.Fatal("mutation ran while the lock was held")
		})
		require.ErrorIs(t, err, context.Canceled)
	})
}
