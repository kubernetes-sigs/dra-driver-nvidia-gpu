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
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	coreclientset "k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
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
	gpu1.index = 1 // -> "gpu-1"
	gpu1.minor = 1
	gpu1.UUID = "GPU-test-1"
	gpus := map[PCIBusID]*GpuInfo{
		"0000:01:00.0": newTestGpuInfo(nil), // index 0 -> "gpu-0"
		"0000:02:00.0": gpu1,
	}

	t.Run("split emits shared-counters slice plus one slice per GPU", func(t *testing.T) {
		d := newTestDriverWithGPUs(true, gpus)
		res := d.GenerateDriverResources(context.Background(), "node-a")

		pool, ok := res.Pools["node-a"]
		require.True(t, ok, "expected pool keyed by node name")
		// 1 shared-counters slice + 2 device slices + 1 admin device slice.
		require.Len(t, pool.Slices, 4)

		// First slice is the shared-counters slice (no devices).
		assert.Empty(t, pool.Slices[0].Devices)

		// Remaining slices each carry exactly one device, ordered by PCI bus ID.
		require.Len(t, pool.Slices[1].Devices, 1)
		require.Len(t, pool.Slices[2].Devices, 1)
		assert.Equal(t, "gpu-0", pool.Slices[1].Devices[0].Name)
		assert.Equal(t, "gpu-1", pool.Slices[2].Devices[0].Name)
		assert.Equal(t, []resourceapi.Device{adminDevice()}, pool.Slices[3].Devices)
	})

	t.Run("combined emits one slice per GPU", func(t *testing.T) {
		d := newTestDriverWithGPUs(false, gpus)
		res := d.GenerateDriverResources(context.Background(), "node-a")

		pool, ok := res.Pools["node-a"]
		require.True(t, ok)
		require.Len(t, pool.Slices, 3)
		assert.Equal(t, "gpu-0", pool.Slices[0].Devices[0].Name)
		assert.Equal(t, "gpu-1", pool.Slices[1].Devices[0].Name)
		assert.Equal(t, []resourceapi.Device{adminDevice()}, pool.Slices[2].Devices)
	})

	// MIG devices or GPUs bound to vfio-pci must not block the admin device,
	// and only the admin.gpu.nvidia.com DeviceClass may select it.
	t.Run("admin device has no counters and type admin", func(t *testing.T) {
		dev := adminDevice()
		assert.Equal(t, AdminDeviceName, dev.Name)
		assert.Equal(t, "admin", *dev.Attributes["type"].StringValue)
		assert.Empty(t, dev.ConsumesCounters)
		assert.Empty(t, dev.Capacity)
		assert.Empty(t, dev.Taints)
	})
}

func TestResourceSlicePublicationPreservesPeerTaint(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.PassthroughSupport, true)
	setVfioTestFeatureGate(t, featuregates.NVMLDeviceHealthCheck, true)
	const nodeName = "node-a"
	gpuA, gpuB := newTestGpuInfo(nil), newTestGpuInfo(nil)
	gpuB.index, gpuB.minor, gpuB.UUID, gpuB.pciBusID = 1, 1, "GPU-peer", "0000:02:00.0"
	gpuB.pciBusIDAttr.Value.StringValue = &gpuB.pciBusID
	d := newTestDriverWithGPUs(true, map[PCIBusID]*GpuInfo{gpuA.pciBusID: gpuA, gpuB.pciBusID: gpuB})
	state := newSliceCheckpointTestState(t)
	state.config.flags.nodeName = nodeName
	state.perGPUAllocatable = d.state.perGPUAllocatable
	d.state = state

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, state.createSliceCheckpoint(ctx, &SliceCheckpoint{V1: &SliceCheckpointV1{
		SliceByPCIBusID: make(ResourceSliceByPCIBusIDV1),
	}}))

	published := make(chan []resourceapi.DeviceTaint, 2)
	submit := func(_ context.Context, snapshot resourceslice.DriverResources) error {
		for _, slice := range snapshot.Pools[nodeName].Slices {
			for _, device := range slice.Devices {
				if device.Name == gpuB.CanonicalName() {
					published <- device.Taints
					return nil
				}
			}
		}
		return fmt.Errorf("peer GPU %s missing from snapshot", gpuB.CanonicalName())
	}

	// Simulate Unprepare reaching submission before GPU B's fault.
	unprepareReady, releaseUnprepare := make(chan struct{}), make(chan struct{})
	finished := make(chan error, 2)
	go func() {
		finished <- d.publishResourceSnapshot(ctx, state.config, func(ctx context.Context, snapshot resourceslice.DriverResources) error {
			close(unprepareReady)
			select {
			case <-releaseUnprepare:
				return submit(ctx, snapshot)
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case <-unprepareReady:
	case <-ctx.Done():
		t.Fatal("Unprepare did not reach submission")
	}
	// Check the critical section directly so this can't pass by chance if
	// the health publisher is not scheduled until after Unprepare.
	if d.publishMu.TryLock() {
		d.publishMu.Unlock()
		t.Error("publication must stay locked while a snapshot is being submitted")
	}

	fault := resourceapi.DeviceTaint{Key: TaintKeyXID, Value: "79", Effect: resourceapi.DeviceTaintEffectNoSchedule}
	peer := state.perGPUAllocatable.GetAllocatableDevice(gpuB.CanonicalName())
	faultRecorded := make(chan bool, 1)
	go func() {
		faultRecorded <- state.AddDeviceTaint(peer, &fault)
	}()
	select {
	case recorded := <-faultRecorded:
		require.True(t, recorded)
	case <-ctx.Done():
		t.Fatal("pending publication prevented recording the peer fault")
	}
	go func() {
		finished <- d.publishResourceSnapshot(ctx, state.config, submit)
	}()
	close(releaseUnprepare)

	for range 2 {
		select {
		case err := <-finished:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal("publication did not finish")
		}
	}
	require.Len(t, published, 2)
	require.Empty(t, <-published, "the older Unprepare snapshot must be submitted first")
	require.Equal(t, []resourceapi.DeviceTaint{fault}, <-published, "the last snapshot must retain the peer's XID taint")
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

func TestWatchHealthStatusUnsupported(t *testing.T) {
	d := &driver{}
	err := d.WatchHealthStatus(context.Background(), make(chan kubeletplugin.DeviceHealthReport))
	assert.ErrorIs(t, err, kubeletplugin.ErrHealthNotSupported)
}

func TestBuildKubeletPluginOptionsPropagatesCDIRootForDeviceMetadata(t *testing.T) {
	previous := featuregates.ToMap()
	require.NoError(t, featuregates.FeatureGates().SetFromMap(map[string]bool{
		string(featuregates.DeviceMetadata): true,
	}))
	t.Cleanup(func() {
		require.NoError(t, featuregates.FeatureGates().SetFromMap(previous))
	})

	customCDIRoot := filepath.Join(t.TempDir(), "custom-cdi")
	regDir := t.TempDir()
	pluginDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(pluginDir, DriverName), 0o750))

	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "test-claim", Namespace: "default", UID: types.UID("claim-uid-1")},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{
						{Request: "gpu", Driver: DriverName, Pool: "test-node", Device: "gpu-0"},
					},
				},
			},
		},
	}

	cfg := &Config{
		flags: &Flags{
			nodeName:                      "test-node",
			kubeletRegistrarDirectoryPath: regDir,
			kubeletPluginsDirectoryPath:   pluginDir,
			cdiRoot:                       customCDIRoot,
		},
	}
	d := &driver{client: k8sfake.NewSimpleClientset(claim)}

	var writtenFiles []string
	opts := append(
		buildKubeletPluginOptions(d, cfg),
		kubeletplugin.MetadataFileOps(kubeletplugin.MetadataFileOperations{
			MkdirAll: func(string, os.FileMode) error { return nil },
			WriteFile: func(name string, _ []byte, _ os.FileMode) error {
				writtenFiles = append(writtenFiles, name)
				return nil
			},
		}),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	helper, err := kubeletplugin.Start(ctx, &stubMetadataPlugin{}, opts...)
	require.NoError(t, err)
	defer helper.Stop()

	conn, err := grpc.NewClient(
		"unix://"+filepath.Join(pluginDir, DriverName, "dra.sock"),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	_, err = drapbv1.NewDRAPluginClient(conn).NodePrepareResources(ctx, &drapbv1.NodePrepareResourcesRequest{
		Claims: []*drapbv1.Claim{{
			Namespace: claim.Namespace,
			Uid:       string(claim.UID),
			Name:      claim.Name,
		}},
	})
	require.NoError(t, err)

	var foundInCustomCDI bool
	for _, p := range writtenFiles {
		if filepath.Dir(p) == customCDIRoot {
			foundInCustomCDI = true
		}
	}
	require.True(t, foundInCustomCDI, "expected DeviceMetadata CDI spec to be written under custom --cdi-root %q, got writes: %v", customCDIRoot, writtenFiles)
}

type stubMetadataPlugin struct{}

func (*stubMetadataPlugin) PrepareResourceClaims(_ context.Context, claims []*resourceapi.ResourceClaim) (map[types.UID]kubeletplugin.PrepareResult, error) {
	res := make(map[types.UID]kubeletplugin.PrepareResult, len(claims))
	for _, c := range claims {
		res[c.UID] = kubeletplugin.PrepareResult{
			Devices: []kubeletplugin.Device{{
				Requests:     []string{"gpu"},
				PoolName:     "test-node",
				DeviceName:   "gpu-0",
				CDIDeviceIDs: []string{"k8s.gpu.nvidia.com/claim=claim-uid-1-gpu-0"},
				Metadata: &kubeletplugin.DeviceMetadata{
					Attributes: map[string]resourceapi.DeviceAttribute{
						"uuid": {StringValue: ptr.To("GPU-0000")},
					},
				},
			}},
		}
	}
	return res, nil
}

func (*stubMetadataPlugin) UnprepareResourceClaims(_ context.Context, claims []kubeletplugin.NamespacedObject) (map[types.UID]error, error) {
	res := make(map[types.UID]error, len(claims))
	for _, c := range claims {
		res[c.UID] = nil
	}
	return res, nil
}

func (*stubMetadataPlugin) HandleError(context.Context, error, string) {}

func (*stubMetadataPlugin) WatchHealthStatus(context.Context, chan<- kubeletplugin.DeviceHealthReport) error {
	return kubeletplugin.ErrHealthNotSupported
}
