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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	nvcdspec "github.com/NVIDIA/nvidia-container-toolkit/pkg/nvcdi/spec"
	resourceapi "k8s.io/api/resource/v1"
	utilcache "k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/utils/ptr"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	"sigs.k8s.io/dra-driver-nvidia-gpu/internal/common"
)

type fakeNVCDI struct {
	getCommonEdits  func() (*cdiapi.ContainerEdits, error)
	getDeviceSpecs  func(...string) ([]cdispec.Device, error)
	commonEditCalls int
	deviceSpecCalls int
}

func (f *fakeNVCDI) GetSpec(...string) (nvcdspec.Interface, error) {
	return nil, nil
}

func (f *fakeNVCDI) GetCommonEdits() (*cdiapi.ContainerEdits, error) {
	f.commonEditCalls++
	return f.getCommonEdits()
}

func (f *fakeNVCDI) GetDeviceSpecsByID(ids ...string) ([]cdispec.Device, error) {
	f.deviceSpecCalls++
	return f.getDeviceSpecs(ids...)
}

func (f *fakeNVCDI) GetAllDeviceSpecs() ([]cdispec.Device, error) {
	return f.GetDeviceSpecsByID("all")
}

func containerEdits(paths ...string) *cdiapi.ContainerEdits {
	var nodes []*cdispec.DeviceNode
	for _, path := range paths {
		nodes = append(nodes, &cdispec.DeviceNode{Path: path})
	}
	return &cdiapi.ContainerEdits{
		ContainerEdits: &cdispec.ContainerEdits{DeviceNodes: nodes},
	}
}

func deviceSpecs(paths ...string) []cdispec.Device {
	return []cdispec.Device{{
		Name:           "gpu",
		ContainerEdits: *containerEdits(paths...).ContainerEdits,
	}}
}

func TestRequiresNVIDIADeviceNodes(t *testing.T) {
	testCases := map[string]struct {
		devices  PreparedDevices
		required bool
	}{
		"no devices": {},
		"GPU": {
			devices: PreparedDevices{
				{Devices: PreparedDeviceList{
					{Gpu: &PreparedGpu{}},
				}},
			},
			required: true,
		},
		"MIG": {
			devices: PreparedDevices{
				{Devices: PreparedDeviceList{
					{Mig: &PreparedMigDevice{}},
				}},
			},
			required: true,
		},
		"VFIO": {
			devices: PreparedDevices{
				{Devices: PreparedDeviceList{
					{Vfio: &PreparedVfioDevice{}},
				}},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.required, requiresNVIDIADeviceNodes(tc.devices))
		})
	}
}

func TestValidateClaimCDIDeviceNodes(t *testing.T) {
	devices := AllocatableDevices{
		"gpu-0": {
			Gpu: &GpuInfo{UUID: "GPU-0", minor: 0},
		},
		"mig-static": {
			MigStatic: &MigDeviceInfo{ParentUUID: "GPU-1", ParentMinor: 1},
		},
		"mig-dynamic": {
			MigDynamic: &MigSpec{Parent: &GpuInfo{UUID: "GPU-2", minor: 2}},
		},
		"vfio-0": {
			Vfio: &VfioDeviceInfo{},
		},
	}
	testCases := []struct {
		name             string
		deviceName       DeviceName
		expectedCDICalls int
	}{
		{name: "GPU", deviceName: "gpu-0", expectedCDICalls: 1},
		{name: "static MIG", deviceName: "mig-static", expectedCDICalls: 1},
		{name: "dynamic MIG", deviceName: "mig-dynamic", expectedCDICalls: 1},
		{name: "VFIO", deviceName: "vfio-0"},
		// The admin device does not need the host device nodes.
		{name: "admin device", deviceName: AdminDeviceName},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeNVCDI{
				getCommonEdits: func() (*cdiapi.ContainerEdits, error) {
					return containerEdits("/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools"), nil
				},
				getDeviceSpecs: func(...string) ([]cdispec.Device, error) {
					return deviceSpecs("/dev/nvidia0"), nil
				},
			}
			state := &DeviceState{
				cdi: &CDIHandler{
					nvcdiClaim: fake,
					specCache:  utilcache.NewExpiring(),
				},
				perGPUAllocatable: &PerGPUAllocatableDevices{
					allocatablesMap: map[PCIBusID]AllocatableDevices{"pci": devices},
				},
			}
			claim := &resourceapi.ResourceClaim{
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{{
								Driver: DriverName,
								Device: tc.deviceName,
							}},
						},
					},
				},
			}

			require.NoError(t, state.validateClaimCDIDeviceNodes(claim))
			require.Equal(t, tc.expectedCDICalls, fake.commonEditCalls)
			require.Equal(t, tc.expectedCDICalls, fake.deviceSpecCalls)
		})
	}
}

func TestValidateCommonDeviceNodes(t *testing.T) {
	required := []string{"/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools"}
	require.NoError(t, validateCommonDeviceNodes(containerEdits(required...)))
	require.Error(t, validateCommonDeviceNodes(nil))

	testCases := map[string]string{
		"missing control node":   "/dev/nvidiactl",
		"missing UVM node":       "/dev/nvidia-uvm",
		"missing UVM tools node": "/dev/nvidia-uvm-tools",
	}
	for name, missing := range testCases {
		t.Run(name, func(t *testing.T) {
			var paths []string
			for _, path := range required {
				if path != missing {
					paths = append(paths, path)
				}
			}
			require.ErrorContains(t, validateCommonDeviceNodes(containerEdits(paths...)), missing)
		})
	}

	wrongRoot := append([]string(nil), required...)
	wrongRoot[0] = "/tmp/nvidiactl"
	require.ErrorContains(t, validateCommonDeviceNodes(containerEdits(wrongRoot...)), "/dev/nvidiactl")
}

func TestGetCommonEditsCachedRejectsIncompleteEdits(t *testing.T) {
	fake := &fakeNVCDI{
		getCommonEdits: func() (*cdiapi.ContainerEdits, error) {
			return containerEdits(), nil
		},
	}
	handler := &CDIHandler{
		nvcdiClaim: fake,
		specCache:  utilcache.NewExpiring(),
	}

	_, err := handler.GetCommonEditsCached()
	require.ErrorContains(t, err, "failed to validate NVIDIA CDI common edits")
	_, err = handler.GetCommonEditsCached()
	require.ErrorContains(t, err, "failed to validate NVIDIA CDI common edits")
	require.Equal(t, 2, fake.commonEditCalls, "incomplete common edits must not be cached")
}

func TestGetCommonEditsCachedCachesCompleteEdits(t *testing.T) {
	fake := &fakeNVCDI{
		getCommonEdits: func() (*cdiapi.ContainerEdits, error) {
			return containerEdits("/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools"), nil
		},
	}
	handler := &CDIHandler{
		nvcdiClaim: fake,
		specCache:  utilcache.NewExpiring(),
	}

	_, err := handler.GetCommonEditsCached()
	require.NoError(t, err)
	_, err = handler.GetCommonEditsCached()
	require.NoError(t, err)
	require.Equal(t, 1, fake.commonEditCalls)
}

func TestGetDeviceSpecsByUUIDCached(t *testing.T) {
	t.Run("complete specs are cached", func(t *testing.T) {
		fake := &fakeNVCDI{
			getDeviceSpecs: func(...string) ([]cdispec.Device, error) {
				return deviceSpecs("/dev/nvidia0"), nil
			},
		}
		handler := &CDIHandler{
			nvcdiClaim: fake,
			specCache:  utilcache.NewExpiring(),
		}

		_, err := handler.GetDeviceSpecsByUUIDCached("GPU-0")
		require.NoError(t, err)
		_, err = handler.GetDeviceSpecsByUUIDCached("GPU-0")
		require.NoError(t, err)
		require.Equal(t, 1, fake.deviceSpecCalls)
	})

	t.Run("incomplete specs are rejected and not cached", func(t *testing.T) {
		testCases := map[string]string{
			"missing":           "",
			"wrong root":        "/tmp/nvidia0",
			"control node":      "/dev/nvidiactl",
			"missing minor":     "/dev/nvidia",
			"negative minor":    "/dev/nvidia-1",
			"leading zero":      "/dev/nvidia01",
			"double zero":       "/dev/nvidia00",
			"three-digit minor": "/dev/nvidia100",
			"MIG capability":    "/dev/nvidia-caps/nvidia-cap30",
		}
		for name, path := range testCases {
			t.Run(name, func(t *testing.T) {
				fake := &fakeNVCDI{
					getDeviceSpecs: func(...string) ([]cdispec.Device, error) {
						return deviceSpecs(path), nil
					},
				}
				handler := &CDIHandler{
					nvcdiClaim: fake,
					specCache:  utilcache.NewExpiring(),
				}

				_, err := handler.GetDeviceSpecsByUUIDCached("GPU-0")
				require.ErrorContains(t, err, "failed to validate NVIDIA CDI device spec")
				_, err = handler.GetDeviceSpecsByUUIDCached("GPU-0")
				require.ErrorContains(t, err, "failed to validate NVIDIA CDI device spec")
				require.Equal(t, 2, fake.deviceSpecCalls, "incomplete device specs must not be cached")
			})
		}
	})
}

func TestCreateClaimSpecFileRejectsMismatchedGPUDeviceMinor(t *testing.T) {
	fake := &fakeNVCDI{
		getCommonEdits: func() (*cdiapi.ContainerEdits, error) {
			return containerEdits("/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools"), nil
		},
		getDeviceSpecs: func(...string) ([]cdispec.Device, error) {
			return deviceSpecs("/dev/nvidia1"), nil
		},
	}
	handler := &CDIHandler{
		nvcdiClaim: fake,
		specCache:  utilcache.NewExpiring(),
		cdiRoot:    t.TempDir(),
	}
	preparedDevices := PreparedDevices{{
		Devices: PreparedDeviceList{{
			Gpu: &PreparedGpu{
				Info: &GpuLiveTuple{UUID: "GPU-0", Minor: ptr.To(0)},
				Device: &CheckpointedDevice{
					DeviceName: "gpu-0",
				},
			},
		}},
	}}

	err := handler.CreateClaimSpecFile("claim", preparedDevices, nil, nil)
	require.ErrorContains(t, err, "expected device node /dev/nvidia0")
	require.Equal(t, 2, fake.deviceSpecCalls)
}

func TestCreateClaimSpecFileMergesClaimContainerEdits(t *testing.T) {
	fake := &fakeNVCDI{
		getCommonEdits: func() (*cdiapi.ContainerEdits, error) {
			return containerEdits("/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools"), nil
		},
		getDeviceSpecs: func(...string) ([]cdispec.Device, error) {
			return deviceSpecs("/dev/nvidia0"), nil
		},
	}
	cdiRoot := t.TempDir()
	handler := &CDIHandler{
		nvcdiClaim: fake,
		specCache:  utilcache.NewExpiring(),
		cdiRoot:    cdiRoot,
	}
	preparedDevices := PreparedDevices{{
		Devices: PreparedDeviceList{{
			Gpu: &PreparedGpu{
				Info: &GpuLiveTuple{UUID: "GPU-0", Minor: ptr.To(0)},
				Device: &CheckpointedDevice{
					DeviceName: "gpu-0",
				},
			},
		}},
	}}
	ipcInfo := &LocalIPCInfo{HostPath: t.TempDir(), ContainerPath: localIPCContainerPath}

	err := handler.CreateClaimSpecFile("claim", preparedDevices, ipcInfo.GetCDIContainerEdits(), nil)
	require.NoError(t, err)

	specName := cdiapi.GenerateTransientSpecName(cdiVendor, cdiClaimClass, "claim")
	spec, err := cdiapi.ReadSpec(filepath.Join(cdiRoot, specName+".yaml"), 0)
	require.NoError(t, err)
	edits := spec.ContainerEdits
	require.Contains(t, edits.Env, "NVIDIA_DRA_LOCAL_IPC_DIR="+localIPCContainerPath)
	require.Len(t, edits.Mounts, 1)
	require.Equal(t, ipcInfo.HostPath, edits.Mounts[0].HostPath)
	require.Equal(t, localIPCContainerPath, edits.Mounts[0].ContainerPath)
	// Claim edits are appended to, not substituted for, the common NVIDIA edits.
	require.Len(t, edits.DeviceNodes, 3)
}

func TestCreateClaimSpecFileRejectsMissingGpuDeviceMinor(t *testing.T) {
	fake := &fakeNVCDI{
		getCommonEdits: func() (*cdiapi.ContainerEdits, error) {
			return containerEdits("/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools"), nil
		},
		getDeviceSpecs: func(...string) ([]cdispec.Device, error) {
			return deviceSpecs("/dev/nvidia1"), nil
		},
	}
	handler := &CDIHandler{
		nvcdiClaim: fake,
		specCache:  utilcache.NewExpiring(),
		cdiRoot:    t.TempDir(),
	}
	preparedDevices := PreparedDevices{{
		Devices: PreparedDeviceList{{
			Gpu: &PreparedGpu{
				Info: &GpuLiveTuple{UUID: "GPU-0", Minor: nil},
				Device: &CheckpointedDevice{
					DeviceName: "gpu-0",
				},
			},
		}},
	}}

	err := handler.CreateClaimSpecFile("claim", preparedDevices, nil, nil)
	require.ErrorContains(t, err, "minor cannot be unset for prepared device \"gpu-0\"")
	require.Equal(t, 0, fake.deviceSpecCalls)
}

func TestGetDeviceSpecsByUUIDAndMinorRefreshesStaleCache(t *testing.T) {
	devicePath := "/dev/nvidia0"
	fake := &fakeNVCDI{
		getDeviceSpecs: func(...string) ([]cdispec.Device, error) {
			return deviceSpecs(devicePath), nil
		},
	}
	handler := &CDIHandler{
		nvcdiClaim: fake,
		specCache:  utilcache.NewExpiring(),
	}

	_, err := handler.GetDeviceSpecsByUUIDCached("GPU-0")
	require.NoError(t, err)

	devicePath = "/dev/nvidia1"
	specs, err := handler.getDeviceSpecsByUUIDAndMinor("GPU-0", 1)
	require.NoError(t, err)
	require.Equal(t, "/dev/nvidia1", specs[0].ContainerEdits.DeviceNodes[0].Path)
	require.Equal(t, 2, fake.deviceSpecCalls)
}

func TestInvalidateDeviceSpec(t *testing.T) {
	devicePath := "/dev/nvidia0"
	fake := &fakeNVCDI{
		getDeviceSpecs: func(...string) ([]cdispec.Device, error) {
			return deviceSpecs(devicePath), nil
		},
	}
	handler := &CDIHandler{
		nvcdiClaim: fake,
		specCache:  utilcache.NewExpiring(),
	}

	specs, err := handler.GetDeviceSpecsByUUIDCached("GPU-0")
	require.NoError(t, err)
	require.Equal(t, "/dev/nvidia0", specs[0].ContainerEdits.DeviceNodes[0].Path)

	devicePath = "/dev/nvidia1"
	handler.InvalidateDeviceSpec("GPU-0")

	specs, err = handler.GetDeviceSpecsByUUIDCached("GPU-0")
	require.NoError(t, err)
	require.Equal(t, "/dev/nvidia1", specs[0].ContainerEdits.DeviceNodes[0].Path)
	require.Equal(t, 2, fake.deviceSpecCalls)
}

// Regression test: on a mock NVML node the MIG capability tree is staged away
// from /proc, and preparing a MIG device must read it from ALT_PROC_DRIVER_PATH.
func TestGetDevNodesForMigDeviceReadsAltProcDriverPath(t *testing.T) {
	procDevices := filepath.Join(t.TempDir(), "proc-devices")
	require.NoError(t, os.WriteFile(procDevices,
		[]byte("Character devices:\n195 nvidia-frontend\n236 nvidia-caps\n\nBlock devices:\n  8 sd\n"), 0o644))
	common.ConfigureProcDevicesPath(procDevices)
	t.Cleanup(common.ResetProcDevicesPath)

	procDriver := filepath.Join(t.TempDir(), "proc", "driver")
	giDir := filepath.Join(procDriver, "nvidia/capabilities/gpu2/mig/gi5")
	require.NoError(t, os.MkdirAll(filepath.Join(giDir, "ci0"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(giDir, "access"),
		[]byte("DeviceFileMinor: 35\nDeviceFileMode: 292\nDeviceFileModify: 1\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(giDir, "ci0", "access"),
		[]byte("DeviceFileMinor: 36\nDeviceFileMode: 292\nDeviceFileModify: 1\n"), 0o644))
	common.ConfigureProcDriverPath(procDriver)
	t.Cleanup(common.ResetProcDriverPath)

	handler := &CDIHandler{}
	nodes, err := handler.GetDevNodesForMigDevice(&MigLiveTuple{ParentMinor: 2, GIID: 5, CIID: 0})
	require.NoError(t, err)
	require.Equal(t, []*cdispec.DeviceNode{
		{Path: "/dev/nvidia-caps/nvidia-cap35", Type: "c", FileMode: ptr.To(os.FileMode(292)), Major: 236, Minor: 35},
		{Path: "/dev/nvidia-caps/nvidia-cap36", Type: "c", FileMode: ptr.To(os.FileMode(292)), Major: 236, Minor: 36},
	}, nodes)
}

func TestCDICacheReturnsIsolatedDeepCopies(t *testing.T) {
	newTestHandler := func(t *testing.T) (*CDIHandler, *fakeNVCDI) {
		t.Helper()
		fake := &fakeNVCDI{
			getCommonEdits: func() (*cdiapi.ContainerEdits, error) {
				return &cdiapi.ContainerEdits{
					ContainerEdits: &cdispec.ContainerEdits{
						Env: []string{"NVIDIA_VISIBLE_DEVICES=void"},
						DeviceNodes: []*cdispec.DeviceNode{
							{Path: "/dev/nvidiactl", HostPath: "/driver-root/dev/nvidiactl", FileMode: ptr.To(os.FileMode(0o666))},
							{Path: "/dev/nvidia-uvm", HostPath: "/driver-root/dev/nvidia-uvm"},
							{Path: "/dev/nvidia-uvm-tools", HostPath: "/driver-root/dev/nvidia-uvm-tools"},
						},
						Hooks: []*cdispec.Hook{
							{
								HookName: "createContainer",
								Path:     "/usr/bin/nvidia-cdi-hook",
								Args:     []string{"nvidia-cdi-hook", "create-symlinks"},
								Env:      []string{"HOOK_ENV=orig"},
								Timeout:  ptr.To(30),
							},
						},
						Mounts: []*cdispec.Mount{
							{HostPath: "/driver-root/usr/lib/libcuda.so.1", ContainerPath: "/usr/lib/libcuda.so.1", Options: []string{"ro", "bind"}},
						},
					},
				}, nil
			},
			getDeviceSpecs: func(...string) ([]cdispec.Device, error) {
				return []cdispec.Device{{
					Name:        "gpu",
					Annotations: map[string]string{"owner": "cache"},
					ContainerEdits: cdispec.ContainerEdits{
						DeviceNodes: []*cdispec.DeviceNode{
							{Path: "/dev/nvidia0", HostPath: "/driver-root/dev/nvidia0", FileMode: ptr.To(os.FileMode(0o666))},
						},
						Hooks: []*cdispec.Hook{
							{
								HookName: "createContainer",
								Path:     "/usr/bin/nvidia-cdi-hook",
								Args:     []string{"nvidia-cdi-hook", "chmod"},
								Env:      []string{"DEV_HOOK=orig"},
								Timeout:  ptr.To(15),
							},
						},
						Mounts: []*cdispec.Mount{
							{HostPath: "/driver-root/dev/nvidia0-meta", ContainerPath: "/meta", Options: []string{"ro"}},
						},
					},
				}}, nil
			},
		}
		return &CDIHandler{
			nvcdiClaim:       fake,
			specCache:        utilcache.NewExpiring(),
			cdiRoot:          t.TempDir(),
			driverRoot:       "/driver-root",
			targetDriverRoot: "/run/nvidia/driver",
		}, fake
	}

	commonCases := []struct {
		name   string
		mutate func(*cdiapi.ContainerEdits)
		assert func(*testing.T, *cdiapi.ContainerEdits)
	}{
		{
			name:   "mount_host_path",
			mutate: func(e *cdiapi.ContainerEdits) { e.Mounts[0].HostPath = "/mutated/by/caller" },
			assert: func(t *testing.T, e *cdiapi.ContainerEdits) {
				require.Equal(t, "/driver-root/usr/lib/libcuda.so.1", e.Mounts[0].HostPath)
			},
		},
		{
			name:   "mount_options_slice",
			mutate: func(e *cdiapi.ContainerEdits) { e.Mounts[0].Options[0] = "rw" },
			assert: func(t *testing.T, e *cdiapi.ContainerEdits) {
				require.Equal(t, []string{"ro", "bind"}, e.Mounts[0].Options)
			},
		},
		{
			name: "device_node_fields_and_file_mode_ptr",
			mutate: func(e *cdiapi.ContainerEdits) {
				e.DeviceNodes[0].HostPath = "/mutated/dev"
				*e.DeviceNodes[0].FileMode = 0o600
			},
			assert: func(t *testing.T, e *cdiapi.ContainerEdits) {
				require.Equal(t, "/driver-root/dev/nvidiactl", e.DeviceNodes[0].HostPath)
				require.NotNil(t, e.DeviceNodes[0].FileMode)
				require.Equal(t, os.FileMode(0o666), *e.DeviceNodes[0].FileMode)
			},
		},
		{
			name: "hook_timeout_ptr_and_nested_slices",
			mutate: func(e *cdiapi.ContainerEdits) {
				*e.Hooks[0].Timeout = 999
				e.Hooks[0].Args[1] = "mutated-arg"
				e.Hooks[0].Env[0] = "HOOK_ENV=mutated"
			},
			assert: func(t *testing.T, e *cdiapi.ContainerEdits) {
				require.NotNil(t, e.Hooks[0].Timeout)
				require.Equal(t, 30, *e.Hooks[0].Timeout)
				require.Equal(t, []string{"nvidia-cdi-hook", "create-symlinks"}, e.Hooks[0].Args)
				require.Equal(t, []string{"HOOK_ENV=orig"}, e.Hooks[0].Env)
			},
		},
	}

	for _, tc := range commonCases {
		t.Run("common_edits/"+tc.name, func(t *testing.T) {
			handler, fake := newTestHandler(t)
			first, err := handler.GetCommonEditsCached()
			require.NoError(t, err)
			tc.mutate(first)

			second, err := handler.GetCommonEditsCached()
			require.NoError(t, err)
			tc.assert(t, second)
			require.Equal(t, 1, fake.commonEditCalls)
		})
	}

	deviceCases := []struct {
		name   string
		mutate func([]cdispec.Device)
		assert func(*testing.T, []cdispec.Device)
	}{
		{
			name:   "annotations_map",
			mutate: func(d []cdispec.Device) { d[0].Annotations["owner"] = "mutated" },
			assert: func(t *testing.T, d []cdispec.Device) {
				require.Equal(t, "cache", d[0].Annotations["owner"])
			},
		},
		{
			name: "mount_host_path_and_options",
			mutate: func(d []cdispec.Device) {
				d[0].ContainerEdits.Mounts[0].HostPath = "/mutated/meta"
				d[0].ContainerEdits.Mounts[0].Options[0] = "rw"
			},
			assert: func(t *testing.T, d []cdispec.Device) {
				require.Equal(t, "/driver-root/dev/nvidia0-meta", d[0].ContainerEdits.Mounts[0].HostPath)
				require.Equal(t, []string{"ro"}, d[0].ContainerEdits.Mounts[0].Options)
			},
		},
		{
			name: "device_node_host_path_and_file_mode_ptr",
			mutate: func(d []cdispec.Device) {
				d[0].ContainerEdits.DeviceNodes[0].HostPath = "/mutated/nvidia0"
				*d[0].ContainerEdits.DeviceNodes[0].FileMode = 0o600
			},
			assert: func(t *testing.T, d []cdispec.Device) {
				require.Equal(t, "/driver-root/dev/nvidia0", d[0].ContainerEdits.DeviceNodes[0].HostPath)
				require.NotNil(t, d[0].ContainerEdits.DeviceNodes[0].FileMode)
				require.Equal(t, os.FileMode(0o666), *d[0].ContainerEdits.DeviceNodes[0].FileMode)
			},
		},
		{
			name: "hook_timeout_ptr_and_nested_slices",
			mutate: func(d []cdispec.Device) {
				*d[0].ContainerEdits.Hooks[0].Timeout = 999
				d[0].ContainerEdits.Hooks[0].Args[1] = "mutated-arg"
				d[0].ContainerEdits.Hooks[0].Env[0] = "DEV_HOOK=mutated"
			},
			assert: func(t *testing.T, d []cdispec.Device) {
				require.NotNil(t, d[0].ContainerEdits.Hooks[0].Timeout)
				require.Equal(t, 15, *d[0].ContainerEdits.Hooks[0].Timeout)
				require.Equal(t, []string{"nvidia-cdi-hook", "chmod"}, d[0].ContainerEdits.Hooks[0].Args)
				require.Equal(t, []string{"DEV_HOOK=orig"}, d[0].ContainerEdits.Hooks[0].Env)
			},
		},
	}

	for _, tc := range deviceCases {
		t.Run("device_specs/"+tc.name, func(t *testing.T) {
			handler, fake := newTestHandler(t)
			first, err := handler.GetDeviceSpecsByUUIDCached("GPU-0")
			require.NoError(t, err)
			tc.mutate(first)

			second, err := handler.GetDeviceSpecsByUUIDCached("GPU-0")
			require.NoError(t, err)
			tc.assert(t, second)
			require.Equal(t, 1, fake.deviceSpecCalls)
		})
	}

	t.Run("create_claim_spec_file_transformroot_isolation", func(t *testing.T) {
		handler, fake := newTestHandler(t)
		prepared := PreparedDevices{{
			Devices: PreparedDeviceList{{
				Gpu: &PreparedGpu{
					Info:   &GpuLiveTuple{UUID: "GPU-0", Minor: ptr.To(0)},
					Device: &CheckpointedDevice{DeviceName: "gpu-0"},
				},
			}},
		}}
		require.NoError(t, handler.CreateClaimSpecFile("claim-a", prepared, nil, nil))
		commonAfterWrite, err := handler.GetCommonEditsCached()
		require.NoError(t, err)
		require.Equal(t, "/driver-root/usr/lib/libcuda.so.1", commonAfterWrite.Mounts[0].HostPath,
			"CreateClaimSpecFile/transformroot must not mutate cached commonEdits in place")
		require.Equal(t, 1, fake.commonEditCalls)
		require.Equal(t, 1, fake.deviceSpecCalls)
	})
}
