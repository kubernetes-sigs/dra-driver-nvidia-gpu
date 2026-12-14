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
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	coreclientset "k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/component-base/featuregate"
	"k8s.io/component-base/metrics/legacyregistry"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceslice"

	"sigs.k8s.io/dra-driver-nvidia-gpu/internal/checkpointmanager"
	cperrors "sigs.k8s.io/dra-driver-nvidia-gpu/internal/checkpointmanager/errors"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flock"
)

// fakeClientWithVersion returns a fake core clientset whose discovery endpoint
// reports gitVersion as the API server version.
func fakeClientWithVersion(t *testing.T, gitVersion string) coreclientset.Interface {
	t.Helper()
	client := k8sfake.NewSimpleClientset()
	fd, ok := client.Discovery().(*fakediscovery.FakeDiscovery)
	require.True(t, ok, "expected fake discovery client")
	fd.FakedServerVersion = &version.Info{GitVersion: gitVersion}
	return client
}

func TestGetAPIServerVersion(t *testing.T) {
	tests := map[string]struct {
		gitVersion  string
		wantVersion string
		wantErr     bool
	}{
		"valid with v prefix":       {gitVersion: "v1.35.2", wantVersion: "1.35.2"},
		"valid without prefix":      {gitVersion: "1.34.0", wantVersion: "1.34.0"},
		"valid with build metadata": {gitVersion: "v1.35.0-alpha.1", wantVersion: "1.35.0-alpha.1"},
		"unparseable":               {gitVersion: "not-a-version", wantErr: true},
		"empty":                     {gitVersion: "", wantErr: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			client := fakeClientWithVersion(t, tc.gitVersion)
			got, err := getAPIServerVersion(client)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantVersion, got.String())
		})
	}
}

func TestShouldUseSplitResourceSlices(t *testing.T) {
	tests := map[string]struct {
		gitVersion string
		wantSplit  bool
		wantErr    bool
	}{
		"1.33 combined":           {gitVersion: "v1.33.4", wantSplit: false},
		"1.34 combined":           {gitVersion: "v1.34.5", wantSplit: false},
		"1.35.0 split (boundary)": {gitVersion: "v1.35.0", wantSplit: true},
		"1.35.2 split":            {gitVersion: "v1.35.2", wantSplit: true},
		"1.36 split":              {gitVersion: "v1.36.0", wantSplit: true},
		"unparseable errors":      {gitVersion: "garbage", wantErr: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			client := fakeClientWithVersion(t, tc.gitVersion)
			gotSplit, err := shouldUseSplitResourceSlices(client)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantSplit, gotSplit)
		})
	}
}

// newTestDriverWithGPUs builds a driver whose state announces the given GPUs,
// keyed by PCI bus ID. GPUs carry no MIG capacity data, so PartSharedCounterSets
// returns nil (the Ampere-MIG-disabled / vGPU case) and no CounterSets are
// emitted.
func newTestDriverWithGPUs(useSplit bool, gpus map[PCIBusID]*GpuInfo) *driver {
	allocatablesMap := make(map[PCIBusID]AllocatableDevices, len(gpus))
	for pciBusID, gpu := range gpus {
		allocatablesMap[pciBusID] = AllocatableDevices{
			gpu.CanonicalName(): &AllocatableDevice{Gpu: gpu},
		}
	}
	return &driver{
		useSplitResourceSlices: useSplit,
		state: &DeviceState{
			perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: allocatablesMap},
		},
	}
}

func TestGenerateDriverResources(t *testing.T) {
	// Both GPUs need valid semver fields; Attributes() calls semver.MustParse
	// on the CUDA/driver version strings. newTestGpuInfo provides them.
	gpu1 := newTestGpuInfo(nil)
	gpu1.minor = 1 // -> "gpu-1"
	gpu1.UUID = "GPU-test-1"
	gpus := map[PCIBusID]*GpuInfo{
		"0000:01:00.0": newTestGpuInfo(nil), // minor 0 -> "gpu-0"
		"0000:02:00.0": gpu1,
	}

	t.Run("split emits shared-counters slice plus one slice per GPU", func(t *testing.T) {
		d := newTestDriverWithGPUs(true, gpus)
		res := d.GenerateDriverResources("node-a")

		pool, ok := res.Pools["node-a"]
		require.True(t, ok, "expected pool keyed by node name")
		// 1 shared-counters slice + 2 device slices.
		require.Len(t, pool.Slices, 3)

		// First slice is the shared-counters slice (no devices).
		assert.Empty(t, pool.Slices[0].Devices)

		// Remaining slices each carry exactly one device, ordered by PCI bus ID.
		require.Len(t, pool.Slices[1].Devices, 1)
		require.Len(t, pool.Slices[2].Devices, 1)
		assert.Equal(t, "gpu-0", pool.Slices[1].Devices[0].Name)
		assert.Equal(t, "gpu-1", pool.Slices[2].Devices[0].Name)
	})

	t.Run("combined emits one slice per GPU", func(t *testing.T) {
		d := newTestDriverWithGPUs(false, gpus)
		res := d.GenerateDriverResources("node-a")

		pool, ok := res.Pools["node-a"]
		require.True(t, ok)
		require.Len(t, pool.Slices, 2)
		assert.Equal(t, "gpu-0", pool.Slices[0].Devices[0].Name)
		assert.Equal(t, "gpu-1", pool.Slices[1].Devices[0].Name)
	})
}

func TestShutdownNilReceiver(t *testing.T) {
	var d *driver
	assert.NoError(t, d.Shutdown())
}

func TestPrepareResourceClaimsEmpty(t *testing.T) {
	d := &driver{}
	results, err := d.PrepareResourceClaims(context.Background(), nil)
	require.NoError(t, err)
	assert.Empty(t, results)
	assert.NotNil(t, results)
}

func TestUnprepareResourceClaimsEmpty(t *testing.T) {
	d := &driver{}
	results, err := d.UnprepareResourceClaims(context.Background(), []kubeletplugin.NamespacedObject{})
	require.NoError(t, err)
	assert.Empty(t, results)
	assert.NotNil(t, results)
}

type checkpointWriteFailure struct {
	checkpointmanager.CheckpointManager
	replaced bool
	err      error
}

func (m checkpointWriteFailure) CreateCheckpoint(key string, cp checkpointmanager.Checkpoint) error {
	if !m.replaced {
		return m.err
	}
	if err := m.CheckpointManager.CreateCheckpoint(key, cp); err != nil {
		return err
	}
	return &cperrors.CheckpointReplacedError{Err: m.err}
}

type testResourcePublisher func(resourceslice.DriverResources)

func (publish testResourcePublisher) PublishResources(_ context.Context, resources resourceslice.DriverResources) error {
	publish(resources)
	return nil
}

func (testResourcePublisher) Stop() {}

func TestPublishResourcesKeepsNewestHealthTaint(t *testing.T) {
	enableDynamicMIGForTest(t)

	const nodeName = "test-node"
	parent := newPartTestGpu(nil, 0)
	parent.pciBusID = "0000:01:00.0"
	mig := &AllocatableDevice{MigDynamic: newPartTestMigSpec(parent, 0, 1)}
	taint := resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "48", Effect: resourceapi.DeviceTaintEffectNoSchedule}
	config := &Config{flags: &Flags{nodeName: nodeName}}

	cleanupSnapshotReady := make(chan struct{})
	allowCleanupPublication := make(chan struct{})
	healthPublicationQueued := make(chan struct{})
	published := make(chan []resourceapi.DeviceTaint, 2)
	d := &driver{
		state: &DeviceState{perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
			parent.pciBusID: {mig.CanonicalName(): mig},
		}}},
		pluginhelper: testResourcePublisher(func(resources resourceslice.DriverResources) {
			taints := resources.Pools[nodeName].Slices[0].Devices[0].Taints
			if len(taints) == 0 {
				close(cleanupSnapshotReady)
				<-allowCleanupPublication
				published <- taints
				return
			}
			published <- taints
			close(healthPublicationQueued)
		}),
	}

	cleanupErr := make(chan error, 1)
	go func() { cleanupErr <- d.publishResources(t.Context(), config) }()
	<-cleanupSnapshotReady

	healthPublicationStarted := make(chan struct{})
	healthErr := make(chan error, 1)
	go func() {
		d.state.AddDeviceTaint(mig, &taint)
		close(healthPublicationStarted)
		healthErr <- d.publishResources(t.Context(), config)
	}()
	<-healthPublicationStarted

	// An unguarded health publication can queue its snapshot while the cleanup
	// publication is paused. Give it that opportunity before resuming cleanup.
	select {
	case <-healthPublicationQueued:
	case <-time.After(100 * time.Millisecond):
	}
	close(allowCleanupPublication)

	require.NoError(t, <-cleanupErr)
	require.NoError(t, <-healthErr)
	require.Empty(t, <-published)
	require.Equal(t, []resourceapi.DeviceTaint{taint}, <-published)
}

func requirePreparedDeviceGauge(t *testing.T, nodeName, deviceType string, count int) {
	t.Helper()
	response := httptest.NewRecorder()
	legacyregistry.Handler().ServeHTTP(response, httptest.NewRequest("GET", "/metrics", nil))
	want := fmt.Sprintf("nvidia_dra_prepared_devices{device_type=%q,driver=%q,node=%q} %d\n", deviceType, DriverName, nodeName, count)
	require.True(t, strings.Contains(response.Body.String(), want), "missing metric sample %q", want)
}

func TestUnprepareClearsMIGTaintAfterCheckpointReplacement(t *testing.T) {
	testGates := map[featuregate.Feature]bool{
		featuregates.DynamicMIG:            true,
		featuregates.NVMLDeviceHealthCheck: true,
		featuregates.MPSSupport:            false,
		featuregates.PassthroughSupport:    false,
		featuregates.ConsumableShares:      true,
	}
	gates := featuregates.FeatureGates()
	previous, desired := make(map[string]bool, len(testGates)), make(map[string]bool, len(testGates))
	for gate, enabled := range testGates {
		previous[string(gate)] = gates.Enabled(gate)
		desired[string(gate)] = enabled
	}
	t.Cleanup(func() {
		require.NoError(t, gates.SetFromMap(previous))
	})
	require.NoError(t, gates.SetFromMap(desired))

	const nodeName = "checkpoint-mig-metrics"
	const claimUID = "claim-uid"
	claimRef := kubeletplugin.NamespacedObject{UID: claimUID}
	checkpointErr := errors.New("checkpoint write failed")
	for name, replaced := range map[string]bool{
		"write fails before replacement": false,
		"directory sync fails":           true,
	} {
		t.Run(name, func(t *testing.T) {
			parent := newPartTestGpu(nil, 0)
			parent.pciBusID = "0000:01:00.0"
			mig := &AllocatableDevice{MigDynamic: newPartTestMigSpec(parent, 0, 1)}
			taint := resourceapi.DeviceTaint{Key: TaintKeyXID, Effect: resourceapi.DeviceTaintEffectNoSchedule}
			mig.AddOrUpdateTaint(&taint)
			prepared := newPreparedMigDevice(mig.CanonicalName(), "MIG-test")
			prepared.Mig.Concrete.ParentUUID = parent.UUID
			status := resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{{
					Request: "request", Driver: DriverName, Pool: nodeName, Device: mig.CanonicalName(),
				}}},
			}}
			state := newCleanupTestDeviceState(t, &Checkpoint{V3: &CheckpointV3{PreparedClaims: PreparedClaimsByUID{
				claimUID: {
					CheckpointState: ClaimCheckpointStatePrepareCompleted,
					Status:          status,
					PreparedDevices: PreparedDevices{{Devices: PreparedDeviceList{prepared}}},
				},
			}}})
			manager := state.checkpointManager
			state.checkpointManager = checkpointWriteFailure{CheckpointManager: manager, replaced: replaced, err: checkpointErr}
			dir := t.TempDir()
			state.config = &Config{flags: &Flags{nodeName: nodeName, consumableShares: "unlimited"}}
			state.cdi = &CDIHandler{cdiRoot: dir}
			state.localIPCManager = NewLocalIPCManager(dir, nil)
			state.perGPUAllocatable = &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
				parent.pciBusID: {mig.CanonicalName(): mig},
			}}
			var teardown []string
			gpu := &fakeNVMLGPU{
				migDevice: &fakeNVMLMigDevice{uuid: prepared.Mig.Concrete.MigUUID},
				gi: &fakeNVMLGpuInstance{
					ci:     &fakeNVMLComputeInstance{events: &teardown},
					events: &teardown,
				},
			}
			state.nvdevlib = &deviceLib{
				gpuInfosByUUID:  map[string]*GpuInfo{parent.UUID: parent},
				devhandleByUUID: map[string]nvml.Device{parent.UUID: gpu},
			}
			var publishedTaints [][]resourceapi.DeviceTaint
			d := &driver{
				state:  state,
				pulock: flock.NewFlock(filepath.Join(dir, DriverPrepUprepFlockFileName)),
				pluginhelper: testResourcePublisher(func(resources resourceslice.DriverResources) {
					slice := resources.Pools[nodeName].Slices[0]
					require.Len(t, slice.Devices, 1)
					require.Equal(t, mig.CanonicalName(), slice.Devices[0].Name)
					publishedTaints = append(publishedTaints, slice.Devices[0].Taints)
				}),
			}

			sharedClaim := &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{UID: "shared-claim"}, Status: status}
			cp, err := state.getCheckpoint(t.Context())
			require.NoError(t, err)
			syncPreparedDevicesGaugeFromCheckpoint(nodeName, cp)
			requirePreparedDeviceGauge(t, nodeName, PreparedMigDeviceType, 1)
			require.NoError(t, state.validateNoOverlappingPreparedDevices(cp, sharedClaim))
			reused, err := state.resolveReusedMIGDevices(sharedClaim, cp)
			require.NoError(t, err)
			devices, err := state.prepareDevices(t.Context(), sharedClaim, cp, reused)
			require.NoError(t, err)
			require.Equal(t, []string{prepared.Mig.Concrete.MigUUID}, devices.MigDeviceUUIDs())

			require.ErrorIs(t, d.nodeUnprepareResource(t.Context(), claimRef), checkpointErr)
			require.Equal(t, []string{"destroy-ci", "destroy-gi"}, teardown)
			gpu.migDevice = nil
			gpu.getInstanceRet = nvml.ERROR_NOT_SUPPORTED
			cp, err = state.getCheckpoint(t.Context())
			require.NoError(t, err)
			if replaced {
				require.NotContains(t, cp.V3.PreparedClaims, claimUID)
				requirePreparedDeviceGauge(t, nodeName, PreparedMigDeviceType, 0)
				require.Empty(t, mig.Taints())
				require.Len(t, publishedTaints, 1)
			} else {
				require.Contains(t, cp.V3.PreparedClaims, claimUID)
				requirePreparedDeviceGauge(t, nodeName, PreparedMigDeviceType, 1)
				require.Equal(t, []resourceapi.DeviceTaint{taint}, mig.Taints())
				require.Empty(t, publishedTaints)

				// A claim that was already allocated can still reach Prepare.
				require.NoError(t, state.validateNoOverlappingPreparedDevices(cp, sharedClaim))
				_, err := state.resolveReusedMIGDevices(sharedClaim, cp)
				require.ErrorContains(t, err, "cannot reuse checkpointed MIG device")
			}
			state.checkpointManager = manager
			require.NoError(t, d.nodeUnprepareResource(t.Context(), claimRef))
			requirePreparedDeviceGauge(t, nodeName, PreparedMigDeviceType, 0)
			require.Len(t, publishedTaints, 1)
			require.Empty(t, publishedTaints[0])
			require.Empty(t, mig.Taints())
			require.Equal(t, []string{"destroy-ci", "destroy-gi"}, teardown)
		})
	}
}

func TestWatchHealthStatusUnsupported(t *testing.T) {
	d := &driver{}
	err := d.WatchHealthStatus(context.Background(), make(chan kubeletplugin.DeviceHealthReport))
	assert.ErrorIs(t, err, kubeletplugin.ErrHealthNotSupported)
}
