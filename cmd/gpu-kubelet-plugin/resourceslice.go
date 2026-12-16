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
	"maps"
	"slices"
	"time"

	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/klog/v2"
	cperrors "k8s.io/kubernetes/pkg/kubelet/checkpointmanager/errors"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flock"
)

// The caller must hold the taints read lock while building a slice.
func (s *DeviceState) generateSliceForGPU(checkpointedSlices map[string]resourceslice.Slice, pciBusID string) resourceslice.Slice {
	var slice resourceslice.Slice
	var gpuInfo *GpuInfo
	var vfioDeviceInfo *VfioDeviceInfo

	allocatables := s.perGPUAllocatable.GetAllDevices(pciBusID)
	// A stored passthrough slice must not reintroduce full-GPU devices
	// after discovery has restricted a host-vGPU GPU to vGPU partitions.
	useCheckpoint := true
	if featuregates.Enabled(featuregates.VGPUSupport) {
		useCheckpoint = len(allocatables) > 0
		for _, device := range allocatables {
			if device.Vgpu != nil {
				useCheckpoint = false
				break
			}
		}
	}
	if featuregates.Enabled(featuregates.PassthroughSupport) && useCheckpoint {
		cs, ok := checkpointedSlices[pciBusID]
		if ok {
			return cs
		}
	}
	// Stable sort order by devicename -- makes the order of devices
	// presented in a resource slice reproducible. Good for debuggability /
	// readability, and leads to a minimal slice diff during kubelet plugin
	// restart (the slice diff is logged).
	for _, devname := range slices.Sorted(maps.Keys(allocatables)) {
		device := allocatables[devname]
		klog.V(4).Infof("About to announce device %s", devname)

		// Remember this GPU so we can emit exactly one shared counter
		// set for it below. MIG partitions reference the parent GPU's
		// counter set by name, so the counter set must be emitted even
		// when the full GPU itself is not announced (e.g. on Ampere
		// with MIG mode enabled, where MIG cannot be toggled without a
		// GPU reset and so only MIG partitions are allocatable).
		if gpuInfo == nil {
			switch {
			case device.Gpu != nil:
				gpuInfo = device.Gpu
			case device.MigDynamic != nil:
				gpuInfo = device.MigDynamic.Parent
			case device.Vgpu != nil:
				gpuInfo = device.Vgpu.Parent
			case device.Vfio != nil:
				vfioDeviceInfo = device.Vfio
				gpuInfo = vfioDeviceInfo.parent
			}
		}

		if device.Type() != MigStaticDeviceType {
			// Add all allocatable devices for this physical GPU to this slice.
			// This includes not-yet-manifested MIG devices, and the physical
			// GPU itself.
			slice.Devices = append(slice.Devices, device.PartGetDevice(s.config))
		} else {
			// Static MIG devices don't support partitionable devices.
			// Add them without any counter consumption.
			slice.Devices = append(slice.Devices, device.GetDevice(s.config))
		}
	}

	if gpuInfo != nil {
		klog.V(4).Infof("Adding shared counter sets for GPU %s", gpuInfo.CanonicalName())
		slice.SharedCounters = gpuInfo.PartSharedCounterSets()
	} else if vfioDeviceInfo != nil {
		// If we didnt get GPUInfo but we have VfioDeviceInfo, then it means the GPU is used
		// in passthrough mode and we don't have its parent GPU snapshot.
		klog.V(4).Infof("Adding shared counter sets for Vfio device %s", vfioDeviceInfo.CanonicalName())
		slice.SharedCounters = vfioDeviceInfo.PartSharedCounterSets()
	}
	return slice
}

func (s *DeviceState) reconcileSliceCheckpoint(ctx context.Context, checkpoints []string, currentBootID string) (*SliceCheckpoint, error) {
	if slices.Contains(checkpoints, DriverPluginSliceCheckpointFileBasename) {
		cp, err := s.getSliceCheckpoint(ctx)
		if err != nil {
			return nil, fmt.Errorf("unable to get slice checkpoint: %w", err)
		}
		storedBootID := cp.GetNodeBootID()
		if storedBootID == currentBootID {
			return cp, nil
		}
		klog.Infof("Invalidating slice checkpoint: nodeBootID %q != current %q", storedBootID, currentBootID)
	}

	klog.Infof("Create empty slice checkpoint")
	cp := &SliceCheckpoint{V1: &SliceCheckpointV1{NodeBootID: currentBootID, SliceByPCIBusID: make(map[string]resourceslice.Slice)}}
	if err := s.createSliceCheckpoint(ctx, cp); err != nil {
		return nil, fmt.Errorf("unable to create fresh slice checkpoint: %w", err)
	}
	return cp, nil
}

func (s *DeviceState) createSliceCheckpoint(ctx context.Context, cp *SliceCheckpoint) error {
	klog.V(7).Info("acquire sliceCpLock (createSliceCheckpoint)")
	release, err := s.sliceCpLock.Acquire(ctx, flock.WithTimeout(10*time.Second))
	if err != nil {
		return fmt.Errorf("error acquiring sliceCpLock: %w", err)
	}
	defer release()
	klog.V(7).Info("acquired sliceCpLock (createSliceCheckpoint)")
	err = s.checkpointManager.CreateCheckpoint(DriverPluginSliceCheckpointFileBasename, cp)
	klog.V(7).Info("create slice cp: done")
	if err != nil {
		return err
	}
	return nil
}

func (s *DeviceState) getSliceCheckpoint(ctx context.Context) (*SliceCheckpoint, error) {
	klog.V(7).Info("acquire sliceCpLock (getSliceCheckpoint)")
	release, err := s.sliceCpLock.Acquire(ctx, flock.WithTimeout(10*time.Second))
	if err != nil {
		return nil, fmt.Errorf("error acquiring cplock: %w", err)
	}
	defer release()
	klog.V(7).Info("acquired sliceCpLock (getSliceCheckpoint)")
	checkpoint := &SliceCheckpoint{}
	if err := s.checkpointManager.GetCheckpoint(DriverPluginSliceCheckpointFileBasename, checkpoint); err != nil {
		if corrupt, ok := errors.AsType[*cperrors.CorruptCheckpointError](err); ok {
			klog.Errorf("slice checkpoint failed checksum verification: expected %d, got %d", corrupt.ExpectedCS, corrupt.ActualCS)
		}
		return nil, err
	}

	klog.V(7).Info("slice checkpoint read")
	return checkpoint.ToLatestVersion(), nil
}

// Read checkpoint from store, perform mutation, and write checkpoint back. Any
// mutation of the checkpoint must go through this function. Perform the
// read-mutate-write sequence under a dedicated lock: we must be conceptually
// certain that multiple read-mutate-write actions never overlap. Currently,
// this is also ensured by the global PU lock -- but this inner lock is
// explicit, tested, and can replace the global PU lock if desired.
func (s *DeviceState) updateSliceCheckpoint(ctx context.Context, mutate func(*SliceCheckpoint)) error {
	tucp0 := time.Now()
	klog.V(7).Info("acquire sliceCpLock (updateSliceCheckpoint)")
	release, err := s.sliceCpLock.Acquire(ctx, flock.WithTimeout(10*time.Second))
	if err != nil {
		return fmt.Errorf("error acquiring sliceCpLock: %w", err)
	}
	defer release()
	klog.V(7).Info("acquired sliceCpLock (updateSliceCheckpoint)")

	checkpoint := &SliceCheckpoint{}
	if err := s.checkpointManager.GetCheckpoint(DriverPluginSliceCheckpointFileBasename, checkpoint); err != nil {
		return fmt.Errorf("unable to get slice checkpoint: %w", err)
	}

	// Mutate the working copy without retaining the previous checksum and payload.
	cp := checkpoint.ToLatestVersion()
	mutate(cp)

	err = s.checkpointManager.CreateCheckpoint(DriverPluginSliceCheckpointFileBasename, cp)
	if err != nil {
		return fmt.Errorf("unable to create slice checkpoint: %w", err)
	}
	klog.V(6).Infof("t_slice_checkpoint_update_total %.3f s", time.Since(tucp0).Seconds())
	return nil
}

func (s *DeviceState) deleteGPUsFromSliceCheckpoint(ctx context.Context, pciBusID ...string) error {
	err := s.updateSliceCheckpoint(ctx, func(cp *SliceCheckpoint) {
		for _, id := range pciBusID {
			delete(cp.V1.SliceByPCIBusID, id)
		}
	})
	if err != nil {
		return fmt.Errorf("unable to update slice checkpoint: %w", err)
	}
	klog.V(6).Infof("Deleted GPU from slice checkpoint: %s", pciBusID)
	return nil
}
