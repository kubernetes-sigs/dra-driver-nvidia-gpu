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
	"os"
	"path/filepath"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

func newVgpuTestProfile(name string, profileID uint32, fbBytes uint64, maxInstances int) *VgpuProfileSpec {
	return &VgpuProfileSpec{
		Name:             name,
		ProfileID:        profileID,
		FramebufferBytes: fbBytes,
		MaxInstances:     maxInstances,
	}
}

func newVgpuTestGpu(profiles ...*VgpuProfileSpec) *GpuInfo {
	gpu := newTestGpuInfo(newScalarNumaNodeAttribute(0))
	gpu.memoryBytes = ptr.To(uint64(48 << 30))
	gpu.pciBusID = "0000:41:00.0"
	gpu.vgpuProfiles = profiles
	return gpu
}

func TestVgpuProfileSlug(t *testing.T) {
	tests := map[string]struct {
		profileName string
		want        string
	}{
		"q-series profile":                {profileName: "NVIDIA L40S-12Q", want: "12q"},
		"MIG-backed profile":              {profileName: "NVIDIA A100-1-5C", want: "5c"},
		"lowercase passthrough unchanged": {profileName: "h100-nvidia-1q", want: "1q"},
		"no hyphen falls back to sanitized full name": {
			profileName: "Just A Profile",
			want:        "just-a-profile",
		},
		"trailing hyphen falls back to sanitized full name": {
			profileName: "something-",
			want:        "something",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			spec := &VgpuProfileSpec{Name: tc.profileName}
			require.Equal(t, tc.want, spec.Slug())
		})
	}
}

func TestVgpuPartitionCanonicalName(t *testing.T) {
	gpu := newVgpuTestGpu()
	partition := &VgpuPartitionInfo{
		Parent:  gpu,
		Profile: newVgpuTestProfile("NVIDIA L40S-12Q", 1177, 12<<30, 4),
		Slot:    2,
	}

	// The name must be deterministic across plugin restarts: it only depends
	// on the parent minor, the profile slug, and the slot index.
	require.Equal(t, "vgpu-gpu-0-12q-2", partition.CanonicalName())
}

func TestVgpuPartitionGetDeviceAttributes(t *testing.T) {
	gpu := newVgpuTestGpu()
	spec := newVgpuTestProfile("NVIDIA L40S-12Q", 1177, 12<<30, 4)
	partition := &VgpuPartitionInfo{
		Parent:    gpu,
		Profile:   spec,
		Slot:      1,
		Framework: vgpuFrameworkMdev,
	}

	dev := partition.PartGetDevice()

	require.Equal(t, "vgpu-gpu-0-12q-1", dev.Name)

	attrs := dev.Attributes
	require.Equal(t, VgpuDeviceType, *attrs["type"].StringValue)
	require.Equal(t, "NVIDIA L40S-12Q", *attrs["profile"].StringValue)
	require.Equal(t, "12q", *attrs["shortProfileName"].StringValue)
	require.Equal(t, int64(1), *attrs["slot"].IntValue)
	// `uuid` carries the parent GPU UUID by design.
	require.Equal(t, gpu.UUID, *attrs["uuid"].StringValue)
	require.Equal(t, gpu.productName, *attrs["productName"].StringValue)
	require.Equal(t, vgpuFrameworkMdev, *attrs["vgpuFramework"].StringValue)
	_, ok := attrs["sriovSupported"]
	require.True(t, ok, "sriovSupported attribute must be published")
	require.Equal(t, false, *attrs["sriovSupported"].BoolValue)
	require.Equal(t, int64(1177), *attrs["profileID"].IntValue)

	// ECC state unknown (nil) → omitted, never misleading.
	_, hasEcc := attrs["eccMode"]
	require.False(t, hasEcc)

	partition.EccMode = ptr.To(true)

	attrs = partition.PartGetDevice().Attributes
	require.Equal(t, true, *attrs["eccMode"].BoolValue)
}

func TestVgpuPartitionConsumesCounters(t *testing.T) {
	gpu := newVgpuTestGpu()
	spec := newVgpuTestProfile("NVIDIA L40S-12Q", 1177, 12<<30, 4)
	partition := &VgpuPartitionInfo{Parent: gpu, Profile: spec, Slot: 0}

	cc := partition.PartConsumesCounters()
	require.Len(t, cc, 1)
	require.Equal(t, "vgpu-0-counter-set", cc[0].CounterSet)
	require.Equal(t, int64(12<<30), counterValue(t, cc[0].Counters, vgpuFramebufferCounterName))
	// One instance slot per slot device is implied by enumeration.
	require.Len(t, cc[0].Counters, 1)
	// Compatibility groups are always published on the vGPU path.
	require.Equal(t, []string{"vgpu-12q"}, cc[0].CompatibilityGroups)
}

func TestVgpuGroupIntersectionMatrix(t *testing.T) {
	// The scheduler rule (KEP-5963): devices consuming from the same CounterSet
	// may be co-allocated iff their group lists intersect.
	intersect := func(a, b []string) bool {
		for _, x := range a {
			for _, y := range b {
				if x == y {
					return true
				}
			}
		}
		return false
	}

	gpu := newVgpuTestGpu()
	spec12q := newVgpuTestProfile("NVIDIA L40S-12Q", 1177, 12<<30, 4)
	spec24q := newVgpuTestProfile("NVIDIA L40S-24Q", 1178, 24<<30, 2)
	gpu.vgpuProfiles = []*VgpuProfileSpec{spec12q, spec24q}

	slotOf := func(spec *VgpuProfileSpec, slot int) []string {
		p := &VgpuPartitionInfo{Parent: gpu, Profile: spec, Slot: slot}
		return p.PartConsumesCounters()[0].CompatibilityGroups
	}
	fullGPU := gpu.PartConsumesCounters()[0].CompatibilityGroups
	migPartition := []string{"mig"}

	vfio := []string{vfioCompatibilityGroup}

	assert.True(t, intersect(slotOf(spec12q, 0), slotOf(spec12q, 1)), "same family packs")
	assert.False(t, intersect(slotOf(spec12q, 0), slotOf(spec24q, 0)), "cross-family blocked")
	assert.False(t, intersect(slotOf(spec12q, 0), migPartition), "mig vs vgpu blocked")
	assert.False(t, intersect(slotOf(spec12q, 0), fullGPU), "full GPU vs vgpu blocked")
	assert.False(t, intersect(migPartition, fullGPU), "mig vs full GPU blocked")
	assert.False(t, intersect(vfio, slotOf(spec12q, 0)), "vfio vs vgpu blocked")
	assert.False(t, intersect(vfio, fullGPU), "vfio vs full GPU blocked")
	assert.False(t, intersect(vfio, migPartition), "vfio vs mig blocked")
}

func TestVgpuGpuCounterSets(t *testing.T) {
	gpu := newVgpuTestGpu(
		newVgpuTestProfile("NVIDIA L40S-12Q", 1177, 12<<30, 4),
		newVgpuTestProfile("NVIDIA L40S-24Q", 1178, 24<<30, 2),
	)

	sets := gpu.PartSharedCounterSets()
	require.Len(t, sets, 1)
	require.Equal(t, "vgpu-0-counter-set", sets[0].Name)

	shared := sets[0].Counters
	require.Equal(t, int64(48<<30), counterValue(t, shared, vgpuFramebufferCounterName))
	// Framebuffer is the only counter; slot counts are bounded by the
	// enumerated slot devices themselves.
	require.Len(t, shared, 1)

	// The full GPU consumes the entire set, so co-allocating it with any
	// partition is capacity-impossible even with the groups gate off.
	consumes := gpu.PartConsumesCounters()
	require.Len(t, consumes, 1)
	require.Len(t, consumes[0].Counters, len(shared))
	for name, c := range shared {
		require.Equal(t, c.Value.Value(), counterValue(t, consumes[0].Counters, name), name)
	}
}

func TestVgpuGpuCounterSetsEdgeCases(t *testing.T) {
	t.Run("no vGPU profiles falls back to MIG/nil behavior", func(t *testing.T) {
		gpu := newVgpuTestGpu()
		require.Nil(t, gpu.PartSharedCounterSets())
		require.Nil(t, gpu.PartConsumesCounters())
	})

	t.Run("unknown framebuffer publishes no CounterSet", func(t *testing.T) {
		gpu := newVgpuTestGpu(newVgpuTestProfile("NVIDIA L40S-12Q", 1177, 12<<30, 4))
		gpu.memoryBytes = nil

		// The framebuffer budget is the only counter; an empty Counters map
		// would be rejected by the API ("spec.sharedCounters[0].counters:
		// Required value").
		require.Nil(t, gpu.PartSharedCounterSets())
		require.Nil(t, gpu.PartConsumesCounters())
	})

	t.Run("full GPU in vGPU scheme always carries gpu-full group", func(t *testing.T) {
		gpu := newVgpuTestGpu(newVgpuTestProfile("NVIDIA L40S-12Q", 1177, 12<<30, 4))
		require.Equal(t, []string{gpuFullCompatibilityGroup}, gpu.PartConsumesCounters()[0].CompatibilityGroups)
	})
}

func TestDetectVgpuFramework(t *testing.T) {
	bdf := "0000:41:00.0"
	sriovMode := func() (nvml.HostVgpuMode, nvml.Return) { return nvml.HOST_VGPU_MODE_SRIOV, nvml.SUCCESS }
	nonSriovMode := func() (nvml.HostVgpuMode, nvml.Return) { return nvml.HOST_VGPU_MODE_NON_SRIOV, nvml.SUCCESS }
	nvmlErr := func() (nvml.HostVgpuMode, nvml.Return) { return 0, nvml.ERROR_NOT_SUPPORTED }

	t.Run("vendor VFIO attribute on a VF is definitive for vf", func(t *testing.T) {
		root := t.TempDir()
		devicesDir := filepath.Join(root, "sys", "bus", "pci", "devices")
		pfDir := filepath.Join(devicesDir, bdf)
		require.NoError(t, os.MkdirAll(pfDir, 0o755))
		vfDir := filepath.Join(devicesDir, "0000:41:01.0", "nvidia")
		require.NoError(t, os.MkdirAll(vfDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(vfDir, vgpuCurrentTypeFile), []byte("0"), 0o644))
		require.NoError(t, os.Symlink(filepath.Join(devicesDir, "0000:41:01.0"), filepath.Join(pfDir, "virtfn0")))

		assert.Equal(t, vgpuFrameworkVf, detectVgpuFramework(sriovMode, root, bdf))
	})

	t.Run("mdev_supported_types on a VF means mdev (SR-IOV mdev host)", func(t *testing.T) {
		root := t.TempDir()
		devicesDir := filepath.Join(root, "sys", "bus", "pci", "devices")
		pfDir := filepath.Join(devicesDir, bdf)
		require.NoError(t, os.MkdirAll(pfDir, 0o755))
		vfDir := filepath.Join(devicesDir, "0000:41:01.4")
		require.NoError(t, os.MkdirAll(filepath.Join(vfDir, "mdev_supported_types", "nvidia-468"), 0o755))
		require.NoError(t, os.Symlink(vfDir, filepath.Join(pfDir, "virtfn0")))

		assert.Equal(t, vgpuFrameworkMdev, detectVgpuFramework(sriovMode, root, bdf))
	})

	t.Run("mdev_supported_types on PF means mdev (legacy host)", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, "sys", "bus", "pci", "devices", bdf, "mdev_supported_types", "nvidia-1234"), 0o755))
		assert.Equal(t, vgpuFrameworkMdev, detectVgpuFramework(nonSriovMode, root, bdf))
	})

	t.Run("no sysfs evidence: NVML SR-IOV mode hints vf", func(t *testing.T) {
		assert.Equal(t, vgpuFrameworkVf, detectVgpuFramework(sriovMode, t.TempDir(), bdf))
	})

	t.Run("no sysfs evidence: NVML non-SR-IOV means mdev", func(t *testing.T) {
		assert.Equal(t, vgpuFrameworkMdev, detectVgpuFramework(nonSriovMode, t.TempDir(), bdf))
	})

	t.Run("NVML error falls back to mdev", func(t *testing.T) {
		assert.Equal(t, vgpuFrameworkMdev, detectVgpuFramework(nvmlErr, t.TempDir(), bdf))
	})
}

func TestDetectSriovSupported(t *testing.T) {
	bdf := "0000:41:00.0"

	t.Run("sriov_totalvfs present", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "sys", "bus", "pci", "devices", bdf)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "sriov_totalvfs"), []byte("32"), 0o600))
		assert.True(t, detectSriovSupported(root, bdf))
	})

	t.Run("sriov_totalvfs absent", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, "sys", "bus", "pci", "devices", bdf), 0o755))
		assert.False(t, detectSriovSupported(root, bdf))
	})
}

func TestVgpuAllocatableDevice(t *testing.T) {
	gpu := newVgpuTestGpu()
	dev := &AllocatableDevice{
		Vgpu: &VgpuPartitionInfo{
			Parent:  gpu,
			Profile: newVgpuTestProfile("NVIDIA L40S-12Q", 1177, 12<<30, 4),
			Slot:    3,
		},
	}

	require.Equal(t, VgpuDeviceType, dev.Type())
	require.Equal(t, "vgpu-gpu-0-12q-3", dev.CanonicalName())
	require.Equal(t, "0000:41:00.0", dev.GetGPUPCIBusID())

	// Abstract partitions have no UUID before actualization (same contract
	// as MigDynamic).
	require.Panics(t, func() { dev.UUID() })

	// The legacy publish path (GetDevice) must never render vGPU partitions;
	// they only exist in the partitionable-devices publish path.
	require.Panics(t, func() { dev.GetDevice(nil) })

	require.Equal(t, "vgpu", *dev.PartGetDevice(nil).Attributes["type"].StringValue)
}
