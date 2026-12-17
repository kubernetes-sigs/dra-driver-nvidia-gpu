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

package featuregates

import (
	"fmt"
	"slices"
	"sync"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/component-base/featuregate"
	logsapi "k8s.io/component-base/logs/api/v1"
)

// featureGateEmulationVersion is the version passed to component-base's versioned
// feature gate. It must use Kubernetes-style versions (major.minor matching the
// Kubernetes release line), not the driver SemVer from VERSION.
//
// k8s.io/component-base/logs registers gates such as ContextualLogging at v1.24+
// / v1.30+. If emulation were driver v0.4, those specs compare as "newer than"
// emulation and the gate falls through to PreAlpha, which makes SetFromMap panic.
//
// Driver-local gates below use 0.x Version fields, they remain visible because
// 0.x < 1.y under apimachinery version ordering.
//
// Keep this major.minor aligned with the Kubernetes release we vendor in go.mod
// (k8s.io/* modules) and bump it whenever those dependencies move to a new kube minor.
//
// TODO: optionally isolate driver-only gates in their own registry so emulation can
// stay purely on driver SemVer without sharing a single version stream with component-base.
var featureGateEmulationVersion = version.MajorMinor(1, 37)

// The generic gates that k8s.io/component-base/featuregate registers for
// every feature gate set, but does not export.
const (
	allAlphaGate featuregate.Feature = "AllAlpha"
	allBetaGate  featuregate.Feature = "AllBeta"
)

const (
	// TimeSlicingSettings allows timeslicing settings to be customized.
	TimeSlicingSettings featuregate.Feature = "TimeSlicingSettings"

	// MPSSupport allows MPS (Multi-Process Service) settings to be specified.
	MPSSupport featuregate.Feature = "MPSSupport"

	// IMEXDaemonsWithDNSNames allows using DNS names instead of raw IPs for IMEX daemons.
	IMEXDaemonsWithDNSNames featuregate.Feature = "IMEXDaemonsWithDNSNames"

	// PassthroughSupport allows gpus to be configured with the vfio-pci driver.
	PassthroughSupport featuregate.Feature = "PassthroughSupport"

	// NVMLDeviceHealthCheck allows Device Health Checking using NVML.
	NVMLDeviceHealthCheck featuregate.Feature = "NVMLDeviceHealthCheck"

	// Enable dynamic MIG device management.
	DynamicMIG featuregate.Feature = "DynamicMIG"

	// ComputeDomainCliques enables using ComputeDomainClique CRD objects instead of
	// storing daemon info directly in ComputeDomainStatus.Nodes.
	ComputeDomainCliques featuregate.Feature = "ComputeDomainCliques"

	// CrashOnNVLinkFabricErrors causes the kubelet plugin to crash instead of
	// falling back to non-fabric mode when NVLink fabric errors are detected.
	CrashOnNVLinkFabricErrors featuregate.Feature = "CrashOnNVLinkFabricErrors"

	// DeviceMetadata allows the kubelet plugin to generate device metadata files
	// in the workloads for prepared devices.
	DeviceMetadata featuregate.Feature = "DeviceMetadata"

	// FabricManagerPartitioning enables Fabric Manager (NVSwitch) partition
	// management for full-GPU (gpu.nvidia.com) devices and Passthrough VFIO
	// devices. When enabled, Prepare activates the FM partition whose member
	// set exactly matches the claim's allocated physical GPUs; a non-matching
	// set fails Prepare. ResourceClaims should constrain allocation with
	// matchAttribute on gpu.nvidia.com/partitionN. Requires Fabric Manager
	// running with FABRIC_MODE=1. Applicable to full-GPU and VFIO claims.
	FabricManagerPartitioning featuregate.Feature = "FabricManagerPartitioning"

	// HostManagedIMEXDaemon gates whether the imex deployment mode
	// may be set to "hostManaged" (see pkg/imex). It does not directly change
	// driver behavior, it only unlocks the mode for clusters where
	// the cluster admin owns the host nvidia-imex daemon lifecycle.
	HostManagedIMEXDaemon featuregate.Feature = "HostManagedIMEXDaemon"

	// NodeLocalFabricIPC runs a single-node IMEX service and exposes its channel
	// to ComputeDomain workloads on nodes without an MNNVL clique.
	NodeLocalFabricIPC featuregate.Feature = "NodeLocalFabricIPC"

	// DRAListTypeAttributes allows the GPU kubelet plugin to publish list-valued
	// DRA device attributes. The cluster must have the Kubernetes feature gate
	// of the same name enabled before enabling this in the driver.
	DRAListTypeAttributes featuregate.Feature = "DRAListTypeAttributes"

	// ConsumableShares enables publishing consumable capacity and multi-allocation
	// (AllowMultipleAllocations) support for devices in ResourceSlices, allowing
	// multiple ResourceClaims to share the same GPU or MIG device when configured
	// via --consumable-shares. Note: MPS sharing is not supported when consumable
	// shares is enabled.
	ConsumableShares featuregate.Feature = "ConsumableShares"

	// LocalIPCDirectory allows a claim-scoped directory to be injected into
	// workload containers for same-node local IPC.
	LocalIPCDirectory featuregate.Feature = "LocalIPCDirectory"

	// ComputeDomainChannelReservations gives each workload ResourceClaimTemplate
	// of a ComputeDomain its own IMEX channel.
	//
	// - A ComputeDomain can list several templates in spec.channels.
	// - The controller assigns the channel when it admits a claim. Channels
	//   are unique per NVLink clique.
	// - Each kubelet plugin publishes one shared channel device, instead of one
	//   device per channel.
	// - ComputeDomains sharing IMEX daemons get distinct channels, so they can
	//   run on the same node.
	ComputeDomainChannelReservations featuregate.Feature = "ComputeDomainChannelReservations"

	// ComputeDomainDaemonSet unlocks imex.daemonLifecycle=static: one static
	// IMEX daemon per node, managed through the ComputeDomainDaemonSet object,
	// is shared by all ComputeDomains, each with its own IMEX channels.
	ComputeDomainDaemonSet featuregate.Feature = "ComputeDomainDaemonSet"
)

// Feature gate Version fields use driver SemVer major.minor.
// Former calendar-based release lines map to SemVer minors for reference when
// adding new VersionedSpecs or backport notes:
//   ~25.3 -> 0.1, ~25.8 -> 0.2, ~25.12 -> 0.3, ~26.4 -> 0.4
//

// featureSpec describes a project-specific feature gate.
type featureSpec struct {
	// minKubernetesVersion is the oldest Kubernetes minor release in which
	// every upstream API and feature gate this gate relies on is at least
	// Beta. The kubelet plugins and the ComputeDomain controller disable the
	// gate at startup when the API server is older, unless the user set it
	// explicitly. A
	// gate must not have a lower minimum than the gates it depends on (see
	// defaultFeatureGateDependencies), otherwise disabling those leaves an
	// invalid default combination behind.
	minKubernetesVersion *version.Version
	// kubernetesFeatureGates are the upstream Kubernetes feature gates this
	// gate relies on. Before minKubernetesVersion, some of them are not Beta
	// yet and must be enabled explicitly in the cluster, otherwise the API
	// server drops the fields they guard.
	kubernetesFeatureGates []string
	// versionedSpecs is the gate's lifecycle, keyed by driver SemVer.
	versionedSpecs featuregate.VersionedSpecs
}

// defaultFeatureGates contains the default settings for all project-specific feature gates.
// These will be registered with the standard Kubernetes feature gate system.
var defaultFeatureGates = map[featuregate.Feature]featureSpec{
	TimeSlicingSettings: {
		minKubernetesVersion: version.MajorMinor(1, 32),
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    false,
				PreRelease: featuregate.Alpha,
				Version:    version.MajorMinor(0, 2),
			},
			{
				Default:    true,
				PreRelease: featuregate.Beta,
				Version:    version.MajorMinor(0, 6),
			},
		},
	},
	MPSSupport: {
		minKubernetesVersion: version.MajorMinor(1, 32),
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    false,
				PreRelease: featuregate.Alpha,
				Version:    version.MajorMinor(0, 2),
			},
			{
				Default:    true,
				PreRelease: featuregate.Beta,
				Version:    version.MajorMinor(0, 6),
			},
		},
	},
	IMEXDaemonsWithDNSNames: {
		minKubernetesVersion: version.MajorMinor(1, 32),
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    true,
				PreRelease: featuregate.Beta,
				Version:    version.MajorMinor(0, 2),
			},
		},
	},
	// PassthroughSupport needs DRAPartitionableDevices (Beta in 1.36).
	PassthroughSupport: {
		minKubernetesVersion:   version.MajorMinor(1, 36),
		kubernetesFeatureGates: []string{"DRAPartitionableDevices"},
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    false,
				PreRelease: featuregate.Alpha,
				Version:    version.MajorMinor(0, 3),
			},
		},
	},
	// DynamicMIG stays disabled in Beta because enabling it destroys MIG
	// devices that no prepared claim uses, which breaks static MIG setups.
	// It needs DRAPartitionableDevices (Beta in 1.36).
	DynamicMIG: {
		minKubernetesVersion:   version.MajorMinor(1, 36),
		kubernetesFeatureGates: []string{"DRAPartitionableDevices"},
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    false,
				PreRelease: featuregate.Alpha,
				Version:    version.MajorMinor(0, 3),
			},
			{
				Default:    false,
				PreRelease: featuregate.Beta,
				Version:    version.MajorMinor(0, 6),
			},
		},
	},
	// NVMLDeviceHealthCheck needs DRADeviceTaints (Beta in 1.36).
	NVMLDeviceHealthCheck: {
		minKubernetesVersion:   version.MajorMinor(1, 36),
		kubernetesFeatureGates: []string{"DRADeviceTaints"},
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    false,
				PreRelease: featuregate.Alpha,
				Version:    version.MajorMinor(0, 3),
			},
		},
	},
	ComputeDomainCliques: {
		minKubernetesVersion: version.MajorMinor(1, 32),
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    true,
				PreRelease: featuregate.Beta,
				Version:    version.MajorMinor(0, 3),
			},
		},
	},
	CrashOnNVLinkFabricErrors: {
		minKubernetesVersion: version.MajorMinor(1, 32),
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    true,
				PreRelease: featuregate.Beta,
				Version:    version.MajorMinor(0, 3),
			},
		},
	},
	DeviceMetadata: {
		minKubernetesVersion: version.MajorMinor(1, 32),
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    false,
				PreRelease: featuregate.Alpha,
				Version:    version.MajorMinor(0, 4),
			},
			{
				Default:    true,
				PreRelease: featuregate.Beta,
				Version:    version.MajorMinor(0, 6),
			},
		},
	},
	FabricManagerPartitioning: {
		minKubernetesVersion: version.MajorMinor(1, 32),
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    false,
				PreRelease: featuregate.Alpha,
				Version:    version.MajorMinor(0, 5),
			},
			{
				Default:    true,
				PreRelease: featuregate.Beta,
				Version:    version.MajorMinor(0, 6),
			},
		},
	},
	HostManagedIMEXDaemon: {
		minKubernetesVersion: version.MajorMinor(1, 32),
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    false,
				PreRelease: featuregate.Alpha,
				Version:    version.MajorMinor(0, 5),
			},
		},
	},
	NodeLocalFabricIPC: {
		minKubernetesVersion: version.MajorMinor(1, 32),
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    false,
				PreRelease: featuregate.Alpha,
				Version:    version.MajorMinor(0, 6),
			},
		},
	},
	// DRAListTypeAttributes needs the Kubernetes gate of the same name (Beta
	// in 1.38).
	DRAListTypeAttributes: {
		minKubernetesVersion:   version.MajorMinor(1, 38),
		kubernetesFeatureGates: []string{"DRAListTypeAttributes"},
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    false,
				PreRelease: featuregate.Alpha,
				Version:    version.MajorMinor(0, 4),
			},
		},
	},
	// ConsumableShares needs DRAConsumableCapacity (Beta in 1.36).
	ConsumableShares: {
		minKubernetesVersion:   version.MajorMinor(1, 36),
		kubernetesFeatureGates: []string{"DRAConsumableCapacity"},
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    false,
				PreRelease: featuregate.Alpha,
				Version:    version.MajorMinor(0, 5),
			},
		},
	},
	LocalIPCDirectory: {
		minKubernetesVersion: version.MajorMinor(1, 32),
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    false,
				PreRelease: featuregate.Alpha,
				Version:    version.MajorMinor(0, 6),
			},
		},
	},
	// ComputeDomainChannelReservations needs DRAConsumableCapacity,
	// DRADeviceBindingConditions and DRADeviceTaints (all Beta in 1.36), and
	// DRAResourceClaimDeviceStatus (Beta in 1.33).
	ComputeDomainChannelReservations: {
		minKubernetesVersion: version.MajorMinor(1, 36),
		kubernetesFeatureGates: []string{
			"DRAConsumableCapacity",
			"DRADeviceBindingConditions",
			"DRADeviceTaints",
			"DRAResourceClaimDeviceStatus",
		},
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    false,
				PreRelease: featuregate.Alpha,
				Version:    version.MajorMinor(0, 6),
			},
		},
	},
	ComputeDomainDaemonSet: {
		minKubernetesVersion: version.MajorMinor(1, 36),
		versionedSpecs: featuregate.VersionedSpecs{
			{
				Default:    false,
				PreRelease: featuregate.Alpha,
				Version:    version.MajorMinor(0, 6),
			},
		},
	},
}

// defaultFeatureGateDependencies lists, for each project-specific feature
// gate, the gates that must also be enabled. The feature gate registry
// rejects any combination that leaves a dependency disabled.
var defaultFeatureGateDependencies = map[featuregate.Feature][]featuregate.Feature{
	ComputeDomainCliques: {IMEXDaemonsWithDNSNames},
	// Static IMEX daemons register in cliques and serve reserved channels.
	ComputeDomainDaemonSet: {ComputeDomainCliques, ComputeDomainChannelReservations},
}

var (
	featureGatesOnce sync.Once
	featureGates     featuregate.MutableVersionedFeatureGate
)

// FeatureGates instantiates and returns the package-level singleton representing
// the set of all feature gates and their values.
// It contains both project-specific feature gates and standard Kubernetes logging feature gates.
func FeatureGates() featuregate.MutableVersionedFeatureGate {
	if featureGates == nil {
		featureGatesOnce.Do(func() {
			featureGates = newFeatureGates(featureGateEmulationVersion)
		})
	}
	return featureGates
}

// newFeatureGates instantiates a new set of feature gates with both standard Kubernetes
// logging feature gates and project-specific feature gates, along with appropriate default values.
// Mostly used for testing.
func newFeatureGates(version *version.Version) featuregate.MutableVersionedFeatureGate {
	// Create a versioned feature gate with the specified version
	// This ensures proper version handling for our feature gates
	fg := featuregate.NewVersionedFeatureGate(version)

	// Add standard Kubernetes logging feature gates
	utilruntime.Must(logsapi.AddFeatureGates(fg))

	// Add project-specific feature gates
	versionedSpecs := make(map[featuregate.Feature]featuregate.VersionedSpecs, len(defaultFeatureGates))
	for feature, spec := range defaultFeatureGates {
		versionedSpecs[feature] = spec.versionedSpecs
	}
	utilruntime.Must(fg.AddVersioned(versionedSpecs))

	// AddDependencies sorts the dependency lists in place.
	dependencies := make(map[featuregate.Feature][]featuregate.Feature, len(defaultFeatureGateDependencies))
	for feature, deps := range defaultFeatureGateDependencies {
		dependencies[feature] = slices.Clone(deps)
	}
	utilruntime.Must(fg.AddDependencies(dependencies))

	// Override default logging feature gate values
	loggingOverrides := map[string]bool{
		string(logsapi.ContextualLogging): true,
	}
	utilruntime.Must(fg.SetFromMap(loggingOverrides))

	return fg
}

// ValidateFeatureGates returns an error for feature gate combinations that
// defaultFeatureGateDependencies cannot express, such as mutually exclusive
// gates.
func ValidateFeatureGates() error {
	if Enabled(PassthroughSupport) && Enabled(NVMLDeviceHealthCheck) {
		return fmt.Errorf("feature gate %s is currently mutually exclusive with %s", PassthroughSupport, NVMLDeviceHealthCheck)
	}

	return nil
}

// MinKubernetesVersion returns the oldest Kubernetes minor release that
// supports a project-specific feature gate, or nil for any other gate.
func MinKubernetesVersion(feature featuregate.Feature) *version.Version {
	return defaultFeatureGates[feature].minKubernetesVersion
}

// KubernetesFeatureGates returns the upstream Kubernetes feature gates that a
// project-specific feature gate relies on, or nil for any other gate.
func KubernetesFeatureGates(feature featuregate.Feature) []string {
	return slices.Clone(defaultFeatureGates[feature].kubernetesFeatureGates)
}

// DisableUnsupportedFeatureGates disables every project-specific feature gate
// that is enabled by default and whose minimum Kubernetes version is newer
// than serverVersion. Gates the user enabled explicitly, by name or through
// AllAlpha or AllBeta, are left as they are, because the cluster may have
// enabled the Kubernetes feature gates they rely on. It returns the disabled
// gates and the explicitly enabled gates below their minimum, both sorted by
// name.
func DisableUnsupportedFeatureGates(serverVersion *version.Version) (disabled, kept []featuregate.Feature, err error) {
	return disableUnsupportedFeatureGates(FeatureGates(), defaultFeatureGates, serverVersion)
}

func disableUnsupportedFeatureGates(fg featuregate.MutableVersionedFeatureGate, specs map[featuregate.Feature]featureSpec, serverVersion *version.Version) ([]featuregate.Feature, []featuregate.Feature, error) {
	var disabled, kept []featuregate.Feature
	for feature, spec := range specs {
		if !fg.Enabled(feature) || serverVersion.AtLeast(spec.minKubernetesVersion) {
			continue
		}
		if userSet(fg, feature) {
			kept = append(kept, feature)
		} else {
			disabled = append(disabled, feature)
		}
	}
	slices.Sort(kept)
	if len(disabled) == 0 {
		return nil, kept, nil
	}
	slices.Sort(disabled)

	states := make(map[string]bool, len(disabled))
	for _, feature := range disabled {
		states[string(feature)] = false
	}
	if err := fg.SetFromMap(states); err != nil {
		return nil, nil, fmt.Errorf("disable feature gates unsupported by Kubernetes %s: %w", serverVersion, err)
	}
	return disabled, kept, nil
}

// userSet reports whether the user set feature by name, or set AllAlpha or
// AllBeta while feature is at that stage. ExplicitlySet only covers the
// former.
func userSet(fg featuregate.MutableVersionedFeatureGate, feature featuregate.Feature) bool {
	if fg.ExplicitlySet(feature) {
		return true
	}
	switch fg.GetAll()[feature].PreRelease {
	case featuregate.Alpha:
		return fg.ExplicitlySet(allAlphaGate)
	case featuregate.Beta:
		return fg.ExplicitlySet(allBetaGate)
	}
	return false
}

// Enabled returns true if the specified feature gate is enabled in the global FeatureGates singleton.
// This is a convenience function that uses the global feature gate registry.
func Enabled(feature featuregate.Feature) bool {
	return FeatureGates().Enabled(feature)
}

// KnownFeatures returns a list of known feature gates with their descriptions.
func KnownFeatures() []string {
	return FeatureGates().KnownFeatures()
}

// ToMap returns all known feature gates as a map[string]bool suitable for
// template rendering (e.g., {"FeatureA": true, "FeatureB": false}).
// Returns an empty map if no feature gates are configured.
func ToMap() map[string]bool {
	result := make(map[string]bool)
	for feature := range FeatureGates().GetAll() {
		result[string(feature)] = FeatureGates().Enabled(feature)
	}
	return result
}
