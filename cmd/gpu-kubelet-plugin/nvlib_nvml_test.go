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
	"testing"

	nvdev "github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/mount-utils"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
)

type mockNVMLLibrary struct {
	nvml.Interface
	initFlags                      []uint32
	devices                        map[string]nvml.Device
	deviceGetHandleByPciBusIdFunc  func(string) (nvml.Device, nvml.Return)
	deviceGetHandleByPciBusIdCalls int
	deviceGetHandleByUUIDFunc      func(string) (nvml.Device, nvml.Return)
	deviceGetHandleByUUIDCalls     int
	deviceGetHandleByUUIDArgs      []string
}

func (l *mockNVMLLibrary) InitWithFlags(flags uint32) nvml.Return {
	l.initFlags = append(l.initFlags, flags)
	return nvml.SUCCESS
}

func (*mockNVMLLibrary) Shutdown() nvml.Return {
	return nvml.SUCCESS
}

func (*mockNVMLLibrary) SystemGetDriverVersion() (string, nvml.Return)  { return "", nvml.SUCCESS }
func (*mockNVMLLibrary) SystemGetCudaDriverVersion() (int, nvml.Return) { return 0, nvml.SUCCESS }

func (l *mockNVMLLibrary) DeviceGetHandleByPciBusId(busID string) (nvml.Device, nvml.Return) {
	l.deviceGetHandleByPciBusIdCalls++
	return l.deviceGetHandleByPciBusIdFunc(busID)
}

func (l *mockNVMLLibrary) DeviceGetHandleByUUID(uuid string) (nvml.Device, nvml.Return) {
	l.deviceGetHandleByUUIDCalls++
	l.deviceGetHandleByUUIDArgs = append(l.deviceGetHandleByUUIDArgs, uuid)
	if l.deviceGetHandleByUUIDFunc != nil {
		return l.deviceGetHandleByUUIDFunc(uuid)
	}
	device, ok := l.devices[uuid]
	if !ok {
		return nil, nvml.ERROR_NOT_FOUND
	}
	return device, nvml.SUCCESS
}

type fakeNVMLDeviceLib struct {
	nvdev.Interface
	device  nvdev.Device
	visited *int
}

type persistenceTestGPU struct {
	nvml.Device
	mode nvml.EnableState
}

func (g *persistenceTestGPU) GetPersistenceMode() (nvml.EnableState, nvml.Return) {
	return g.mode, nvml.SUCCESS
}

func (g *persistenceTestGPU) SetPersistenceMode(mode nvml.EnableState) nvml.Return {
	g.mode = mode
	return nvml.SUCCESS
}

func TestRestorePersistenceOnReboundGPU(t *testing.T) {
	const busID = "0000:3b:00.0"
	gpu := &persistenceTestGPU{mode: nvml.FEATURE_DISABLED}
	nvmllib := &mockNVMLLibrary{}
	nvmllib.deviceGetHandleByPciBusIdFunc = func(address string) (nvml.Device, nvml.Return) {
		require.Equal(t, busID, address)
		require.Len(t, nvmllib.initFlags, 1)
		// Model the A30 teardown failure: the NVIDIA-bound GPU is not
		// visible through a no-attach session.
		if nvmllib.initFlags[0]&nvml.INIT_FLAG_NO_ATTACH != 0 {
			return nil, nvml.ERROR_NOT_FOUND
		}
		return gpu, nvml.SUCCESS
	}

	lib := deviceLib{nvmllib: nvmllib}
	require.NoError(t, lib.EnableGPUPersistenceMode(busID))
	require.Equal(t, nvml.FEATURE_ENABLED, gpu.mode)
	require.Equal(t, 1, nvmllib.deviceGetHandleByPciBusIdCalls)
	require.Equal(t, []uint32{nvml.INIT_FLAG_NO_GPUS}, nvmllib.initFlags)
}

func TestRediscoverGPUDoesNotEnumeratePeers(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.DynamicMIG, false)
	const busID = "0000:01:00.0"
	gpu := fakeNVDevice{uuid: "GPU-returned"}
	visits := 0
	nvmllib := &mockNVMLLibrary{
		deviceGetHandleByPciBusIdFunc: func(address string) (nvml.Device, nvml.Return) {
			require.Equal(t, busID, address)
			return gpu, nvml.SUCCESS
		},
	}
	lib := &deviceLib{
		Interface:         fakeNVMLDeviceLib{device: gpu, visited: &visits},
		nvmllib:           nvmllib,
		gpuInfosByUUID:    make(map[string]*GpuInfo),
		gpuUUIDbyPCIBusID: make(map[PCIBusID]string),
	}
	parent, siblings, err := lib.DiscoverGPUByPCIBusID(7, busID)
	require.NoError(t, err)
	require.Len(t, siblings, 1)
	device := siblings[0]
	require.Equal(t, "gpu-7", device.CanonicalName())
	require.Equal(t, busID, device.GetGPUPCIBusID())
	require.Equal(t, gpu.uuid, parent.UUID)
	require.Same(t, parent, device.Gpu)
	require.Equal(t, 1, nvmllib.deviceGetHandleByPciBusIdCalls)
	require.Equal(t, []uint32{nvml.INIT_FLAG_NO_GPUS}, nvmllib.initFlags)
	require.Zero(t, visits)
}

type emptyStaticMIGGPU struct{ fakeNVDevice }

func (emptyStaticMIGGPU) GetMaxMigDeviceCount() (int, nvml.Return) { return 0, nvml.SUCCESS }

func TestRediscoverStaticMIGDoesNotAdvertiseFullGPU(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.DynamicMIG, false)
	const busID = "0000:01:00.0"
	gpu := emptyStaticMIGGPU{fakeNVDevice{uuid: "GPU-static-mig", migEnabled: true}}
	nvmllib := &mockNVMLLibrary{
		devices: map[string]nvml.Device{gpu.uuid: gpu},
		deviceGetHandleByPciBusIdFunc: func(string) (nvml.Device, nvml.Return) {
			return gpu, nvml.SUCCESS
		},
	}
	lib := &deviceLib{
		Interface:         fakeNVMLDeviceLib{device: gpu},
		nvmllib:           nvmllib,
		gpuInfosByUUID:    make(map[string]*GpuInfo),
		gpuUUIDbyPCIBusID: make(map[PCIBusID]string),
	}
	parent, siblings, err := lib.DiscoverGPUByPCIBusID(7, busID)
	require.NoError(t, err)
	require.Equal(t, gpu.uuid, parent.UUID)
	require.Empty(t, siblings)
}

func (l fakeNVMLDeviceLib) NewDevice(nvml.Device) (nvdev.Device, error) {
	return l.device, nil
}

// VisitDevices walks device when it is set, and otherwise reports a machine
// with no GPUs, which keeps a caller that only needs to reach the walk away
// from NVML.
func (l fakeNVMLDeviceLib) VisitDevices(visit func(int, nvdev.Device) error) error {
	if l.visited != nil {
		*l.visited++
	}
	if l.device == nil {
		return nil
	}
	return visit(0, l.device)
}

// NewMigProfile offers testMigProfile for the first profile triple only. The
// others get G != C, which getGpuInfo skips.
func (l fakeNVMLDeviceLib) NewMigProfile(gi, ci, eng int, _, _ uint64) (nvdev.MigProfile, error) {
	if gi == 0 && ci == 0 && eng == 0 {
		return testMigProfile(), nil
	}
	return &nvdev.MigProfileInfo{C: 1, G: 2}, nil
}

type fakeNVDevice struct {
	nvdev.Device
	uuid       string
	migEnabled bool
	profiles   []nvdev.MigProfile
	giProfile  nvml.GpuInstanceProfileInfo
	placements []nvml.GpuInstancePlacement
}

func (d fakeNVDevice) IsMigEnabled() (bool, error) {
	return d.migEnabled, nil
}

// The rest of what getGpuInfo reads; any well-formed answer will do.
func (d fakeNVDevice) GetUUID() (string, nvml.Return)                    { return d.uuid, nvml.SUCCESS }
func (d fakeNVDevice) GetMinorNumber() (int, nvml.Return)                { return 0, nvml.SUCCESS }
func (d fakeNVDevice) IsMigCapable() (bool, error)                       { return d.migEnabled, nil }
func (d fakeNVDevice) GetMemoryInfo() (nvml.Memory, nvml.Return)         { return nvml.Memory{}, nvml.SUCCESS }
func (d fakeNVDevice) GetName() (string, nvml.Return)                    { return "", nvml.SUCCESS }
func (d fakeNVDevice) GetArchitectureAsString() (string, error)          { return "", nil }
func (d fakeNVDevice) GetBrandAsString() (string, error)                 { return "", nil }
func (d fakeNVDevice) GetCudaComputeCapabilityAsString() (string, error) { return "", nil }
func (d fakeNVDevice) GetPCIBusID() (string, error)                      { return "0000:01:00.0", nil }
func (d fakeNVDevice) GetAddressingModeAsString() (string, error)        { return "", nil }
func (d fakeNVDevice) GetModuleId() (int, nvml.Return)                   { return 0, nvml.ERROR_NOT_SUPPORTED }

// GetArchitecture reports Ampere, where maybeDisableMigMode leaves MIG mode
// alone, so a teardown walk that finds no MIG device stops there.
func (d fakeNVDevice) GetArchitecture() (nvml.DeviceArchitecture, nvml.Return) {
	return nvml.DEVICE_ARCH_AMPERE, nvml.SUCCESS
}

func (d fakeNVDevice) VisitMigProfiles(visit func(nvdev.MigProfile) error) error {
	for _, profile := range d.profiles {
		if err := visit(profile); err != nil {
			return err
		}
	}
	return nil
}

func (d fakeNVDevice) GetGpuInstanceProfileInfo(int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
	return d.giProfile, nvml.SUCCESS
}

func (d fakeNVDevice) GetGpuInstancePossiblePlacements(*nvml.GpuInstanceProfileInfo) ([]nvml.GpuInstancePlacement, nvml.Return) {
	return d.placements, nvml.SUCCESS
}

type fakeNVMLGPU struct {
	nvml.Device
	minor     int
	migDevice nvml.Device
	gi        nvml.GpuInstance
	giProfile nvml.GpuInstanceProfileInfo
	// giProfiles maps a GPU instance profile index to its info. When nil,
	// index 0 maps to giProfile. Unmapped indices yield ERROR_NOT_SUPPORTED.
	giProfiles      map[int]nvml.GpuInstanceProfileInfo
	setMigModeCalls []int
	events          *[]string
	// getGpuInstancesRet is returned by GetGpuInstances when not SUCCESS.
	getGpuInstancesRet nvml.Return
}

func (d *fakeNVMLGPU) GetMinorNumber() (int, nvml.Return) {
	return d.minor, nvml.SUCCESS
}

func (*fakeNVMLGPU) GetMaxMigDeviceCount() (int, nvml.Return) {
	return 1, nvml.SUCCESS
}

func (d *fakeNVMLGPU) GetMigDeviceHandleByIndex(int) (nvml.Device, nvml.Return) {
	if d.migDevice == nil {
		return nil, nvml.ERROR_NOT_FOUND
	}
	return d.migDevice, nvml.SUCCESS
}

func (d *fakeNVMLGPU) GetGpuInstanceById(int) (nvml.GpuInstance, nvml.Return) {
	return d.gi, nvml.SUCCESS
}

// GetGpuInstances models NVML listing the GPU instances of a profile,
// including ones that have no compute instance (and hence no MIG handle).
func (d *fakeNVMLGPU) GetGpuInstances(info *nvml.GpuInstanceProfileInfo) ([]nvml.GpuInstance, nvml.Return) {
	if d.getGpuInstancesRet != nvml.SUCCESS {
		return nil, d.getGpuInstancesRet
	}
	if d.gi == nil || info.Id != d.giProfile.Id {
		return nil, nvml.SUCCESS
	}
	if gi, ok := d.gi.(*fakeNVMLGpuInstance); ok && gi.destroyed {
		return nil, nvml.SUCCESS
	}
	return []nvml.GpuInstance{d.gi}, nvml.SUCCESS
}

func (d *fakeNVMLGPU) GetGpuInstanceProfileInfo(index int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
	profiles := d.giProfiles
	if profiles == nil {
		profiles = map[int]nvml.GpuInstanceProfileInfo{0: d.giProfile}
	}
	info, ok := profiles[index]
	if !ok {
		return nvml.GpuInstanceProfileInfo{}, nvml.ERROR_NOT_SUPPORTED
	}
	return info, nvml.SUCCESS
}

func (d *fakeNVMLGPU) CreateGpuInstanceWithPlacement(*nvml.GpuInstanceProfileInfo, *nvml.GpuInstancePlacement) (nvml.GpuInstance, nvml.Return) {
	return d.gi, nvml.SUCCESS
}

func (d *fakeNVMLGPU) GetArchitecture() (nvml.DeviceArchitecture, nvml.Return) {
	return nvml.DEVICE_ARCH_HOPPER, nvml.SUCCESS
}

func (d *fakeNVMLGPU) SetMigMode(mode int) (nvml.Return, nvml.Return) {
	d.setMigModeCalls = append(d.setMigModeCalls, mode)
	if d.events != nil {
		*d.events = append(*d.events, "set-mig-mode")
	}
	return nvml.SUCCESS, nvml.SUCCESS
}

type fakeNVMLGpuInstance struct {
	nvml.GpuInstance
	info                     nvml.GpuInstanceInfo
	ci                       nvml.ComputeInstance
	ciProfile                nvml.ComputeInstanceProfileInfo
	ciProfiles               map[[2]int]nvml.ComputeInstanceProfileInfo
	ciProfileReturns         map[[2]int]nvml.Return
	ciProfileCalls           [][2]int
	createdCIProfile         *nvml.ComputeInstanceProfileInfo
	createComputeInstanceRet nvml.Return
	getComputeInstanceRet    nvml.Return
	// computeInstances is what GetComputeInstances lists, keyed by CI
	// profile ID.
	computeInstances map[uint32][]nvml.ComputeInstance
	events           *[]string
	destroyed        bool
}

func (g *fakeNVMLGpuInstance) GetInfo() (nvml.GpuInstanceInfo, nvml.Return) {
	return g.info, nvml.SUCCESS
}

func (g *fakeNVMLGpuInstance) GetComputeInstanceById(int) (nvml.ComputeInstance, nvml.Return) {
	return g.ci, g.getComputeInstanceRet
}

// GetComputeInstances lists computeInstances when set, else `ci` until it is
// destroyed.
func (g *fakeNVMLGpuInstance) GetComputeInstances(info *nvml.ComputeInstanceProfileInfo) ([]nvml.ComputeInstance, nvml.Return) {
	if g.computeInstances != nil {
		return g.computeInstances[info.Id], nvml.SUCCESS
	}
	if ci, ok := g.ci.(*fakeNVMLComputeInstance); ok && !ci.destroyed {
		return []nvml.ComputeInstance{ci}, nvml.SUCCESS
	}
	return nil, nvml.SUCCESS
}

func (g *fakeNVMLGpuInstance) GetComputeInstanceProfileInfo(profileID, engineID int) (nvml.ComputeInstanceProfileInfo, nvml.Return) {
	key := [2]int{profileID, engineID}
	g.ciProfileCalls = append(g.ciProfileCalls, key)
	if g.ciProfiles != nil {
		return g.ciProfiles[key], g.ciProfileReturns[key]
	}
	return g.ciProfile, nvml.SUCCESS
}

func (g *fakeNVMLGpuInstance) CreateComputeInstance(profile *nvml.ComputeInstanceProfileInfo) (nvml.ComputeInstance, nvml.Return) {
	copy := *profile
	g.createdCIProfile = &copy
	return g.ci, g.createComputeInstanceRet
}

func (g *fakeNVMLGpuInstance) Destroy() nvml.Return {
	g.destroyed = true
	if g.events != nil {
		*g.events = append(*g.events, "destroy-gi")
	}
	return nvml.SUCCESS
}

type fakeNVMLComputeInstance struct {
	nvml.ComputeInstance
	info      nvml.ComputeInstanceInfo
	events    *[]string
	destroyed bool
}

func (c *fakeNVMLComputeInstance) GetInfo() (nvml.ComputeInstanceInfo, nvml.Return) {
	return c.info, nvml.SUCCESS
}

func (c *fakeNVMLComputeInstance) Destroy() nvml.Return {
	c.destroyed = true
	if c.events != nil {
		*c.events = append(*c.events, "destroy-ci")
	}
	return nvml.SUCCESS
}

type fakeNVMLMigDevice struct {
	nvml.Device
	giID                    int
	ciID                    int
	uuid                    string
	getComputeInstanceIDRet nvml.Return
	getUUIDRet              nvml.Return
}

func (d *fakeNVMLMigDevice) GetGpuInstanceId() (int, nvml.Return) {
	return d.giID, nvml.SUCCESS
}

func (d *fakeNVMLMigDevice) GetComputeInstanceId() (int, nvml.Return) {
	return d.ciID, d.getComputeInstanceIDRet
}

func (d *fakeNVMLMigDevice) GetUUID() (string, nvml.Return) {
	return d.uuid, d.getUUIDRet
}

func enableDynamicMIGForTest(t *testing.T) {
	t.Helper()
	previous := featuregates.Enabled(featuregates.DynamicMIG)
	require.NoError(t, featuregates.FeatureGates().SetFromMap(map[string]bool{
		string(featuregates.DynamicMIG): true,
	}))
	t.Cleanup(func() {
		require.NoError(t, featuregates.FeatureGates().SetFromMap(map[string]bool{
			string(featuregates.DynamicMIG): previous,
		}))
	})
}

func testMigProfile() nvdev.MigProfile {
	return &nvdev.MigProfileInfo{
		C:              1,
		G:              1,
		GB:             5,
		GIProfileID:    0,
		CIProfileID:    0,
		CIEngProfileID: 0,
	}
}

func TestDeviceLibGetMigDevices(t *testing.T) {
	enableDynamicMIGForTest(t)

	migDevice := &fakeNVMLMigDevice{giID: 3, ciID: 4, uuid: "MIG-1"}
	ci := &fakeNVMLComputeInstance{info: nvml.ComputeInstanceInfo{Id: 4, ProfileId: 7}}
	gi := &fakeNVMLGpuInstance{
		info:      nvml.GpuInstanceInfo{Id: 3, ProfileId: 19, Placement: nvml.GpuInstancePlacement{Start: 2, Size: 1}},
		ci:        ci,
		ciProfile: nvml.ComputeInstanceProfileInfo{Id: 7},
	}
	gpu := &fakeNVMLGPU{
		migDevice: migDevice,
		gi:        gi,
		giProfile: nvml.GpuInstanceProfileInfo{Id: 19},
	}
	gpuInfo := &GpuInfo{
		UUID:        "GPU-1",
		minor:       1,
		migEnabled:  true,
		migProfiles: []*MigProfileInfo{{profile: testMigProfile()}},
	}
	l := deviceLib{nvmllib: &mockNVMLLibrary{devices: map[string]nvml.Device{gpuInfo.UUID: gpu}}}

	got, err := l.getMigDevices(gpuInfo)
	require.NoError(t, err)
	require.Equal(t, &MigDeviceInfo{
		UUID:           "MIG-1",
		Profile:        "1g.5gb",
		ParentMinor:    1,
		ParentUUID:     "GPU-1",
		CIID:           4,
		GIID:           3,
		PlacementStart: 2,
		PlacementSize:  1,
		GiProfileID:    19,
	}, withoutMigDeviceRuntimeFields(got["MIG-1"]))
}

func TestDeviceLibCreateMigDevice(t *testing.T) {
	enableDynamicMIGForTest(t)

	alternate := testMigProfile().GetInfo()
	alternate.CIProfileID = nvml.COMPUTE_INSTANCE_PROFILE_1_SLICE_REV1
	selectedProfile := nvml.ComputeInstanceProfileInfo{Id: uint32(alternate.CIProfileID), MultiprocessorCount: 16}
	migDevice := &fakeNVMLMigDevice{giID: 3, ciID: 4, uuid: "MIG-1"}
	ci := &fakeNVMLComputeInstance{info: nvml.ComputeInstanceInfo{Id: 4, ProfileId: 7}}
	gi := &fakeNVMLGpuInstance{
		info: nvml.GpuInstanceInfo{Id: 3},
		ci:   ci,
		ciProfiles: map[[2]int]nvml.ComputeInstanceProfileInfo{
			{0, 0}: {Id: 0, MultiprocessorCount: 14},
			{alternate.CIProfileID, alternate.CIEngProfileID}: selectedProfile,
		},
	}
	gpu := &fakeNVMLGPU{migDevice: migDevice, gi: gi, giProfile: nvml.GpuInstanceProfileInfo{Id: 19, MultiprocessorCount: 16}}
	// As in real NVML, ComputeInstanceInfo.Device is the parent GPU handle,
	// not the MIG device handle. The MIG device UUID must be resolved via the
	// parent's MIG device handles, never from ComputeInstanceInfo.Device.
	ci.info.Device = gpu
	parent := &GpuInfo{UUID: "GPU-1", minor: 1}
	l := deviceLib{
		Interface: fakeNVMLDeviceLib{device: fakeNVDevice{}},
		nvmllib:   &mockNVMLLibrary{devices: map[string]nvml.Device{parent.UUID: gpu}},
	}

	got, err := l.CreateMigDevice(&MigSpec{
		Parent:            parent,
		CandidateProfiles: []nvdev.MigProfile{testMigProfile(), &alternate},
		Placement:         nvml.GpuInstancePlacement{Start: 2, Size: 1},
	})
	require.NoError(t, err)
	require.Equal(t, &selectedProfile, gi.createdCIProfile)
	require.Equal(t, []int{nvml.DEVICE_MIG_ENABLE}, gpu.setMigModeCalls)
	require.Equal(t, &MigDeviceInfo{
		UUID:           "MIG-1",
		CIID:           4,
		GIID:           3,
		ParentMinor:    1,
		ParentUUID:     "GPU-1",
		Profile:        "1g.5gb",
		PlacementStart: 2,
		PlacementSize:  1,
		GiProfileID:    19,
	}, withoutMigDeviceRuntimeFields(got))
}

func TestDeviceStateRollbackAfterComputeInstanceCreationFailure(t *testing.T) {
	enableDynamicMIGForTest(t)

	var events []string
	migDevice := &fakeNVMLMigDevice{
		giID:                    3,
		getComputeInstanceIDRet: nvml.ERROR_NOT_FOUND,
		getUUIDRet:              nvml.ERROR_NOT_FOUND,
	}
	gi := &fakeNVMLGpuInstance{
		info:                     nvml.GpuInstanceInfo{Id: 3, ProfileId: 19, Placement: nvml.GpuInstancePlacement{Start: 2, Size: 1}},
		ciProfile:                nvml.ComputeInstanceProfileInfo{Id: 7},
		createComputeInstanceRet: nvml.ERROR_UNKNOWN,
		getComputeInstanceRet:    nvml.ERROR_NOT_FOUND,
		events:                   &events,
	}
	gpu := &fakeNVMLGPU{
		migDevice: migDevice,
		gi:        gi,
		giProfile: nvml.GpuInstanceProfileInfo{Id: 19},
		events:    &events,
	}
	parent := &GpuInfo{UUID: "GPU-1", index: 1, minor: 1, pciBusID: "0000:01:00.0"}
	nvmllib := &mockNVMLLibrary{devices: map[string]nvml.Device{parent.UUID: gpu}}
	l := &deviceLib{
		Interface:         fakeNVMLDeviceLib{device: fakeNVDevice{migEnabled: true}},
		nvmllib:           nvmllib,
		gpuInfosByUUID:    map[string]*GpuInfo{parent.UUID: parent},
		gpuUUIDbyPCIBusID: map[PCIBusID]string{parent.pciBusID: parent.UUID},
	}
	migSpec := &MigSpec{
		Parent:            parent,
		CandidateProfiles: []nvdev.MigProfile{testMigProfile()},
		GIProfileInfo:     nvml.GpuInstanceProfileInfo{Id: 19},
		Placement:         nvml.GpuInstancePlacement{Start: 2, Size: 1},
	}

	_, err := l.CreateMigDevice(migSpec)
	require.ErrorContains(t, err, "error creating Compute instance")

	deviceName := migSpec.CanonicalName()
	parsedSpec, err := NewMigSpecTupleFromCanonicalName(deviceName)
	require.NoError(t, err)
	require.Empty(t, parsedSpec.ParentPCIBusID)

	preparedClaim := PreparedClaim{
		CheckpointState: ClaimCheckpointStatePrepareStarted,
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{
					{Driver: DriverName, Device: deviceName},
				}},
			},
		},
	}
	checkpoint := &Checkpoint{V3: &CheckpointV3{PreparedClaims: PreparedClaimsByUID{
		"claim-uid": preparedClaim,
	}}}
	state := &DeviceState{
		nvdevlib: l,
		perGPUAllocatable: &PerGPUAllocatableDevices{allocatablesMap: map[PCIBusID]AllocatableDevices{
			parent.pciBusID: {
				deviceName: {MigDynamic: migSpec},
			},
		}},
		localIPCManager: NewLocalIPCManager(t.TempDir(), mount.NewFakeMounter(nil)),
	}

	err = state.rollbackPartiallyPreparedClaim(context.Background(), "claim-uid", preparedClaim, checkpoint)
	require.NoError(t, err)
	require.Equal(t, []string{"destroy-gi", "set-mig-mode"}, events)
	require.Equal(t, 3, nvmllib.deviceGetHandleByUUIDCalls)
}

func TestDeviceLibDeleteMigDevice(t *testing.T) {
	enableDynamicMIGForTest(t)

	var events []string
	ci := &fakeNVMLComputeInstance{events: &events}
	gi := &fakeNVMLGpuInstance{ci: ci, events: &events}
	gpu := &fakeNVMLGPU{gi: gi, events: &events}
	parent := &GpuInfo{UUID: "GPU-1", minor: 1}
	l := deviceLib{
		nvmllib:        &mockNVMLLibrary{devices: map[string]nvml.Device{parent.UUID: gpu}},
		gpuInfosByUUID: map[string]*GpuInfo{parent.UUID: parent},
	}

	err := l.DeleteMigDevice(&MigLiveTuple{ParentUUID: parent.UUID, GIID: 3, CIID: 4, MigUUID: "MIG-1"})
	require.NoError(t, err)
	require.Equal(t, []string{"destroy-ci", "destroy-gi", "set-mig-mode"}, events)
	require.Equal(t, []int{nvml.DEVICE_MIG_DISABLE}, gpu.setMigModeCalls)
}

// The MIG UUID is what tells deleteMigDevice that a compute instance exists:
// CI id 0 is a valid id, so a tuple without a UUID names no compute instance
// whatever its CIID, and only the GPU instance is destroyed.
func TestDeviceLibDeleteMigDeviceCIDecidedByMigUUID(t *testing.T) {
	enableDynamicMIGForTest(t)

	tests := map[string]struct {
		live       MigLiveTuple
		wantEvents []string
	}{
		"no UUID, CI id 0: GI only":               {live: MigLiveTuple{GIID: 3, CIID: 0}, wantEvents: []string{"destroy-gi"}},
		"no UUID, nonzero CI id: GI only":         {live: MigLiveTuple{GIID: 3, CIID: 7}, wantEvents: []string{"destroy-gi"}},
		"UUID, CI id 0 is a valid CI: CI then GI": {live: MigLiveTuple{GIID: 3, CIID: 0, MigUUID: "MIG-1"}, wantEvents: []string{"destroy-ci", "destroy-gi"}},
		"UUID, nonzero CI id: CI then GI":         {live: MigLiveTuple{GIID: 3, CIID: 7, MigUUID: "MIG-1"}, wantEvents: []string{"destroy-ci", "destroy-gi"}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var events []string
			ci := &fakeNVMLComputeInstance{events: &events}
			gi := &fakeNVMLGpuInstance{
				info:   nvml.GpuInstanceInfo{Id: 3, ProfileId: 19, Placement: nvml.GpuInstancePlacement{Start: 2, Size: 1}},
				ci:     ci,
				events: &events,
			}
			parent := &GpuInfo{UUID: "GPU-1", index: 1, minor: 1}
			gpu := &fakeNVMLGPU{gi: gi, giProfile: nvml.GpuInstanceProfileInfo{Id: 19}}
			l := deviceLib{
				nvmllib: &mockNVMLLibrary{
					deviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) { return gpu, nvml.SUCCESS },
				},
				gpuInfosByUUID: map[string]*GpuInfo{parent.UUID: parent},
			}

			live := tc.live
			live.ParentUUID = parent.UUID
			require.NoError(t, l.DeleteMigDevice(&live))
			require.Equal(t, tc.wantEvents, events)
		})
	}
}

func withoutMigDeviceRuntimeFields(info *MigDeviceInfo) *MigDeviceInfo {
	if info == nil {
		return nil
	}
	copy := *info
	copy.parent = nil
	copy.giProfileInfo = nil
	copy.gIInfo = nil
	copy.ciProfileInfo = nil
	copy.cIInfo = nil
	return &copy
}

func TestDeviceLibSelectCIProfile(t *testing.T) {
	standard := [2]int{nvml.COMPUTE_INSTANCE_PROFILE_1_SLICE, nvml.COMPUTE_INSTANCE_ENGINE_PROFILE_SHARED}
	rev1 := [2]int{nvml.COMPUTE_INSTANCE_PROFILE_1_SLICE_REV1, nvml.COMPUTE_INSTANCE_ENGINE_PROFILE_SHARED}
	low := nvml.ComputeInstanceProfileInfo{Id: uint32(standard[0]), MultiprocessorCount: 14}
	high := nvml.ComputeInstanceProfileInfo{Id: uint32(rev1[0]), MultiprocessorCount: 16}
	tests := map[string]struct {
		order   [][2]int
		returns map[[2]int]nvml.Return
		want    nvml.ComputeInstanceProfileInfo
		wantErr string
	}{
		"single candidate":      {order: [][2]int{standard}, want: low},
		"highest count last":    {order: [][2]int{standard, rev1}, want: high},
		"highest count first":   {order: [][2]int{rev1, standard}, want: high},
		"unsupported alternate": {order: [][2]int{rev1, standard}, returns: map[[2]int]nvml.Return{rev1: nvml.ERROR_NOT_SUPPORTED}, want: low},
		"unsupported standard":  {order: [][2]int{standard, rev1}, returns: map[[2]int]nvml.Return{standard: nvml.ERROR_NOT_SUPPORTED}, want: high},
		"all unsupported":       {order: [][2]int{standard, rev1}, returns: map[[2]int]nvml.Return{standard: nvml.ERROR_NOT_SUPPORTED, rev1: nvml.ERROR_NOT_SUPPORTED}, wantErr: "no valid CI profiles found"},
		"unexpected NVML error": {order: [][2]int{standard}, returns: map[[2]int]nvml.Return{standard: nvml.ERROR_UNKNOWN}, wantErr: "error getting Compute instance profile info"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			gi := &fakeNVMLGpuInstance{ciProfiles: map[[2]int]nvml.ComputeInstanceProfileInfo{standard: low, rev1: high}, ciProfileReturns: tc.returns}
			var profiles []nvdev.MigProfile
			for _, key := range tc.order {
				profile := testMigProfile().GetInfo()
				profile.CIProfileID, profile.CIEngProfileID = key[0], key[1]
				profiles = append(profiles, &profile)
			}
			got, err := (deviceLib{}).selectCIProfile(gi, profiles)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
			require.Equal(t, tc.order, gi.ciProfileCalls)
		})
	}
}

func TestDeviceLibInspectMigProfilesAndPlacements(t *testing.T) {
	for name, ids := range map[string][]int{
		"rev1": {nvml.COMPUTE_INSTANCE_PROFILE_1_SLICE, nvml.COMPUTE_INSTANCE_PROFILE_1_SLICE_REV1},
		"nvl":  {nvml.COMPUTE_INSTANCE_PROFILE_7_SLICE, nvml.COMPUTE_INSTANCE_PROFILE_7_SLICE_NVL},
	} {
		t.Run(name, func(t *testing.T) {
			var profiles []nvdev.MigProfile
			for _, id := range ids {
				profile := testMigProfile().GetInfo()
				profile.CIProfileID = id
				if name == "nvl" {
					profile.C, profile.G, profile.GB = 7, 7, 80
				}
				profiles = append(profiles, &profile)
			}
			partial := testMigProfile().GetInfo()
			partial.C = 0
			parent := &GpuInfo{minor: 1}
			device := fakeNVDevice{
				profiles:   append(append([]nvdev.MigProfile{}, profiles...), &partial),
				giProfile:  nvml.GpuInstanceProfileInfo{Id: 19, MultiprocessorCount: 16},
				placements: []nvml.GpuInstancePlacement{{Start: 0, Size: 1}, {Start: 2, Size: 1}},
			}
			got, err := (deviceLib{}).inspectMigProfilesAndPlacements(parent, device)
			require.NoError(t, err)
			require.Len(t, got, len(device.placements))
			for _, placement := range device.placements {
				spec := &MigSpec{Parent: parent, CandidateProfiles: profiles, GIProfileInfo: device.giProfile, Placement: placement}
				require.Equal(t, spec, got[spec.CanonicalName()])
			}
		})
	}
}

func TestDeviceLibFindMigDevBySpecGPUInstanceWithoutComputeInstance(t *testing.T) {
	enableDynamicMIGForTest(t)

	tests := map[string]struct {
		profileID          int
		placementStart     int
		wantGIID           int
		wantFound          bool
		getGpuInstancesRet nvml.Return
	}{
		"orphan GI matching profile and placement is found": {profileID: 19, placementStart: 2, wantGIID: 3, wantFound: true},
		"orphan GI at another placement is not matched":     {profileID: 19, placementStart: 4},
		"orphan GI of another profile is not matched":       {profileID: 14, placementStart: 2},
		"MIG disabled: no GPU instances is not an error":    {profileID: 19, placementStart: 2, getGpuInstancesRet: nvml.ERROR_NOT_SUPPORTED},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// Prepare created the GI, then CI creation failed: the GI exists
			// but no MIG device handle does (GetMigDeviceHandleByIndex yields
			// ERROR_NOT_FOUND for every index).
			var events []string
			gi := &fakeNVMLGpuInstance{
				info:      nvml.GpuInstanceInfo{Id: 3, ProfileId: 19, Placement: nvml.GpuInstancePlacement{Start: 2, Size: 1}},
				ciProfile: nvml.ComputeInstanceProfileInfo{Id: 7},
				events:    &events,
			}
			gpu := &fakeNVMLGPU{gi: gi, giProfile: nvml.GpuInstanceProfileInfo{Id: 19}, getGpuInstancesRet: tc.getGpuInstancesRet, events: &events}
			parent := &GpuInfo{UUID: "GPU-1", minor: 1, pciBusID: "0000:01:00.0"}
			l := deviceLib{
				nvmllib: &mockNVMLLibrary{
					deviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) { return gpu, nvml.SUCCESS },
				},
				gpuInfosByUUID:    map[string]*GpuInfo{parent.UUID: parent},
				gpuUUIDbyPCIBusID: map[PCIBusID]string{parent.pciBusID: parent.UUID},
			}

			got, err := l.FindMigDevBySpec(&MigSpecTuple{
				ParentMinor:    parent.minor,
				ProfileID:      tc.profileID,
				PlacementStart: tc.placementStart,
			})
			require.NoError(t, err)
			require.Empty(t, events, "a lookup must not change MIG state")
			if !tc.wantFound {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, tc.wantGIID, got.GIID)
			require.Equal(t, parent.UUID, got.ParentUUID)
		})
	}
}

// Rollback after CI creation failed: the GI is left without a CI and without a
// MIG device handle, and must still be destroyed.
func TestDeviceStateRollbackDestroysGPUInstanceWithoutComputeInstance(t *testing.T) {
	enableDynamicMIGForTest(t)

	var events []string
	gi := &fakeNVMLGpuInstance{
		info:                  nvml.GpuInstanceInfo{Id: 3, ProfileId: 19, Placement: nvml.GpuInstancePlacement{Start: 2, Size: 1}},
		getComputeInstanceRet: nvml.ERROR_NOT_FOUND,
		events:                &events,
	}
	gpu := &fakeNVMLGPU{gi: gi, giProfile: nvml.GpuInstanceProfileInfo{Id: 19}, events: &events}
	parent := &GpuInfo{UUID: "GPU-1", minor: 1, pciBusID: "0000:01:00.0"}
	state := &DeviceState{nvdevlib: &deviceLib{
		nvmllib: &mockNVMLLibrary{
			deviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) { return gpu, nvml.SUCCESS },
		},
		gpuInfosByUUID:    map[string]*GpuInfo{parent.UUID: parent},
		gpuUUIDbyPCIBusID: map[PCIBusID]string{parent.pciBusID: parent.UUID},
	}}

	err := state.deleteMigDevIfExistsAndNotUsedByCompletedClaim(
		&MigSpecTuple{ParentMinor: parent.minor, ProfileID: 19, PlacementStart: 2}, "gpu-1-mig-1g10gb-19-2", nil)
	require.NoError(t, err)
	require.Equal(t, []string{"destroy-gi", "set-mig-mode"}, events)
}
