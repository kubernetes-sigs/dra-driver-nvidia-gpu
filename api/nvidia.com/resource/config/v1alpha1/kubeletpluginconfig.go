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

package v1alpha1

import (
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
)

// MigMode selects which MIG implementation a node uses. An explicit mode is
// authoritative for the node; the DynamicMIG feature gate only supplies the
// default when no configuration sets a mode.
type MigMode string

const (
	MigModeNone    MigMode = "none"
	MigModeStatic  MigMode = "static"
	MigModeDynamic MigMode = "dynamic"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// KubeletPluginConfig is the node-local startup configuration of the kubelet
// plugins. Sections are per plugin.
type KubeletPluginConfig struct {
	metav1.TypeMeta `json:",inline"`
	Gpu             *GpuPluginConfig `json:"gpu,omitempty"`
}

// GpuPluginConfig is the GPU kubelet plugin section.
type GpuPluginConfig struct {
	Resources GpuResourceConfig `json:"resources"`
}

// GpuResourceConfig selects which discovered device types are published.
// Omitted resources are not advertised.
type GpuResourceConfig struct {
	FullGPU GpuResourceAdvertisement  `json:"fullGpu,omitempty"`
	Mig     MigResourceAdvertisement  `json:"mig,omitempty"`
	Vfio    VfioResourceAdvertisement `json:"vfio,omitempty"`
}

// GpuResourceAdvertisement selects whether full GPUs are published. Disabling
// it dedicates a node to MIG or VFIO devices, so the scheduler cannot allocate
// the same hardware through a full-GPU representation.
type GpuResourceAdvertisement struct {
	// Enabled is a value because omission and false both mean that full GPUs
	// are not advertised; profiles are complete policies and are not merged.
	Enabled bool `json:"enabled,omitempty"`
}

// MigResourceAdvertisement selects the node's MIG implementation and thereby
// whether MIG devices are published. An omitted mode is none. Drain a node
// before changing its mode, because MIG teardown follows the current mode.
type MigResourceAdvertisement struct {
	Mode MigMode `json:"mode,omitempty"`
}

// VfioResourceAdvertisement selects whether GPUs are published as VFIO
// passthrough devices. It requires the PassthroughSupport feature gate and
// cannot be combined with dynamic MIG.
type VfioResourceAdvertisement struct {
	// Enabled is a value because omission and false both mean that VFIO devices
	// are not advertised; profiles are complete policies and are not merged.
	Enabled bool `json:"enabled,omitempty"`
}

// Normalize defaults an omitted MIG mode to none.
func (c *KubeletPluginConfig) Normalize() error {
	if c.Gpu == nil {
		return nil
	}
	return c.Gpu.Normalize()
}

// Validate requires the GPU section, which is the only one consumed so far.
func (c *KubeletPluginConfig) Validate() error {
	if c.Gpu == nil {
		return errors.New("gpu section is required")
	}
	return c.Gpu.Validate()
}

// Normalize defaults an omitted MIG mode to none.
func (c *GpuPluginConfig) Normalize() error {
	if c.Resources.Mig.Mode == "" {
		c.Resources.Mig.Mode = MigModeNone
	}
	return nil
}

// Validate checks the advertisement independently of feature gates, so that an
// overridden release-wide default is not rejected for this node.
func (c *GpuPluginConfig) Validate() error {
	a := c.Resources
	switch a.Mig.Mode {
	case MigModeNone, MigModeStatic, MigModeDynamic:
	default:
		return fmt.Errorf("unknown mig mode %q", a.Mig.Mode)
	}
	if !a.FullGPU.Enabled && a.Mig.Mode == MigModeNone && !a.Vfio.Enabled {
		return errors.New("must enable at least one device type")
	}
	// Dynamic MIG owns every MIG device on the GPUs it manages, which leaves
	// no GPU that passthrough could safely detach.
	if a.Mig.Mode == MigModeDynamic && a.Vfio.Enabled {
		return fmt.Errorf("mig mode %q cannot be combined with vfio", a.Mig.Mode)
	}
	return nil
}

// ValidateFeatureGates rejects device types whose implementation is not
// enabled. DynamicMIG is a default selector, not an availability gate: an
// explicit mode selects the node's MIG implementation regardless of that gate.
func (c *GpuPluginConfig) ValidateFeatureGates() error {
	if c.Resources.Vfio.Enabled && !featuregates.Enabled(featuregates.PassthroughSupport) {
		return fmt.Errorf("vfio requires feature gate %s", featuregates.PassthroughSupport)
	}
	return nil
}
