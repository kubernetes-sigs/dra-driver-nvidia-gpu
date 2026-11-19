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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	pluginconfigapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/config/v1alpha1"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
	pkgflags "sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flags"
)

var (
	gpuAdvertised        = pluginconfigapi.GpuResourceAdvertisement{Enabled: true}
	vfioAdvertised       = pluginconfigapi.VfioResourceAdvertisement{Enabled: true}
	staticMigAdvertised  = pluginconfigapi.MigResourceAdvertisement{Mode: pluginconfigapi.MigModeStatic}
	dynamicMigAdvertised = pluginconfigapi.MigResourceAdvertisement{Mode: pluginconfigapi.MigModeDynamic}
	noMigAdvertised      = pluginconfigapi.MigResourceAdvertisement{Mode: pluginconfigapi.MigModeNone}
)

// migModeDriverConfig returns a full-GPU config with an explicit MIG mode.
func migModeDriverConfig(mode pluginconfigapi.MigMode) *DriverConfig {
	return &DriverConfig{Resources: pluginconfigapi.GpuResourceConfig{
		FullGPU: gpuAdvertised,
		Mig:     pluginconfigapi.MigResourceAdvertisement{Mode: mode},
	}}
}

const dynamicProfile = `
apiVersion: config.resource.nvidia.com/v1alpha1
kind: KubeletPluginConfig
gpu:
  resources:
    mig: {mode: dynamic}
`

const containerProfile = `
apiVersion: config.resource.nvidia.com/v1alpha1
kind: KubeletPluginConfig
gpu:
  resources:
    fullGpu: {enabled: true}
    mig: {mode: static}
`

// newDriverConfigTestEnv writes profiles into a temporary config directory and
// returns it with a fake client holding node-a with the given labels. Nil
// profiles leave the directory absent, as when no ConfigMap is configured.
func newDriverConfigTestEnv(t *testing.T, labels map[string]string, profiles map[string]string) (string, *k8sfake.Clientset) {
	t.Helper()
	directory := filepath.Join(t.TempDir(), "available-configs")
	if profiles != nil {
		require.NoError(t, os.Mkdir(directory, 0700))
	}
	for name, contents := range profiles {
		require.NoError(t, os.WriteFile(filepath.Join(directory, name), []byte(contents), 0600))
	}
	client := k8sfake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: labels},
	})
	return directory, client
}

func TestDriverConfigAdvertises(t *testing.T) {
	tests := map[string]struct {
		config     *DriverConfig
		dynamicMIG bool
		want       map[string]bool
	}{
		"nil config publishes static MIG by default": {
			want: map[string]bool{GpuDeviceType: true, MigStaticDeviceType: true, MigDynamicDeviceType: false, VfioDeviceType: true},
		},
		"nil config publishes dynamic MIG when DynamicMIG is enabled": {
			dynamicMIG: true,
			want:       map[string]bool{GpuDeviceType: true, MigStaticDeviceType: false, MigDynamicDeviceType: true, VfioDeviceType: true},
		},
		"explicit static MIG mode ignores DynamicMIG": {
			config:     &DriverConfig{Resources: pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised, Mig: staticMigAdvertised}},
			dynamicMIG: true,
			want:       map[string]bool{GpuDeviceType: true, MigStaticDeviceType: true, MigDynamicDeviceType: false, VfioDeviceType: false},
		},
		"static MIG mode advertises only static MIG": {
			config: &DriverConfig{Resources: pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised, Mig: staticMigAdvertised}},
			want:   map[string]bool{GpuDeviceType: true, MigStaticDeviceType: true, MigDynamicDeviceType: false, VfioDeviceType: false},
		},
		"dynamic MIG mode advertises only dynamic MIG": {
			config: &DriverConfig{Resources: pluginconfigapi.GpuResourceConfig{Mig: dynamicMigAdvertised}},
			want:   map[string]bool{GpuDeviceType: false, MigStaticDeviceType: false, MigDynamicDeviceType: true, VfioDeviceType: false},
		},
		"vfio only": {
			config: &DriverConfig{Resources: pluginconfigapi.GpuResourceConfig{Mig: noMigAdvertised, Vfio: vfioAdvertised}},
			want:   map[string]bool{GpuDeviceType: false, MigStaticDeviceType: false, MigDynamicDeviceType: false, VfioDeviceType: true},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			setVfioTestFeatureGate(t, featuregates.DynamicMIG, tc.dynamicMIG)
			for deviceType, want := range tc.want {
				assert.Equal(t, want, tc.config.advertises(deviceType), deviceType)
			}
		})
	}
}

// The effective MIG mode selects the MIG implementation. DynamicMIG supplies
// it only when no config is selected; an omitted mode in a selected config is
// none, not the gate default.
func TestDriverConfigMigMode(t *testing.T) {
	tests := map[string]struct {
		config         *DriverConfig
		dynamicMIG     bool
		wantMode       pluginconfigapi.MigMode
		wantDynamicMIG bool
	}{
		"unset mode follows DynamicMIG off": {
			wantMode: pluginconfigapi.MigModeStatic,
		},
		"unset mode follows DynamicMIG on": {
			dynamicMIG:     true,
			wantMode:       pluginconfigapi.MigModeDynamic,
			wantDynamicMIG: true,
		},
		"explicit static with DynamicMIG on stays static": {
			config:     migModeDriverConfig(pluginconfigapi.MigModeStatic),
			dynamicMIG: true,
			wantMode:   pluginconfigapi.MigModeStatic,
		},
		"explicit dynamic with DynamicMIG off is dynamic": {
			config:         migModeDriverConfig(pluginconfigapi.MigModeDynamic),
			wantMode:       pluginconfigapi.MigModeDynamic,
			wantDynamicMIG: true,
		},
		"explicit none with DynamicMIG on uses no MIG implementation": {
			config:     migModeDriverConfig(pluginconfigapi.MigModeNone),
			dynamicMIG: true,
			wantMode:   pluginconfigapi.MigModeNone,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			setVfioTestFeatureGate(t, featuregates.DynamicMIG, tc.dynamicMIG)
			assert.Equal(t, tc.wantMode, tc.config.migMode())
			assert.Equal(t, tc.wantDynamicMIG, tc.config.dynamicMIG())
			state := &DeviceState{config: &Config{driverConfig: tc.config}}
			assert.Equal(t, tc.wantDynamicMIG, state.dynamicMIG(), "DeviceState must follow the effective mode")
		})
	}
}

// Each node's plugin resolves its own mode, so one cluster can run static and
// dynamic MIG nodes side by side under the same feature gates.
func TestNewRuntimeConfigMixedNodes(t *testing.T) {
	for _, dynamicMIG := range []bool{false, true} {
		setVfioTestFeatureGate(t, featuregates.DynamicMIG, dynamicMIG)
		setVfioTestFeatureGate(t, featuregates.PassthroughSupport, false)
		profiles := map[string]string{"container": containerProfile, "dynamic": dynamicProfile}
		got := map[string]pluginconfigapi.MigMode{}
		for node, profile := range map[string]string{"static-node": "container", "dynamic-node": "dynamic"} {
			directory := filepath.Join(t.TempDir(), "available-configs")
			require.NoError(t, os.Mkdir(directory, 0700))
			for name, contents := range profiles {
				require.NoError(t, os.WriteFile(filepath.Join(directory, name), []byte(contents), 0600))
			}
			client := k8sfake.NewSimpleClientset(&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: node, Labels: map[string]string{driverConfigNodeLabel: profile}},
			})
			flags := Flags{nodeName: node}
			config, err := newRuntimeConfig(context.Background(), &flags, pkgflags.ClientSets{Core: client}, directory)
			require.NoError(t, err, "DynamicMIG=%v node %s", dynamicMIG, node)
			got[node] = config.driverConfig.migMode()
		}
		assert.Equal(t, map[string]pluginconfigapi.MigMode{
			"static-node":  pluginconfigapi.MigModeStatic,
			"dynamic-node": pluginconfigapi.MigModeDynamic,
		}, got, "DynamicMIG=%v", dynamicMIG)
	}
}

func TestResolveDriverConfig(t *testing.T) {
	containerAdvertisement := &pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised, Mig: staticMigAdvertised}
	tests := map[string]struct {
		labels            map[string]string
		defaultProfile    string
		profiles          map[string]string
		wantProfile       string
		wantAdvertisement *pluginconfigapi.GpuResourceConfig
		wantErr           string
	}{
		"node label overrides default": {
			labels:            map[string]string{driverConfigNodeLabel: "container"},
			defaultProfile:    "missing",
			profiles:          map[string]string{"container": containerProfile},
			wantProfile:       "container",
			wantAdvertisement: containerAdvertisement,
		},
		"documented node label selects profile": {
			labels:            map[string]string{"resource.nvidia.com/kubelet-plugin.config": "container"},
			profiles:          map[string]string{"container": containerProfile},
			wantProfile:       "container",
			wantAdvertisement: containerAdvertisement,
		},
		"default applies to unlabeled node": {
			defaultProfile:    "container",
			profiles:          map[string]string{"container": containerProfile},
			wantProfile:       "container",
			wantAdvertisement: containerAdvertisement,
		},
		"configured ConfigMap with no label and no default fails closed": {
			profiles: map[string]string{"container": containerProfile},
			wantErr:  `kubelet plugin config profiles are configured but node "node-a" selects none`,
		},
		"unconfigured ConfigMap applies no profile": {
			labels:         map[string]string{driverConfigNodeLabel: "container"},
			defaultProfile: "container",
		},
		"configured ConfigMap without profiles fails": {
			profiles: map[string]string{"..data": ""},
			wantErr:  "configured kubelet plugin config ConfigMap has no profiles",
		},
		"empty label fails closed": {
			labels:   map[string]string{driverConfigNodeLabel: ""},
			profiles: map[string]string{"container": containerProfile},
			wantErr:  "must not be empty",
		},
		"label names profile missing from present ConfigMap": {
			labels:   map[string]string{driverConfigNodeLabel: "missing"},
			profiles: map[string]string{"container": containerProfile},
			wantErr:  `read kubelet plugin config profile "missing"`,
		},
		"default names profile missing from present ConfigMap": {
			defaultProfile: "missing",
			profiles:       map[string]string{"container": containerProfile},
			wantErr:        `read kubelet plugin config profile "missing"`,
		},
		"profile name escaping the config directory": {
			defaultProfile: "../container",
			profiles:       map[string]string{"container": containerProfile},
			wantErr:        `invalid kubelet plugin config profile "../container"`,
		},
		"other kind": {
			defaultProfile: "container",
			profiles: map[string]string{"container": `
apiVersion: resource.nvidia.com/v1beta1
kind: GpuConfig
`},
			wantErr: "no kind",
		},
		"unknown field fails strict decoding": {
			defaultProfile: "container",
			profiles: map[string]string{"container": `
apiVersion: config.resource.nvidia.com/v1alpha1
kind: KubeletPluginConfig
gpu:
  resources: {fullGpu: {enabled: true}}
  sharing: {}
`},
			wantErr: `unknown field "gpu.sharing"`,
		},
		"unknown mig mode": {
			defaultProfile: "container",
			profiles: map[string]string{"container": `
apiVersion: config.resource.nvidia.com/v1alpha1
kind: KubeletPluginConfig
gpu:
  resources: {mig: {mode: mixed}}
`},
			wantErr: `validate kubelet plugin config profile "container": unknown mig mode "mixed"`,
		},
		"duplicate enabled key fails strict decoding": {
			defaultProfile: "container",
			profiles: map[string]string{"container": `
apiVersion: config.resource.nvidia.com/v1alpha1
kind: KubeletPluginConfig
gpu:
  resources:
    fullGpu: {enabled: false, enabled: true}
`},
			wantErr: "decode kubelet plugin config profile \"container\": yaml: unmarshal errors:\n  line 6: key \"enabled\" already set in map",
		},
		"duplicate mode key fails strict decoding": {
			defaultProfile: "container",
			profiles: map[string]string{"container": `
apiVersion: config.resource.nvidia.com/v1alpha1
kind: KubeletPluginConfig
gpu:
  resources:
    fullGpu:
      enabled: true
    mig:
      mode: none
      mode: static
`},
			wantErr: "decode kubelet plugin config profile \"container\": yaml: unmarshal errors:\n  line 10: key \"mode\" already set in map",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			directory, client := newDriverConfigTestEnv(t, tc.labels, tc.profiles)

			config, profile, err := resolveDriverConfigFromDirectory(context.Background(), client, "node-a", directory, tc.defaultProfile)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantProfile, profile)
			if tc.wantAdvertisement == nil {
				assert.Nil(t, config)
				return
			}
			require.NotNil(t, config)
			assert.Equal(t, *tc.wantAdvertisement, config.Resources)
		})
	}
}

func TestResolveDriverConfigWithoutProfilesOrDefaultSkipsNodeLookup(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "available-configs")
	client := k8sfake.NewSimpleClientset()

	config, profile, err := resolveDriverConfigFromDirectory(context.Background(), client, "node-a", directory, "")

	require.NoError(t, err)
	assert.Nil(t, config)
	assert.Empty(t, profile)
	assert.Empty(t, client.Actions())
}

// Helm renders the release-wide advertisement as FULL_GPU, MIG_MODE, and VFIO variables, so an
// explicit false or none must still count as set.
func TestAdvertiseFlagsSetFromEnvironment(t *testing.T) {
	tests := map[string]struct {
		env     map[string]string
		args    []string
		wantSet bool
		wantGpu bool
		wantMig string
	}{
		"unset": {
			wantSet: false,
		},
		"explicit false and none from environment": {
			env:     map[string]string{"FULL_GPU": "false", "MIG_MODE": "none", "VFIO": "false"},
			wantSet: true,
			wantMig: "none",
		},
		"environment enables gpu": {
			env:     map[string]string{"FULL_GPU": "true"},
			wantSet: true,
			wantGpu: true,
		},
		"command-line flag": {
			args:    []string{"--mig-mode=dynamic"},
			wantSet: true,
			wantMig: "dynamic",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			for _, key := range []string{"FULL_GPU", "MIG_MODE", "VFIO"} {
				t.Setenv(key, "")
				require.NoError(t, os.Unsetenv(key))
			}
			for key, value := range tc.env {
				t.Setenv(key, value)
			}

			var gotSet, gotGpu bool
			var gotMig string
			app := newApp()
			app.Before = nil
			app.After = nil
			app.Action = func(c *cli.Context) error {
				gotSet = c.IsSet("full-gpu") || c.IsSet("mig-mode") || c.IsSet("vfio")
				gotGpu = c.Bool("full-gpu")
				gotMig = c.String("mig-mode")
				return nil
			}

			require.NoError(t, app.Run(append([]string{"gpu-kubelet-plugin", "--node-name=node-a", "--image-name=image"}, tc.args...)))
			assert.Equal(t, tc.wantSet, gotSet)
			assert.Equal(t, tc.wantGpu, gotGpu)
			assert.Equal(t, tc.wantMig, gotMig)
		})
	}
}

func TestNewRuntimeConfig(t *testing.T) {
	releaseAdvertisement := &pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised, Mig: noMigAdvertised}
	tests := map[string]struct {
		labels            map[string]string
		profiles          map[string]string
		flags             Flags
		dynamicMIG        bool
		passthrough       bool
		wantAdvertisement *pluginconfigapi.GpuResourceConfig
		wantMigMode       pluginconfigapi.MigMode
		wantErr           string
	}{
		"node profile overrides release-wide advertisement": {
			labels:            map[string]string{driverConfigNodeLabel: "container"},
			profiles:          map[string]string{"container": containerProfile},
			flags:             Flags{advertisementSet: true, fullGPU: true},
			wantAdvertisement: &pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised, Mig: staticMigAdvertised},
		},
		"unconfigured ConfigMap applies release-wide advertisement": {
			labels:            map[string]string{driverConfigNodeLabel: "container"},
			flags:             Flags{defaultConfig: "container", advertisementSet: true, fullGPU: true},
			wantAdvertisement: releaseAdvertisement,
		},
		"unselected node with configured profiles fails instead of applying release-wide advertisement": {
			profiles: map[string]string{"container": containerProfile},
			flags:    Flags{advertisementSet: true, fullGPU: true},
			wantErr:  `resolve kubelet plugin config: kubelet plugin config profiles are configured but node "node-a" selects none`,
		},
		"unset release-wide advertisement keeps gate-derived publication": {
			flags:       Flags{fullGPU: true},
			wantMigMode: pluginconfigapi.MigModeStatic,
		},
		"unset MIG mode follows DynamicMIG": {
			dynamicMIG:  true,
			wantMigMode: pluginconfigapi.MigModeDynamic,
		},
		"gate-derived dynamic MIG with PassthroughSupport fails": {
			dynamicMIG:  true,
			passthrough: true,
			wantErr:     "validate feature-gate defaults: without an explicit MIG mode, feature gate DynamicMIG selects dynamic MIG, which cannot be combined with PassthroughSupport: set gpu.resources.mig.mode in a kubelet plugin config profile, or resources.gpus.advertisement.mig.mode (--mig-mode) for the release-wide advertisement",
		},
		"explicit static MIG with DynamicMIG and PassthroughSupport keeps vfio": {
			labels:            map[string]string{driverConfigNodeLabel: "legacy"},
			profiles:          map[string]string{"legacy": containerProfile + "    vfio: {enabled: true}\n"},
			dynamicMIG:        true,
			passthrough:       true,
			wantAdvertisement: &pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised, Mig: staticMigAdvertised, Vfio: vfioAdvertised},
			wantMigMode:       pluginconfigapi.MigModeStatic,
		},
		"release-wide dynamic MIG with DynamicMIG": {
			flags:             Flags{advertisementSet: true, migMode: "dynamic"},
			dynamicMIG:        true,
			wantAdvertisement: &pluginconfigapi.GpuResourceConfig{Mig: dynamicMigAdvertised},
			wantMigMode:       pluginconfigapi.MigModeDynamic,
		},
		"release-wide dynamic MIG without DynamicMIG is dynamic": {
			flags:             Flags{advertisementSet: true, migMode: "dynamic"},
			wantAdvertisement: &pluginconfigapi.GpuResourceConfig{Mig: dynamicMigAdvertised},
			wantMigMode:       pluginconfigapi.MigModeDynamic,
		},
		"release-wide static MIG with DynamicMIG stays static": {
			flags:             Flags{advertisementSet: true, migMode: "static"},
			dynamicMIG:        true,
			wantAdvertisement: &pluginconfigapi.GpuResourceConfig{Mig: staticMigAdvertised},
			wantMigMode:       pluginconfigapi.MigModeStatic,
		},
		"release-wide full GPU without MIG mode does not inherit DynamicMIG": {
			flags:             Flags{advertisementSet: true, fullGPU: true},
			dynamicMIG:        true,
			wantAdvertisement: releaseAdvertisement,
			wantMigMode:       pluginconfigapi.MigModeNone,
		},
		"profile dynamic MIG overrides release-wide static MIG with DynamicMIG off": {
			labels:            map[string]string{driverConfigNodeLabel: "dynamic"},
			profiles:          map[string]string{"dynamic": dynamicProfile},
			flags:             Flags{advertisementSet: true, migMode: "static"},
			wantAdvertisement: &pluginconfigapi.GpuResourceConfig{Mig: dynamicMigAdvertised},
			wantMigMode:       pluginconfigapi.MigModeDynamic,
		},
		"profile static MIG overrides release-wide dynamic MIG with DynamicMIG on": {
			labels:            map[string]string{driverConfigNodeLabel: "container"},
			profiles:          map[string]string{"container": containerProfile},
			flags:             Flags{advertisementSet: true, migMode: "dynamic"},
			dynamicMIG:        true,
			wantAdvertisement: &pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised, Mig: staticMigAdvertised},
			wantMigMode:       pluginconfigapi.MigModeStatic,
		},
		"effective release-wide dynamic MIG with vfio fails": {
			flags:       Flags{advertisementSet: true, migMode: "dynamic", vfio: true},
			passthrough: true,
			wantErr:     `validate release-wide advertisement: mig mode "dynamic" cannot be combined with vfio`,
		},
		"effective release-wide vfio without PassthroughSupport fails": {
			flags:   Flags{advertisementSet: true, vfio: true},
			wantErr: "validate release-wide advertisement: vfio requires feature gate PassthroughSupport",
		},
		"effective release-wide advertisement of nothing fails": {
			flags:   Flags{advertisementSet: true},
			wantErr: "validate release-wide advertisement: must enable at least one device type",
		},
		"overridden release-wide advertisement of nothing is not validated": {
			labels:            map[string]string{driverConfigNodeLabel: "container"},
			profiles:          map[string]string{"container": containerProfile},
			flags:             Flags{advertisementSet: true},
			wantAdvertisement: &pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised, Mig: staticMigAdvertised},
		},
		"effective release-wide unknown MIG mode fails": {
			flags:   Flags{advertisementSet: true, fullGPU: true, migMode: "bogus"},
			wantErr: `validate release-wide advertisement: unknown mig mode "bogus"`,
		},
		"overridden release-wide unknown MIG mode is not validated": {
			labels:            map[string]string{driverConfigNodeLabel: "container"},
			profiles:          map[string]string{"container": containerProfile},
			flags:             Flags{advertisementSet: true, fullGPU: true, migMode: "bogus"},
			wantAdvertisement: &pluginconfigapi.GpuResourceConfig{FullGPU: gpuAdvertised, Mig: staticMigAdvertised},
		},
		"profile resolution errors are reported": {
			profiles: map[string]string{"container": containerProfile},
			flags:    Flags{defaultConfig: "missing"},
			wantErr:  `resolve kubelet plugin config: read kubelet plugin config profile "missing"`,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			setVfioTestFeatureGate(t, featuregates.DynamicMIG, tc.dynamicMIG)
			setVfioTestFeatureGate(t, featuregates.PassthroughSupport, tc.passthrough)
			directory, client := newDriverConfigTestEnv(t, tc.labels, tc.profiles)
			flags := tc.flags
			flags.nodeName = "node-a"

			config, err := newRuntimeConfig(context.Background(), &flags, pkgflags.ClientSets{Core: client}, directory)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			if tc.wantMigMode != "" {
				assert.Equal(t, tc.wantMigMode, config.driverConfig.migMode())
			}
			if tc.wantAdvertisement == nil {
				assert.Nil(t, config.driverConfig)
				return
			}
			require.NotNil(t, config.driverConfig)
			assert.Equal(t, *tc.wantAdvertisement, config.driverConfig.Resources)
		})
	}
}
