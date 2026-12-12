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
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
	cperrors "k8s.io/kubernetes/pkg/kubelet/checkpointmanager/errors"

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

		require.NoError(t, state.deleteGPUFromSliceCheckpoint(ctx, remove))
		require.NoError(t, state.deleteGPUFromSliceCheckpoint(ctx, remove))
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
		require.ErrorIs(t, state.deleteGPUFromSliceCheckpoint(t.Context(), "0000:01:00.0"), cperrors.ErrCheckpointNotFound)
	})

	t.Run("It preserves a corrupt checkpoint for diagnosis", func(t *testing.T) {
		state := newSliceCheckpointTestState(t)
		path := filepath.Join(state.config.DriverPluginPath(), DriverPluginSliceCheckpointFileBasename)
		data := []byte(`{"v1":{"checksum":0,"slices":{},"nodeBootID":"previous-boot"}}`)
		require.NoError(t, os.WriteFile(path, data, 0o600))

		cp, err := state.reconcileSliceCheckpoint(t.Context(), []string{DriverPluginSliceCheckpointFileBasename}, "current-boot")
		require.ErrorIs(t, err, cperrors.CorruptCheckpointError{})
		require.Nil(t, cp)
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

func TestLogSliceCheckpointDiff(t *testing.T) {
	for name, tc := range map[string]struct {
		onDisk string
		want   []string
	}{
		"field differs on disk": {
			onDisk: `{"v1":{"checksum":0,"slices":{},"nodeBootID":"old"}}`,
			want:   []string{`-    "nodeBootID": "old"`, `+    "nodeBootID": "new"`},
		},
		"file is missing": {want: []string{"diagnostic dump unavailable", DriverPluginSliceCheckpointFileBasename}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.onDisk != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, DriverPluginSliceCheckpointFileBasename), []byte(tc.onDisk), 0o600))
			}
			var log bytes.Buffer
			t.Cleanup(klog.CaptureState().Restore)
			klog.LogToStderr(false)
			klog.SetOutput(&log)

			logSliceCheckpointDiff(dir, &SliceCheckpoint{V1: &SliceCheckpointV1{NodeBootID: "new", SliceByPCIBusID: ResourceSliceByPCIBusIDV1{}}})
			for _, fragment := range tc.want {
				require.Contains(t, log.String(), fragment)
			}
		})
	}
}
