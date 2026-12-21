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

	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flock"
)

const vgpuCleanupPF = "0000:01:00.0"

// Only deletion is used by the sweep; discovery reads the fake host's sysfs.
type vgpuCleanupMdevStore struct {
	root      string
	deleted   []string
	deleteErr error
}

func (s *vgpuCleanupMdevStore) ParentsWithAvailability(string, string) ([]vgpuMdevParent, error) {
	return nil, fmt.Errorf("unexpected availability lookup")
}

func (s *vgpuCleanupMdevStore) CreateMdev(string, string, string) error {
	return fmt.Errorf("unexpected mdev creation")
}

func (s *vgpuCleanupMdevStore) DeleteMdev(id string) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	s.deleted = append(s.deleted, id)
	return os.Remove(sysfsMdevDeviceDir(s.root, id))
}

func newVgpuCleanupState(t *testing.T) (*DeviceState, *Checkpoint, *vgpuCleanupMdevStore) {
	t.Helper()
	root := t.TempDir()
	store := &vgpuCleanupMdevStore{root: root}
	parent := &GpuInfo{pciBusID: vgpuCleanupPF}
	state := &DeviceState{
		config:   &Config{flags: &Flags{}},
		nvdevlib: &deviceLib{sysfsRoot: root, vgpuMdev: store},
		perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
			vgpuCleanupPF: {"vgpu-gpu-0-12q-0": {Vgpu: &VgpuPartitionInfo{Parent: parent}}},
		}},
	}
	return state, &Checkpoint{V3: &CheckpointV3{PreparedClaims: make(PreparedClaimsByUID)}}, store
}

func addVgpuCleanupMdev(t *testing.T, root, parent, id string) *VgpuConcrete {
	t.Helper()
	parentDir := sysfsPciDeviceDir(root, parent)
	require.NoError(t, os.MkdirAll(filepath.Join(parentDir, id), 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, vgpuMdevDevicesRoot), 0755))
	require.NoError(t, os.Symlink(filepath.Join(parentDir, id), sysfsMdevDeviceDir(root, id)))
	return &VgpuConcrete{Framework: vgpuFrameworkMdev, ParentPCIBusID: parent, MdevUUID: id}
}

func addVgpuCleanupVF(t *testing.T, root, parent, vf, currentType string) *VgpuConcrete {
	t.Helper()
	pfDir := sysfsPciDeviceDir(root, parent)
	vfDir := sysfsPciDeviceDir(root, vf)
	require.NoError(t, os.MkdirAll(pfDir, 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(vfDir, "nvidia"), 0755))
	require.NoError(t, os.Symlink(vfDir, filepath.Join(pfDir, "virtfn"+vf)))
	require.NoError(t, os.Symlink(pfDir, filepath.Join(vfDir, "physfn")))
	require.NoError(t, os.WriteFile(filepath.Join(vfDir, "nvidia", vgpuCurrentTypeFile), []byte(currentType), 0644))
	return &VgpuConcrete{Framework: vgpuFrameworkVf, ParentPCIBusID: parent, VFPCIBusID: vf}
}

func vgpuCleanupClaim(state ClaimCheckpointState, concrete *VgpuConcrete) PreparedClaim {
	return PreparedClaim{
		CheckpointState: state,
		PreparedDevices: PreparedDevices{{Devices: PreparedDeviceList{{Vgpu: &PreparedVgpuDevice{
			Concrete: concrete, Device: &CheckpointedDevice{DeviceName: "vgpu-gpu-0-12q-0"},
		}}}}},
	}
}

func TestCleanupUnreferencedVgpuDevices(t *testing.T) {
	state, cp, store := newVgpuCleanupState(t)
	root := store.root
	kept := addVgpuCleanupMdev(t, root, vgpuCleanupPF, "completed")
	partial := addVgpuCleanupMdev(t, root, vgpuCleanupPF, "partial")
	addVgpuCleanupMdev(t, root, vgpuCleanupPF, "orphan")
	addVgpuCleanupMdev(t, root, "0000:02:00.0", "unmanaged")
	cp.V3.PreparedClaims["completed"] = vgpuCleanupClaim(ClaimCheckpointStatePrepareCompleted, kept)
	cp.V3.PreparedClaims["partial"] = vgpuCleanupClaim(ClaimCheckpointStatePrepareStarted, partial)

	keptVF := addVgpuCleanupVF(t, root, vgpuCleanupPF, "0000:01:00.1", "1177")
	addVgpuCleanupVF(t, root, vgpuCleanupPF, "0000:01:00.2", "1177")
	addVgpuCleanupVF(t, root, vgpuCleanupPF, "0000:01:00.3", "0")
	cp.V3.PreparedClaims["completed-vf"] = vgpuCleanupClaim(ClaimCheckpointStatePrepareCompleted, keptVF)

	// A mediated device can also live on a VF. Protect both its UUID and VF.
	mdevVF := addVgpuCleanupVF(t, root, vgpuCleanupPF, "0000:01:00.4", "1177")
	keptMdevVF := addVgpuCleanupMdev(t, root, mdevVF.VFPCIBusID, "completed-on-vf")
	keptMdevVF.ParentPCIBusID = vgpuCleanupPF
	keptMdevVF.VFPCIBusID = mdevVF.VFPCIBusID
	cp.V3.PreparedClaims["completed-mdev-vf"] = vgpuCleanupClaim(ClaimCheckpointStatePrepareCompleted, keptMdevVF)
	orphanVF := addVgpuCleanupVF(t, root, vgpuCleanupPF, "0000:01:00.5", "0")
	addVgpuCleanupMdev(t, root, orphanVF.VFPCIBusID, "orphan-on-vf")

	require.NoError(t, state.cleanupUnreferencedVgpuDevices(cp))
	require.ElementsMatch(t, []string{"partial", "orphan", "orphan-on-vf"}, store.deleted)
	for _, id := range []string{"completed", "unmanaged", "completed-on-vf"} {
		_, err := os.Lstat(sysfsMdevDeviceDir(root, id))
		require.NoError(t, err)
	}
	for vf, expected := range map[string]string{
		"0000:01:00.1": "1177", "0000:01:00.2": "0", "0000:01:00.3": "0", "0000:01:00.4": "1177",
	} {
		got, err := readTrimmed(filepath.Join(vgpuVFNVidiaDir(root, vf), vgpuCurrentTypeFile))
		require.NoError(t, err)
		require.Equal(t, expected, got)
	}
	// Repeated cleanup must not affect devices of completed claims.
	require.NoError(t, state.cleanupUnreferencedVgpuDevices(cp))
	require.Len(t, store.deleted, 3)
}

func TestCleanupUnreferencedVgpuDevicesErrors(t *testing.T) {
	for _, name := range []string{"enumeration", "deletion", "missing identity", "invalid identity"} {
		t.Run(name, func(t *testing.T) {
			state, cp, store := newVgpuCleanupState(t)
			addVgpuCleanupMdev(t, store.root, vgpuCleanupPF, "orphan")
			switch name {
			case "enumeration":
				addVgpuCleanupVF(t, store.root, vgpuCleanupPF, "0000:01:00.1", "invalid")
			case "deletion":
				store.deleteErr = fmt.Errorf("device busy")
			case "missing identity":
				cp.V3.PreparedClaims["completed"] = vgpuCleanupClaim(ClaimCheckpointStatePrepareCompleted, nil)
			case "invalid identity":
				cp.V3.PreparedClaims["completed"] = vgpuCleanupClaim(ClaimCheckpointStatePrepareCompleted, &VgpuConcrete{Framework: vgpuFrameworkMdev})
			}
			require.Error(t, state.cleanupUnreferencedVgpuDevices(cp))
			require.Empty(t, store.deleted)
			_, err := os.Lstat(sysfsMdevDeviceDir(store.root, "orphan"))
			require.NoError(t, err)
		})
	}
}

func TestCleanupUnreferencedVgpuDevicesScope(t *testing.T) {
	for _, name := range []string{"static MIG", "MIG enabled", "no selected profiles", "no managed GPUs", "no vGPU subsystem"} {
		t.Run(name, func(t *testing.T) {
			state, cp, store := newVgpuCleanupState(t)
			var expectedDeleted []string
			switch name {
			case "static MIG":
				addVgpuCleanupMdev(t, store.root, vgpuCleanupPF, "orphan")
				state.perGPUAllocatable.allocatablesMap[vgpuCleanupPF] = AllocatableDevices{"mig-0": {MigStatic: &MigDeviceInfo{}}}
				expectedDeleted = []string{"orphan"}
			case "MIG enabled":
				addVgpuCleanupMdev(t, store.root, vgpuCleanupPF, "orphan")
				state.perGPUAllocatable.allocatablesMap[vgpuCleanupPF]["vgpu-gpu-0-12q-0"].Vgpu.Parent.migEnabled = true
				expectedDeleted = []string{"orphan"}
			case "no selected profiles":
				addVgpuCleanupMdev(t, store.root, vgpuCleanupPF, "orphan")
				state.perGPUAllocatable.allocatablesMap[vgpuCleanupPF] = AllocatableDevices{}
				expectedDeleted = []string{"orphan"}
			case "no managed GPUs":
				state.perGPUAllocatable.allocatablesMap = nil
			}
			require.NoError(t, state.cleanupUnreferencedVgpuDevices(cp))
			require.Equal(t, expectedDeleted, store.deleted)
		})
	}
}

func TestVgpuCleanupRecoveryPaths(t *testing.T) {
	previous := featuregates.Enabled(featuregates.VGPUSupport)
	require.NoError(t, featuregates.FeatureGates().SetFromMap(map[string]bool{string(featuregates.VGPUSupport): true}))
	t.Cleanup(func() {
		require.NoError(t, featuregates.FeatureGates().SetFromMap(map[string]bool{string(featuregates.VGPUSupport): previous}))
	})
	for _, name := range []string{"startup", "prepare retry", "partial unprepare", "checkpoint read failure"} {
		t.Run(name, func(t *testing.T) {
			state, cp, store := newVgpuCleanupState(t)
			kept := addVgpuCleanupMdev(t, store.root, vgpuCleanupPF, "completed")
			addVgpuCleanupMdev(t, store.root, vgpuCleanupPF, "orphan")
			cp.V3.PreparedClaims["completed"] = vgpuCleanupClaim(ClaimCheckpointStatePrepareCompleted, kept)
			cpDir := t.TempDir()
			manager, err := checkpointmanager.NewCheckpointManager(cpDir)
			require.NoError(t, err)
			state.checkpointManager = manager
			state.deviceCpLock = flock.NewFlock(filepath.Join(cpDir, "cp.lock"))
			if name != "checkpoint read failure" {
				require.NoError(t, state.createDeviceCheckpoint(context.Background(), cp))
			}
			switch name {
			case "startup":
				require.NoError(t, state.destroyUnknownVgpuDevices(context.Background()))
			case "prepare retry":
				// Fail after the sweep but before device creation. The next
				// retry must reclaim devices left by an interrupted attempt.
				adminAccess := true
				claim := &resourceapi.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{UID: "retry"},
					Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{{Driver: DriverName, Device: "missing", AdminAccess: &adminAccess}}},
					}},
				}
				_, err := state.Prepare(context.Background(), claim)
				require.Error(t, err)
				addVgpuCleanupMdev(t, store.root, vgpuCleanupPF, "retry-orphan")
				_, err = state.Prepare(context.Background(), claim)
				require.Error(t, err)
				require.ElementsMatch(t, []string{"orphan", "retry-orphan"}, store.deleted)
			case "partial unprepare":
				require.NoError(t, state.unpreparePartiallyPreparedClaim(context.Background(), "partial", PreparedClaim{}, cp))
			case "checkpoint read failure":
				require.Error(t, state.destroyUnknownVgpuDevices(context.Background()))
				require.Empty(t, store.deleted)
				return
			}
			require.Contains(t, store.deleted, "orphan")
			require.NotContains(t, store.deleted, "completed")
		})
	}
}
