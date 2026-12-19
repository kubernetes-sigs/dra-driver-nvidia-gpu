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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	nvdev "github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	resourceapi "k8s.io/api/resource/v1"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	drametrics "sigs.k8s.io/dra-driver-nvidia-gpu/pkg/metrics"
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

// mockHealthMonitor supplies a controllable heartbeat for health reports.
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
func (m *mockHealthMonitor) IsMonitored(PCIBusID) bool            { return true }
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

func TestIsXIDNonFatal(t *testing.T) {
	const (
		pciBusID = "0000:01:00.0"
		xid      = uint64(43)
	)

	tests := map[string]struct {
		eventType DeviceHealthEventType
		action    nvml.DeviceGpuRecoveryAction
		ignored   bool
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
			event := &DeviceHealthEvent{EventType: tc.eventType, EventData: xid}
			if event.EventType == HealthEventXID {
				event.NonFatal = monitor.isXIDNonFatal(pciBusID, xid)
				assert.Equal(t, 1, nvmllib.deviceGetHandleByPciBusIdCalls)
			}
			assert.Equal(t, tc.want, event.NonFatal)
			wantQueries := 0
			if event.EventType == HealthEventXID && tc.handleRet == nvml.SUCCESS {
				wantQueries = 1
			}
			assert.Equal(t, wantQueries, device.getFieldValuesCalls)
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

func TestMIGScopedXID(t *testing.T) {
	parent := &GpuInfo{UUID: "GPU-parent-1", minor: 0, pciBusID: "0000:01:00.0"}
	staticMIG := &AllocatableDevice{
		MigStatic: &MigDeviceInfo{
			ParentUUID: parent.UUID,
			GIID:       2,
			CIID:       3,
			parent:     parent},
	}
	monitor := &nvmlDeviceHealthMonitor{
		nvmllib: &mockNVMLLibrary{
			deviceGetHandleByPciBusIdFunc: func(busID string) (nvml.Device, nvml.Return) {
				require.Equal(t, parent.pciBusID, busID)
				return newMockRecoveryActionDevice(t, nvml.GPU_RECOVERY_ACTION_GPU_RESET, nvml.SUCCESS, nvml.SUCCESS, nvml.VALUE_TYPE_UNSIGNED_INT), nvml.SUCCESS
			},
		},
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				parent.pciBusID: {
					"static": staticMIG,
				},
			},
		},
	}

	got, err := monitor.xidHealthEvent(parent.pciBusID, parent.UUID, nil, 2, 3, 79)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, []*AllocatableDevice{staticMIG}, got.Devices)
	require.False(t, got.ParentXID)

	got, err = monitor.xidHealthEvent(parent.pciBusID, parent.UUID, nil, FullGPUInstanceID, 3, 79)
	require.Nil(t, got)
	require.NoError(t, err)

	got, err = monitor.xidHealthEvent(parent.pciBusID, "GPU-unknown", nil, 2, 3, 79)
	require.ErrorContains(t, err, "no allocatable MIG device for parent GPU GPU-unknown, GI=2, CI=3")
	require.Nil(t, got)
}

func TestWholeGPUXIDAffectsOnlyItsNativeDevices(t *testing.T) {
	for name, tc := range map[string]struct {
		action        nvml.DeviceGpuRecoveryAction
		migOnly       bool
		static        bool
		wantGPU       bool
		wantMIG       bool
		wantParentXID bool
	}{
		"fatal on dynamic MIG and full GPU": {action: nvml.GPU_RECOVERY_ACTION_GPU_RESET, wantGPU: true, wantMIG: true, wantParentXID: true},
		"fatal on static MIG-only GPU":      {action: nvml.GPU_RECOVERY_ACTION_GPU_RESET, migOnly: true, static: true, wantMIG: true, wantParentXID: true},
		"fatal on dynamic MIG-only GPU":     {action: nvml.GPU_RECOVERY_ACTION_GPU_RESET, migOnly: true, wantMIG: true, wantParentXID: true},
		"non-fatal remains on full GPU":     {action: nvml.GPU_RECOVERY_ACTION_NONE, wantGPU: true},
		"non-fatal on MIG-only GPU":         {action: nvml.GPU_RECOVERY_ACTION_NONE, migOnly: true, static: true},
	} {
		t.Run(name, func(t *testing.T) {
			parent := &GpuInfo{UUID: "GPU-parent", pciBusID: "0000:01:00.0"}
			gpu := &AllocatableDevice{Gpu: parent}
			mig := &AllocatableDevice{MigDynamic: &MigSpec{Parent: parent}}
			if tc.static {
				mig = &AllocatableDevice{MigStatic: &MigDeviceInfo{parent: parent, ParentUUID: parent.UUID}}
			}
			siblings := AllocatableDevices{"mig": mig, "vfio": {Vfio: &VfioDeviceInfo{PciBusID: parent.pciBusID}}}
			var secondMIG *AllocatableDevice
			if tc.migOnly && !tc.static {
				secondMIG = &AllocatableDevice{MigDynamic: &MigSpec{
					Parent:    parent,
					Placement: nvml.GpuInstancePlacement{Start: 1},
				}}
				siblings["second-mig"] = secondMIG
			}
			if !tc.migOnly {
				siblings["gpu"] = gpu
			}
			nvmlGPU := newMockRecoveryActionDevice(t, tc.action, nvml.SUCCESS, nvml.SUCCESS, nvml.VALUE_TYPE_UNSIGNED_INT)
			monitor := &nvmlDeviceHealthMonitor{
				nvmllib: &mockNVMLLibrary{
					deviceGetHandleByPciBusIdFunc: func(busID string) (nvml.Device, nvml.Return) {
						require.Equal(t, parent.pciBusID, busID)
						return nvmlGPU, nvml.SUCCESS
					},
				},
				perGPUAllocatable: &PerGPUAllocatableDevices{
					allocatablesMap: map[PCIBusID]AllocatableDevices{
						parent.pciBusID: siblings,
						"0000:02:00.0":  {"other-gpu": {Gpu: &GpuInfo{}}},
					},
				},
			}

			pciBusID, found := monitor.perGPUAllocatable.gpuPCIBusIDByUUID(parent.UUID)
			require.True(t, found)
			event, err := monitor.xidHealthEvent(pciBusID, parent.UUID, nil, FullGPUInstanceID, FullGPUInstanceID, 79)
			require.NoError(t, err)
			require.Equal(t, 1, nvmlGPU.getFieldValuesCalls)
			var want []*AllocatableDevice
			if tc.wantGPU {
				want = append(want, gpu)
			}
			if tc.wantMIG {
				want = append(want, mig)
				if secondMIG != nil {
					want = append(want, secondMIG)
				}
			}
			if len(want) == 0 {
				require.Nil(t, event)
				return
			}
			require.NotNil(t, event)
			assert.ElementsMatch(t, want, event.Devices)
			assert.Equal(t, tc.wantParentXID, event.ParentXID)
			assert.Equal(t, !tc.wantParentXID, event.NonFatal)
		})
	}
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

func TestGPULostEventWithoutPassthrough(t *testing.T) {
	devA := &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-a"}}
	devB := &AllocatableDevice{MigStatic: &MigDeviceInfo{ParentUUID: "GPU-a"}}
	m := &nvmlDeviceHealthMonitor{
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				"0000:01:00.0": {"gpu": devA, "mig": devB},
			},
		},
	}

	event := m.gpuLostEvent()
	assert.Equal(t, HealthEventGPULost, event.EventType)
	assert.Len(t, event.Devices, 2)
}

func TestXIDUnknownPCIBus(t *testing.T) {
	parent := &GpuInfo{index: 0, UUID: "GPU-parent-1", pciBusID: "0000:01:00.0"}
	monitor := &nvmlDeviceHealthMonitor{
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{},
		},
	}

	_, err := monitor.xidHealthEvent(parent.pciBusID, parent.UUID, nil, FullGPUInstanceID, FullGPUInstanceID, 79)
	require.ErrorContains(t, err, "failed to find PCI Bus ID")
}

// fakeEventSet returns whatever the test's wait function returns.
type fakeEventSet struct {
	nvml.EventSet
	wait func() (nvml.EventData, nvml.Return)
}

func (f *fakeEventSet) Wait(uint32) (nvml.EventData, nvml.Return) { return f.wait() }

type unreadableUUIDDevice struct{ nvml.Device }

func (unreadableUUIDDevice) GetUUID() (string, nvml.Return) {
	return "", nvml.ERROR_UNKNOWN
}

func TestWaitForHealthEventSkipsXIDWithoutGPUUUID(t *testing.T) {
	m := &nvmlDeviceHealthMonitor{
		eventSet: &fakeEventSet{wait: func() (nvml.EventData, nvml.Return) {
			return nvml.EventData{
				Device:    unreadableUUIDDevice{},
				EventType: nvml.EventTypeXidCriticalError,
				EventData: 79,
			}, nvml.SUCCESS
		}},
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				"0000:01:00.0": {"gpu": {Gpu: &GpuInfo{UUID: "GPU-peer"}}},
			},
		},
	}

	require.Nil(t, m.waitForHealthEvent(500))
}

// TestNvmlDeviceHealthMonitor_Heartbeat checks that the heartbeat advances
// only while NVML actually answers the event wait, so that a monitor whose
// wait keeps failing stops vouching for healthy devices.
func TestNvmlDeviceHealthMonitor_Heartbeat(t *testing.T) {
	var waitRet atomic.Int32
	waitRet.Store(int32(nvml.ERROR_UNKNOWN))
	var waits atomic.Int64
	m := &nvmlDeviceHealthMonitor{
		registrationComplete: true,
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

func scrapeDriverMetrics(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	drametrics.NewLegacyPrometheusHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	return rec.Body.String()
}

func taintedDevicesSeries(node, key string, effect resourceapi.DeviceTaintEffect, value string) string {
	return `nvidia_dra_tainted_devices{driver="` + DriverName + `",effect="` + string(effect) +
		`",node="` + node + `",taint_key="` + key + `"} ` + value
}

func TestSyncTaintedDevicesGauge(t *testing.T) {
	gpu0 := &AllocatableDevice{Gpu: &GpuInfo{}}
	gpu1 := &AllocatableDevice{Gpu: &GpuInfo{}}
	state := &DeviceState{
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				"0000:01:00.0": {"gpu-0": gpu0},
				"0000:02:00.0": {"gpu-1": gpu1},
			},
		},
	}
	// Wire the gauge to the taint-change hook the same way NewDriver does.
	state.onTaintsChanged = func() { state.syncTaintedDevicesGauge("node-1") }

	// Before any taint, every known series is exposed with value 0.
	state.syncTaintedDevicesGauge("node-1")
	body := scrapeDriverMetrics(t)
	assert.Len(t, knownTaintSeries(), 9)
	for _, s := range knownTaintSeries() {
		assert.Contains(t, body, taintedDevicesSeries("node-1", s.Key, resourceapi.DeviceTaintEffect(s.Effect), "0"))
	}

	// Two GPUs get an XID taint; gpu0 additionally gets a GPU-lost taint, so it
	// carries two taints and is counted once per taint key.
	xid := &resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "79", Effect: resourceapi.DeviceTaintEffectNoSchedule}
	lost := &resourceapi.DeviceTaint{Key: TaintKeyGPULost, Effect: resourceapi.DeviceTaintEffectNoExecute}
	require.True(t, state.AddDeviceTaint(gpu0, xid))
	require.True(t, state.AddDeviceTaint(gpu1, xid))
	require.True(t, state.AddDeviceTaint(gpu0, lost))

	body = scrapeDriverMetrics(t)
	assert.Contains(t, body, taintedDevicesSeries("node-1", TaintKeyXID, resourceapi.DeviceTaintEffectNoSchedule, "2"))
	assert.Contains(t, body, taintedDevicesSeries("node-1", TaintKeyGPULost, resourceapi.DeviceTaintEffectNoExecute, "1"))
	assert.Contains(t, body, taintedDevicesSeries("node-1", TaintKeyUnmonitored, resourceapi.DeviceTaintEffectNone, "0"))
	assert.False(t, strings.Contains(body, taintedDevicesSeries("node-1", TaintKeyXID, resourceapi.DeviceTaintEffectNoSchedule, "3")))
}
