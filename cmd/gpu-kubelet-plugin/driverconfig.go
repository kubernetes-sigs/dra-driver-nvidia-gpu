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
	"os"
	"path/filepath"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	coreclientset "k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	"sigs.k8s.io/yaml"

	pluginconfigapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/config/v1alpha1"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
)

const (
	driverConfigDirectory = "/available-configs"
	driverConfigNodeLabel = "resource.nvidia.com/kubelet-plugin.config"
)

// DriverConfig is the GPU section selected for this node. A local type keeps
// plugin-internal device-type mapping out of the API package.
type DriverConfig pluginconfigapi.GpuPluginConfig

// defaultMigMode is the MIG mode of a node for which neither a profile nor
// the release-wide advertisement is set. Only then does the DynamicMIG gate
// select the MIG implementation.
func defaultMigMode() pluginconfigapi.MigMode {
	if featuregates.Enabled(featuregates.DynamicMIG) {
		return pluginconfigapi.MigModeDynamic
	}
	return pluginconfigapi.MigModeStatic
}

// migMode is the node's effective MIG mode. It selects the MIG implementation
// for discovery, ResourceSlices, Prepare, Unprepare, and startup cleanup, so
// an explicit mode is authoritative over the DynamicMIG gate.
func (c *DriverConfig) migMode() pluginconfigapi.MigMode {
	if c == nil {
		return defaultMigMode()
	}
	return c.Resources.Mig.Mode
}

// dynamicMIG reports whether this node uses the dynamic MIG implementation.
func (c *DriverConfig) dynamicMIG() bool {
	return c.migMode() == pluginconfigapi.MigModeDynamic
}

// A nil config publishes every type, with the MIG type of the default mode.
// Each mode maps to exactly one MIG device type.
func (c *DriverConfig) advertises(deviceType string) bool {
	if c == nil {
		switch deviceType {
		case MigStaticDeviceType, MigDynamicDeviceType:
			return deviceType == migDeviceTypeForMode(defaultMigMode())
		}
		return true
	}
	switch deviceType {
	case GpuDeviceType:
		return c.Resources.FullGPU.Enabled
	case MigStaticDeviceType:
		return c.Resources.Mig.Mode == pluginconfigapi.MigModeStatic
	case MigDynamicDeviceType:
		return c.Resources.Mig.Mode == pluginconfigapi.MigModeDynamic
	case VfioDeviceType:
		return c.Resources.Vfio.Enabled
	}
	return false
}

func migDeviceTypeForMode(mode pluginconfigapi.MigMode) string {
	switch mode {
	case pluginconfigapi.MigModeStatic:
		return MigStaticDeviceType
	case pluginconfigapi.MigModeDynamic:
		return MigDynamicDeviceType
	}
	return ""
}

// validateDefaultDriverConfig applies the per-node checks to the gate-derived
// defaults, which publish VFIO devices whenever PassthroughSupport is enabled.
func validateDefaultDriverConfig() error {
	if defaultMigMode() == pluginconfigapi.MigModeDynamic && featuregates.Enabled(featuregates.PassthroughSupport) {
		return fmt.Errorf("without an explicit MIG mode, feature gate %s selects dynamic MIG, which cannot be combined with %s: set gpu.resources.mig.mode in a kubelet plugin config profile, or resources.gpus.advertisement.mig.mode (--mig-mode) for the release-wide advertisement", featuregates.DynamicMIG, featuregates.PassthroughSupport)
	}
	return nil
}

// validate checks the effective advertisement only, so a node profile can
// override a release-wide default that would be invalid on this node.
func (c *DriverConfig) validate() error {
	config := (*pluginconfigapi.GpuPluginConfig)(c)
	if err := config.Normalize(); err != nil {
		return err
	}
	if err := config.Validate(); err != nil {
		return err
	}
	return config.ValidateFeatureGates()
}

// newReleaseDriverConfig returns the unvalidated release-wide advertisement
// from CLI flags, or nil when it is unset so the gate-derived defaults stay in
// effect.
func newReleaseDriverConfig(flags *Flags) *DriverConfig {
	if !flags.advertisementSet {
		return nil
	}
	config := &pluginconfigapi.GpuPluginConfig{
		Resources: pluginconfigapi.GpuResourceConfig{
			FullGPU: pluginconfigapi.GpuResourceAdvertisement{Enabled: flags.fullGPU},
			Mig:     pluginconfigapi.MigResourceAdvertisement{Mode: pluginconfigapi.MigMode(flags.migMode)},
			Vfio:    pluginconfigapi.VfioResourceAdvertisement{Enabled: flags.vfio},
		},
	}
	return (*DriverConfig)(config)
}

// profilesConfigured reports whether a profile ConfigMap is mounted. Helm
// mounts the directory only when profiles are configured, and the volume is
// not optional, so a configured ConfigMap that is missing keeps the pod from
// starting. A configured ConfigMap without profiles is an error.
func profilesConfigured(configDirectory string) (bool, error) {
	entries, err := os.ReadDir(configDirectory)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read kubelet plugin config directory: %w", err)
	}
	for _, entry := range entries {
		// Skip the ..data and timestamped directories of the atomic writer.
		if !strings.HasPrefix(entry.Name(), "..") {
			return true, nil
		}
	}
	return false, errors.New("configured kubelet plugin config ConfigMap has no profiles")
}

// resolveDriverConfigFromDirectory gives an explicit node label precedence over
// the Helm-selected default. A configured ConfigMap is authoritative, so a node
// that selects no profile, or a selected profile that is missing or invalid,
// fails closed. Returning no profile, which leaves publication to the
// release-wide settings, happens only without a configured ConfigMap. Feature
// gates are checked by the caller on the effective config only.
func resolveDriverConfigFromDirectory(
	ctx context.Context,
	client coreclientset.Interface,
	nodeName string,
	configDirectory string,
	defaultProfile string,
) (*DriverConfig, string, error) {
	configured, err := profilesConfigured(configDirectory)
	if err != nil {
		return nil, "", err
	}
	// Without profiles or a default, a node label cannot change the result,
	// so the release-wide path must not depend on the API server.
	if !configured && defaultProfile == "" {
		return nil, "", nil
	}

	if client == nil {
		return nil, "", errors.New("kubernetes client is required")
	}
	node, err := client.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, "", fmt.Errorf("get node %q: %w", nodeName, err)
	}

	profile := defaultProfile
	if selected, exists := node.Labels[driverConfigNodeLabel]; exists {
		if selected == "" {
			return nil, "", fmt.Errorf("kubelet plugin config node label %q must not be empty", driverConfigNodeLabel)
		}
		profile = selected
	}
	// Reached only with a configured ConfigMap: without one, an empty default
	// returned above.
	if profile == "" {
		return nil, "", fmt.Errorf("kubelet plugin config profiles are configured but node %q selects none: set node label %q or a default profile", nodeName, driverConfigNodeLabel)
	}
	if !configured {
		klog.Warningf("Kubelet plugin config profile %q is selected but no profile ConfigMap is configured; using the release-wide advertisement", profile)
		return nil, "", nil
	}

	if errs := validation.IsConfigMapKey(profile); len(errs) > 0 {
		return nil, "", fmt.Errorf("invalid kubelet plugin config profile %q: %v", profile, errs)
	}

	data, err := os.ReadFile(filepath.Join(configDirectory, profile))
	if err != nil {
		return nil, "", fmt.Errorf("read kubelet plugin config profile %q: %w", profile, err)
	}

	// Strict conversion rejects duplicate keys, which would otherwise resolve
	// silently to the last value before the strict decoder sees the JSON.
	jsonData, err := yaml.YAMLToJSONStrict(data)
	if err != nil {
		return nil, "", fmt.Errorf("decode kubelet plugin config profile %q: %w", profile, err)
	}
	obj, err := runtime.Decode(pluginconfigapi.StrictDecoder, jsonData)
	if err != nil {
		return nil, "", fmt.Errorf("decode kubelet plugin config profile %q: %w", profile, err)
	}
	config, ok := obj.(*pluginconfigapi.KubeletPluginConfig)
	if !ok {
		return nil, "", fmt.Errorf("kubelet plugin config profile %q: expected kind %s, got %T", profile, pluginconfigapi.KubeletPluginConfigKind, obj)
	}
	if err := config.Normalize(); err != nil {
		return nil, "", fmt.Errorf("normalize kubelet plugin config profile %q: %w", profile, err)
	}
	if err := config.Validate(); err != nil {
		return nil, "", fmt.Errorf("validate kubelet plugin config profile %q: %w", profile, err)
	}

	return (*DriverConfig)(config.Gpu), profile, nil
}
