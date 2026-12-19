/*
Copyright The Kubernetes Authors

Licensed under the Apache License, Version 2.0 (the "License")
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
	"encoding/binary"
	"testing"

	nvdev "github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
)

// recoveryTestNVML serves one recoveryTestGPU per PCI address.
type recoveryTestNVML struct {
	nvml.Interface
	gpus map[PCIBusID]*recoveryTestGPU
}

func (l *recoveryTestNVML) DeviceGetHandleByPciBusId(busID string) (nvml.Device, nvml.Return) {
	if gpu, ok := l.gpus[busID]; ok {
		return gpu, nvml.SUCCESS
	}
	return nil, nvml.ERROR_NOT_FOUND
}

type recoveryTestGPU struct {
	nvml.Device
	uuid     string
	action   nvml.DeviceGpuRecoveryAction
	queryRet nvml.Return
	// instances lists the live (GI, CI) pairs.
	instances map[[2]int]bool
}

func (g *recoveryTestGPU) GetUUID() (string, nvml.Return) { return g.uuid, nvml.SUCCESS }

func (g *recoveryTestGPU) GetFieldValues(values []nvml.FieldValue) nvml.Return {
	if g.queryRet != nvml.SUCCESS {
		return g.queryRet
	}
	values[0].NvmlReturn = uint32(nvml.SUCCESS)
	values[0].ValueType = uint32(nvml.VALUE_TYPE_UNSIGNED_INT)
	binary.NativeEndian.PutUint32(values[0].Value[:4], uint32(g.action))
	return nvml.SUCCESS
}

func (g *recoveryTestGPU) GetGpuInstanceById(id int) (nvml.GpuInstance, nvml.Return) {
	for instance := range g.instances {
		if instance[0] == id {
			return &recoveryTestGI{gpu: g, id: id}, nvml.SUCCESS
		}
	}
	return nil, nvml.ERROR_NOT_FOUND
}

type recoveryTestGI struct {
	nvml.GpuInstance
	gpu *recoveryTestGPU
	id  int
}

func (gi *recoveryTestGI) GetComputeInstanceById(id int) (nvml.ComputeInstance, nvml.Return) {
	if gi.gpu.instances[[2]int{gi.id, id}] {
		return recoveryTestCI{}, nvml.SUCCESS
	}
	return nil, nvml.ERROR_NOT_FOUND
}

type recoveryTestCI struct{ nvml.ComputeInstance }

func (recoveryTestCI) GetInfo() (nvml.ComputeInstanceInfo, nvml.Return) {
	return nvml.ComputeInstanceInfo{}, nvml.SUCCESS
}

func newRecoveryTestMonitor(gpus map[PCIBusID]*recoveryTestGPU) *nvmlDeviceHealthMonitor {
	return &nvmlDeviceHealthMonitor{
		nvmllib:         &recoveryTestNVML{gpus: gpus},
		nvmlInitialized: true,
		eventSet:        &fakeEventSet{},
	}
}

func fatalXIDTaint(xid string) *resourceapi.DeviceTaint {
	return &resourceapi.DeviceTaint{Key: TaintKeyXID, Value: xid, Effect: resourceapi.DeviceTaintEffectNoSchedule}
}

func TestRecoveredDevices(t *testing.T) {
	parent := &GpuInfo{UUID: "GPU-a", pciBusID: testHealthPCIA}
	gpu := &AllocatableDevice{Gpu: parent}
	staticMIG := &AllocatableDevice{MigStatic: &MigDeviceInfo{
		UUID: "MIG-a", ParentUUID: parent.UUID, GIID: 1, CIID: 0, parent: parent,
	}}
	dynamicMIG := &AllocatableDevice{MigDynamic: &MigSpec{
		Parent:            parent,
		CandidateProfiles: []nvdev.MigProfile{&nvdev.MigProfileInfo{G: 1, GB: 5, GIProfileID: 19}},
	}}
	vfio := &AllocatableDevice{Vfio: &VfioDeviceInfo{PciBusID: testHealthPCIA, parent: parent}}
	all := []*AllocatableDevice{gpu, staticMIG, dynamicMIG, vfio}

	tests := []struct {
		name string
		gpu  *recoveryTestGPU
		want []*AllocatableDevice
	}{
		{
			name: "recovery action NONE and devices validate",
			gpu:  &recoveryTestGPU{uuid: parent.UUID, instances: map[[2]int]bool{{1, 0}: true}},
			want: []*AllocatableDevice{gpu, staticMIG, dynamicMIG},
		},
		{
			name: "static MIG device destroyed by the recovery",
			gpu:  &recoveryTestGPU{uuid: parent.UUID},
			want: []*AllocatableDevice{gpu, dynamicMIG},
		},
		{
			name: "static MIG compute instance missing",
			gpu:  &recoveryTestGPU{uuid: parent.UUID, instances: map[[2]int]bool{{1, 1}: true}},
			want: []*AllocatableDevice{gpu, dynamicMIG},
		},
		{
			name: "GPU reset still pending",
			gpu:  &recoveryTestGPU{uuid: parent.UUID, action: nvml.GPU_RECOVERY_ACTION_GPU_RESET},
		},
		{
			name: "node reboot still pending",
			gpu:  &recoveryTestGPU{uuid: parent.UUID, action: nvml.GPU_RECOVERY_ACTION_NODE_REBOOT},
		},
		{
			name: "IMEX domain recovery is not GPU recovery",
			gpu:  &recoveryTestGPU{uuid: parent.UUID, action: nvml.GPU_RECOVERY_ACTION_RECOVER_IMEX_DOMAIN},
		},
		{
			name: "recovery action query fails",
			gpu:  &recoveryTestGPU{uuid: parent.UUID, queryRet: nvml.ERROR_UNKNOWN},
		},
		{
			name: "a different GPU now answers at the PCI address",
			gpu:  &recoveryTestGPU{uuid: "GPU-other", instances: map[[2]int]bool{{1, 0}: true}},
		},
		{
			name: "GPU handle unavailable",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gpus := map[PCIBusID]*recoveryTestGPU{}
			if tc.gpu != nil {
				gpus[testHealthPCIA] = tc.gpu
			}
			m := newRecoveryTestMonitor(gpus)
			assert.Equal(t, tc.want, m.RecoveredDevices(all))
		})
	}
}

func TestRecoveredDevicesChecksEachGPU(t *testing.T) {
	gpuA := &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-a", pciBusID: testHealthPCIA}}
	gpuB := &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-b", pciBusID: testHealthPCIB}}
	m := newRecoveryTestMonitor(map[PCIBusID]*recoveryTestGPU{
		testHealthPCIA: {uuid: "GPU-a", action: nvml.GPU_RECOVERY_ACTION_DRAIN_AND_RESET},
		testHealthPCIB: {uuid: "GPU-b"},
	})

	assert.Equal(t, []*AllocatableDevice{gpuB}, m.RecoveredDevices([]*AllocatableDevice{gpuA, gpuB}))
}

func TestRecoveredDevicesRequiresActiveSession(t *testing.T) {
	gpu := &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-a", pciBusID: testHealthPCIA}}
	gpus := map[PCIBusID]*recoveryTestGPU{testHealthPCIA: {uuid: "GPU-a"}}

	tests := map[string]func(*nvmlDeviceHealthMonitor){
		"NVML not initialized":  func(m *nvmlDeviceHealthMonitor) { m.nvmlInitialized = false },
		"event set closed":      func(m *nvmlDeviceHealthMonitor) { m.eventSet = nil },
		"monitor shutting down": func(m *nvmlDeviceHealthMonitor) { m.shutdownStarted = true },
		"GPU not registered for events": func(m *nvmlDeviceHealthMonitor) {
			// On a VFIO-capable node only registered GPUs are monitored.
			m.shouldRegisterGPU = func(PCIBusID) bool { return true }
			m.registeredGPUs.Store(&map[PCIBusID]bool{testHealthPCIB: true})
		},
	}
	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			m := newRecoveryTestMonitor(gpus)
			setup(m)
			assert.Empty(t, m.RecoveredDevices([]*AllocatableDevice{gpu}))
		})
	}
}

func TestClearXID(t *testing.T) {
	gpuLost := &resourceapi.DeviceTaint{Key: TaintKeyGPULost, Effect: resourceapi.DeviceTaintEffectNoSchedule}

	t.Run("parent fault over an informational XID", func(t *testing.T) {
		dev := &AllocatableDevice{}
		require.True(t, dev.AddOrUpdateTaint(&resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "43", Effect: resourceapi.DeviceTaintEffectNone}))
		require.True(t, dev.AddOrUpdateTaint(gpuLost))
		require.True(t, dev.addParentXID(fatalXIDTaint("79")))
		require.True(t, dev.hasFatalXID())

		published, removed := dev.clearXID()
		require.True(t, removed)
		assert.Equal(t, *fatalXIDTaint("79"), published)
		assert.Equal(t, []resourceapi.DeviceTaint{*gpuLost}, dev.Taints())
		assert.False(t, dev.hasFatalXID())
	})

	t.Run("device-local fatal XID", func(t *testing.T) {
		dev := &AllocatableDevice{}
		require.True(t, dev.AddOrUpdateTaint(fatalXIDTaint("48")))
		require.True(t, dev.hasFatalXID())

		published, removed := dev.clearXID()
		require.True(t, removed)
		assert.Equal(t, *fatalXIDTaint("48"), published)
		assert.Empty(t, dev.Taints())

		// A fatal XID after recovery taints the device again.
		require.True(t, dev.AddOrUpdateTaint(fatalXIDTaint("79")))
		assert.Equal(t, []resourceapi.DeviceTaint{*fatalXIDTaint("79")}, dev.Taints())
	})

	t.Run("no XID", func(t *testing.T) {
		dev := &AllocatableDevice{}
		require.True(t, dev.AddOrUpdateTaint(gpuLost))
		assert.False(t, dev.hasFatalXID())

		_, removed := dev.clearXID()
		assert.False(t, removed)
		assert.Equal(t, []resourceapi.DeviceTaint{*gpuLost}, dev.Taints())
	})
}

// recoveryMockMonitor reports the devices chosen by the test as recovered.
type recoveryMockMonitor struct {
	mockHealthMonitor
	candidates []*AllocatableDevice
	recovered  func([]*AllocatableDevice) []*AllocatableDevice
}

func (m *recoveryMockMonitor) RecoveredDevices(candidates []*AllocatableDevice) []*AllocatableDevice {
	m.candidates = candidates
	return m.recovered(candidates)
}

func TestDriverClearRecoveredTaints(t *testing.T) {
	gpuA := &AllocatableDevice{Gpu: &GpuInfo{index: 0, pciBusID: testHealthPCIA}}
	gpuB := &AllocatableDevice{Gpu: &GpuInfo{index: 1, pciBusID: testHealthPCIB}}
	gpuC := &AllocatableDevice{Gpu: &GpuInfo{index: 2, pciBusID: "0000:03:00.0"}}
	informational := &resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "43", Effect: resourceapi.DeviceTaintEffectNone}

	var notified int
	state := &DeviceState{
		perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
			testHealthPCIA: {"gpu-0": gpuA},
			testHealthPCIB: {"gpu-1": gpuB},
			"0000:03:00.0": {"gpu-2": gpuC},
		}},
		onTaintsChanged: func() { notified++ },
	}
	require.True(t, state.addDeviceTaints([]*AllocatableDevice{gpuA, gpuB}, fatalXIDTaint("79"), true))
	require.True(t, state.AddDeviceTaint(gpuC, informational))
	notified = 0

	monitor := &recoveryMockMonitor{}
	d := &driver{state: state, deviceHealthMonitor: monitor}

	// Nothing recovered: taints stay and no republish is requested.
	monitor.recovered = func([]*AllocatableDevice) []*AllocatableDevice { return nil }
	assert.False(t, d.clearRecoveredTaints())
	assert.ElementsMatch(t, []*AllocatableDevice{gpuA, gpuB}, monitor.candidates, "only devices with a fatal XID are checked")
	assert.Zero(t, notified)

	// GPU A recovers, GPU B still needs recovery.
	monitor.recovered = func([]*AllocatableDevice) []*AllocatableDevice { return []*AllocatableDevice{gpuA} }
	assert.True(t, d.clearRecoveredTaints())
	assert.Empty(t, gpuA.Taints())
	assert.Equal(t, []resourceapi.DeviceTaint{*fatalXIDTaint("79")}, gpuB.Taints())
	assert.Equal(t, []resourceapi.DeviceTaint{*informational}, gpuC.Taints())
	assert.Equal(t, 1, notified, "health watchers are woken once")

	// GPU B recovers next.
	monitor.recovered = func(candidates []*AllocatableDevice) []*AllocatableDevice { return candidates }
	assert.True(t, d.clearRecoveredTaints())
	assert.Equal(t, []*AllocatableDevice{gpuB}, monitor.candidates)
	assert.Empty(t, gpuB.Taints())
	assert.Equal(t, 2, notified)

	// With no fatal XID left, the monitor is not queried.
	monitor.candidates = nil
	monitor.recovered = func([]*AllocatableDevice) []*AllocatableDevice {
		t.Fatal("RecoveredDevices called without candidates")
		return nil
	}
	assert.False(t, d.clearRecoveredTaints())
}
