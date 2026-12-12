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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	coreapi "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	draclient "k8s.io/dynamic-resource-allocation/client"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/bootid"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
	pkgflags "sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flags"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flock"
)

const profileFileHeader = "apiVersion: config.resource.nvidia.com/v1alpha1\nkind: KubeletPluginConfig\ngpu:\n  resources:\n"

func writeTestGPUProfile(t *testing.T, dir, resources string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "test"), []byte(profileFileHeader+resources), 0600))
}

func TestGPUProfileGateAuthorization(t *testing.T) {
	for name, tc := range map[string]struct {
		resources       string
		dynamic, vfio   bool
		settings        gpuProfile
		wantErrContains string
	}{
		"dynamic unavailable": {resources: "    mig: {mode: dynamic}\n", wantErrContains: "requires feature gate DynamicMIG"},
		"VFIO unavailable":    {resources: "    vfio: {enabled: true}\n", wantErrContains: "requires feature gate PassthroughSupport"},
		"dynamic accepted": {
			dynamic: true, resources: "    mig: {mode: dynamic}\n", settings: gpuProfile{Key: "test", MIG: migDynamic},
		},
		"static instead of dynamic": {
			dynamic: true, resources: "    mig: {mode: static}\n", settings: gpuProfile{Key: "test", MIG: migStatic},
		},
		"VFIO accepted": {
			vfio: true, resources: "    vfio: {enabled: true}\n", settings: gpuProfile{Key: "test", MIG: migNone, VFIO: true},
		},
		"VFIO declined": {
			vfio: true, resources: "    fullGpu: {enabled: true}\n    vfio: {enabled: false}\n",
			settings: gpuProfile{Key: "test", FullGPU: true, MIG: migNone},
		},
		"unknown mode":    {resources: "    mig: {mode: auto}\n", wantErrContains: "invalid mig.mode"},
		"unknown field":   {resources: "    fullGpu: {enabled: true}\n    extra: true\n", wantErrContains: "unknown field"},
		"duplicate field": {resources: "    mig: {mode: none}\n    mig: {mode: static}\n", wantErrContains: "already set"},
		"no device":       {resources: "    fullGpu: {enabled: false}\n", wantErrContains: "at least one"},
	} {
		t.Run(name, func(t *testing.T) {
			setVfioTestFeatureGate(t, featuregates.DynamicMIG, tc.dynamic)
			setVfioTestFeatureGate(t, featuregates.PassthroughSupport, tc.vfio)
			dir := t.TempDir()
			writeTestGPUProfile(t, dir, tc.resources)
			got, err := readGPUProfile(dir, "test")
			if tc.wantErrContains != "" {
				require.ErrorContains(t, err, tc.wantErrContains)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.settings, got)
		})
	}
	for _, key := range []string{"", ".", "..", "..data", "../test"} {
		_, err := readGPUProfile(t.TempDir(), key)
		require.ErrorContains(t, err, "invalid GPU profile key")
	}
}

func newProfileTestConfig(t *testing.T, labels map[string]string, objects ...runtime.Object) (*Config, *k8sfake.Clientset) {
	t.Helper()
	node := &coreapi.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "uid", Labels: labels, ResourceVersion: "1"}}
	client := k8sfake.NewSimpleClientset(append(objects, node)...)
	return &Config{
		flags:      &Flags{nodeName: node.Name, kubeletPluginsDirectoryPath: t.TempDir()},
		clientsets: pkgflags.ClientSets{Core: client, Resource: draclient.New(client)},
	}, client
}

func testGPUAllocation(name, driverName, pool string) *resourceapi.ResourceClaim {
	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{
			Results: []resourceapi.DeviceRequestAllocationResult{{Driver: driverName, Pool: pool}},
		}}},
	}
}

func writeProfileTestCheckpoint(t *testing.T, config *Config, boot string, state ClaimCheckpointState) {
	t.Helper()
	manager, err := checkpointmanager.NewCheckpointManager(config.DriverPluginPath())
	require.NoError(t, err)
	cp := &Checkpoint{V2: &CheckpointV2{NodeBootID: boot, PreparedClaims: PreparedClaimsByUID{
		"claim-uid": {CheckpointState: state},
	}}}
	require.NoError(t, manager.CreateCheckpoint(DriverPluginCheckpointFileBasename, cp))
}

func TestGPUProfileLegacyStartup(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.PassthroughSupport, false)
	setVfioTestFeatureGate(t, featuregates.DynamicMIG, true)
	config, client := newProfileTestConfig(t, nil, testGPUAllocation("existing", DriverName, "node"))
	dir := t.TempDir()
	unmounted := filepath.Join(dir, "not-mounted")
	profile, err := loadGPUProfileAtStartup(t.Context(), config, unmounted)
	require.NoError(t, err)
	require.Nil(t, profile)
	require.Empty(t, client.Actions())

	// An empty optional mount permits a baseline even with active claims.
	profile, err = loadGPUProfileAtStartup(t.Context(), config, dir)
	require.NoError(t, err)
	require.Equal(t, gpuProfile{FullGPU: true, MIG: migDynamic}, profile.record.Profile)
	require.NoError(t, profile.activate())

	setVfioTestFeatureGate(t, featuregates.DynamicMIG, false)
	client.ClearActions()
	profile, err = loadGPUProfileAtStartup(t.Context(), config, dir)
	require.NoError(t, err)
	require.Nil(t, profile.pending)
	require.Equal(t, gpuProfile{FullGPU: true, MIG: migStatic}, profile.record.Profile)
	require.Len(t, client.Actions(), 1)
	require.True(t, client.Actions()[0].Matches("get", "nodes"))
	require.NoError(t, profile.activate())

	client.ClearActions()
	profile, err = loadGPUProfileAtStartup(t.Context(), config, unmounted)
	require.NoError(t, err)
	require.Nil(t, profile)
	require.Empty(t, client.Actions())
	require.NoFileExists(t, filepath.Join(config.DriverPluginPath(), gpuProfileRecordFile))
}

func TestGPUProfileFirstSelectionWithoutBaseline(t *testing.T) {
	for _, tc := range []string{"allocated", "legacy checkpoint", "missing key", "empty label", "API uncertain", "quiescent"} {
		t.Run(tc, func(t *testing.T) {
			dir := t.TempDir()
			key := "test"
			var objects []runtime.Object
			switch tc {
			case "allocated":
				objects = append(objects, testGPUAllocation("existing", DriverName, "node"))
			case "quiescent":
				objects = append(objects, testGPUAllocation("different-node", DriverName, "other"), testGPUAllocation("different-driver", "other", "node"))
			case "empty label":
				key = ""
			}
			config, client := newProfileTestConfig(t, map[string]string{gpuProfileLabel: key}, objects...)
			if tc != "missing key" {
				writeTestGPUProfile(t, dir, "    fullGpu: {enabled: true}\n")
			}
			if tc == "legacy checkpoint" {
				writeProfileTestCheckpoint(t, config, "", ClaimCheckpointStatePrepareCompleted)
			}
			if tc == "API uncertain" {
				client.PrependReactor("list", "resourceclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("claim API unavailable")
				})
			}
			got, err := loadGPUProfileAtStartup(t.Context(), config, dir)
			if tc != "quiescent" {
				require.ErrorContains(t, err, "revert the label and restart under unchanged Helm settings")
				require.Nil(t, got)
				require.NoFileExists(t, filepath.Join(config.DriverPluginPath(), gpuProfileRecordFile))
				return
			}
			require.NoError(t, err)
			require.NoError(t, got.activate())
		})
	}
}

func TestGPUProfileRetainsPreviousPolicy(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.DynamicMIG, true)
	setVfioTestFeatureGate(t, featuregates.PassthroughSupport, false)
	for _, tc := range []string{"same-key allocated", "same-key partial", "removed mount", "removed label", "invalid edit", "previous boot", "different Node"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			config, client := newProfileTestConfig(t, map[string]string{gpuProfileLabel: "test"})
			writeTestGPUProfile(t, dir, "    mig: {mode: dynamic}\n")
			start, err := loadGPUProfileAtStartup(ctx, config, dir)
			require.NoError(t, err)
			require.NoError(t, start.activate())
			path := filepath.Join(config.DriverPluginPath(), gpuProfileRecordFile)
			snapshot, err := os.ReadFile(path)
			require.NoError(t, err)

			readDir := dir
			writeTestGPUProfile(t, dir, "    fullGpu: {enabled: true}\n")
			nodes := client.CoreV1().Nodes()
			switch tc {
			case "same-key partial":
				currentBoot, err := bootid.GetCurrentBootID()
				require.NoError(t, err)
				writeProfileTestCheckpoint(t, config, currentBoot, ClaimCheckpointStatePrepareStarted)
			case "previous boot":
				writeProfileTestCheckpoint(t, config, "older-boot", ClaimCheckpointStatePrepareCompleted)
			case "invalid edit":
				writeTestGPUProfile(t, dir, "    mig: {mode: broken}\n")
			case "removed mount":
				readDir = filepath.Join(dir, "unmounted")
			case "removed label", "different Node":
				node, err := nodes.Get(ctx, "node", metav1.GetOptions{})
				require.NoError(t, err)
				if tc == "different Node" {
					node.UID = "replacement"
				} else {
					delete(node.Labels, gpuProfileLabel)
				}
				_, err = nodes.Update(ctx, node, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			if tc != "previous boot" && tc != "same-key partial" && tc != "invalid edit" {
				_, err = client.ResourceV1().ResourceClaims("default").Create(ctx, testGPUAllocation("live", DriverName, "node"), metav1.CreateOptions{})
				require.NoError(t, err)
			}
			restart, err := loadGPUProfileAtStartup(ctx, config, readDir)
			if tc == "different Node" {
				require.ErrorContains(t, err, "without a saved baseline")
				return
			}
			require.NoError(t, err)
			if tc == "previous boot" {
				require.Nil(t, restart.pending)
				require.Equal(t, migNone, restart.record.Profile.MIG)
				require.NoError(t, restart.activate())
				return
			}
			require.Error(t, restart.pending)
			require.Equal(t, start.record, restart.record)
			state, _ := restart.status(restart.requested)
			require.Equal(t, "pending", state)
			require.NoError(t, restart.activate())
			stillApplied, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, snapshot, stillApplied)

			if tc == "same-key allocated" {
				require.NoError(t, client.ResourceV1().ResourceClaims("default").Delete(ctx, "live", metav1.DeleteOptions{}))
				drained, err := loadGPUProfileAtStartup(ctx, config, dir)
				require.NoError(t, err)
				require.Nil(t, drained.pending)
				require.True(t, drained.record.Profile.FullGPU)
				require.False(t, drained.record.Profile.dynamicMIG())
				require.NoError(t, drained.activate())
				state, _ := drained.status(drained.requested)
				require.Equal(t, "applied", state)
			}
		})
	}
}

func TestGPUProfileStatusOnlyObservation(t *testing.T) {
	dir := t.TempDir()
	config, client := newProfileTestConfig(t, map[string]string{gpuProfileLabel: "test", "unrelated": "preserved"})
	writeTestGPUProfile(t, dir, "    fullGpu: {enabled: true}\n")
	start, err := loadGPUProfileAtStartup(t.Context(), config, dir)
	require.NoError(t, err)
	require.NoError(t, start.activate())

	// Neither an invalid file edit nor a label edit can apply runtime settings.
	writeTestGPUProfile(t, dir, "    mig: {mode: broken}\n")
	nodes := client.CoreV1().Nodes()
	for _, step := range []struct{ selection, state string }{{"test", "applied"}, {"other", "pending"}, {"test", "applied"}} {
		node, err := nodes.Get(t.Context(), "node", metav1.GetOptions{})
		require.NoError(t, err)
		node.Labels[gpuProfileLabel] = step.selection
		_, err = nodes.Update(t.Context(), node, metav1.UpdateOptions{})
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		client.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			cancel()
			return false, nil, nil
		})
		start.observe(ctx, client)
		cancel()
		node, err = nodes.Get(t.Context(), "node", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, map[string]string{
			gpuProfileLabel: step.selection, gpuProfileStateLabel: step.state, "unrelated": "preserved",
		}, node.Labels)
		require.Equal(t, gpuProfile{Key: "test", FullGPU: true, MIG: migNone}, start.record.Profile)
	}
}

func TestGPUProfileAdvertisedTypes(t *testing.T) {
	devices := []*AllocatableDevice{
		{Gpu: &GpuInfo{}}, {MigStatic: &MigDeviceInfo{}}, {MigDynamic: &MigSpec{}}, {Vfio: &VfioDeviceInfo{}},
	}
	for _, tc := range []struct {
		profile *gpuProfile
		want    []string
	}{
		{nil, []string{GpuDeviceType, MigStaticDeviceType, MigDynamicDeviceType, VfioDeviceType}},
		{&gpuProfile{Key: "full", FullGPU: true, MIG: migNone}, []string{GpuDeviceType}},
		{&gpuProfile{Key: "static", MIG: migStatic}, []string{MigStaticDeviceType}},
		{&gpuProfile{Key: "dynamic", MIG: migDynamic}, []string{MigDynamicDeviceType}},
		{&gpuProfile{Key: "vfio", MIG: migNone, VFIO: true}, []string{VfioDeviceType}},
	} {
		var got []string
		for _, dev := range devices {
			if tc.profile.advertises(dev) {
				got = append(got, dev.Type())
			}
		}
		require.Equal(t, tc.want, got)
	}
}

func TestGPUProfileRestartKeepsStaticUnprepare(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.DynamicMIG, true)
	setVfioTestFeatureGate(t, featuregates.PassthroughSupport, false)
	setVfioTestFeatureGate(t, featuregates.MPSSupport, false)
	dir := t.TempDir()
	config, _ := newProfileTestConfig(t, map[string]string{gpuProfileLabel: "test"})
	writeTestGPUProfile(t, dir, "    mig: {mode: static}\n")
	start, err := loadGPUProfileAtStartup(t.Context(), config, dir)
	require.NoError(t, err)
	require.NoError(t, start.activate())

	writeProfileTestCheckpoint(t, config, "", ClaimCheckpointStatePrepareCompleted)
	writeTestGPUProfile(t, dir, "    mig: {mode: dynamic}\n")
	restart, err := loadGPUProfileAtStartup(t.Context(), config, dir)
	require.NoError(t, err)
	require.Error(t, restart.pending)
	config.gpuProfile = &restart.record.Profile

	// A prepared static MIG is not destroyed when a restart requests dynamic
	// MIG; there must be no calls into NVML from this Unprepare.
	state := &DeviceState{config: config}
	devices := PreparedDevices{{Devices: PreparedDeviceList{{Mig: &PreparedMigDevice{
		Concrete: &MigLiveTuple{MigUUID: "MIG-static"},
		Device:   &CheckpointedDevice{DeviceName: "static"},
	}}}}}
	tainted, err := state.unprepareDevices(t.Context(), "claim-uid", devices, nil)
	require.NoError(t, err)
	require.False(t, tainted)
}

func TestGPUProfileReplacementNodeChecksClaimsAfterOptOut(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		removeLabel, unmounted bool
	}{
		{name: "label removed", removeLabel: true},
		{name: "mount removed", unmounted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			config, client := newProfileTestConfig(t, map[string]string{gpuProfileLabel: "test"})
			writeTestGPUProfile(t, dir, "    fullGpu: {enabled: true}\n")
			initial, err := loadGPUProfileAtStartup(ctx, config, dir)
			require.NoError(t, err)
			require.NoError(t, initial.activate())
			recordPath := filepath.Join(config.DriverPluginPath(), gpuProfileRecordFile)
			before, err := os.ReadFile(recordPath)
			require.NoError(t, err)

			currentBoot, err := bootid.GetCurrentBootID()
			require.NoError(t, err)
			writeProfileTestCheckpoint(t, config, currentBoot, ClaimCheckpointStatePrepareCompleted)
			nodes := client.CoreV1().Nodes()
			node, err := nodes.Get(ctx, "node", metav1.GetOptions{})
			require.NoError(t, err)
			node.UID = "replacement"
			if tc.removeLabel {
				delete(node.Labels, gpuProfileLabel)
			}
			_, err = nodes.Update(ctx, node, metav1.UpdateOptions{})
			require.NoError(t, err)
			if tc.unmounted {
				dir = filepath.Join(dir, "unmounted")
			}

			restart, err := loadGPUProfileAtStartup(ctx, config, dir)
			require.ErrorContains(t, err, "cannot restore Helm GPU settings without a trusted saved profile")
			require.ErrorContains(t, err, "GPU claim preparation still exists")
			require.Nil(t, restart)
			after, err := os.ReadFile(recordPath)
			require.NoError(t, err)
			require.Equal(t, before, after)

			manager, err := checkpointmanager.NewCheckpointManager(config.DriverPluginPath())
			require.NoError(t, err)
			require.NoError(t, manager.RemoveCheckpoint(DriverPluginCheckpointFileBasename))
			restart, err = loadGPUProfileAtStartup(ctx, config, dir)
			require.NoError(t, err)
			require.Equal(t, node.UID, restart.record.NodeUID)
			require.Equal(t, helmGPUProfile(), restart.record.Profile)
			require.NoError(t, restart.activate())
			if tc.unmounted {
				require.NoFileExists(t, recordPath)
			}
		})
	}
}

func TestGPUProfilePrepareRejectsExcludedDeviceOnlyForFreshPreparation(t *testing.T) {
	config, _ := newProfileTestConfig(t, nil)
	config.gpuProfile = &gpuProfile{Key: "static-only", MIG: migStatic}
	dir := config.DriverPluginPath()
	manager, err := checkpointmanager.NewCheckpointManager(dir)
	require.NoError(t, err)
	gpu := &GpuInfo{UUID: "GPU-test", pciBusID: "0000:01:00.0"}
	deviceName := gpu.CanonicalName()
	claim := testGPUAllocation("test", DriverName, config.flags.nodeName)
	claim.UID = "claim-uid"
	claim.Status.Allocation.Devices.Results[0].Device = deviceName
	state := &DeviceState{
		config:            config,
		checkpointManager: manager,
		cplock:            flock.NewFlock(filepath.Join(dir, "cp.lock")),
		localIPCManager:   NewLocalIPCManager(dir, nil),
		perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
			gpu.pciBusID: {deviceName: {Gpu: gpu}},
		}},
	}

	checkpoint := &Checkpoint{V2: &CheckpointV2{PreparedClaims: PreparedClaimsByUID{}}}
	require.NoError(t, manager.CreateCheckpoint(DriverPluginCheckpointFileBasename, checkpoint))
	prepared, err := state.Prepare(t.Context(), claim)
	require.ErrorContains(t, err, "excluded by the active GPU profile")
	require.Empty(t, prepared)
	current, err := state.getCheckpoint(t.Context())
	require.NoError(t, err)
	require.Empty(t, current.V2.PreparedClaims)
	require.NotNil(t, state.perGPUAllocatable.GetAllocatableDevice(deviceName))

	devices := PreparedDevices{{Devices: PreparedDeviceList{{Gpu: &PreparedGpu{
		Info:   gpu,
		Device: &CheckpointedDevice{DeviceName: deviceName},
	}}}}}
	checkpoint.V2.PreparedClaims[string(claim.UID)] = PreparedClaim{
		CheckpointState: ClaimCheckpointStatePrepareCompleted,
		PreparedDevices: devices,
	}
	require.NoError(t, manager.CreateCheckpoint(DriverPluginCheckpointFileBasename, checkpoint))
	prepared, err = state.Prepare(t.Context(), claim)
	require.NoError(t, err)
	require.Equal(t, devices.GetDevices(), prepared)
}
