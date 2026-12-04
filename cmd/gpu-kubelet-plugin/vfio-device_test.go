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
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvlib/pkg/nvpassthrough"
	"github.com/NVIDIA/go-nvlib/pkg/nvpci"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
)

func TestCheckIommuEnabled(t *testing.T) {
	tests := map[string]struct {
		setup       func(t *testing.T, path string)
		wantEnabled bool
		wantErr     bool
	}{
		"missing iommu groups": {},
		"empty iommu groups": {
			setup: func(t *testing.T, path string) {
				require.NoError(t, os.MkdirAll(path, 0o755))
			},
		},
		"populated iommu groups": {
			setup: func(t *testing.T, path string) {
				require.NoError(t, os.MkdirAll(filepath.Join(path, "0"), 0o755))
			},
			wantEnabled: true,
		},
		"unexpected read error": {
			setup: func(t *testing.T, path string) {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, nil, 0o644))
			},
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			hostRoot := t.TempDir()
			iommuGroupsPath := filepath.Join(hostRoot, kernelIommuGroupPath)
			if tc.setup != nil {
				tc.setup(t, iommuGroupsPath)
			}

			enabled, err := checkIommuEnabled(hostRoot)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantEnabled, enabled)
		})
	}
}

func TestGetVfioModuleName(t *testing.T) {
	tests := map[string]struct {
		vfioDriver string
		want       string
	}{
		"empty name": {},
		"name without separators": {
			vfioDriver: "vfiopci",
			want:       "vfiopci",
		},
		"underscores unchanged": {
			vfioDriver: "nvgrace_gpu_vfio_pci",
			want:       "nvgrace_gpu_vfio_pci",
		},
		"standard vfio driver": {
			vfioDriver: "vfio-pci",
			want:       "vfio_pci",
		},
		"multiple dashes": {
			vfioDriver: "nvgrace-gpu-vfio-pci",
			want:       "nvgrace_gpu_vfio_pci",
		},
		"mixed dashes and underscores": {
			vfioDriver: "nvgrace-gpu-vfio_pci",
			want:       "nvgrace_gpu_vfio_pci",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, getVfioModuleName(tc.vfioDriver))
		})
	}
}

func TestGetDriver(t *testing.T) {
	t.Run("returns empty driver", func(t *testing.T) {
		pciDevicesPath := t.TempDir()
		pciAddress := "0000:00:01.0"
		devicePath := filepath.Join(pciDevicesPath, pciAddress)
		require.NoError(t, os.MkdirAll(devicePath, 0o755))

		driver, err := getDriver(pciDevicesPath, pciAddress)
		require.NoError(t, err)
		require.Empty(t, driver)
	})

	t.Run("returns valid driver", func(t *testing.T) {
		pciDevicesPath := t.TempDir()
		pciDriversPath := t.TempDir()
		pciAddress := "0000:00:01.0"
		devicePath := filepath.Join(pciDevicesPath, pciAddress)
		require.NoError(t, os.MkdirAll(devicePath, 0o755))

		require.NoError(t, os.Symlink(filepath.Join(pciDriversPath, "nvidia"), filepath.Join(devicePath, "driver")))
		driver, err := getDriver(pciDevicesPath, pciAddress)
		require.NoError(t, err)
		require.Equal(t, "nvidia", driver)
	})
}

type healthTestPCITransition struct {
	nvpassthrough.Interface
	driverLink   string
	nvml         *vfioHealthTestNVML
	beforeUnbind func()
}

func (p healthTestPCITransition) Unbind(string) error {
	if p.nvml.initialized {
		return errors.New("unbind must not run with the NVML session open")
	}
	if p.beforeUnbind != nil {
		p.beforeUnbind()
	}
	return os.Remove(p.driverLink)
}

func (p healthTestPCITransition) BindToDriver(_ string, driver string) error {
	if p.nvml.initialized {
		return errors.New("bind must not run with the NVML session open")
	}
	return os.Symlink(driver, p.driverLink)
}

func TestVfioDriverSwitchStaysInflightAfterCancellation(t *testing.T) {
	const busID, vfioDriver = "0000:01:00.0", "vfio-pci"
	dir := t.TempDir()
	driverLink := filepath.Join(dir, "devices", busID, "driver")
	require.NoError(t, os.MkdirAll(filepath.Dir(driverLink), 0o755))
	require.NoError(t, os.Symlink(nvidiaDriver, driverLink))
	unbinding, unblock := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	defer release()
	gpu := &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-test", pciBusID: busID}}
	vfio := &AllocatableDevice{Vfio: &VfioDeviceInfo{PciBusID: busID, parent: gpu.Gpu}}
	nvml := &vfioHealthTestNVML{devices: map[string]*vfioHealthTestDevice{busID: {uuid: gpu.Gpu.UUID}}}
	lib := &deviceLib{nvmllib: nvml, nvpasst: healthTestPCITransition{
		driverLink: driverLink,
		nvml:       nvml,
		beforeUnbind: func() {
			close(unbinding)
			<-unblock
		},
	}}
	vm := NewVfioPciManager(dir, dir, lib, true)
	vm.pciSysfsPath = dir
	state := &DeviceState{
		nvdevlib:       lib,
		vfioPciManager: vm,
		perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
			busID: {gpu.CanonicalName(): gpu, vfio.CanonicalName(): vfio},
		}},
	}
	monitor, err := newNvmlDeviceHealthMonitor(&Config{flags: &Flags{}}, state)
	require.NoError(t, err)
	t.Cleanup(monitor.Stop)
	require.NoError(t, monitor.RegisterEvents())
	vm.healthMonitor = monitor

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-unbinding:
			cancel()
		case <-ctx.Done():
		}
	}()

	err = vm.withHealthTransition(busID, vfioDriver, func() error {
		return vm.switchDriver(ctx, busID, vfioDriver, time.Second)
	})
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, vm.isDriverSwitchInflight(busID))
	driver, err := vm.getDriver(busID)
	require.NoError(t, err)
	require.Equal(t, nvidiaDriver, driver, "sysfs still reports the old binding while the kernel is blocked")
	require.False(t, nvml.initialized, "the monitor must not attach to a GPU whose switch might still complete")
	require.Nil(t, state.perGPUAllocatable.GetAllocatableDevice(gpu.CanonicalName()))
	require.Same(t, vfio, state.perGPUAllocatable.GetAllocatableDevice(vfio.CanonicalName()), "rollback still needs the VFIO device")
	require.ErrorContains(t, vm.switchDriver(context.Background(), busID, nvidiaDriver, time.Second), "inflight")
	release()
	require.Eventually(t, func() bool { return !vm.isDriverSwitchInflight(busID) }, time.Second, time.Millisecond)
	driver, err = vm.getDriver(busID)
	require.NoError(t, err)
	require.Equal(t, vfioDriver, driver, "cancelling the request did not cancel the kernel operation")
}

func TestVfioPciManagerDetachesHealthMonitorBeforeCheckingForOpenHandles(t *testing.T) {
	const busID, vfioDriver = "0000:01:00.0", "vfio-pci"
	gpu := &GpuInfo{UUID: "GPU-test", pciBusID: busID}
	allocatable := &AllocatableDevice{Gpu: gpu}
	vfio := &AllocatableDevice{Vfio: &VfioDeviceInfo{PciBusID: busID, parent: gpu, vfioModule: "vfio_pci"}}
	dir := t.TempDir()
	closed := filepath.Join(dir, "nvml-closed")
	driverLink := filepath.Join(dir, "devices", busID, "driver")
	require.NoError(t, os.MkdirAll(filepath.Dir(driverLink), 0o755))
	require.NoError(t, os.Symlink(nvidiaDriver, driverLink))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "drivers", vfioDriver), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, sysModulePath, vfio.Vfio.vfioModule), 0o755))

	// Stand in for `chroot ... fuser` and only report a free GPU after
	// the real Configure path has released the monitor's NVML session.
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$2\" = fuser ] && [ -f %q ]; then exit 1; fi\nexit 2\n", closed)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "chroot"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	lib := &vfioHealthTestNVML{
		devices:    map[string]*vfioHealthTestDevice{busID: {uuid: gpu.UUID}},
		onShutdown: func() { require.NoError(t, os.WriteFile(closed, nil, 0o600)) },
	}
	nvdevlib := &deviceLib{
		hostRoot: dir,
		nvmllib:  lib,
		nvpasst:  healthTestPCITransition{driverLink: driverLink, nvml: lib},
		nvpci: &nvpci.InterfaceMock{
			GetGPUByPciBusIDFunc: func(string) (*nvpci.NvidiaPCIDevice, error) {
				return &nvpci.NvidiaPCIDevice{}, nil
			},
		},
	}
	vm := NewVfioPciManager(dir, dir, nvdevlib, true)
	vm.pciSysfsPath = dir
	state := &DeviceState{
		vfioPciManager: vm,
		nvdevlib:       nvdevlib,
		perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
			busID: {allocatable.CanonicalName(): allocatable, vfio.CanonicalName(): vfio},
		}},
	}
	monitor, err := newNvmlDeviceHealthMonitor(&Config{flags: &Flags{}}, state)
	require.NoError(t, err)
	t.Cleanup(monitor.Stop)
	require.NoError(t, monitor.RegisterEvents())
	vm.healthMonitor = monitor
	firstSet := lib.eventSet
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, monitor.Start(ctx))

	require.NoError(t, vm.Configure(ctx, nil, vfio.Vfio))
	gotDriver, err := vm.getDriver(busID)
	require.NoError(t, err)
	require.Equal(t, vfioDriver, gotDriver)
	require.True(t, firstSet.freed)
	require.False(t, lib.initialized, "there are no NVIDIA GPUs left to monitor")
	require.Equal(t, []resourceapi.DeviceTaint{{Key: TaintKeyUnmonitored, Effect: resourceapi.DeviceTaintEffectNone}}, vfio.Taints())
	require.Len(t, monitor.monitoringChanged, 1)
	require.Nil(t, state.perGPUAllocatable.GetAllocatableDevice(allocatable.CanonicalName()),
		"health publication must not advertise the NVIDIA sibling after a VFIO bind")
	require.Same(t, vfio, state.perGPUAllocatable.GetAllocatableDevice(vfio.CanonicalName()))

	require.NoError(t, vm.Unconfigure(ctx, vfio.Vfio))
	gotDriver, err = vm.getDriver(busID)
	require.NoError(t, err)
	require.Equal(t, nvidiaDriver, gotDriver)
	require.True(t, lib.initialized)
	require.NotSame(t, firstSet, lib.eventSet)
	require.Empty(t, vfio.Taints())
}

func TestTryChangeDriverWithTimeout(t *testing.T) {
	vm := &VfioPciManager{
		nvidiaEnabled: true,
	}

	t.Run("returns success", func(t *testing.T) {
		err := vm.tryChangeDriverWithTimeout(context.Background(), time.Second, func() error {
			return nil
		})
		require.NoError(t, err)
	})

	t.Run("returns error", func(t *testing.T) {
		expected := errors.New("work function failed")
		err := vm.tryChangeDriverWithTimeout(context.Background(), time.Second, func() error {
			return expected
		})
		require.ErrorIs(t, err, expected)
	})

	t.Run("returns on timeout", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		finished := make(chan struct{})

		err := vm.tryChangeDriverWithTimeout(context.Background(), 10*time.Millisecond, func() error {
			close(started)
			defer close(finished)
			<-release
			return nil
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		requireClosed(t, started)

		close(release)
		requireEventuallyClosed(t, finished)
	})

	t.Run("returns on caller cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		release := make(chan struct{})
		finished := make(chan struct{})

		go func() {
			<-started
			cancel()
		}()

		err := vm.tryChangeDriverWithTimeout(ctx, time.Second, func() error {
			close(started)
			defer close(finished)
			<-release
			return nil
		})
		require.ErrorIs(t, err, context.Canceled)

		close(release)
		requireEventuallyClosed(t, finished)
	})
}

func requireClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	default:
		t.Fatal("expected channel to be closed")
	}
}

func requireEventuallyClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for channel to close")
	}
}
