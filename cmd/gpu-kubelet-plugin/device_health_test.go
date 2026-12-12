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
	"encoding/binary"
	"sync/atomic"
	"testing"
	"time"

	nvdev "github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvlib/pkg/nvpassthrough"
	"github.com/NVIDIA/go-nvlib/pkg/nvpci"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
)

type mockNVMLDevice struct {
	nvml.Device
	getFieldValuesFunc  func([]nvml.FieldValue) nvml.Return
	getFieldValuesCalls int
}

func (m *mockNVMLDevice) GetFieldValues(values []nvml.FieldValue) nvml.Return {
	m.getFieldValuesCalls++
	return m.getFieldValuesFunc(values)
}

type mockNVMLLibrary struct {
	nvml.Interface
	deviceGetHandleByPciBusIdFunc  func(string) (nvml.Device, nvml.Return)
	deviceGetHandleByPciBusIdCalls int
	deviceGetHandleByUUIDFunc      func(string) (nvml.Device, nvml.Return)
	deviceGetHandleByUUIDCalls     int
	deviceGetHandleByUUIDArgs      []string
}

func (m *mockNVMLLibrary) DeviceGetHandleByPciBusId(busID string) (nvml.Device, nvml.Return) {
	m.deviceGetHandleByPciBusIdCalls++
	return m.deviceGetHandleByPciBusIdFunc(busID)
}

func (m *mockNVMLLibrary) DeviceGetHandleByUUID(uuid string) (nvml.Device, nvml.Return) {
	m.deviceGetHandleByUUIDCalls++
	m.deviceGetHandleByUUIDArgs = append(m.deviceGetHandleByUUIDArgs, uuid)
	return m.deviceGetHandleByUUIDFunc(uuid)
}

func (m *mockNVMLLibrary) SystemGetDriverVersion() (string, nvml.Return)  { return "", nvml.SUCCESS }
func (m *mockNVMLLibrary) SystemGetCudaDriverVersion() (int, nvml.Return) { return 0, nvml.SUCCESS }

// mockHealthMonitor implements deviceHealthMonitor for testing.
type mockHealthMonitor struct {
	// heartbeat is returned by LastHeartbeat, in Unix nanoseconds; zero
	// means the monitor is working. Atomic because a health watcher reads it
	// while a test changes it.
	heartbeat atomic.Int64
}

func (m *mockHealthMonitor) setHeartbeat(t time.Time) { m.heartbeat.Store(t.UnixNano()) }

func (m *mockHealthMonitor) Start(context.Context) error          { return nil }
func (m *mockHealthMonitor) Stop()                                {}
func (m *mockHealthMonitor) Unhealthy() <-chan *DeviceHealthEvent { return nil }
func (m *mockHealthMonitor) LastHeartbeat() time.Time {
	if ns := m.heartbeat.Load(); ns != 0 {
		return time.Unix(0, ns)
	}
	return time.Now()
}

func TestAddOrUpdateTaint_NewTaint(t *testing.T) {
	dev := &AllocatableDevice{}
	taint := &resourceapi.DeviceTaint{
		Key:    TaintKeyXID,
		Value:  "48",
		Effect: resourceapi.DeviceTaintEffectNoSchedule,
	}

	changed := dev.AddOrUpdateTaint(taint)

	require.True(t, changed)
	require.Len(t, dev.Taints(), 1)
	assert.Equal(t, TaintKeyXID, dev.Taints()[0].Key)
	assert.Equal(t, "48", dev.Taints()[0].Value)
	assert.Equal(t, resourceapi.DeviceTaintEffectNoSchedule, dev.Taints()[0].Effect)
}

func TestAddOrUpdateTaint_DuplicateNoChange(t *testing.T) {
	dev := &AllocatableDevice{}
	taint := &resourceapi.DeviceTaint{
		Key:    TaintKeyGPULost,
		Effect: resourceapi.DeviceTaintEffectNoSchedule,
	}

	dev.AddOrUpdateTaint(taint)
	changed := dev.AddOrUpdateTaint(taint)

	assert.False(t, changed, "identical taint should not count as a change")
	assert.Len(t, dev.Taints(), 1)
}

func TestAddOrUpdateTaint_NoScheduleIsSticky(t *testing.T) {
	tests := []struct {
		name     string
		incoming resourceapi.DeviceTaint
	}{
		{
			name: "later NoSchedule XID",
			incoming: resourceapi.DeviceTaint{
				Key:    TaintKeyXID,
				Value:  "63",
				Effect: resourceapi.DeviceTaintEffectNoSchedule,
			},
		},
		{
			name: "later informational XID",
			incoming: resourceapi.DeviceTaint{
				Key:    TaintKeyXID,
				Value:  "43",
				Effect: resourceapi.DeviceTaintEffectNone,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			original := resourceapi.DeviceTaint{
				Key:    TaintKeyXID,
				Value:  "48",
				Effect: resourceapi.DeviceTaintEffectNoSchedule,
			}
			dev := &AllocatableDevice{}
			require.True(t, dev.AddOrUpdateTaint(&original))

			assert.False(t, dev.AddOrUpdateTaint(&tc.incoming))
			assert.Equal(t, []resourceapi.DeviceTaint{original}, dev.Taints())
		})
	}
}

func TestAddOrUpdateTaint_UpdateEffect(t *testing.T) {
	dev := &AllocatableDevice{}
	dev.AddOrUpdateTaint(&resourceapi.DeviceTaint{
		Key:    TaintKeyXID,
		Value:  "48",
		Effect: resourceapi.DeviceTaintEffectNone,
	})

	changed := dev.AddOrUpdateTaint(&resourceapi.DeviceTaint{
		Key:    TaintKeyXID,
		Value:  "48",
		Effect: resourceapi.DeviceTaintEffectNoSchedule,
	})

	require.True(t, changed)
	assert.Equal(t, resourceapi.DeviceTaintEffectNoSchedule, dev.Taints()[0].Effect)
}

func TestAddOrUpdateTaint_DifferentKeysAppended(t *testing.T) {
	dev := &AllocatableDevice{}
	dev.AddOrUpdateTaint(&resourceapi.DeviceTaint{
		Key:    TaintKeyXID,
		Value:  "48",
		Effect: resourceapi.DeviceTaintEffectNoSchedule,
	})
	dev.AddOrUpdateTaint(&resourceapi.DeviceTaint{
		Key:    TaintKeyGPULost,
		Effect: resourceapi.DeviceTaintEffectNoSchedule,
	})

	taints := dev.Taints()
	require.Len(t, taints, 2)
	assert.Equal(t, TaintKeyXID, taints[0].Key)
	assert.Equal(t, TaintKeyGPULost, taints[1].Key)
}

func TestAddOrUpdateTaint_TimeAddedResetOnChange(t *testing.T) {
	dev := &AllocatableDevice{}
	dev.AddOrUpdateTaint(&resourceapi.DeviceTaint{
		Key:    TaintKeyXID,
		Value:  "48",
		Effect: resourceapi.DeviceTaintEffectNone,
	})

	dev.AddOrUpdateTaint(&resourceapi.DeviceTaint{
		Key:    TaintKeyXID,
		Value:  "63",
		Effect: resourceapi.DeviceTaintEffectNoSchedule,
	})

	assert.Nil(t, dev.Taints()[0].TimeAdded, "TimeAdded should be nil so the API server sets a fresh timestamp")
}

func TestPartGetDeviceIncludesHealthTaints(t *testing.T) {
	parent := &GpuInfo{
		UUID:                  "GPU-parent-1",
		minor:                 0,
		cudaComputeCapability: "9.0",
		driverVersion:         "580.0",
		cudaDriverVersion:     "13.0",
	}
	dev := &AllocatableDevice{MigDynamic: &MigSpec{
		Parent:            parent,
		CandidateProfiles: []nvdev.MigProfile{&nvdev.MigProfileInfo{G: 1, GB: 5, GIProfileID: 19}},
		GIProfileInfo:     nvml.GpuInstanceProfileInfo{Id: 19},
		Placement:         nvml.GpuInstancePlacement{Start: 0, Size: 1},
	}}
	taint := &resourceapi.DeviceTaint{
		Key:    TaintKeyXID,
		Value:  "43",
		Effect: resourceapi.DeviceTaintEffectNone,
	}
	require.True(t, dev.AddOrUpdateTaint(taint))

	got := dev.PartGetDevice(nil)
	require.Len(t, got.Taints, 1)
	assert.Equal(t, *taint, got.Taints[0])
}

func TestHealthEventToTaint(t *testing.T) {
	tests := []struct {
		name           string
		event          *DeviceHealthEvent
		expectedKey    string
		expectedValue  string
		expectedEffect resourceapi.DeviceTaintEffect
	}{
		{
			name: "fatal XID",
			event: &DeviceHealthEvent{
				EventType: HealthEventXID,
				EventData: 48,
			},
			expectedKey:    TaintKeyXID,
			expectedValue:  "48",
			expectedEffect: resourceapi.DeviceTaintEffectNoSchedule,
		},
		{
			name: "non-fatal XID",
			event: &DeviceHealthEvent{
				EventType: HealthEventXID,
				EventData: 13,
				NonFatal:  true,
			},
			expectedKey:    TaintKeyXID,
			expectedValue:  "13",
			expectedEffect: resourceapi.DeviceTaintEffectNone,
		},
		{
			name: "GPU lost",
			event: &DeviceHealthEvent{
				EventType: HealthEventGPULost,
			},
			expectedKey:    TaintKeyGPULost,
			expectedValue:  "",
			expectedEffect: resourceapi.DeviceTaintEffectNoSchedule,
		},
		{
			name: "unmonitored",
			event: &DeviceHealthEvent{
				EventType: HealthEventUnmonitored,
			},
			expectedKey:    TaintKeyUnmonitored,
			expectedValue:  "",
			expectedEffect: resourceapi.DeviceTaintEffectNone,
		},
		{
			name: "unknown event type defaults to unmonitored",
			event: &DeviceHealthEvent{
				EventType: DeviceHealthEventType("bogus"),
			},
			expectedKey:    TaintKeyUnmonitored,
			expectedValue:  "",
			expectedEffect: resourceapi.DeviceTaintEffectNone,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			taint := healthEventToTaint(tc.event)
			assert.Equal(t, tc.expectedKey, taint.Key)
			assert.Equal(t, tc.expectedValue, taint.Value)
			assert.Equal(t, tc.expectedEffect, taint.Effect)
		})
	}
}

func newMockRecoveryActionDevice(
	t *testing.T,
	action nvml.DeviceGpuRecoveryAction,
	queryRet nvml.Return,
	fieldRet nvml.Return,
	valueType nvml.ValueType,
) *mockNVMLDevice {
	t.Helper()

	return &mockNVMLDevice{
		getFieldValuesFunc: func(values []nvml.FieldValue) nvml.Return {
			require.Len(t, values, 1)
			require.EqualValues(t, nvml.FI_DEV_GET_GPU_RECOVERY_ACTION, values[0].FieldId)

			if queryRet != nvml.SUCCESS {
				return queryRet
			}

			values[0].NvmlReturn = uint32(fieldRet)
			values[0].ValueType = uint32(valueType)
			binary.NativeEndian.PutUint32(values[0].Value[:4], uint32(action))
			return nvml.SUCCESS
		},
	}
}

func TestXidsToSkip(t *testing.T) {
	tests := map[string]struct {
		input string
		want  map[uint64]bool
	}{
		"empty input has no built-in defaults": {
			want: map[uint64]bool{},
		},
		"configured XIDs": {
			input: "13, 109",
			want:  map[uint64]bool{13: true, 109: true},
		},
		"malformed empty and duplicate values": {
			input: "43,invalid,,43",
			want:  map[uint64]bool{43: true},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, xidsToSkip(tc.input))
		})
	}
}

func TestQueryGPURecoveryAction(t *testing.T) {
	tests := map[string]struct {
		action    nvml.DeviceGpuRecoveryAction
		queryRet  nvml.Return
		fieldRet  nvml.Return
		valueType nvml.ValueType
		want      nvml.DeviceGpuRecoveryAction
		wantErr   string
	}{
		"none": {
			action:    nvml.GPU_RECOVERY_ACTION_NONE,
			fieldRet:  nvml.SUCCESS,
			valueType: nvml.VALUE_TYPE_UNSIGNED_INT,
			want:      nvml.GPU_RECOVERY_ACTION_NONE,
		},
		"GPU reset": {
			action:    nvml.GPU_RECOVERY_ACTION_GPU_RESET,
			fieldRet:  nvml.SUCCESS,
			valueType: nvml.VALUE_TYPE_UNSIGNED_INT,
			want:      nvml.GPU_RECOVERY_ACTION_GPU_RESET,
		},
		"recover IMEX domain": {
			action:    nvml.GPU_RECOVERY_ACTION_RECOVER_IMEX_DOMAIN,
			fieldRet:  nvml.SUCCESS,
			valueType: nvml.VALUE_TYPE_UNSIGNED_INT,
			want:      nvml.GPU_RECOVERY_ACTION_RECOVER_IMEX_DOMAIN,
		},
		"unknown action": {
			action:    nvml.DeviceGpuRecoveryAction(99),
			fieldRet:  nvml.SUCCESS,
			valueType: nvml.VALUE_TYPE_UNSIGNED_INT,
			want:      nvml.DeviceGpuRecoveryAction(99),
		},
		"query failure": {
			queryRet: nvml.ERROR_UNKNOWN,
			wantErr:  "failed to query GPU recovery action",
		},
		"field failure": {
			fieldRet:  nvml.ERROR_NOT_SUPPORTED,
			valueType: nvml.VALUE_TYPE_UNSIGNED_INT,
			wantErr:   "failed to read GPU recovery action field",
		},
		"unexpected value type": {
			fieldRet:  nvml.SUCCESS,
			valueType: nvml.VALUE_TYPE_DOUBLE,
			wantErr:   "failed to decode GPU recovery action",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			device := newMockRecoveryActionDevice(t, tc.action, tc.queryRet, tc.fieldRet, tc.valueType)

			got, err := queryGPURecoveryAction(device)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Equal(t, 1, device.getFieldValuesCalls)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, 1, device.getFieldValuesCalls)
		})
	}
}

func TestIsEventNonFatal(t *testing.T) {
	const (
		pciBusID = "0000:01:00.0"
		xid      = uint64(43)
	)

	tests := map[string]struct {
		eventType DeviceHealthEventType
		action    nvml.DeviceGpuRecoveryAction
		ignored   bool
		mig       bool
		handleRet nvml.Return
		queryRet  nvml.Return
		fieldRet  nvml.Return
		fullGPU   bool
		want      bool
	}{
		"full-GPU XID without an advertised device uses the GPU PCI bus ID": {
			eventType: HealthEventXID,
			action:    nvml.GPU_RECOVERY_ACTION_GPU_RESET,
			fullGPU:   true,
			want:      false,
		},
		"recovery action none is non-fatal": {
			eventType: HealthEventXID,
			action:    nvml.GPU_RECOVERY_ACTION_NONE,
			want:      true,
		},
		"MIG event queries the parent GPU": {
			eventType: HealthEventXID,
			action:    nvml.GPU_RECOVERY_ACTION_NONE,
			mig:       true,
			want:      true,
		},
		"GPU reset is fatal": {
			eventType: HealthEventXID,
			action:    nvml.GPU_RECOVERY_ACTION_GPU_RESET,
		},
		"node reboot is fatal": {
			eventType: HealthEventXID,
			action:    nvml.GPU_RECOVERY_ACTION_NODE_REBOOT,
		},
		"drain P2P is fatal": {
			eventType: HealthEventXID,
			action:    nvml.GPU_RECOVERY_ACTION_DRAIN_P2P,
		},
		"drain and reset is fatal": {
			eventType: HealthEventXID,
			action:    nvml.GPU_RECOVERY_ACTION_DRAIN_AND_RESET,
		},
		"recover IMEX domain is non-fatal for GPU scheduling": {
			eventType: HealthEventXID,
			action:    nvml.GPU_RECOVERY_ACTION_RECOVER_IMEX_DOMAIN,
			want:      true,
		},
		"unknown non-zero action is fatal": {
			eventType: HealthEventXID,
			action:    nvml.DeviceGpuRecoveryAction(99),
		},
		"administrator override remains non-fatal": {
			eventType: HealthEventXID,
			action:    nvml.GPU_RECOVERY_ACTION_GPU_RESET,
			ignored:   true,
			want:      true,
		},
		"query failure is fatal": {
			eventType: HealthEventXID,
			queryRet:  nvml.ERROR_UNKNOWN,
		},
		"administrator override survives query failure": {
			eventType: HealthEventXID,
			ignored:   true,
			queryRet:  nvml.ERROR_UNKNOWN,
			want:      true,
		},
		"field failure is fatal": {
			eventType: HealthEventXID,
			fieldRet:  nvml.ERROR_NOT_SUPPORTED,
		},
		"parent handle failure is fatal": {
			eventType: HealthEventXID,
			handleRet: nvml.ERROR_INVALID_ARGUMENT,
		},
		"administrator override survives parent handle failure": {
			eventType: HealthEventXID,
			ignored:   true,
			handleRet: nvml.ERROR_INVALID_ARGUMENT,
			want:      true,
		},
		"GPU lost is not classified as a non-fatal XID": {
			eventType: HealthEventGPULost,
		},
		"unmonitored is not classified as a non-fatal XID": {
			eventType: HealthEventUnmonitored,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			parent := &GpuInfo{UUID: "GPU-parent-1", pciBusID: pciBusID}
			affectedDevice := &AllocatableDevice{Gpu: parent}
			if tc.mig {
				affectedDevice = &AllocatableDevice{
					MigStatic: &MigDeviceInfo{
						ParentUUID: parent.UUID,
						parent:     parent,
					},
				}
			}

			device := newMockRecoveryActionDevice(
				t,
				tc.action,
				tc.queryRet,
				tc.fieldRet,
				nvml.VALUE_TYPE_UNSIGNED_INT,
			)

			nvmllib := &mockNVMLLibrary{
				deviceGetHandleByPciBusIdFunc: func(got string) (nvml.Device, nvml.Return) {
					assert.Equal(t, pciBusID, got)
					if tc.handleRet != nvml.SUCCESS {
						return nil, tc.handleRet
					}
					return device, nvml.SUCCESS
				},
			}

			skippedXids := make(map[uint64]bool)
			if tc.ignored {
				skippedXids[xid] = true
			}

			monitor := &nvmlDeviceHealthMonitor{
				nvmllib:     nvmllib,
				skippedXids: skippedXids,
			}
			event := &DeviceHealthEvent{
				EventType: tc.eventType,
				EventData: xid,
			}
			if tc.eventType == HealthEventXID {
				event.Devices = []*AllocatableDevice{affectedDevice}
			}
			if tc.fullGPU {
				event.Devices = nil
				event.GPUPCIBusID = pciBusID
			}

			assert.Equal(t, tc.want, monitor.IsEventNonFatal(event))

			wantHandleCalls := 0
			wantQueryCalls := 0
			if tc.eventType == HealthEventXID {
				wantHandleCalls = 1
				if tc.handleRet == nvml.SUCCESS {
					wantQueryCalls = 1
				}
			}
			assert.Equal(t, wantHandleCalls, nvmllib.deviceGetHandleByPciBusIdCalls)
			assert.Equal(t, wantQueryCalls, device.getFieldValuesCalls)
		})
	}
}

func TestAllocatableDevicesFindByAddress(t *testing.T) {
	parent := &GpuInfo{UUID: "GPU-parent-1", minor: 0, pciBusID: "0000:01:00.0"}
	fullGPU := &AllocatableDevice{Gpu: parent}
	staticMIG := &AllocatableDevice{
		MigStatic: &MigDeviceInfo{
			ParentUUID: parent.UUID,
			GIID:       2,
			CIID:       3,
			parent:     parent},
	}
	devices := AllocatableDevices{
		"gpu":    fullGPU,
		"static": staticMIG,
	}

	assert.Equal(t, fullGPU, devices.GetGPUDeviceByUUID(parent.UUID))
	assert.Nil(t, devices.GetGPUDeviceByUUID("GPU-unknown"))
	assert.Equal(t, staticMIG, devices.GetMigStaticDeviceByLiveTuple(&MigLiveTuple{
		ParentUUID: parent.UUID,
		GIID:       2,
		CIID:       3,
	}))
	assert.Nil(t, devices.GetMigStaticDeviceByLiveTuple(&MigLiveTuple{
		ParentUUID: parent.UUID,
		GIID:       2,
		CIID:       4,
	}))
	assert.Nil(t, devices.GetMigStaticDeviceByLiveTuple(&MigLiveTuple{
		ParentUUID: "GPU-unknown",
		GIID:       2,
		CIID:       3,
	}))
	assert.Nil(t, devices.GetMigStaticDeviceByLiveTuple(nil))
}

func TestAllocatableDevicesFindDynamicMIGBySpec(t *testing.T) {
	parent := &GpuInfo{UUID: "GPU-parent-1", minor: 0, pciBusID: "0000:01:00.0"}
	dynamicMIG := &AllocatableDevice{MigDynamic: &MigSpec{
		Parent:        parent,
		GIProfileInfo: nvml.GpuInstanceProfileInfo{Id: 19},
		Placement:     nvml.GpuInstancePlacement{Start: 0},
	}}
	devices := AllocatableDevices{"dynamic": dynamicMIG}

	tests := []struct {
		name string
		spec *MigSpecTuple
		want *AllocatableDevice
	}{
		{name: "exact match", spec: &MigSpecTuple{ParentPCIBusID: parent.pciBusID, ProfileID: 19, PlacementStart: 0}, want: dynamicMIG},
		{name: "profile mismatch", spec: &MigSpecTuple{ParentPCIBusID: parent.pciBusID, ProfileID: 14, PlacementStart: 0}},
		{name: "placement mismatch", spec: &MigSpecTuple{ParentPCIBusID: parent.pciBusID, ProfileID: 19, PlacementStart: 1}},
		{name: "parent mismatch", spec: &MigSpecTuple{ParentPCIBusID: "0000:02:00.0", ProfileID: 19, PlacementStart: 0}},
		{name: "nil spec"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, devices.GetMigDynamicDeviceByTuple(tc.spec))
		})
	}
}

func TestResolveDeviceByEventAddressUsesGPUUUIDIndex(t *testing.T) {
	parent := &GpuInfo{UUID: "GPU-parent-1", minor: 0, pciBusID: "0000:01:00.0"}
	staticMIG := &AllocatableDevice{
		MigStatic: &MigDeviceInfo{
			ParentUUID: parent.UUID,
			GIID:       2,
			CIID:       3,
			parent:     parent},
	}
	monitor := &nvmlDeviceHealthMonitor{
		state: &DeviceState{perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				parent.pciBusID: {
					"static": staticMIG,
				},
			},
		}},
		gpuInfosByUUID: map[string]*GpuInfo{parent.UUID: parent},
	}

	got, pciBusID, err := monitor.resolveDeviceByEventAddress(parent.UUID, nil, 2, 3)
	require.NoError(t, err)
	require.Equal(t, staticMIG, got)
	require.Empty(t, pciBusID)

	got, pciBusID, err = monitor.resolveDeviceByEventAddress(parent.UUID, nil, FullGPUInstanceID, FullGPUInstanceID)
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, parent.pciBusID, pciBusID)

	got, pciBusID, err = monitor.resolveDeviceByEventAddress(parent.UUID, nil, FullGPUInstanceID, 3)
	require.NoError(t, err)
	require.Nil(t, got)
	require.Empty(t, pciBusID)

	_, _, err = monitor.resolveDeviceByEventAddress("GPU-unknown", nil, 2, 3)
	require.ErrorContains(t, err, "failed to find parent GPU UUID")

}

func TestAllocatableDevicesFindRejectsWrongParent(t *testing.T) {
	parent := &GpuInfo{
		UUID:     "GPU-parent-1",
		pciBusID: "0000:01:00.0",
	}
	otherParent := &GpuInfo{
		UUID:     "GPU-parent-2",
		pciBusID: parent.pciBusID,
	}

	devices := AllocatableDevices{
		"wrong-gpu": {
			Gpu: otherParent,
		},
		"wrong-static-mig": {
			MigStatic: &MigDeviceInfo{
				ParentUUID: otherParent.UUID,
				GIID:       2,
				CIID:       3,
				parent:     otherParent,
			},
		},
	}
	require.Nil(t, devices.GetGPUDeviceByUUID(parent.UUID))
	require.Nil(t, devices.GetMigStaticDeviceByLiveTuple(&MigLiveTuple{
		ParentUUID: parent.UUID,
		GIID:       2,
		CIID:       3,
	}))
}

func TestHealthMonitorStartRequiresRegisteredEvents(t *testing.T) {
	m := &nvmlDeviceHealthMonitor{}
	require.ErrorContains(t, m.Start(context.Background()), "events have not been registered")
}

func TestGetDeviceIncludesHealthTaints(t *testing.T) {
	dev := &AllocatableDevice{Gpu: &GpuInfo{
		UUID:                  "GPU-1",
		minor:                 0,
		cudaComputeCapability: "9.0",
		driverVersion:         "580.0",
		cudaDriverVersion:     "13.0",
	}}
	taint := &resourceapi.DeviceTaint{
		Key:    TaintKeyXID,
		Value:  "43",
		Effect: resourceapi.DeviceTaintEffectNone,
	}
	require.True(t, dev.AddOrUpdateTaint(taint))

	got := dev.GetDevice(nil)

	require.Len(t, got.Taints, 1)
	assert.Equal(t, *taint, got.Taints[0])
}
func TestClearDynamicMIGXIDTaint(t *testing.T) {
	dynamic := &AllocatableDevice{MigDynamic: &MigSpec{Parent: &GpuInfo{pciBusID: "0000:01:00.0"}}}
	dynamic.AddOrUpdateTaint(&resourceapi.DeviceTaint{
		Key:   TaintKeyXID,
		Value: "43",
	})
	dynamic.AddOrUpdateTaint(&resourceapi.DeviceTaint{
		Key: TaintKeyGPULost,
	})

	static := &AllocatableDevice{MigStatic: &MigDeviceInfo{}}
	static.AddOrUpdateTaint(&resourceapi.DeviceTaint{
		Key:   TaintKeyXID,
		Value: "43",
	})

	state := &DeviceState{
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				"0000:01:00.0": {
					"dynamic": dynamic,
					"static":  static,
				},
			},
		},
	}

	state.clearDynamicMIGXIDTaint("dynamic")
	state.clearDynamicMIGXIDTaint("static")

	require.Len(t, dynamic.Taints(), 1)
	assert.Equal(t, TaintKeyGPULost, dynamic.Taints()[0].Key)

	require.Len(t, static.Taints(), 1)
	assert.Equal(t, TaintKeyXID, static.Taints()[0].Key)
}
func TestSendBatchedHealthEvent(t *testing.T) {
	devA := &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-a"}}
	devB := &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-b"}}

	t.Run("empty devices sends nothing", func(t *testing.T) {
		m := &nvmlDeviceHealthMonitor{unhealthy: make(chan *DeviceHealthEvent, 1)}
		m.sendBatchedHealthEvent(nil, HealthEventGPULost)
		assert.Len(t, m.unhealthy, 0)
	})

	t.Run("normal batched send", func(t *testing.T) {
		m := &nvmlDeviceHealthMonitor{unhealthy: make(chan *DeviceHealthEvent, 1)}
		m.sendBatchedHealthEvent([]*AllocatableDevice{devA, devB}, HealthEventGPULost)
		require.Len(t, m.unhealthy, 1)
		event := <-m.unhealthy
		assert.Equal(t, HealthEventGPULost, event.EventType)
		assert.Len(t, event.Devices, 2)
	})

	t.Run("full channel drops without blocking", func(t *testing.T) {
		m := &nvmlDeviceHealthMonitor{unhealthy: make(chan *DeviceHealthEvent, 1)}
		m.unhealthy <- &DeviceHealthEvent{} // fill the channel
		// Must return instead of blocking; the second event is dropped.
		m.sendBatchedHealthEvent([]*AllocatableDevice{devA}, HealthEventUnmonitored)
		assert.Len(t, m.unhealthy, 1)
	})
}

func TestSendHealthEventForAllDevices(t *testing.T) {
	devA := &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-a"}}
	devB := &AllocatableDevice{MigStatic: &MigDeviceInfo{ParentUUID: "GPU-a"}}
	m := &nvmlDeviceHealthMonitor{
		unhealthy: make(chan *DeviceHealthEvent, 1),
		state: &DeviceState{perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				"0000:01:00.0": {"gpu": devA, "mig": devB},
				"0000:02:00.0": {"gpu-vfio-1": {Vfio: &VfioDeviceInfo{PciBusID: "0000:02:00.0"}}},
			},
		}},
	}

	m.sendHealthEventForAllDevices(HealthEventGPULost)

	require.Len(t, m.unhealthy, 1)
	event := <-m.unhealthy
	assert.Equal(t, HealthEventGPULost, event.EventType)
	assert.ElementsMatch(t, []*AllocatableDevice{devA, devB}, event.Devices)

	// With only VFIO devices there is no GPU-lost update to publish.
	delete(m.state.perGPUAllocatable.allocatablesMap, "0000:01:00.0")
	m.sendHealthEventForAllDevices(HealthEventGPULost)
	assert.Empty(t, m.unhealthy)
}

func TestResolveDeviceByEventAddressUnknownPCIBus(t *testing.T) {
	// Parent GPU is in the UUID index but its PCI bus is absent from the
	// allocatable inventory: an inconsistent inventory must surface an error.
	parent := &GpuInfo{UUID: "GPU-parent-1", pciBusID: "0000:01:00.0"}
	monitor := &nvmlDeviceHealthMonitor{
		state: &DeviceState{perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{},
		}},
		gpuInfosByUUID: map[string]*GpuInfo{parent.UUID: parent},
	}

	_, _, err := monitor.resolveDeviceByEventAddress(parent.UUID, nil, FullGPUInstanceID, FullGPUInstanceID)
	require.ErrorContains(t, err, "failed to find PCI Bus ID")
}

// fakeEventSet returns whatever the test's wait function returns.
type fakeEventSet struct {
	nvml.EventSet
	wait func() (nvml.EventData, nvml.Return)
}

func (f *fakeEventSet) Wait(uint32) (nvml.EventData, nvml.Return) { return f.wait() }
func (f *fakeEventSet) Free() nvml.Return                         { return nvml.SUCCESS }

// TestNvmlDeviceHealthMonitor_Heartbeat checks that the heartbeat advances
// only while NVML actually answers the event wait, so that a monitor whose
// wait keeps failing stops vouching for healthy devices.
func TestNvmlDeviceHealthMonitor_Heartbeat(t *testing.T) {
	var waitRet atomic.Int32
	waitRet.Store(int32(nvml.ERROR_UNKNOWN))
	var waits atomic.Int64
	m := &nvmlDeviceHealthMonitor{
		eventsRegistered: true,
		eventSet: &fakeEventSet{wait: func() (nvml.EventData, nvml.Return) {
			waits.Add(1)
			time.Sleep(time.Millisecond)
			return nvml.EventData{}, nvml.Return(waitRet.Load())
		}},
		unhealthy: make(chan *DeviceHealthEvent, 1),
	}
	stale := time.Now().Add(-time.Hour)
	m.heartbeat.Store(stale.UnixNano())

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, m.Start(ctx))
	t.Cleanup(func() {
		cancel()
		m.wg.Wait()
	})

	require.Eventually(t, func() bool { return waits.Load() >= 3 }, 5*time.Second, time.Millisecond)
	assert.True(t, m.LastHeartbeat().Equal(stale), "failing waits must not advance the heartbeat")

	waitRet.Store(int32(nvml.ERROR_TIMEOUT))
	require.Eventually(t, func() bool {
		return time.Since(m.LastHeartbeat()) < time.Minute
	}, 5*time.Second, time.Millisecond, "a wait that times out normally advances the heartbeat")
}

// TestXidHealthEvent checks that only full-GPU XIDs carry a PCI bus ID.
func TestXidHealthEvent(t *testing.T) {
	parent := &GpuInfo{UUID: "GPU-parent-1", pciBusID: "0000:01:00.0"}
	fullGPU := &AllocatableDevice{Gpu: parent}
	staticMIG := &AllocatableDevice{
		MigStatic: &MigDeviceInfo{
			ParentUUID: parent.UUID,
			GIID:       2,
			CIID:       3,
			parent:     parent},
	}

	tests := map[string]struct {
		devices     AllocatableDevices
		gi, ci      uint32
		wantEvent   bool
		wantDevices []*AllocatableDevice
		wantGPU     PCIBusID
	}{
		"full-GPU XID with an advertised GPU": {
			devices:     AllocatableDevices{"gpu": fullGPU, "mig": staticMIG},
			gi:          FullGPUInstanceID,
			ci:          FullGPUInstanceID,
			wantEvent:   true,
			wantDevices: []*AllocatableDevice{fullGPU},
			wantGPU:     parent.pciBusID,
		},
		"full-GPU XID with only MIG devices advertised": {
			devices:   AllocatableDevices{"mig": staticMIG},
			gi:        FullGPUInstanceID,
			ci:        FullGPUInstanceID,
			wantEvent: true,
			wantGPU:   parent.pciBusID,
		},
		"MIG device": {
			devices:     AllocatableDevices{"gpu": fullGPU, "mig": staticMIG},
			gi:          2,
			ci:          3,
			wantEvent:   true,
			wantDevices: []*AllocatableDevice{staticMIG},
		},
		"unknown MIG device": {
			devices: AllocatableDevices{"gpu": fullGPU, "mig": staticMIG},
			gi:      2,
			ci:      4,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			monitor := &nvmlDeviceHealthMonitor{
				state: &DeviceState{perGPUAllocatable: &PerGPUAllocatableDevices{
					allocatablesMap: map[PCIBusID]AllocatableDevices{parent.pciBusID: tc.devices},
				}},
				gpuInfosByUUID: map[string]*GpuInfo{parent.UUID: parent},
			}

			event, err := monitor.xidHealthEvent(parent.UUID, nil, tc.gi, tc.ci, 79)
			require.NoError(t, err)
			if !tc.wantEvent {
				require.Nil(t, event)
				return
			}
			require.NotNil(t, event)
			assert.Equal(t, HealthEventXID, event.EventType)
			assert.Equal(t, uint64(79), event.EventData)
			assert.Equal(t, tc.wantDevices, event.Devices)
			assert.Equal(t, tc.wantGPU, event.GPUPCIBusID)
		})
	}
}

// TestApplyHealthEvent checks that only fatal full-GPU XIDs also taint MIG siblings.
func TestApplyHealthEvent(t *testing.T) {
	const (
		busA = PCIBusID("0000:01:00.0")
		busB = PCIBusID("0000:02:00.0")
	)
	fatal := &resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "79", Effect: resourceapi.DeviceTaintEffectNoSchedule}
	nonFatal := &resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "43", Effect: resourceapi.DeviceTaintEffectNone}

	tests := map[string]struct {
		event       func(devices map[string]*AllocatableDevice) *DeviceHealthEvent
		taint       *resourceapi.DeviceTaint
		wantTainted []string
	}{
		"fatal full-GPU XID taints the GPU and its MIG devices": {
			event: func(devices map[string]*AllocatableDevice) *DeviceHealthEvent {
				return &DeviceHealthEvent{Devices: []*AllocatableDevice{devices["gpu-a"]}, EventType: HealthEventXID, EventData: 79, GPUPCIBusID: busA}
			},
			taint:       fatal,
			wantTainted: []string{"gpu-a", "mig-a1", "mig-a2"},
		},
		"fatal full-GPU XID without a device in the event uses the PCI bus ID": {
			event: func(map[string]*AllocatableDevice) *DeviceHealthEvent {
				return &DeviceHealthEvent{EventType: HealthEventXID, EventData: 79, GPUPCIBusID: busA}
			},
			taint:       fatal,
			wantTainted: []string{"mig-a1", "mig-a2"},
		},
		"non-fatal full-GPU XID taints only the GPU": {
			event: func(devices map[string]*AllocatableDevice) *DeviceHealthEvent {
				return &DeviceHealthEvent{Devices: []*AllocatableDevice{devices["gpu-a"]}, EventType: HealthEventXID, EventData: 43, GPUPCIBusID: busA}
			},
			taint:       nonFatal,
			wantTainted: []string{"gpu-a"},
		},
		"non-fatal full-GPU XID without a device in the event taints nothing": {
			event: func(map[string]*AllocatableDevice) *DeviceHealthEvent {
				return &DeviceHealthEvent{EventType: HealthEventXID, EventData: 43, GPUPCIBusID: busA}
			},
			taint: nonFatal,
		},
		"fatal XID of a MIG device taints only that device": {
			event: func(devices map[string]*AllocatableDevice) *DeviceHealthEvent {
				return &DeviceHealthEvent{Devices: []*AllocatableDevice{devices["mig-a1"]}, EventType: HealthEventXID, EventData: 79}
			},
			taint:       fatal,
			wantTainted: []string{"mig-a1"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			parentA := &GpuInfo{UUID: "GPU-a", pciBusID: busA}
			parentB := &GpuInfo{UUID: "GPU-b", pciBusID: busB}
			devices := map[string]*AllocatableDevice{
				"gpu-a":      {Gpu: parentA},
				"mig-a1":     {MigStatic: &MigDeviceInfo{ParentUUID: parentA.UUID, GIID: 1, CIID: 0, parent: parentA}},
				"mig-a2":     {MigStatic: &MigDeviceInfo{ParentUUID: parentA.UUID, GIID: 2, CIID: 0, parent: parentA}},
				"gpu-b":      {Gpu: parentB},
				"gpu-vfio-a": {Vfio: &VfioDeviceInfo{PciBusID: busA}},
			}
			d := &driver{state: &DeviceState{
				perGPUAllocatable: &PerGPUAllocatableDevices{
					allocatablesMap: map[PCIBusID]AllocatableDevices{
						busA: {"gpu-a": devices["gpu-a"], "mig-a1": devices["mig-a1"], "mig-a2": devices["mig-a2"], "gpu-vfio-a": devices["gpu-vfio-a"]},
						busB: {"gpu-b": devices["gpu-b"]},
					},
				},
			}}

			event := tc.event(devices)
			if len(event.Devices) == 0 {
				delete(d.state.perGPUAllocatable.allocatablesMap[busA], "gpu-a")
			}
			modified := d.applyHealthEvent(event, tc.taint)

			assert.Equal(t, len(tc.wantTainted) > 0, modified)
			var tainted []string
			for name, device := range devices {
				if len(device.Taints()) > 0 {
					tainted = append(tainted, name)
				}
			}
			assert.ElementsMatch(t, tc.wantTainted, tainted)
		})
	}
}

// Destroying a Dynamic MIG device must not clear a fatal full-GPU XID.
func TestClearDynamicMIGXIDTaintKeepsFullGPUXID(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.DynamicMIG, true)
	parent := &GpuInfo{UUID: "GPU-a", pciBusID: "0000:01:00.0"}
	dynamic := &AllocatableDevice{MigDynamic: &MigSpec{Parent: parent}}
	state := &DeviceState{
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				parent.pciBusID: {"dynamic": dynamic},
			},
		},
	}
	fatal := &resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "79", Effect: resourceapi.DeviceTaintEffectNoSchedule}
	require.True(t, state.AddFullGPUXIDTaint(&DeviceHealthEvent{GPUPCIBusID: parent.pciBusID}, fatal))

	assert.False(t, state.clearDynamicMIGXIDTaint("dynamic"))
	require.Len(t, dynamic.Taints(), 1)
	assert.Equal(t, *fatal, dynamic.Taints()[0])
}

// fakeSessionNVML implements the NVML calls of a health monitor session. NVML
// finds the GPUs in visible, which are bound to the nvidia driver.
type fakeSessionNVML struct {
	nvml.Interface
	visible     map[string]*fakeSessionDevice
	inits       int
	shutdowns   int
	shutdownRet nvml.Return
}

func (f *fakeSessionNVML) InitWithFlags(uint32) nvml.Return {
	f.inits++
	return nvml.SUCCESS
}

func (f *fakeSessionNVML) Shutdown() nvml.Return {
	f.shutdowns++
	return f.shutdownRet
}

func (f *fakeSessionNVML) EventSetCreate() (nvml.EventSet, nvml.Return) {
	return &fakeEventSet{wait: func() (nvml.EventData, nvml.Return) {
		return nvml.EventData{}, nvml.ERROR_TIMEOUT
	}}, nvml.SUCCESS
}

func (f *fakeSessionNVML) DeviceGetHandleByPciBusId(pciBusID string) (nvml.Device, nvml.Return) {
	if device := f.visible[pciBusID]; device != nil {
		return device, nvml.SUCCESS
	}
	return nil, nvml.ERROR_NOT_FOUND
}

type fakeSessionDevice struct {
	nvml.Device
	registered nvml.EventSet
}

func (*fakeSessionDevice) GetSupportedEventTypes() (uint64, nvml.Return) {
	return nvml.EventTypeXidCriticalError, nvml.SUCCESS
}

func (d *fakeSessionDevice) RegisterEvents(mask uint64, set nvml.EventSet) nvml.Return {
	if mask&nvml.EventTypeXidCriticalError != 0 {
		d.registered = set
	}
	return nvml.SUCCESS
}

// newPassthroughHealthMonitor returns a monitor of two GPUs, each with a full
// GPU and a passthrough device, and the devices by name.
func newPassthroughHealthMonitor(t *testing.T, nvmllib nvml.Interface) (*nvmlDeviceHealthMonitor, map[string]*AllocatableDevice) {
	t.Helper()
	const busA, busB = PCIBusID("0000:01:00.0"), PCIBusID("0000:02:00.0")
	devices := map[string]*AllocatableDevice{
		"gpu-0":      {Gpu: &GpuInfo{UUID: "GPU-0", pciBusID: busA}},
		"gpu-vfio-0": {Vfio: &VfioDeviceInfo{PciBusID: busA}},
		"gpu-1":      {Gpu: &GpuInfo{UUID: "GPU-1", pciBusID: busB, minor: 1}},
		"gpu-vfio-1": {Vfio: &VfioDeviceInfo{PciBusID: busB, index: 1}},
	}
	state := &DeviceState{
		config: &Config{flags: &Flags{nodeName: "node-a"}},
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				busA: {"gpu-0": devices["gpu-0"], "gpu-vfio-0": devices["gpu-vfio-0"]},
				busB: {"gpu-1": devices["gpu-1"], "gpu-vfio-1": devices["gpu-vfio-1"]},
			},
		},
		nvdevlib: &deviceLib{nvmllib: nvmllib, gpuInfosByUUID: map[string]*GpuInfo{
			"GPU-0": devices["gpu-0"].Gpu, "GPU-1": devices["gpu-1"].Gpu,
		}},
	}
	m, err := newNvmlDeviceHealthMonitor(state.config, state)
	require.NoError(t, err)
	return m, devices
}

func isUnmonitored(device *AllocatableDevice) bool {
	for _, taint := range device.Taints() {
		if taint.Key == TaintKeyUnmonitored {
			return true
		}
	}
	return false
}

// A rediscovered GPU starts without the old GPU's fault or VFIO's unmonitored taint.
func TestHealthMonitorDriverSwitch(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.NVMLDeviceHealthCheck, true)
	setVfioTestFeatureGate(t, featuregates.PassthroughSupport, true)
	const busA, busB = "0000:01:00.0", "0000:02:00.0"
	tests := map[string]struct {
		foundAfterRebind bool
		registerFirst    bool
	}{
		"GPU found after the rebind is monitored":  {foundAfterRebind: true},
		"registration failure after rediscovery":   {},
		"registration succeeds before rediscovery": {foundAfterRebind: true, registerFirst: true},
		"registration failure before rediscovery":  {registerFirst: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			gpuA := &fakeSessionDevice{Device: newMockRecoveryActionDevice(t, nvml.GPU_RECOVERY_ACTION_GPU_RESET, nvml.SUCCESS, nvml.SUCCESS, nvml.VALUE_TYPE_UNSIGNED_INT)}
			nvmllib := &fakeSessionNVML{visible: map[string]*fakeSessionDevice{busA: gpuA, busB: {}}}
			m, devices := newPassthroughHealthMonitor(t, nvmllib)
			d := &driver{state: m.state, deviceHealthMonitor: m}
			vfio := devices["gpu-vfio-0"]
			readXID := func(xid uint64) *DeviceHealthEvent {
				t.Helper()
				// Deliver the event only through the set registered for this GPU.
				set, ok := gpuA.registered.(*fakeEventSet)
				require.True(t, ok)
				require.Same(t, m.eventSet, set)
				set.wait = func() (nvml.EventData, nvml.Return) {
					return nvml.EventData{
						Device:            &fakeParentDevice{uuid: "GPU-0"},
						EventType:         nvml.EventTypeXidCriticalError,
						EventData:         xid,
						GpuInstanceId:     FullGPUInstanceID,
						ComputeInstanceId: FullGPUInstanceID,
					}, nvml.SUCCESS
				}
				event, ready := m.checkSessionAndWaitForEvent()
				require.True(t, ready)
				require.NotNil(t, event)
				require.False(t, event.NonFatal)
				return event
			}

			require.Zero(t, nvmllib.inits)
			require.NoError(t, m.RegisterEvents())
			t.Cleanup(m.Stop)
			assert.Equal(t, 1, nvmllib.inits)
			initialSet := m.eventSet
			old := readXID(48)
			require.True(t, d.applyHealthEvent(old, healthEventToTaint(old)))
			require.Empty(t, vfio.Taints())
			require.Equal(t, kubeletplugin.HealthStatusUnhealthy, healthByDevice(d.deviceHealthReport())["gpu-0"])
			t.Logf("before: gpu-0=%v, gpu-vfio-0=%v", devices["gpu-0"].Taints(), vfio.Taints())

			// The worker may return before Prepare updates the inventory.
			m.DelayResume()
			require.Same(t, initialSet, m.eventSet, "delaying resume must not close an active session")
			resume, err := m.Suspend(busA)
			require.NoError(t, err)
			assert.Equal(t, 1, nvmllib.shutdowns, "the pause must release NVML")
			delete(nvmllib.visible, busA)
			resume()
			resume() // A second call has no effect.
			event, ready := m.checkSessionAndWaitForEvent()
			assert.False(t, ready)
			assert.Nil(t, event)
			assert.Equal(t, 1, nvmllib.inits)
			assert.False(t, isUnmonitored(devices["gpu-0"]))
			assert.Empty(t, vfio.Taints())
			assert.Empty(t, m.monitoringChanged)

			m.state.onTaintsChanged = d.notifyHealthWatchers
			watcher := d.addHealthWatcher()
			m.state.removeSiblingAllocatables(vfio)
			require.Len(t, watcher, 1)
			require.Nil(t, m.state.perGPUAllocatable.GetAllocatableDevice("gpu-0"))
			require.Equal(t, []resourceapi.DeviceTaint{{Key: TaintKeyUnmonitored, Effect: resourceapi.DeviceTaintEffectNone}}, vfio.Taints())
			m.Resume()
			event, ready = m.checkSessionAndWaitForEvent()
			assert.True(t, ready, "a normal event wait timeout must not trigger a session retry")
			assert.Nil(t, event)
			assert.Equal(t, 2, nvmllib.inits)
			assert.Empty(t, m.monitoringChanged, "Prepare already publishes the final inventory")
			assert.Equal(t, kubeletplugin.HealthStatusUnknown, healthByDevice(d.deviceHealthReport())["gpu-vfio-0"])
			assert.False(t, isUnmonitored(devices["gpu-1"]))
			t.Logf("bound: gpu-0 absent, gpu-vfio-0=%v", vfio.Taints())

			resume, err = m.Suspend(busA)
			require.NoError(t, err)
			if tc.foundAfterRebind {
				nvmllib.visible[busA] = gpuA
			}
			resume()
			require.Zero(t, m.paused, "monitoring can resume before rediscovery")

			// Registration can finish before the full GPU is advertised again.
			var pending *DeviceHealthEvent
			if tc.registerFirst {
				_, ready = m.checkSessionAndWaitForEvent()
				require.True(t, ready)
				require.True(t, isUnmonitored(vfio))
				if tc.foundAfterRebind {
					pending = readXID(79)
					require.Empty(t, pending.Devices)
				}
			}
			gpu := &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-0", pciBusID: busA}}
			require.NoError(t, m.state.restoreSiblingDevice(vfio, gpu))
			// Even a queued event from the old session must not taint the new GPU.
			require.False(t, d.applyHealthEvent(old, healthEventToTaint(old)))
			require.Empty(t, gpu.Taints())
			require.Empty(t, vfio.Taints())
			require.Empty(t, m.monitoringChanged)
			if !tc.registerFirst {
				_, ready = m.checkSessionAndWaitForEvent()
				require.True(t, ready)
			}
			assert.Equal(t, 3, nvmllib.inits)
			assert.Equal(t, 2, nvmllib.shutdowns)
			t.Logf("returned: gpu-0=%v, gpu-vfio-0=%v", gpu.Taints(), vfio.Taints())
			require.Empty(t, vfio.Taints())
			if !tc.foundAfterRebind {
				require.Equal(t, !tc.registerFirst, isUnmonitored(gpu))
				require.Equal(t, !tc.registerFirst, len(m.monitoringChanged) > 0)
				return
			}
			require.NotSame(t, initialSet, m.eventSet)
			if pending != nil {
				require.False(t, d.applyHealthEvent(pending, healthEventToTaint(pending)))
			}
			require.Empty(t, gpu.Taints())
			require.Empty(t, m.monitoringChanged)
			assert.Equal(t, kubeletplugin.HealthStatusHealthy, healthByDevice(d.deviceHealthReport())["gpu-0"])
			event = readXID(63)
			require.True(t, d.applyHealthEvent(event, healthEventToTaint(event)))
			require.Len(t, gpu.Taints(), 1)
			require.Equal(t, "63", gpu.Taints()[0].Value)
			require.Empty(t, vfio.Taints())
			t.Logf("new event: gpu-0=%v, gpu-vfio-0=%v", gpu.Taints(), vfio.Taints())
		})
	}
}

func TestHealthMonitorDriverSwitchShutdownFailure(t *testing.T) {
	lib := &fakeSessionNVML{
		visible:     map[string]*fakeSessionDevice{"0000:01:00.0": {}, "0000:02:00.0": {}},
		shutdownRet: nvml.ERROR_UNKNOWN,
	}
	m, _ := newPassthroughHealthMonitor(t, lib)
	require.NoError(t, m.RegisterEvents())

	resume, err := m.Suspend("0000:01:00.0")
	require.ErrorIs(t, err, nvml.ERROR_UNKNOWN)
	require.Nil(t, resume)
	require.Zero(t, m.paused)
}

// TestHealthMonitorPausedForSeveralSwitches checks that NVML stays closed until
// every driver switch that needs it closed has returned.
func TestHealthMonitorPausedForSeveralSwitches(t *testing.T) {
	nvmllib := &fakeSessionNVML{visible: map[string]*fakeSessionDevice{"0000:01:00.0": {}, "0000:02:00.0": {}}}
	m, _ := newPassthroughHealthMonitor(t, nvmllib)
	require.NoError(t, m.RegisterEvents())
	t.Cleanup(m.Stop)

	m.DelayResume()
	resumeA, err := m.Suspend("0000:01:00.0")
	require.NoError(t, err)
	m.Resume() // Prepare timed out, but the kernel switch is still running.
	_, ready := m.checkSessionAndWaitForEvent()
	assert.False(t, ready)
	resumeB, err := m.Suspend("0000:02:00.0")
	require.NoError(t, err)
	resumeA()
	_, ready = m.checkSessionAndWaitForEvent()
	assert.False(t, ready, "the switch of the other GPU has not returned yet")
	resumeB()
	_, ready = m.checkSessionAndWaitForEvent()
	assert.True(t, ready)
	assert.Equal(t, 2, nvmllib.inits)
}

type fakeVfioVariant struct{ nvpassthrough.Interface }

func (fakeVfioVariant) FindBestVFIOVariant(string) (string, error) {
	return "nvgrace_gpu_vfio_pci", nil
}

// TestHealthMonitorStartsWithAllGPUsOnVFIO checks that the plugin can start when
// every GPU is bound to vfio-pci, for example after a restart while all of them
// are passed through to VMs.
func TestHealthMonitorStartsWithAllGPUsOnVFIO(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.NVMLDeviceHealthCheck, true)
	lib := &deviceLib{
		hostRoot: t.TempDir(),
		nvmllib:  &fakeSessionNVML{},
		nvpasst:  fakeVfioVariant{},
		nvpci: &nvpci.InterfaceMock{GetGPUsFunc: func() ([]*nvpci.NvidiaPCIDevice, error) {
			return []*nvpci.NvidiaPCIDevice{
				{Address: "0000:01:00.0", Driver: "vfio-pci"},
				{Address: "0000:02:00.0", Driver: "nvgrace-gpu-vfio-pci"},
			}, nil
		}},
	}
	inventory := &PerGPUAllocatableDevices{allocatablesMap: make(map[PCIBusID]AllocatableDevices)}
	require.NoError(t, lib.enumerateGpuVfioDevices(inventory))
	m, err := newNvmlDeviceHealthMonitor(&Config{flags: &Flags{}}, &DeviceState{nvdevlib: lib, perGPUAllocatable: inventory})
	require.NoError(t, err)

	require.NoError(t, m.RegisterEvents())
	require.NoError(t, m.Start(t.Context()))
	t.Cleanup(m.Stop)
	require.Empty(t, m.monitoringChanged, "PCI discovery already restored VFIO status")
	devices := inventory.GetAllDevices()
	require.Len(t, devices, 2)
	for name, device := range devices {
		assert.True(t, isUnmonitored(device), name)
	}
}
