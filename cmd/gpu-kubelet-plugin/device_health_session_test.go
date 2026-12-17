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
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
)

const (
	testHealthPCIA = "0000:01:00.0"
	testHealthPCIB = "0000:02:00.0"
)

type sessionTestNVML struct {
	nvml.Interface
	initFlags       []uint32
	initRet         nvml.Return
	handleLookups   []string
	eventSets       int
	eventSetRet     nvml.Return
	frees           int
	shutdowns       int
	shutdownRet     nvml.Return
	notYetVisible   string
	invalidates     string
	nextEvent       *nvml.EventData
	onRecoveryQuery func()
}

func (l *sessionTestNVML) InitWithFlags(flags uint32) nvml.Return {
	l.initFlags = append(l.initFlags, flags)
	return l.initRet
}

func (l *sessionTestNVML) Shutdown() nvml.Return {
	l.shutdowns++
	return l.shutdownRet
}

func (l *sessionTestNVML) EventSetCreate() (nvml.EventSet, nvml.Return) {
	l.eventSets++
	if l.eventSetRet != nvml.SUCCESS {
		return nil, l.eventSetRet
	}
	return &sessionTestEventSet{lib: l}, nvml.SUCCESS
}

func (l *sessionTestNVML) DeviceGetHandleByPciBusId(busID string) (nvml.Device, nvml.Return) {
	l.handleLookups = append(l.handleLookups, busID)
	if busID == l.notYetVisible {
		return nil, nvml.ERROR_NOT_FOUND
	}
	gpu := sessionTestGPU{uuid: "GPU-" + busID, onRecoveryQuery: l.onRecoveryQuery}
	if busID == l.invalidates {
		gpu.registerErr = nvml.ERROR_UNKNOWN
	}
	return gpu, nvml.SUCCESS
}

type sessionTestGPU struct {
	nvml.Device
	uuid            string
	registerErr     nvml.Return
	onRecoveryQuery func()
}

func (gpu sessionTestGPU) GetUUID() (string, nvml.Return) { return gpu.uuid, nvml.SUCCESS }

func (gpu sessionTestGPU) GetFieldValues([]nvml.FieldValue) nvml.Return {
	if gpu.onRecoveryQuery != nil {
		gpu.onRecoveryQuery()
	}
	return nvml.ERROR_NOT_SUPPORTED
}

func (sessionTestGPU) GetSupportedEventTypes() (uint64, nvml.Return) {
	return nvml.EventTypeXidCriticalError, nvml.SUCCESS
}

func (gpu sessionTestGPU) RegisterEvents(uint64, nvml.EventSet) nvml.Return { return gpu.registerErr }

type sessionTestEventSet struct {
	nvml.EventSet
	lib *sessionTestNVML
}

func (s *sessionTestEventSet) Free() nvml.Return {
	s.lib.frees++
	return nvml.SUCCESS
}

func (s *sessionTestEventSet) Wait(uint32) (nvml.EventData, nvml.Return) {
	if event := s.lib.nextEvent; event != nil {
		s.lib.nextEvent = nil
		return *event, nvml.SUCCESS
	}
	time.Sleep(time.Millisecond) // Model an event wait without spinning in run.
	return nvml.EventData{}, nvml.ERROR_TIMEOUT
}

func newSessionTestMonitor(t *testing.T, lib *sessionTestNVML, eligible func(string) bool) *nvmlDeviceHealthMonitor {
	t.Helper()
	allocatables := &PerGPUAllocatableDevices{
		allocatablesMap: map[PCIBusID]AllocatableDevices{
			testHealthPCIA: {
				"gpu-0":      {Gpu: &GpuInfo{pciBusID: testHealthPCIA, UUID: "GPU-" + testHealthPCIA}},
				"gpu-vfio-0": {Vfio: &VfioDeviceInfo{PciBusID: testHealthPCIA}},
			},
			testHealthPCIB: {"gpu-1": {Gpu: &GpuInfo{pciBusID: testHealthPCIB, UUID: "GPU-" + testHealthPCIB}}},
		},
	}
	m, err := newNvmlDeviceHealthMonitor(&Config{flags: &Flags{}}, allocatables, &deviceLib{nvmllib: lib})
	require.NoError(t, err)
	m.shouldRegisterGPU = eligible
	t.Cleanup(m.Stop)
	return m
}

func TestNVMLSessionResumesPeersAndPicksUpLateBindOnNextReopen(t *testing.T) {
	lib := &sessionTestNVML{}
	inflightA := false
	m := newSessionTestMonitor(t, lib, func(busID string) bool { return busID != testHealthPCIA || !inflightA })
	require.NoError(t, m.RegisterEvents())
	require.True(t, m.IsMonitored(testHealthPCIA))
	require.True(t, m.IsMonitored(testHealthPCIB))

	require.NoError(t, m.Suspend())
	require.Equal(t, 1, lib.frees)
	require.Equal(t, 1, lib.shutdowns)
	require.False(t, m.IsMonitored(testHealthPCIB))

	inflightA = true
	m.Resume()
	_, active := m.pollEvent()
	require.True(t, active)
	require.False(t, m.IsMonitored(testHealthPCIA))
	require.True(t, m.IsMonitored(testHealthPCIB))
	require.Equal(t, []string{testHealthPCIA, testHealthPCIB, testHealthPCIB}, lib.handleLookups)
	require.Equal(t, []*AllocatableDevice{m.perGPUAllocatable.GetAllocatableDevice("gpu-1")}, m.gpuLostEvent().Devices)

	inflightA = false
	_, active = m.pollEvent()
	require.True(t, active)
	require.False(t, m.IsMonitored(testHealthPCIA))
	require.True(t, m.IsMonitored(testHealthPCIB))
	require.Len(t, lib.initFlags, 2, "a late bind must not reopen the peer's session")
	require.Equal(t, 1, lib.frees)

	require.NoError(t, m.Suspend())
	m.Resume()
	_, active = m.pollEvent()
	require.True(t, active)
	require.True(t, m.IsMonitored(testHealthPCIA))
	require.True(t, m.IsMonitored(testHealthPCIB))
	require.Equal(t, []string{testHealthPCIA, testHealthPCIB, testHealthPCIB, testHealthPCIA, testHealthPCIB}, lib.handleLookups)
	require.Len(t, lib.initFlags, 3)
	require.Equal(t, 2, lib.frees)
	for _, flags := range lib.initFlags {
		require.EqualValues(t, nvml.INIT_FLAG_NO_GPUS, flags)
	}
	require.Empty(t, m.unhealthy, "monitoring state must not emit taint events")
}

func TestNVMLSessionRoutesXIDsAfterVfioRebind(t *testing.T) {
	lib := &sessionTestNVML{}
	onNvidia := true
	m := newSessionTestMonitor(t, lib, func(id PCIBusID) bool { return id != testHealthPCIA || onNvidia })
	require.NoError(t, m.RegisterEvents())
	state := &DeviceState{nvmlHealthMonitor: m, perGPUAllocatable: m.perGPUAllocatable}
	oldGPU := state.perGPUAllocatable.GetAllocatableDevice("gpu-0")
	peer := state.perGPUAllocatable.GetAllocatableDevice("gpu-1")
	oldTaint := resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "48", Effect: resourceapi.DeviceTaintEffectNoSchedule}
	require.True(t, state.AddDeviceTaint(oldGPU, &oldTaint))

	require.NoError(t, state.withNVMLHealthSuspended(func() error {
		onNvidia = false
		return nil
	}))
	_, active := m.pollEvent()
	require.True(t, active)
	require.False(t, m.IsMonitored(testHealthPCIA))
	require.True(t, m.IsMonitored(testHealthPCIB))

	fresh := &AllocatableDevice{Gpu: &GpuInfo{pciBusID: testHealthPCIA, UUID: oldGPU.Gpu.UUID}}
	vfio := &AllocatableDevice{Vfio: &VfioDeviceInfo{PciBusID: testHealthPCIA}}
	require.NoError(t, state.withNVMLHealthSuspended(func() error {
		onNvidia = true
		return state.replaceVfioAllocatables(testHealthPCIA, AllocatableDevices{"gpu-0": fresh, "gpu-vfio-0": vfio}, true)
	}))
	_, active = m.pollEvent()
	require.True(t, active)
	require.True(t, m.IsMonitored(testHealthPCIA))
	require.True(t, m.IsMonitored(testHealthPCIB))
	require.EqualValues(t, nvml.INIT_FLAG_NO_GPUS, lib.initFlags[len(lib.initFlags)-1],
		"CDI shares the resumed NVML session and needs regular lazy initialization")
	require.Empty(t, fresh.Taints())

	deliverXID := func(gpu *AllocatableDevice, code uint64) {
		t.Helper()
		lib.nextEvent = &nvml.EventData{
			Device:            sessionTestGPU{uuid: gpu.Gpu.UUID},
			EventType:         nvml.EventTypeXidCriticalError,
			EventData:         code,
			GpuInstanceId:     FullGPUInstanceID,
			ComputeInstanceId: FullGPUInstanceID,
		}
		event, active := m.pollEvent()
		require.True(t, active)
		require.NotNil(t, event)
		require.Len(t, event.Devices, 1)
		require.Same(t, gpu, event.Devices[0])
		require.True(t, state.addDeviceTaints(event.Devices, healthEventToTaint(event), event.ParentXID))
	}

	deliverXID(fresh, 79)
	require.Empty(t, peer.Taints(), "the returning GPU's XID must not spread to its peer")
	deliverXID(peer, 63)
	require.Equal(t, []resourceapi.DeviceTaint{{Key: TaintKeyXID, Value: "79", Effect: resourceapi.DeviceTaintEffectNoSchedule}}, fresh.Taints())
	require.Equal(t, []resourceapi.DeviceTaint{{Key: TaintKeyXID, Value: "63", Effect: resourceapi.DeviceTaintEffectNoSchedule}}, peer.Taints())
	require.Equal(t, []resourceapi.DeviceTaint{oldTaint}, oldGPU.Taints())
	require.Empty(t, vfio.Taints())
}

func TestNVMLSessionRetriesRegistrationOnReopen(t *testing.T) {
	lib := &sessionTestNVML{notYetVisible: testHealthPCIA}
	m := newSessionTestMonitor(t, lib, func(string) bool { return true })
	require.NoError(t, m.RegisterEvents())
	require.False(t, m.IsMonitored(testHealthPCIA))
	require.True(t, m.IsMonitored(testHealthPCIB))

	lib.notYetVisible = ""
	_, active := m.pollEvent()
	require.True(t, active)
	require.False(t, m.IsMonitored(testHealthPCIA))
	require.True(t, m.IsMonitored(testHealthPCIB))
	require.Equal(t, []string{testHealthPCIA, testHealthPCIB}, lib.handleLookups)
	require.Len(t, lib.initFlags, 1)
	require.Zero(t, lib.frees)

	require.NoError(t, m.Suspend())
	m.Resume()
	_, active = m.pollEvent()
	require.True(t, active)
	require.True(t, m.IsMonitored(testHealthPCIA))
	require.True(t, m.IsMonitored(testHealthPCIB))
	require.Equal(t, []string{testHealthPCIA, testHealthPCIB, testHealthPCIA, testHealthPCIB}, lib.handleLookups)
}

func TestInvalidRegistrationDoesNotKeepResettingPeers(t *testing.T) {
	lib := &sessionTestNVML{invalidates: testHealthPCIA}
	m := newSessionTestMonitor(t, lib, func(string) bool { return true })
	require.NoError(t, m.RegisterEvents())
	require.False(t, m.IsMonitored(testHealthPCIA))
	require.True(t, m.IsMonitored(testHealthPCIB))
	require.Equal(t, 1, lib.frees)
	for range 3 {
		_, active := m.pollEvent()
		require.True(t, active)
		require.True(t, m.IsMonitored(testHealthPCIB))
	}
	require.Equal(t, 1, lib.frees)
	require.Equal(t, []string{testHealthPCIA, testHealthPCIB}, lib.handleLookups)

	lib.invalidates = ""
	_, active := m.pollEvent()
	require.True(t, active)
	require.False(t, m.IsMonitored(testHealthPCIA))
	require.True(t, m.IsMonitored(testHealthPCIB))
	require.Equal(t, 1, lib.frees, "a failed registration must not keep resetting the peer's subscription")
}

func TestNVMLSessionWakesWhenAllGPUsInitiallyUseVFIO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lib := &sessionTestNVML{}
		rebound := false
		m := newSessionTestMonitor(t, lib, func(busID string) bool { return busID == testHealthPCIA && rebound })
		require.NoError(t, m.RegisterEvents())
		require.Empty(t, lib.initFlags)

		ctx, cancel := context.WithCancel(t.Context())
		defer func() {
			// Let the fake event wait finish before Stop takes sessionMu.
			cancel()
			m.wg.Wait()
		}()
		require.NoError(t, m.Start(ctx))
		synctest.Wait()
		require.False(t, m.IsMonitored(testHealthPCIA))

		require.NoError(t, m.Suspend())
		rebound = true
		heartbeat := m.LastHeartbeat()
		m.Resume()
		time.Sleep(time.Millisecond)
		synctest.Wait()
		require.True(t, m.IsMonitored(testHealthPCIA))
		require.True(t, m.LastHeartbeat().After(heartbeat), "Resume must wake the parked poller")
		require.Equal(t, []string{testHealthPCIA}, lib.handleLookups)
	})
}

func TestVfioGroupReturnsWithoutWaitingForNVMLResume(t *testing.T) {
	switchErr := errors.New("VFIO switch failed")
	for name, tc := range map[string]struct {
		shutdownRet nvml.Return
		initRet     nvml.Return
		eventSetRet nvml.Return
		groupErr    error
	}{
		"shutdown fails during suspend": {
			shutdownRet: nvml.ERROR_UNKNOWN,
		},
		"initialization fails on resume": {
			initRet: nvml.ERROR_UNKNOWN,
		},
		"event-set creation fails alongside a switch error": {
			eventSetRet: nvml.ERROR_UNKNOWN,
			groupErr:    switchErr,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lib := &sessionTestNVML{}
				m := newSessionTestMonitor(t, lib, func(string) bool { return true })
				require.NoError(t, m.RegisterEvents())
				state := &DeviceState{nvmlHealthMonitor: m}

				lib.shutdownRet = tc.shutdownRet
				ranGroup := false
				err := state.withNVMLHealthSuspended(func() error {
					ranGroup = true
					lib.initRet = tc.initRet
					lib.eventSetRet = tc.eventSetRet
					return tc.groupErr
				})
				require.Equal(t, tc.shutdownRet == nvml.SUCCESS, ranGroup)
				if ranGroup {
					require.Equal(t, tc.groupErr, err)
				} else {
					require.ErrorIs(t, err, tc.shutdownRet)
					require.Empty(t, m.resumeSignal)
				}
				require.Len(t, lib.initFlags, 1, "the claim must not initialize NVML")

				ctx, cancel := context.WithCancel(t.Context())
				defer func() {
					// Let the fake poll finish before Stop takes sessionMu.
					// Fake time can't advance while a goroutine waits on a mutex.
					cancel()
					m.wg.Wait()
				}()
				require.NoError(t, m.Start(ctx))
				synctest.Wait()
				require.False(t, m.IsMonitored(testHealthPCIB))
				initCount, eventSetCount, shutdownCount := len(lib.initFlags), lib.eventSets, lib.shutdowns
				if ranGroup {
					require.Equal(t, 2, initCount, "the poller makes one reopen attempt")
				} else {
					require.Equal(t, 1, initCount, "a failed Suspend must not reopen NVML")
				}
				if tc.eventSetRet != nvml.SUCCESS {
					require.Equal(t, 2, eventSetCount)
				}

				// Even if NVML becomes available again, the poller waits
				// for another request rather than retrying the failed open.
				m.sessionMu.Lock()
				lib.shutdownRet = nvml.SUCCESS
				lib.initRet = nvml.SUCCESS
				lib.eventSetRet = nvml.SUCCESS
				m.sessionMu.Unlock()
				time.Sleep(2 * time.Second)
				synctest.Wait()
				require.False(t, m.IsMonitored(testHealthPCIB))
				require.Len(t, lib.initFlags, initCount)
				require.Equal(t, eventSetCount, lib.eventSets)
				require.Equal(t, shutdownCount, lib.shutdowns)

				require.NoError(t, state.withNVMLHealthSuspended(func() error { return nil }))
				synctest.Wait()
				require.True(t, m.IsMonitored(testHealthPCIB))
			})
		})
	}
}

func TestSuspendCancelsPendingNVMLResume(t *testing.T) {
	lib := &sessionTestNVML{}
	m := newSessionTestMonitor(t, lib, func(string) bool { return true })
	require.NoError(t, m.RegisterEvents())

	require.NoError(t, m.Suspend())
	m.Resume()
	// A second group can enter Suspend before the poller wakes up.
	require.NoError(t, m.Suspend())
	_, active := m.pollEvent()
	require.False(t, active)
	require.Len(t, lib.initFlags, 1, "the older resume must not reopen NVML during the switch")

	m.Resume()
	_, active = m.pollEvent()
	require.True(t, active)
	require.Len(t, lib.initFlags, 2)
}

func TestHealthMonitorStopWithBlockedXIDSend(t *testing.T) {
	classifying := make(chan struct{})
	m := newSessionTestMonitor(t, &sessionTestNVML{
		nextEvent: &nvml.EventData{
			Device:            sessionTestGPU{uuid: "GPU-" + testHealthPCIA},
			EventType:         nvml.EventTypeXidCriticalError,
			EventData:         79,
			GpuInstanceId:     FullGPUInstanceID,
			ComputeInstanceId: FullGPUInstanceID,
		},
		onRecoveryQuery: func() { close(classifying) },
	}, func(busID string) bool { return busID == testHealthPCIA })
	m.unhealthy = make(chan *DeviceHealthEvent) // no consumer
	require.NoError(t, m.RegisterEvents())
	require.NoError(t, m.Start(t.Context()))
	select {
	case <-classifying:
	case <-time.After(5 * time.Second):
		t.Fatal("monitor did not reach XID classification")
	}

	stopped := make(chan struct{})
	go func() {
		m.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		// Unblock a regressed producer before failing the test.
		select {
		case <-m.unhealthy:
		case <-time.After(time.Second):
		}
		t.Fatal("Stop blocked while handing off an XID without a consumer")
	}
	_, open := <-m.Unhealthy()
	require.False(t, open)
}

func TestVfioGroupSuspendsOnceAndReturnsShutdownError(t *testing.T) {
	for _, shutdownRet := range []nvml.Return{nvml.SUCCESS, nvml.ERROR_UNKNOWN} {
		t.Run(shutdownRet.Error(), func(t *testing.T) {
			lib := &sessionTestNVML{shutdownRet: shutdownRet}
			m := newSessionTestMonitor(t, lib, func(string) bool { return true })
			require.NoError(t, m.RegisterEvents())
			state := &DeviceState{nvmlHealthMonitor: m}
			var switched []string
			err := state.withNVMLHealthSuspended(func() error {
				for _, id := range []string{testHealthPCIA, testHealthPCIB} {
					require.False(t, m.IsMonitored(id))
					require.Equal(t, 1, lib.shutdowns)
					switched = append(switched, id)
				}
				return nil
			})
			require.Equal(t, 1, lib.shutdowns)
			if shutdownRet != nvml.SUCCESS {
				require.ErrorIs(t, err, shutdownRet)
				require.Empty(t, switched)
				require.Empty(t, m.resumeSignal)
				lib.shutdownRet = nvml.SUCCESS
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{testHealthPCIA, testHealthPCIB}, switched)
			require.Len(t, m.resumeSignal, 1)
			_, active := m.pollEvent()
			require.True(t, active)
			require.Len(t, lib.initFlags, 2)
		})
	}
}

func TestVfioGroupResumesAfterRebindWithPersistenceError(t *testing.T) {
	lib := &sessionTestNVML{}
	onNvidia := false
	m := newSessionTestMonitor(t, lib, func(id string) bool { return id == testHealthPCIB || onNvidia })
	require.NoError(t, m.RegisterEvents())
	state := &DeviceState{nvmlHealthMonitor: m, perGPUAllocatable: m.perGPUAllocatable}
	persistenceErr := errors.New("failed to restore persistence mode")

	err := state.withNVMLHealthSuspended(func() error {
		onNvidia = true
		return persistenceErr
	})
	require.ErrorIs(t, err, persistenceErr)
	require.Len(t, m.resumeSignal, 1)
	_, active := m.pollEvent()
	require.True(t, active)
	require.True(t, m.IsMonitored(testHealthPCIA))
	require.True(t, m.IsMonitored(testHealthPCIB))
	require.Empty(t, m.unhealthy)

	state.config = &Config{flags: &Flags{nodeName: "node-a"}}
	d := &driver{state: state, deviceHealthMonitor: m}
	device := state.perGPUAllocatable.GetAllocatableDevice("gpu-0")
	taint := &resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "79", Effect: resourceapi.DeviceTaintEffectNoSchedule}
	require.True(t, state.AddDeviceTaint(device, taint))
	require.NoError(t, m.Suspend())
	health := healthByDevice(d.deviceHealthReport())
	require.Equal(t, kubeletplugin.HealthStatusUnhealthy, health["gpu-0"])
	require.Equal(t, kubeletplugin.HealthStatusUnknown, health["gpu-1"])
	require.Equal(t, kubeletplugin.HealthStatusUnknown, health["gpu-vfio-0"])
	require.Equal(t, []resourceapi.DeviceTaint{*taint}, device.Taints())
}

func TestWatchHealthStatusReportsCoveragePeriodically(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newSessionTestMonitor(t, &sessionTestNVML{}, func(string) bool { return true })
		require.NoError(t, m.RegisterEvents())
		d := &driver{
			state: &DeviceState{
				config:            &Config{flags: &Flags{nodeName: "node-a"}},
				nvmlHealthMonitor: m,
				perGPUAllocatable: m.perGPUAllocatable,
			},
			deviceHealthMonitor:  m,
			healthReportInterval: time.Second,
		}
		d.state.onTaintsChanged = d.notifyHealthWatchers
		reports, _, _ := startWatch(t, d)
		require.Equal(t, kubeletplugin.HealthStatusHealthy, healthByDevice(receiveReport(t, reports))["gpu-1"])

		require.NoError(t, m.Suspend())
		synctest.Wait()
		select {
		case <-reports:
			t.Fatal("coverage change sent a report before the next tick")
		default:
		}
		require.Equal(t, kubeletplugin.HealthStatusUnknown, healthByDevice(receiveReport(t, reports))["gpu-1"])

		m.Resume()
		_, active := m.pollEvent()
		require.True(t, active)
		require.Equal(t, kubeletplugin.HealthStatusHealthy, healthByDevice(receiveReport(t, reports))["gpu-1"])
	})
}

func TestReplaceVfioAllocatablesOnlyClearsFaultsAfterActualSwitch(t *testing.T) {
	gpuA, gpuB := &AllocatableDevice{Gpu: &GpuInfo{}}, &AllocatableDevice{Gpu: &GpuInfo{}}
	state := &DeviceState{perGPUAllocatable: &PerGPUAllocatableDevices{
		allocatablesMap: map[PCIBusID]AllocatableDevices{
			testHealthPCIA: {"gpu-0": gpuA},
			testHealthPCIB: {"gpu-1": gpuB},
		},
	}}
	taint := &resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "79", Effect: resourceapi.DeviceTaintEffectNoSchedule}
	require.True(t, state.addDeviceTaints([]*AllocatableDevice{gpuA, gpuB}, taint, true))

	require.NoError(t, state.replaceVfioAllocatables(testHealthPCIA, AllocatableDevices{"gpu-0": {Gpu: &GpuInfo{}}}, false))
	require.Equal(t, []resourceapi.DeviceTaint{*taint}, state.perGPUAllocatable.GetAllocatableDevice("gpu-0").Taints())

	require.NoError(t, state.replaceVfioAllocatables(testHealthPCIA, AllocatableDevices{"gpu-0": {Gpu: &GpuInfo{}}}, true))
	require.Empty(t, state.perGPUAllocatable.GetAllocatableDevice("gpu-0").Taints())
	require.Equal(t, []resourceapi.DeviceTaint{*taint}, gpuB.Taints())
}

func TestNoopVfioRediscoveryKeepsRecordsForQueuedFaults(t *testing.T) {
	parent := &GpuInfo{pciBusID: testHealthPCIA}
	gpu := &AllocatableDevice{Gpu: parent}
	vfio := &AllocatableDevice{Vfio: &VfioDeviceInfo{PciBusID: testHealthPCIA, parent: parent}}
	state := &DeviceState{
		vfioPciManager: NewVfioPciManager("", "", nil, true),
		perGPUAllocatable: &PerGPUAllocatableDevices{
			allocatablesMap: map[PCIBusID]AllocatableDevices{
				testHealthPCIA: {gpu.CanonicalName(): gpu, vfio.CanonicalName(): vfio},
			},
		},
	}
	require.NoError(t, state.discoverSiblingAllocatables(vfio))
	taint := &resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "79", Effect: resourceapi.DeviceTaintEffectNoSchedule}
	require.True(t, state.addDeviceTaints([]*AllocatableDevice{gpu}, taint, true))
	require.Equal(t, []resourceapi.DeviceTaint{*taint}, state.perGPUAllocatable.GetAllocatableDevice(gpu.CanonicalName()).Taints())
}
