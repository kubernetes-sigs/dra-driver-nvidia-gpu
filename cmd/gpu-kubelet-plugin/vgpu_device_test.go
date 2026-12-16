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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2/ktesting"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
)

const (
	vgpuTestPCIBusID = "0000:41:00.0"
	vgpuTestTypeID   = 1177
)

// newMdevTestPartition returns a vGPU partition on an mdev-framework parent.
func newMdevTestPartition() *VgpuPartitionInfo {
	return &VgpuPartitionInfo{
		Parent: &GpuInfo{
			UUID:        "GPU-test",
			minor:       0,
			pciBusID:    "0000:41:00.0",
			productName: "NVIDIA Test GPU",
		},
		Profile: &VgpuProfileSpec{
			Name:             "NVIDIA L40S-12Q",
			ProfileID:        vgpuTestTypeID,
			FramebufferBytes: 12 << 30,
			MaxInstances:     4,
		},
		Slot:      0,
		Framework: vgpuFrameworkMdev,
	}
}

// setupFakeMdevHost builds a fake sysfs tree for a legacy vGPU-manager host
// (type dir on the PF) and installs the write seam.
func setupFakeMdevHost(t *testing.T, availableInstances string) string {
	t.Helper()
	root := t.TempDir()

	typeDir := filepath.Join(root, "bus", "pci", "devices", vgpuTestPCIBusID,
		"mdev_supported_types", vgpuMdevSysfsTypeName(vgpuTestTypeID))
	require.NoError(t, os.MkdirAll(typeDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(typeDir, "name"), []byte("NVIDIA L40S-12Q"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(typeDir, "available_instances"), []byte(availableInstances), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(typeDir, "create"), nil, 0644))

	require.NoError(t, os.MkdirAll(filepath.Join(root, "bus", "mdev", "devices"), 0755))

	origWrite := vgpuWriteFile
	t.Cleanup(func() { vgpuWriteFile = origWrite })
	vgpuWriteFile = fakeMdevKernelWrites(root)

	return root
}

// vgpuTestDeviceLib builds a deviceLib for vGPU unit tests: production sysfs mdev store
// on the given sysfs root and a host root with the nvidia_vgpu_vfio module
// "loaded" (directory present), like a vGPU Manager host.
func vgpuTestDeviceLib(t *testing.T, sysfsRoot string) *deviceLib {
	t.Helper()
	hostRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(hostRoot, "sys", "module", nvidiaVgpuVfioModule), 0755))
	return &deviceLib{
		sysfsRoot: sysfsRoot,
		hostRoot:  hostRoot,
		vgpuMdev:  newSysfsMdevStore(sysfsRoot),
	}
}

func TestSysfsMdevStoreUsesAlternateRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sys")
	const id = "alternate-root-mdev"
	typeDir := filepath.Join(root, "bus", "pci", "devices", vgpuTestPCIBusID, "mdev_supported_types", "nvidia-1177")
	require.NoError(t, os.MkdirAll(typeDir, 0755))
	for name, contents := range map[string]string{"name": "NVIDIA L40S-12Q", "available_instances": "4", "create": ""} {
		require.NoError(t, os.WriteFile(filepath.Join(typeDir, name), []byte(contents), 0600))
	}
	// A real sysfs tree exposes mdev instances as symlinks into the PCI tree.
	deviceDir := filepath.Join(root, "bus", "pci", "devices", vgpuTestPCIBusID, id)
	require.NoError(t, os.MkdirAll(deviceDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(deviceDir, "remove"), nil, 0600))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "bus", "mdev", "devices"), 0755))
	require.NoError(t, os.Symlink(deviceDir, filepath.Join(root, "bus", "mdev", "devices", id)))

	store := newSysfsMdevStore(root)
	parents, err := store.ParentsWithAvailability(vgpuTestPCIBusID, "L40S-12Q")
	require.NoError(t, err)
	require.Equal(t, []vgpuMdevParent{{Address: vgpuTestPCIBusID, AvailableInstances: 4}}, parents)
	require.NoError(t, store.CreateMdev(vgpuTestPCIBusID, "L40S-12Q", id))
	contents, err := os.ReadFile(filepath.Join(typeDir, "create"))
	require.NoError(t, err)
	require.Equal(t, id, string(contents))

	lib := deviceLib{sysfsRoot: root, vgpuMdev: store}
	devices, err := lib.listVgpuDevices(map[string]bool{vgpuTestPCIBusID: true})
	require.NoError(t, err)
	require.Len(t, devices, 1)
	require.Equal(t, id, devices[0].MdevUUID)
	require.NoError(t, store.DeleteMdev(id))
	contents, err = os.ReadFile(filepath.Join(deviceDir, "remove"))
	require.NoError(t, err)
	require.Equal(t, "1", string(contents))

	// A missing subsystem in the alternate tree is idempotent; never fall
	// back to the host's real /sys just because that tree is absent.
	empty := newSysfsMdevStore(filepath.Join(t.TempDir(), "sys"))
	require.NoError(t, empty.DeleteMdev(id))
	parents, err = empty.ParentsWithAvailability(vgpuTestPCIBusID, "L40S-12Q")
	require.NoError(t, err)
	require.Empty(t, parents)
}

func TestVgpuSysfsPaths(t *testing.T) {
	for _, root := range []string{"", "/sys", "/driver-root/sys"} {
		t.Run(root, func(t *testing.T) {
			wantRoot := root
			if wantRoot == "" {
				wantRoot = "/sys"
			}
			require.Equal(t, filepath.Join(wantRoot, "bus", "pci", "devices", vgpuTestPCIBusID), sysfsPciDeviceDir(root, vgpuTestPCIBusID))
			require.Equal(t, filepath.Join(wantRoot, "bus", "mdev", "devices", "uuid"), sysfsMdevDeviceDir(root, "uuid"))
			require.Equal(t, filepath.Join(wantRoot, "bus", "pci", "devices", vgpuTestPCIBusID, "nvidia"), vgpuVFNVidiaDir(root, vgpuTestPCIBusID))
		})
	}
}

func TestCreateVgpuDeviceMdev(t *testing.T) {
	root := setupFakeMdevHost(t, "4")
	lib := vgpuTestDeviceLib(t, root)

	concrete, err := lib.createVgpuDevice(newMdevTestPartition())
	require.NoError(t, err)

	if assert.NotNil(t, concrete) {
		assert.Equal(t, vgpuFrameworkMdev, concrete.Framework)
		assert.Equal(t, uint32(vgpuTestTypeID), concrete.ProfileID)
		assert.Equal(t, "NVIDIA L40S-12Q", concrete.Profile)
		assert.Equal(t, vgpuTestPCIBusID, concrete.ParentPCIBusID)
		assert.NotEmpty(t, concrete.MdevUUID)
	}

	// The mdev instance exists on the host, including its removable handle.
	devDir := filepath.Join(root, "bus", "mdev", "devices", concrete.MdevUUID)
	require.DirExists(t, devDir)
}

// SR-IOV mdev hosts expose mdev_supported_types on the VFs, not the PF; at
// most one vGPU per VF. The driver must create on a free VF and record its
// PCI bus ID in the concrete device identity.
// (NVIDIA vGPU user guide: "Creating an NVIDIA vGPU that Supports SR-IOV".)
func TestCreateVgpuDeviceMdevOnFreeVF(t *testing.T) {
	root := t.TempDir()
	mdevRoot := filepath.Join(root, "bus", "mdev", "devices")
	require.NoError(t, os.MkdirAll(mdevRoot, 0755))

	devicesDir := filepath.Join(root, "bus", "pci", "devices")
	pfDir := filepath.Join(devicesDir, vgpuTestPCIBusID)
	require.NoError(t, os.MkdirAll(pfDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(pfDir, "sriov_numvfs"), []byte("2"), 0644))

	// virtfn0: occupied (0 available instances); virtfn1: free (1).
	freeVF, busyVF := "0000:41:01.0", "0000:41:01.1"
	for i, vf := range []string{freeVF, busyVF} {
		typeDir := filepath.Join(devicesDir, vf, "mdev_supported_types", vgpuMdevSysfsTypeName(vgpuTestTypeID))
		require.NoError(t, os.MkdirAll(typeDir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(typeDir, "name"), []byte("NVIDIA L40S-12Q"), 0644))
		avail := "1"
		if i == 1 {
			avail = "0"
		}
		require.NoError(t, os.WriteFile(filepath.Join(typeDir, "available_instances"), []byte(avail), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(typeDir, "create"), nil, 0644))
		require.NoError(t, os.Symlink(filepath.Join(devicesDir, vf), filepath.Join(pfDir, fmt.Sprintf("virtfn%d", i))))
	}

	origWrite := vgpuWriteFile
	t.Cleanup(func() { vgpuWriteFile = origWrite })
	vgpuWriteFile = fakeMdevKernelWrites(root)

	lib := vgpuTestDeviceLib(t, root)
	concrete, err := lib.createVgpuDevice(newMdevTestPartition())
	require.NoError(t, err)

	// Created on the free VF, recording both identities.
	assert.Equal(t, freeVF, concrete.VFPCIBusID)
	assert.NotEmpty(t, concrete.MdevUUID)
	require.DirExists(t, filepath.Join(mdevRoot, concrete.MdevUUID))

	// The busy VF's create file was never touched (content still empty).
	content, err := os.ReadFile(filepath.Join(devicesDir, busyVF, "mdev_supported_types", vgpuMdevSysfsTypeName(vgpuTestTypeID), "create"))
	require.NoError(t, err)
	assert.Empty(t, content)
}

// fakeMdevKernelWrites installs the kernel-emulating write seam: writing a
// UUID to a "create" file instantiates the mdev device dir; writing "1" to an
// instance's "remove" file destroys it.
func fakeMdevKernelWrites(root string) func(string, []byte, os.FileMode) error {
	mdevRoot := filepath.Join(root, "bus", "mdev", "devices")
	return func(path string, data []byte, perm os.FileMode) error {
		switch {
		case strings.HasSuffix(path, "/create"):
			devDir := filepath.Join(mdevRoot, string(data))
			if err := os.MkdirAll(devDir, 0755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(devDir, "remove"), nil, 0644); err != nil {
				return err
			}
			return nil
		case strings.HasSuffix(path, "/remove"):
			return os.RemoveAll(filepath.Dir(path))
		}
		return os.WriteFile(path, data, perm)
	}
}

// Without the mediated-device kernel module, mdev creation must fail fast
// with an actionable error instead of a bare mdev "type not found".
func TestCreateVgpuDeviceMdevModuleMissing(t *testing.T) {
	root := setupFakeMdevHost(t, "4")
	lib := vgpuTestDeviceLib(t, root)

	// Remove the fake nvidia_vgpu_vfio module dir: host has /sys/module but
	// the module is not loaded.
	hostRoot := lib.hostRoot
	require.NoError(t, os.RemoveAll(filepath.Join(hostRoot, "sys", "module", nvidiaVgpuVfioModule)))

	_, err := lib.createVgpuDevice(newMdevTestPartition())
	require.ErrorContains(t, err, nvidiaVgpuVfioModule+"\" is not loaded")
}

func TestVgpuVfioModuleDetection(t *testing.T) {
	t.Run("loaded when directory present", func(t *testing.T) {
		lib := vgpuTestDeviceLib(t, t.TempDir())
		loaded, err := lib.isVgpuVfioModuleLoaded()
		require.NoError(t, err)
		require.True(t, loaded)
	})

	t.Run("not loaded when directory missing from existing /sys/module", func(t *testing.T) {
		hostRoot := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(hostRoot, "sys", "module"), 0755))
		lib := &deviceLib{hostRoot: hostRoot}
		loaded, err := lib.isVgpuVfioModuleLoaded()
		require.NoError(t, err)
		require.False(t, loaded)
	})

}

func TestCreateVgpuDeviceMdevNoInstances(t *testing.T) {
	root := setupFakeMdevHost(t, "0")
	lib := vgpuTestDeviceLib(t, root)

	_, err := lib.createVgpuDevice(newMdevTestPartition())
	require.ErrorContains(t, err, "not found or busy on GPU")
}

func TestCreateVgpuDeviceMdevUnknownType(t *testing.T) {
	root := setupFakeMdevHost(t, "4")
	lib := vgpuTestDeviceLib(t, root)

	// The host advertises L40S-12Q; creating an unadvertised profile must
	// fail before writing any sysfs "create" file.
	partition := newMdevTestPartition()
	partition.Profile.Name = "NVIDIA L40S-24Q"

	_, err := lib.createVgpuDevice(partition)
	require.ErrorContains(t, err, "not found or busy on GPU")
}

func TestDeleteVgpuDeviceMdev(t *testing.T) {
	root := setupFakeMdevHost(t, "4")
	lib := vgpuTestDeviceLib(t, root)

	concrete, err := lib.createVgpuDevice(newMdevTestPartition())
	require.NoError(t, err)

	require.NoError(t, lib.deleteVgpuDevice(concrete))
	require.NoDirExists(t, filepath.Join(root, "bus", "mdev", "devices", concrete.MdevUUID))

	// Idempotent: deleting again must succeed (retried Unprepare).
	require.NoError(t, lib.deleteVgpuDevice(concrete))
}

// setupFakeVdevHost builds a fake SR-IOV sysfs tree for the vendor-specific
// VFIO framework: a PF with sriov_numvfs enabled, and two VFs whose
// nvidia/ directories carry the vGPU management attributes from the NVIDIA
// docs (current_vgpu_type, creatable_vgpu_types). One VF is already
// programmed with another vGPU type.
func setupFakeVdevHost(t *testing.T) (root string, freeVF string, busyVF string) {
	t.Helper()
	root = t.TempDir()

	freeVF = "0000:41:01.0"
	busyVF = "0000:41:01.1"

	devicesDir := filepath.Join(root, "bus", "pci", "devices")
	pfDir := filepath.Join(devicesDir, vgpuTestPCIBusID)
	require.NoError(t, os.MkdirAll(pfDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(pfDir, "sriov_numvfs"), []byte("2"), 0644))

	for i, vf := range []string{freeVF, busyVF} {
		nvidiaDir := filepath.Join(devicesDir, vf, "nvidia")
		require.NoError(t, os.MkdirAll(nvidiaDir, 0755))
		current := "0"
		if i == 1 {
			current = "1178"
		}
		require.NoError(t, os.WriteFile(filepath.Join(nvidiaDir, vgpuCurrentTypeFile), []byte(current), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(nvidiaDir, vgpuCreatableTypesFile), []byte("NVIDIA L40S-12Q   1177\n"), 0644))
	}

	require.NoError(t, os.Symlink(filepath.Join(devicesDir, freeVF), filepath.Join(pfDir, "virtfn0")))
	require.NoError(t, os.Symlink(filepath.Join(devicesDir, busyVF), filepath.Join(pfDir, "virtfn1")))

	return root, freeVF, busyVF
}

func newVdevTestPartition() *VgpuPartitionInfo {
	p := newMdevTestPartition()
	p.Framework = vgpuFrameworkVf

	return p
}

func TestCreateVgpuDeviceVdev(t *testing.T) {
	root, freeVF, busyVF := setupFakeVdevHost(t)
	lib := vgpuTestDeviceLib(t, root)

	concrete, err := lib.createVgpuDevice(newVdevTestPartition())
	require.NoError(t, err)

	// The busy VF must have been skipped, the free one programmed.
	assert.Equal(t, freeVF, concrete.VFPCIBusID)

	readBack, err := os.ReadFile(filepath.Join(root, "bus", "pci", "devices", freeVF, "nvidia", vgpuCurrentTypeFile))
	require.NoError(t, err)
	assert.Equal(t, "1177", strings.TrimSpace(string(readBack)))

	busyReadBack, err := os.ReadFile(filepath.Join(root, "bus", "pci", "devices", busyVF, "nvidia", vgpuCurrentTypeFile))
	require.NoError(t, err)
	assert.Equal(t, "1178", strings.TrimSpace(string(busyReadBack)))
}

// createVgpuDevice must reject an unknown sysfs type ID before writing
// anything (documented consequence of an invalid write: the write fails and
// the VF's current_vgpu_type resets to 0).
func TestCreateVgpuDeviceVdevUncreatableType(t *testing.T) {
	root, freeVF, _ := setupFakeVdevHost(t)
	lib := vgpuTestDeviceLib(t, root)

	partition := newVdevTestPartition()
	partition.Profile.ProfileID = 9999

	_, err := lib.createVgpuDevice(partition)
	require.ErrorContains(t, err, "no free VF")

	current, err := os.ReadFile(filepath.Join(root, "bus", "pci", "devices", freeVF, "nvidia", vgpuCurrentTypeFile))
	require.NoError(t, err)
	assert.Equal(t, "0", strings.TrimSpace(string(current)), "uncreatable type must not have been programmed")
}

func TestDeleteVgpuDeviceVdev(t *testing.T) {
	root, _, _ := setupFakeVdevHost(t)
	lib := vgpuTestDeviceLib(t, root)

	concrete, err := lib.createVgpuDevice(newVdevTestPartition())
	require.NoError(t, err)

	require.NoError(t, lib.deleteVgpuDevice(concrete))

	readBack, err := os.ReadFile(filepath.Join(root, "bus", "pci", "devices", concrete.VFPCIBusID, "nvidia", vgpuCurrentTypeFile))
	require.NoError(t, err)
	assert.Equal(t, "0", strings.TrimSpace(string(readBack)))

	// Idempotent.
	require.NoError(t, lib.deleteVgpuDevice(concrete))
}

func TestCreateVgpuDeviceVdevNoVFs(t *testing.T) {
	root, _, _ := setupFakeVdevHost(t)
	lib := vgpuTestDeviceLib(t, root)

	require.NoError(t, os.WriteFile(
		filepath.Join(root, "bus", "pci", "devices", vgpuTestPCIBusID, "sriov_numvfs"),
		[]byte("0"), 0644))

	_, err := lib.createVgpuDevice(newVdevTestPartition())
	require.ErrorContains(t, err, "no SR-IOV VFs enabled")
}

func newVgpuLifecycleTestState(t *testing.T, sysfsRoot string) *DeviceState {
	t.Helper()
	state := newCleanupTestDeviceState(t, &Checkpoint{V3: &CheckpointV3{NodeBootID: "boot-vgpu-test"}})
	state.nvdevlib = vgpuTestDeviceLib(t, sysfsRoot)
	state.config = &Config{flags: &Flags{kubeletPluginsDirectoryPath: t.TempDir()}}
	return state
}

func TestUnprepareVgpuAfterGateDisabled(t *testing.T) {
	for _, framework := range []string{vgpuFrameworkMdev, vgpuFrameworkVf} {
		for _, failDelete := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/failDelete=%t", framework, failDelete), func(t *testing.T) {
				setVgpuSupport(t, true)
				setVfioTestFeatureGate(t, featuregates.PassthroughSupport, false)
				setVfioTestFeatureGate(t, featuregates.MPSSupport, false)
				setVfioTestFeatureGate(t, featuregates.TimeSlicingSettings, false)
				partition := newMdevTestPartition()
				var root, busyVF string
				if framework == vgpuFrameworkMdev {
					root = setupFakeMdevHost(t, "4")
				} else {
					root, _, busyVF = setupFakeVdevHost(t)
					partition = newVdevTestPartition()
				}
				state := newVgpuLifecycleTestState(t, root)
				state.cdi = &CDIHandler{cdiRoot: t.TempDir()}
				state.localIPCManager = NewLocalIPCManager(t.TempDir(), nil)
				concrete, err := state.prepareVgpuDevice(partition)
				require.NoError(t, err)
				ctx := t.Context()
				const uid = "claim-vgpu"
				ref := kubeletplugin.NamespacedObject{UID: uid}
				require.NoError(t, state.updateDeviceCheckpoint(ctx, func(cp *Checkpoint) {
					cp.V3.PreparedClaims[uid] = PreparedClaim{
						CheckpointState: ClaimCheckpointStatePrepareCompleted,
						PreparedDevices: PreparedDevices{{Devices: PreparedDeviceList{{Vgpu: &PreparedVgpuDevice{
							Concrete: concrete, Device: &CheckpointedDevice{DeviceName: partition.CanonicalName()},
						}}}}},
					}
				}))
				setVgpuSupport(t, false)
				if failDelete {
					write := vgpuWriteFile
					t.Cleanup(func() { vgpuWriteFile = write })
					vgpuWriteFile = func(path string, data []byte, perm os.FileMode) error {
						if strings.HasSuffix(path, "/remove") || (strings.HasSuffix(path, "/"+vgpuCurrentTypeFile) && string(data) == "0") {
							return fmt.Errorf("injected deletion failure")
						}
						return write(path, data, perm)
					}
					_, err = state.Unprepare(ctx, ref)
					require.ErrorContains(t, err, "injected deletion failure")
					cp, err := state.getDeviceCheckpoint(ctx)
					require.NoError(t, err)
					require.Contains(t, cp.V3.PreparedClaims, uid, "failed teardown must remain retryable")
					vgpuWriteFile = write
				}
				_, err = state.Unprepare(ctx, ref)
				require.NoError(t, err)
				cp, err := state.getDeviceCheckpoint(ctx)
				require.NoError(t, err)
				require.NotContains(t, cp.V3.PreparedClaims, uid)
				if framework == vgpuFrameworkMdev {
					require.NoDirExists(t, sysfsMdevDeviceDir(root, concrete.MdevUUID))
				} else {
					value, err := readTrimmed(filepath.Join(vgpuVFNVidiaDir(root, concrete.VFPCIBusID), vgpuCurrentTypeFile))
					require.NoError(t, err)
					require.Equal(t, "0", value)
					value, err = readTrimmed(filepath.Join(vgpuVFNVidiaDir(root, busyVF), vgpuCurrentTypeFile))
					require.NoError(t, err)
					require.Equal(t, "1178", value, "cleanup must leave unrelated VFs untouched")
				}
				_, err = state.Unprepare(ctx, ref)
				require.NoError(t, err, "repeated Unprepare must be idempotent")
			})
		}
	}
}

func TestPrepareUnprepareVgpuDevice(t *testing.T) {
	root := setupFakeMdevHost(t, "4")
	state := newVgpuLifecycleTestState(t, root)

	concrete, err := state.prepareVgpuDevice(newMdevTestPartition())
	require.NoError(t, err)
	require.DirExists(t, filepath.Join(root, "bus", "mdev", "devices", concrete.MdevUUID))

	devices := PreparedDeviceList{{
		Vgpu: &PreparedVgpuDevice{
			Concrete: concrete,
			Device:   &CheckpointedDevice{DeviceName: "vgpu-gpu-0-12q-0"},
		},
	}}
	require.NoError(t, state.unprepareVgpuDevices(devices))

	require.NoDirExists(t, filepath.Join(root, "bus", "mdev", "devices", concrete.MdevUUID))
}

// Unprepare is retried by the kubelet, so deleting an already-deleted
// concrete device must stay a no-op rather than an error.
func TestUnprepareVgpuDeviceIsIdempotent(t *testing.T) {
	root := setupFakeMdevHost(t, "4")
	state := newVgpuLifecycleTestState(t, root)

	concrete, err := state.prepareVgpuDevice(newMdevTestPartition())
	require.NoError(t, err)

	devices := PreparedDeviceList{{
		Vgpu: &PreparedVgpuDevice{
			Concrete: concrete,
			Device:   &CheckpointedDevice{DeviceName: "vgpu-gpu-0-12q-0"},
		},
	}}
	require.NoError(t, state.unprepareVgpuDevices(devices))
	require.NoError(t, state.unprepareVgpuDevices(devices))
}

// TestPrepareVgpuDeviceClaimWithoutConfig exercises the full prepareDevices
// path for a vGPU claim. vGPU partitions accept no opaque config, so they
// are not part of the config-keyed grouping and must still end up in a
// group of their own — one that carries the base container edits for VM
// consumers.
func TestPrepareVgpuDeviceClaimWithoutConfig(t *testing.T) {
	setVgpuSupport(t, true)

	root := setupFakeMdevHost(t, "4")
	state := newVgpuLifecycleTestState(t, root)

	state.cdi = &CDIHandler{}

	partition := newMdevTestPartition()
	state.perGPUAllocatable = &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
		vgpuTestPCIBusID: {partition.CanonicalName(): {Vgpu: partition}},
	}}

	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: "uid-vgpu-1", Namespace: "default", Name: "claim-vgpu"},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{{
						Driver: DriverName, Pool: "pool", Device: partition.CanonicalName(), Request: "r0",
					}},
				},
			},
		},
	}

	_, ctx := ktesting.NewTestContext(t)
	prepared, err := state.prepareDevices(ctx, claim, &Checkpoint{V3: &CheckpointV3{}})
	require.NoError(t, err)

	devs := prepared.GetDevices()
	require.Len(t, devs, 1)
	require.Equal(t, partition.CanonicalName(), devs[0].DeviceName)

	require.Len(t, prepared, 1)
	require.Nil(t, prepared[0].ConfigState.Config, "vGPU partitions take no opaque config")
	require.NotNil(t, prepared[0].ConfigState.containerEdits, "vGPU group must carry the base container edits")

	preparedGroupVgpu := prepared[0].Devices[0].Vgpu
	require.NotNil(t, preparedGroupVgpu)
	require.NotEmpty(t, preparedGroupVgpu.Concrete.MdevUUID)
	require.DirExists(t, filepath.Join(root, "bus", "mdev", "devices", preparedGroupVgpu.Concrete.MdevUUID))
}

func TestVgpuConcreteID(t *testing.T) {
	mdev := &VgpuConcrete{Framework: vgpuFrameworkMdev, MdevUUID: "uuid-1"}
	assert.Equal(t, "uuid-1", mdev.id())

	vdev := &VgpuConcrete{Framework: vgpuFrameworkVf, VFPCIBusID: "0000:41:01.0"}
	assert.Equal(t, "0000:41:01.0", vdev.id())
}

func TestVgpuMetadataAttributes(t *testing.T) {
	partition := newMdevTestPartition()
	concrete := &VgpuConcrete{Framework: vgpuFrameworkMdev, MdevUUID: "uuid-x", ProfileID: vgpuTestTypeID, Profile: "NVIDIA L40S-12Q"}

	attrs := vgpuMetadataAttributes(partition, concrete)
	require.Equal(t, "vgpu", *attrs["type"].StringValue)
	require.Equal(t, "NVIDIA L40S-12Q", *attrs["profile"].StringValue)
	require.Equal(t, "uuid-x", *attrs["mdevUUID"].StringValue)
	require.NotContains(t, attrs, "vfPCIBusID")

	concrete = &VgpuConcrete{Framework: vgpuFrameworkVf, VFPCIBusID: "0000:41:01.3"}
	attrs = vgpuMetadataAttributes(partition, concrete)
	// KubeVirt expects `pciBusID` (the VF's address) for the vdev framework.
	require.Equal(t, "0000:41:01.3", *attrs["pciBusID"].StringValue)
	require.NotContains(t, attrs, "mdevUUID")
}

func TestPreparedVgpuCheckpointRoundtrip(t *testing.T) {
	status := resourceapi.ResourceClaimStatus{
		ReservedFor: []resourceapi.ResourceClaimConsumerReference{
			{Resource: "pods", Name: "pod-1", UID: "pod-uid-1"},
		},
	}
	devices := PreparedDevices{
		{
			Devices: PreparedDeviceList{{
				Gpu: &PreparedGpu{
					Info: &GpuLiveTuple{UUID: "GPU-0"},
					Device: &CheckpointedDevice{
						Requests: []string{"req0"}, PoolName: "pool0", DeviceName: "gpu-0", CDIDeviceIDs: []string{"cdi0"},
					},
				},
			}},
		},
		{
			Devices: PreparedDeviceList{{
				Vgpu: &PreparedVgpuDevice{
					Concrete: &VgpuConcrete{
						Framework:      vgpuFrameworkMdev,
						ProfileID:      vgpuTestTypeID,
						Profile:        "NVIDIA L40S-12Q",
						ParentPCIBusID: vgpuTestPCIBusID,
						MdevUUID:       "uuid-roundtrip",
					},
					Device: &CheckpointedDevice{DeviceName: "vgpu-gpu-0-12q-0"},
				},
			}},
		},
	}

	state := newVgpuLifecycleTestState(t, "")
	_, ctx := ktesting.NewTestContext(t)

	require.NoError(t, state.updateDeviceCheckpoint(ctx, func(cp *Checkpoint) {
		if cp.V3.PreparedClaims == nil {
			cp.V3.PreparedClaims = PreparedClaimsByUID{}
		}
		cp.V3.PreparedClaims["uid-vgpu"] = PreparedClaim{
			CheckpointState: ClaimCheckpointStatePrepareCompleted,
			Status:          status,
			PreparedDevices: devices,
		}
	}))

	loaded, err := state.getDeviceCheckpoint(ctx)
	require.NoError(t, err)

	pc := loaded.V3.PreparedClaims["uid-vgpu"]
	require.Len(t, pc.PreparedDevices, 2)
	vgpu := pc.PreparedDevices[1].Devices[0].Vgpu
	require.NotNil(t, vgpu)
	require.Equal(t, "uuid-roundtrip", vgpu.Concrete.MdevUUID)
	require.Equal(t, uint32(vgpuTestTypeID), vgpu.Concrete.ProfileID)
}
