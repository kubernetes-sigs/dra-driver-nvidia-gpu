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

package framework

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// GatePreset is a feature gate combination that the FabricManagerPartitioning
// suites run with.
type GatePreset struct {
	Name string
	// Helm is what enable-gates sets with helm upgrade.
	Helm map[string]bool
	// Check is what preflight requires the plugin to run with.
	Check map[string]bool
}

// GatePresets are the feature gate groups, plus the combination the VFIO and
// KubeVirt suite runs with. KubeVirt GPUsWithDRA reads the VFIO device's
// pciBusID from the KEP-5304 metadata file that DeviceMetadata generates.
var GatePresets = map[string]GatePreset{
	"A": {
		Name: "A",
		Helm: map[string]bool{
			"DynamicMIG": true, "NVMLDeviceHealthCheck": true, "FabricManagerPartitioning": true,
			"PassthroughSupport": false, "MPSSupport": false,
		},
		Check: map[string]bool{
			"DynamicMIG": true, "NVMLDeviceHealthCheck": true, "FabricManagerPartitioning": true,
			"PassthroughSupport": false, "MPSSupport": false,
		},
	},
	"B": {
		Name: "B",
		Helm: map[string]bool{
			"PassthroughSupport": true, "MPSSupport": true, "FabricManagerPartitioning": true, "DeviceMetadata": true,
			"DynamicMIG": false, "NVMLDeviceHealthCheck": false,
		},
		Check: map[string]bool{
			"PassthroughSupport": true, "MPSSupport": true, "FabricManagerPartitioning": true,
			"DynamicMIG": false, "NVMLDeviceHealthCheck": false,
		},
	},
	"C": {
		Name: "C",
		Helm: map[string]bool{
			"MPSSupport": true, "NVMLDeviceHealthCheck": true, "FabricManagerPartitioning": true,
			"DynamicMIG": false, "PassthroughSupport": false,
		},
		Check: map[string]bool{
			"MPSSupport": true, "NVMLDeviceHealthCheck": true, "FabricManagerPartitioning": true,
			"DynamicMIG": false, "PassthroughSupport": false,
		},
	},
	"vfio": {
		Name: "vfio",
		Helm: map[string]bool{
			"PassthroughSupport": true, "FabricManagerPartitioning": true, "DeviceMetadata": true,
			"DynamicMIG": false, "NVMLDeviceHealthCheck": false, "MPSSupport": false,
		},
		Check: map[string]bool{
			"PassthroughSupport": true, "FabricManagerPartitioning": true, "DeviceMetadata": true,
			"DynamicMIG": false, "NVMLDeviceHealthCheck": false,
		},
	},
}

// LookupGatePreset returns the preset called name (A, B, C, or vfio).
func LookupGatePreset(name string) (GatePreset, error) {
	p, ok := GatePresets[name]
	if !ok {
		return GatePreset{}, fmt.Errorf("unknown gate preset %q, want A, B, C, or vfio", name)
	}
	return p, nil
}

// SortedGates returns the gate names of m, sorted.
func SortedGates(m map[string]bool) []string {
	var names []string
	for g := range m {
		names = append(names, g)
	}
	sort.Strings(names)
	return names
}

func allPresetGates() []string {
	set := map[string]bool{}
	for _, p := range GatePresets {
		for g := range p.Helm {
			set[g] = true
		}
	}
	return SortedGates(set)
}

// helmUpgrade runs helm upgrade on the DRA driver with the given --set and -f
// arguments. Without DRA_VALUES, it reuses the release's values.
func (c *Cluster) helmUpgrade(ctx context.Context, extra ...string) error {
	args := []string{"upgrade", c.DRARelease, c.DRAChart, "-n", c.DRANamespace, "--wait"}
	if c.DRAValues != "" {
		args = append(args, "-f", c.DRAValues)
	} else {
		args = append(args, "--reuse-values")
	}
	args = append(args, extra...)
	c.Logf("helm %s", strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, "helm", args...)
	cmd.Stdout, cmd.Stderr = c.Log, c.Log
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("helm upgrade: %w", err)
	}
	return nil
}

// EnableGates saves the release's current featureGates to statePath (unless
// it already exists), then sets the preset's gates with helm upgrade and
// waits for the plugin.
func (c *Cluster) EnableGates(ctx context.Context, p GatePreset, statePath string) error {
	if _, err := os.Stat(statePath); os.IsNotExist(err) {
		out, err := exec.CommandContext(ctx, "helm", "get", "values", "-n", c.DRANamespace, c.DRARelease, "-o", "json").Output()
		if err != nil {
			return fmt.Errorf("helm get values: %w", err)
		}
		var values map[string]any
		if err := json.Unmarshal(out, &values); err != nil {
			return fmt.Errorf("parse helm values: %w", err)
		}
		state, _ := json.MarshalIndent(map[string]any{"featureGates": values["featureGates"]}, "", "  ")
		if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(statePath, state, 0o644); err != nil {
			return err
		}
		c.Logf("Saved current gates to %s", statePath)
	}
	var args []string
	for _, g := range SortedGates(p.Helm) {
		args = append(args, "--set", fmt.Sprintf("featureGates.%s=%t", g, p.Helm[g]))
	}
	if err := c.helmUpgrade(ctx, args...); err != nil {
		return err
	}
	_, err := c.WaitPluginReady(ctx)
	return err
}

// RestoreGates sets the featureGates saved by EnableGates with helm upgrade,
// turns off any preset gate the saved values don't set, and removes statePath.
func (c *Cluster) RestoreGates(ctx context.Context, statePath string) error {
	data, err := os.ReadFile(statePath)
	if err != nil {
		return fmt.Errorf("%s: %w; nothing to restore", statePath, err)
	}
	var state struct {
		FeatureGates map[string]any `json:"featureGates"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("parse %s: %w", statePath, err)
	}
	args := []string{"-f", statePath}
	for _, g := range allPresetGates() {
		if _, ok := state.FeatureGates[g]; !ok {
			args = append(args, "--set", fmt.Sprintf("featureGates.%s=false", g))
		}
	}
	if err := c.helmUpgrade(ctx, args...); err != nil {
		return err
	}
	if _, err := c.WaitPluginReady(ctx); err != nil {
		return err
	}
	return os.Remove(statePath)
}
