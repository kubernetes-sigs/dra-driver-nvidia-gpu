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
	"testing/synctest"
	"time"

	"github.com/NVIDIA/go-nvlib/pkg/nvpassthrough"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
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

type bindingTestPassthrough struct {
	nvpassthrough.Interface
	unbind func(string) error
	bind   func(string, string) error
}

func (p bindingTestPassthrough) Unbind(address string) error {
	return p.unbind(address)
}

func (p bindingTestPassthrough) BindToDriver(address, driver string) error {
	return p.bind(address, driver)
}

func TestDriverBindingChangeTracking(t *testing.T) {
	const pciAddress = "0000:00:01.0"
	switchErr := errors.New("driver switch failed")
	for name, tc := range map[string]struct {
		currentDriver string
		unbindErr     error
		removeBinding bool
		bindErr       error
		wantChanged   bool
	}{
		"already on target driver": {currentDriver: nvidiaDriver},
		"bind an unbound GPU":      {wantChanged: true},
		"failed bind":              {bindErr: switchErr},
		"failed unbind":            {currentDriver: "vfio-pci", unbindErr: switchErr},
		"unbind before failed bind": {
			currentDriver: "vfio-pci",
			removeBinding: true,
			bindErr:       switchErr,
			wantChanged:   true,
		},
		"auxiliary unbind fails after GPU unbind": {
			currentDriver: "vfio-pci",
			removeBinding: true,
			unbindErr:     switchErr,
			wantChanged:   true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			devicesPath := t.TempDir()
			devicePath := filepath.Join(devicesPath, pciAddress)
			require.NoError(t, os.Mkdir(devicePath, 0o700))
			driverLink := filepath.Join(devicePath, "driver")
			if tc.currentDriver != "" {
				require.NoError(t, os.Symlink(tc.currentDriver, driverLink))
			}
			passthrough := bindingTestPassthrough{
				unbind: func(string) error {
					if tc.removeBinding {
						if err := os.Remove(driverLink); err != nil {
							return err
						}
					}
					return tc.unbindErr
				},
				bind: func(_ string, driver string) error {
					if tc.bindErr != nil {
						return tc.bindErr
					}
					return os.Symlink(driver, driverLink)
				},
			}
			vm := NewVfioPciManager("", "", &deviceLib{nvpasst: passthrough}, true)
			err := vm.changeDriver(devicesPath, pciAddress, nvidiaDriver)
			if tc.unbindErr != nil || tc.bindErr != nil {
				require.ErrorIs(t, err, switchErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantChanged, vm.driverBindingChanged(pciAddress))
			vm.ackDriverBindingChange("0000:00:02.0")
			require.Equal(t, tc.wantChanged, vm.driverBindingChanged(pciAddress))
			vm.ackDriverBindingChange(pciAddress)
			require.False(t, vm.driverBindingChanged(pciAddress))
		})
	}
}

func TestTrackBindingChangeAfterTimeout(t *testing.T) {
	const pciAddress = "0000:00:01.0"
	synctest.Test(t, func(t *testing.T) {
		devicesPath := t.TempDir()
		releaseCtx, release := context.WithCancel(t.Context())
		defer release()
		passthrough := bindingTestPassthrough{bind: func(string, string) error {
			<-releaseCtx.Done()
			return nil
		}}
		vm := NewVfioPciManager("", "", &deviceLib{nvpasst: passthrough}, true)
		err := vm.tryChangeDriverWithTimeout(t.Context(), pciAddress, time.Second, func() error {
			return vm.changeDriver(devicesPath, pciAddress, nvidiaDriver)
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.True(t, vm.isDriverSwitchInflight(pciAddress))
		require.False(t, vm.driverBindingChanged(pciAddress))

		release()
		synctest.Wait()
		require.False(t, vm.isDriverSwitchInflight(pciAddress))
		require.True(t, vm.driverBindingChanged(pciAddress), "a retry must still see the late binding change")
	})
}

func TestWaitForGPUFree(t *testing.T) {
	const waitBound = 5 * time.Second
	vm := NewVfioPciManager("", "/", &deviceLib{hostRoot: "/"}, true)
	info := &VfioDeviceInfo{PciBusID: "0000:00:01.0", parent: &GpuInfo{minor: 0}}

	mockFuser := func(t *testing.T, script string) {
		t.Helper()
		binDir := t.TempDir()
		script = "#!/bin/sh\n[ \"$2\" = fuser ] || exit 2\n" + script
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "chroot"), []byte(script), 0o700))
		t.Setenv("PATH", binDir)
	}

	t.Run("exit code one means no open clients", func(t *testing.T) {
		mockFuser(t, "exit 1\n")
		ctx, cancel := context.WithTimeout(t.Context(), waitBound)
		defer cancel()
		require.NoError(t, vm.WaitForGPUFree(ctx, info))
	})

	t.Run("expired deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 0)
		defer cancel()
		require.ErrorIs(t, vm.WaitForGPUFree(ctx, info), context.DeadlineExceeded)
	})

	t.Run("cancel a running fuser", func(t *testing.T) {
		dir := t.TempDir()
		started := filepath.Join(dir, "started")
		block := filepath.Join(dir, "block")
		require.NoError(t, unix.Mkfifo(block, 0o600))
		// The subprocess blocks reading the FIFO. Closing our end also
		// releases it if the test fails before cancellation takes effect.
		pipe, err := os.OpenFile(block, os.O_RDWR, 0)
		require.NoError(t, err)
		defer pipe.Close()
		t.Setenv("VFIO_FUSER_TEST_STARTED", started)
		t.Setenv("VFIO_FUSER_TEST_BLOCK", block)
		mockFuser(t, `
exec 3<"$VFIO_FUSER_TEST_BLOCK"
: >"$VFIO_FUSER_TEST_STARTED"
read -r line <&3
exit 1
`)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			result <- vm.WaitForGPUFree(ctx, info)
		}()
		require.Eventually(t, func() bool {
			_, err := os.Stat(started)
			return err == nil
		}, waitBound, 10*time.Millisecond)

		cancel()
		select {
		case err := <-result:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(waitBound):
			t.Fatal("fuser did not stop after cancellation")
		}
	})
}

func TestTryChangeDriverWithTimeout(t *testing.T) {
	const pciAddress = "0000:00:01.0"

	for name, wantErr := range map[string]error{
		"success": nil,
		"failure": errors.New("driver switch failed"),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				vm := NewVfioPciManager("", "", nil, true)

				err := vm.tryChangeDriverWithTimeout(t.Context(), pciAddress, time.Second, func() error {
					if !vm.isDriverSwitchInflight(pciAddress) {
						t.Error("driver switch must be marked while the worker runs")
					}
					return wantErr
				})
				require.ErrorIs(t, err, wantErr)
				require.False(t, vm.isDriverSwitchInflight(pciAddress))
			})
		})
	}

	t.Run("does not start when already canceled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			vm := NewVfioPciManager("", "", nil, true)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			err := vm.tryChangeDriverWithTimeout(ctx, pciAddress, time.Second, func() error {
				t.Error("driver switch ran with an already canceled context")
				return nil
			})
			require.ErrorIs(t, err, context.Canceled)
			synctest.Wait()
			require.False(t, vm.isDriverSwitchInflight(pciAddress))
		})
	})

	for name, wantErr := range map[string]error{
		"bounded wait times out before completion": context.DeadlineExceeded,
		"caller cancels before completion":         context.Canceled,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				vm := NewVfioPciManager("", "", nil, true)
				callerCtx, cancel := context.WithCancel(t.Context())
				defer cancel()
				workerCtx, release := context.WithCancel(t.Context())
				defer release()
				result := make(chan error, 1)
				go func() {
					result <- vm.tryChangeDriverWithTimeout(callerCtx, pciAddress, time.Second, func() error {
						<-workerCtx.Done()
						return errors.New("driver switch failed after the caller stopped waiting")
					})
				}()
				synctest.Wait()
				require.True(t, vm.isDriverSwitchInflight(pciAddress))
				require.Empty(t, result, "caller must still be waiting for the worker")

				unexpectedSwitch := func() error {
					t.Error("duplicate driver switch ran")
					return nil
				}
				err := vm.tryChangeDriverWithTimeout(t.Context(), pciAddress, time.Second, unexpectedSwitch)
				require.ErrorContains(t, err, "inflight")

				if wantErr == context.Canceled {
					cancel()
				}
				require.ErrorIs(t, <-result, wantErr)
				require.True(t, vm.isDriverSwitchInflight(pciAddress))
				err = vm.tryChangeDriverWithTimeout(t.Context(), pciAddress, time.Second, unexpectedSwitch)
				require.ErrorContains(t, err, "inflight")

				noOpSwitch := func() error { return nil }
				require.NoError(t, vm.tryChangeDriverWithTimeout(t.Context(), "0000:00:02.0", time.Second, noOpSwitch))
				require.True(t, vm.isDriverSwitchInflight(pciAddress), "another GPU can complete without clearing the first GPU's marker")

				release()
				synctest.Wait()
				require.False(t, vm.isDriverSwitchInflight(pciAddress))
				require.NoError(t, vm.tryChangeDriverWithTimeout(t.Context(), pciAddress, time.Second, noOpSwitch))
			})
		})
	}
}
