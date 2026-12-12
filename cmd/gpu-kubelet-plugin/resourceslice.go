package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pmezard/go-difflib/difflib"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/klog/v2"
	cperrors "k8s.io/kubernetes/pkg/kubelet/checkpointmanager/errors"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flock"
)

func (s *DeviceState) generateSliceForGPU(checkpointedSlices map[string]resourceslice.Slice, pciBusID string) resourceslice.Slice {
	var slice resourceslice.Slice
	var gpuInfo *GpuInfo
	var vfioDeviceInfo *VfioDeviceInfo

	if featuregates.Enabled(featuregates.PassthroughSupport) {
		cs, ok := checkpointedSlices[pciBusID]
		if ok {
			return cs
		}
	}
	allocatables := s.perGPUAllocatable.GetAllDevices(pciBusID)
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
		if errors.Is(err, cperrors.CorruptCheckpointError{}) {
			logSliceCheckpointDiff(s.config.DriverPluginPath(), checkpoint)
		}
		return nil, err
	}

	klog.V(7).Info("slice checkpoint read")
	return checkpoint.ToLatestVersion(), nil

}

// logCheckpointDiff is invoked when GetCheckpoint returns
// CorruptCheckpointError: the on-disk JSON deserialized cleanly but the
// checksum recomputed at verification time disagrees with the one encoded in
// the file. The typical cause is a backward-incompatible field addition
// somewhere in the checkpoint type graph (see issue 1080). Emit a unified diff
// between the on-disk bytes and what the current binary would re-marshal, so an
// operator can spot the offending fields immediately.
func logSliceCheckpointDiff(driverPluginPath string, deserialized *SliceCheckpoint) {
	ondisk, rerr := os.ReadFile(filepath.Join(driverPluginPath, DriverPluginSliceCheckpointFileBasename))
	remarshaled, merr := json.Marshal(deserialized)
	if rerr != nil || merr != nil {
		klog.Errorf("slice checkpoint failed checksum verification; diagnostic dump unavailable (readErr=%v, marshalErr=%v)", rerr, merr)
		return
	}
	var a, b bytes.Buffer
	_ = json.Indent(&a, ondisk, "", "  ")
	_ = json.Indent(&b, remarshaled, "", "  ")
	diff, derr := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:        strings.SplitAfter(a.String(), "\n"),
		B:        strings.SplitAfter(b.String(), "\n"),
		FromFile: "on-disk",
		ToFile:   "re-marshaled",
		Context:  3,
	})
	if derr != nil {
		klog.Errorf("slice checkpoint failed checksum verification; diff computation failed: %v. on-disk: %s. re-marshaled: %s", derr, ondisk, remarshaled)
		return
	}
	klog.Errorf("slice checkpoint failed checksum verification; unified diff (on-disk vs re-marshaled by current binary):\n%s", diff)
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

	// Potentially migrate to newest version. This also creates an empty
	// `PreparedClaims` map if that field is so far `nil` (so that insertion is
	// always safe). This is also called in the getCheckpoint() helper.
	cp := checkpoint.ToLatestVersion()
	mutate(cp)

	err = s.checkpointManager.CreateCheckpoint(DriverPluginSliceCheckpointFileBasename, cp)
	if err != nil {
		return fmt.Errorf("unable to create slice checkpoint: %w", err)
	}
	klog.V(6).Infof("t_slice_checkpoint_update_total %.3f s", time.Since(tucp0).Seconds())
	return nil
}

func (s *DeviceState) deleteGPUFromSliceCheckpoint(ctx context.Context, pciBusID string) error {
	err := s.updateSliceCheckpoint(ctx, func(cp *SliceCheckpoint) {
		delete(cp.V1.SliceByPCIBusID, pciBusID)
	})
	if err != nil {
		return fmt.Errorf("unable to update slice checkpoint: %w", err)
	}
	klog.V(6).Infof("Deleted GPU from slice checkpoint: %s", pciBusID)
	return nil
}
