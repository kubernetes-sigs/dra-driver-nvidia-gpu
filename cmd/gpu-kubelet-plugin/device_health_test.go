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
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// mockHealthMonitor implements deviceHealthMonitor for testing health reports.
type mockHealthMonitor struct {
	// heartbeat is returned by LastHeartbeat, in Unix nanoseconds; zero
	// means the monitor is working. Atomic because a health watcher reads it
	// while a test changes it.
	heartbeat atomic.Int64
}

func (m *mockHealthMonitor) setHeartbeat(t time.Time) { m.heartbeat.Store(t.UnixNano()) }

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
				nonFatal:  true,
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
		want      bool
	}{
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

			assert.Equal(t, tc.want, monitor.isEventNonFatal(event))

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
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				parent.pciBusID: {
					"static": staticMIG,
				},
			},
		},
		gpuInfosByUUID: map[string]*GpuInfo{parent.UUID: parent},
	}

	got, err := monitor.resolveDeviceByEventAddress(parent.UUID, nil, 2, 3)
	require.NoError(t, err)
	require.Equal(t, staticMIG, got)

	got, err = monitor.resolveDeviceByEventAddress(parent.UUID, nil, FullGPUInstanceID, 3)
	require.Nil(t, got)
	require.NoError(t, err)

	_, err = monitor.resolveDeviceByEventAddress("GPU-unknown", nil, 2, 3)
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
	dynamic := &AllocatableDevice{MigDynamic: &MigSpec{}}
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
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				"0000:01:00.0": {"gpu": devA, "mig": devB},
			},
		},
	}

	m.sendHealthEventForAllDevices(HealthEventGPULost)

	require.Len(t, m.unhealthy, 1)
	event := <-m.unhealthy
	assert.Equal(t, HealthEventGPULost, event.EventType)
	assert.Len(t, event.Devices, 2)
}

func TestResolveDeviceByEventAddressUnknownPCIBus(t *testing.T) {
	// Parent GPU is in the UUID index but its PCI bus is absent from the
	// allocatable inventory: an inconsistent inventory must surface an error.
	parent := &GpuInfo{UUID: "GPU-parent-1", pciBusID: "0000:01:00.0"}
	monitor := &nvmlDeviceHealthMonitor{
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{},
		},
		gpuInfosByUUID: map[string]*GpuInfo{parent.UUID: parent},
	}

	_, err := monitor.resolveDeviceByEventAddress(parent.UUID, nil, FullGPUInstanceID, FullGPUInstanceID)
	require.ErrorContains(t, err, "failed to find PCI Bus ID")
}

// fakeEventSet returns whatever the test's wait function returns.
type fakeEventSet struct {
	nvml.EventSet
	wait func() (nvml.EventData, nvml.Return)
}

func (f *fakeEventSet) Wait(uint32) (nvml.EventData, nvml.Return) { return f.wait() }

type vfioHealthTestNVML struct {
	nvml.Interface
	initialized bool
	eventSet    *vfioHealthTestEventSet
	eventSets   []*vfioHealthTestEventSet
	devices     map[string]*vfioHealthTestDevice
	lookups     []string
	initFlags   uint32
	onShutdown  func()
}

func (l *vfioHealthTestNVML) InitWithFlags(flags uint32) nvml.Return {
	l.initialized = true
	l.initFlags = flags
	return nvml.SUCCESS
}

func (l *vfioHealthTestNVML) EventSetCreate() (nvml.EventSet, nvml.Return) {
	l.eventSet = &vfioHealthTestEventSet{}
	l.eventSets = append(l.eventSets, l.eventSet)
	return l.eventSet, nvml.SUCCESS
}

func (l *vfioHealthTestNVML) Shutdown() nvml.Return {
	l.initialized = false
	if l.onShutdown != nil {
		l.onShutdown()
	}
	return nvml.SUCCESS
}

func (l *vfioHealthTestNVML) DeviceGetHandleByPciBusId(busID string) (nvml.Device, nvml.Return) {
	l.lookups = append(l.lookups, busID)
	if device, ok := l.devices[busID]; ok {
		return device, nvml.SUCCESS
	}
	return nil, nvml.ERROR_NOT_FOUND
}

type vfioHealthTestEventSet struct {
	nvml.EventSet
	freed bool
}

func (s *vfioHealthTestEventSet) Free() nvml.Return {
	s.freed = true
	return nvml.SUCCESS
}

func (*vfioHealthTestEventSet) Wait(uint32) (nvml.EventData, nvml.Return) {
	// An active event loop must let Prepare acquire the session lock.
	time.Sleep(time.Millisecond)
	return nvml.EventData{}, nvml.ERROR_TIMEOUT
}

type vfioHealthTestDevice struct {
	nvml.Device
	uuid       string
	registerRC nvml.Return
}

func (d *vfioHealthTestDevice) GetUUID() (string, nvml.Return) { return d.uuid, nvml.SUCCESS }
func (d *vfioHealthTestDevice) GetPersistenceMode() (nvml.EnableState, nvml.Return) {
	return nvml.FEATURE_ENABLED, nvml.SUCCESS
}
func (d *vfioHealthTestDevice) GetSupportedEventTypes() (uint64, nvml.Return) {
	return nvml.EventTypeXidCriticalError, nvml.SUCCESS
}
func (d *vfioHealthTestDevice) RegisterEvents(uint64, nvml.EventSet) nvml.Return {
	return d.registerRC
}

func TestNVMLHealthDuringVfioTransitions(t *testing.T) {
	const target, other = "0000:01:00.0", "0000:02:00.0"
	tests := map[string]struct {
		startOnVFIO bool
		onNvidia    bool
		switchErr   error
		registerRC  nvml.Return
	}{
		"bind to VFIO":                  {},
		"GPU busy before switching":     {onNvidia: true, switchErr: context.Canceled},
		"kernel switch still in flight": {switchErr: context.DeadlineExceeded},
		"rebind after plugin restart":   {startOnVFIO: true, onNvidia: true},
		"rebind with registration failure": {
			startOnVFIO: true, onNvidia: true, registerRC: nvml.ERROR_NOT_SUPPORTED,
		},
		"rebind with invalidated event set": {
			startOnVFIO: true, onNvidia: true, registerRC: nvml.ERROR_UNKNOWN,
		},
	}
	unmonitored := resourceapi.DeviceTaint{Key: TaintKeyUnmonitored, Effect: resourceapi.DeviceTaintEffectNone}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			gpu := &GpuInfo{UUID: "GPU-target", pciBusID: target}
			gpuDevice := &AllocatableDevice{Gpu: gpu}
			vfioDevice := &AllocatableDevice{Vfio: &VfioDeviceInfo{PciBusID: target}}
			targetDevices := AllocatableDevices{vfioDevice.CanonicalName(): vfioDevice}
			if !tc.startOnVFIO {
				vfioDevice.Vfio.parent = gpu
				targetDevices[gpuDevice.CanonicalName()] = gpuDevice
			}
			otherDevice := &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-other", pciBusID: other, minor: 1}}
			mockGPU := &vfioHealthTestDevice{uuid: gpu.UUID}
			lib := &vfioHealthTestNVML{devices: map[string]*vfioHealthTestDevice{
				target: mockGPU,
				other:  {uuid: otherDevice.Gpu.UUID},
			}}
			config := &Config{flags: &Flags{}}
			state := &DeviceState{
				vfioPciManager: &VfioPciManager{},
				nvdevlib:       &deviceLib{nvmllib: lib},
				perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
					target: targetDevices,
					other:  {otherDevice.CanonicalName(): otherDevice},
				}},
			}
			monitor, err := newNvmlDeviceHealthMonitor(config, state)
			require.NoError(t, err)
			t.Cleanup(monitor.Stop)
			require.NoError(t, monitor.RegisterEvents())
			require.EqualValues(t, nvml.INIT_FLAG_NO_GPUS|nvml.INIT_FLAG_NO_ATTACH, lib.initFlags)
			if tc.startOnVFIO {
				require.Equal(t, []string{other}, lib.lookups)
				require.Equal(t, []resourceapi.DeviceTaint{unmonitored}, vfioDevice.Taints())
			} else {
				require.ElementsMatch(t, []string{target, other}, lib.lookups)
				require.Empty(t, vfioDevice.Taints())
			}

			before := lib.eventSet
			lib.lookups = nil
			err = monitor.vfioTransition(target, func() (bool, error) {
				require.True(t, before.freed, "events must be unregistered before checking for open GPU handles")
				require.False(t, lib.initialized, "handles must be released before checking for open GPU handles")
				require.Equal(t, []resourceapi.DeviceTaint{unmonitored}, vfioDevice.Taints())
				health, _ := deviceHealthFromTaints(vfioDevice.Taints())
				assert.Equal(t, kubeletplugin.HealthStatusUnknown, health)
				mockGPU.registerRC = tc.registerRC
				return tc.onNvidia, tc.switchErr
			})
			require.ErrorIs(t, err, tc.switchErr)
			require.NotSame(t, before, lib.eventSet)
			require.Empty(t, otherDevice.Taints(), "VFIO must not disable monitoring on other GPUs")
			if tc.registerRC == nvml.ERROR_UNKNOWN {
				require.Len(t, lib.eventSets, 3)
				require.True(t, lib.eventSets[1].freed, "NVML documents the set as invalid after ERROR_UNKNOWN")
			}
			if tc.onNvidia {
				require.ElementsMatch(t, []string{target, other}, lib.lookups)
			} else {
				require.Equal(t, []string{other}, lib.lookups, "must not reattach while bound to VFIO or switching drivers")
			}
			if !tc.onNvidia || tc.registerRC != nvml.SUCCESS {
				monitor.sendHealthEventForAllDevices(HealthEventGPULost)
				require.Len(t, monitor.unhealthy, 1)
				require.Equal(t, []*AllocatableDevice{otherDevice}, (<-monitor.unhealthy).Devices)
			}
			if tc.onNvidia && tc.registerRC == nvml.SUCCESS {
				require.Empty(t, vfioDevice.Taints())
				resolved, err := monitor.resolveDeviceByEventAddress(gpu.UUID, mockGPU, FullGPUInstanceID, FullGPUInstanceID)
				require.NoError(t, err)
				require.NotNil(t, resolved)

				fault := &resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "79", Effect: resourceapi.DeviceTaintEffectNoSchedule}
				require.True(t, state.AddDeviceTaint(resolved, fault))
				require.NoError(t, state.addSiblingAllocatable(vfioDevice, &AllocatableDevice{Gpu: gpu}))
				require.Equal(t, []resourceapi.DeviceTaint{*fault}, state.perGPUAllocatable.GetAllocatableDevice(gpuDevice.CanonicalName()).Taints())
			} else {
				require.Equal(t, []resourceapi.DeviceTaint{unmonitored}, vfioDevice.Taints())
			}
		})
	}
}

func TestNVMLHealthRegistersStaticMIGWithVfioEnabled(t *testing.T) {
	const busID = "0000:01:00.0"
	gpu := &GpuInfo{UUID: "GPU-mig", pciBusID: busID}
	mig := &AllocatableDevice{MigStatic: &MigDeviceInfo{UUID: "MIG-test", ParentUUID: gpu.UUID, parent: gpu}}
	vfio := &AllocatableDevice{Vfio: &VfioDeviceInfo{PciBusID: busID}}
	lib := &vfioHealthTestNVML{devices: map[string]*vfioHealthTestDevice{busID: {uuid: gpu.UUID}}}
	state := &DeviceState{
		vfioPciManager: &VfioPciManager{},
		nvdevlib:       &deviceLib{nvmllib: lib},
		perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
			busID: {mig.CanonicalName(): mig, vfio.CanonicalName(): vfio},
		}},
	}
	monitor, err := newNvmlDeviceHealthMonitor(&Config{flags: &Flags{}}, state)
	require.NoError(t, err)
	t.Cleanup(monitor.Stop)
	require.NoError(t, monitor.RegisterEvents())
	require.Equal(t, []string{busID}, lib.lookups)
	require.Empty(t, mig.Taints(), "a missing full-GPU view does not mean a static MIG GPU is bound to VFIO")
}

func TestNVMLHealthStartsWithAllGPUsBoundToVfio(t *testing.T) {
	const busID = "0000:01:00.0"
	device := &AllocatableDevice{Vfio: &VfioDeviceInfo{PciBusID: busID}}
	lib := &vfioHealthTestNVML{devices: map[string]*vfioHealthTestDevice{
		busID: {uuid: "GPU-restored"},
	}}
	state := &DeviceState{
		vfioPciManager: &VfioPciManager{},
		nvdevlib:       &deviceLib{nvmllib: lib},
		perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
			busID: {device.CanonicalName(): device},
		}},
	}
	monitor, err := newNvmlDeviceHealthMonitor(&Config{flags: &Flags{}}, state)
	require.NoError(t, err)
	t.Cleanup(monitor.Stop)
	require.NoError(t, monitor.RegisterEvents())
	require.False(t, lib.initialized, "NVML does not need to run until a GPU is rebound to NVIDIA")
	require.Empty(t, lib.lookups)
	health, _ := deviceHealthFromTaints(device.Taints())
	require.Equal(t, kubeletplugin.HealthStatusUnknown, health)

	require.NoError(t, monitor.vfioTransition(busID, func() (bool, error) { return true, nil }))
	require.True(t, lib.initialized)
	require.Equal(t, []string{busID}, lib.lookups)
	require.Empty(t, device.Taints())
}

// TestNvmlDeviceHealthMonitor_Heartbeat checks that the heartbeat advances
// only while NVML actually answers the event wait, so that a monitor whose
// wait keeps failing stops vouching for healthy devices.
func TestNvmlDeviceHealthMonitor_Heartbeat(t *testing.T) {
	var waitRet atomic.Int32
	waitRet.Store(int32(nvml.ERROR_UNKNOWN))
	var waits atomic.Int64
	m := &nvmlDeviceHealthMonitor{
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
