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

package v1alpha1_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/component-base/featuregate"

	pluginconfigapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/config/v1alpha1"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
)

func setGates(t *testing.T, gates map[string]bool) {
	t.Helper()
	original := map[string]bool{}
	for name := range gates {
		original[name] = featuregates.Enabled(featuregate.Feature(name))
	}
	require.NoError(t, featuregates.FeatureGates().SetFromMap(gates))
	t.Cleanup(func() {
		require.NoError(t, featuregates.FeatureGates().SetFromMap(original))
	})
}

func TestKubeletPluginConfigValidation(t *testing.T) {
	gpu := pluginconfigapi.GpuResourceAdvertisement{Enabled: true}
	vfio := pluginconfigapi.VfioResourceAdvertisement{Enabled: true}
	tests := map[string]struct {
		gpuSection  *pluginconfigapi.GpuPluginConfig
		dynamicMIG  bool
		passthrough bool
		wantErr     string
	}{
		"full GPU only": {
			gpuSection: &pluginconfigapi.GpuPluginConfig{Resources: pluginconfigapi.GpuResourceConfig{FullGPU: gpu}},
		},
		"static MIG without DynamicMIG": {
			gpuSection: &pluginconfigapi.GpuPluginConfig{Resources: pluginconfigapi.GpuResourceConfig{
				Mig: pluginconfigapi.MigResourceAdvertisement{Mode: pluginconfigapi.MigModeStatic},
			}},
		},
		"explicit static MIG is valid with DynamicMIG": {
			gpuSection: &pluginconfigapi.GpuPluginConfig{Resources: pluginconfigapi.GpuResourceConfig{
				Mig: pluginconfigapi.MigResourceAdvertisement{Mode: pluginconfigapi.MigModeStatic},
			}},
			dynamicMIG: true,
		},
		"dynamic MIG with DynamicMIG": {
			gpuSection: &pluginconfigapi.GpuPluginConfig{Resources: pluginconfigapi.GpuResourceConfig{
				Mig: pluginconfigapi.MigResourceAdvertisement{Mode: pluginconfigapi.MigModeDynamic},
			}},
			dynamicMIG: true,
		},
		"explicit dynamic MIG is valid without DynamicMIG": {
			gpuSection: &pluginconfigapi.GpuPluginConfig{Resources: pluginconfigapi.GpuResourceConfig{
				Mig: pluginconfigapi.MigResourceAdvertisement{Mode: pluginconfigapi.MigModeDynamic},
			}},
		},
		"dynamic MIG with vfio": {
			gpuSection: &pluginconfigapi.GpuPluginConfig{Resources: pluginconfigapi.GpuResourceConfig{
				Mig:  pluginconfigapi.MigResourceAdvertisement{Mode: pluginconfigapi.MigModeDynamic},
				Vfio: vfio,
			}},
			dynamicMIG:  true,
			passthrough: true,
			wantErr:     `mig mode "dynamic" cannot be combined with vfio`,
		},
		"static MIG with vfio while DynamicMIG and PassthroughSupport are enabled": {
			gpuSection: &pluginconfigapi.GpuPluginConfig{Resources: pluginconfigapi.GpuResourceConfig{
				FullGPU: gpu,
				Mig:     pluginconfigapi.MigResourceAdvertisement{Mode: pluginconfigapi.MigModeStatic},
				Vfio:    vfio,
			}},
			dynamicMIG:  true,
			passthrough: true,
		},
		"unknown MIG mode": {
			gpuSection: &pluginconfigapi.GpuPluginConfig{Resources: pluginconfigapi.GpuResourceConfig{
				FullGPU: gpu,
				Mig:     pluginconfigapi.MigResourceAdvertisement{Mode: "mixed"},
			}},
			wantErr: `unknown mig mode "mixed"`,
		},
		"vfio with PassthroughSupport": {
			gpuSection:  &pluginconfigapi.GpuPluginConfig{Resources: pluginconfigapi.GpuResourceConfig{Vfio: vfio}},
			passthrough: true,
		},
		"vfio without PassthroughSupport": {
			gpuSection: &pluginconfigapi.GpuPluginConfig{Resources: pluginconfigapi.GpuResourceConfig{Vfio: vfio}},
			wantErr:    "vfio requires feature gate PassthroughSupport",
		},
		"no device type advertised": {
			gpuSection: &pluginconfigapi.GpuPluginConfig{},
			wantErr:    "must enable at least one device type",
		},
		"missing gpu section": {
			wantErr: "gpu section is required",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			setGates(t, map[string]bool{
				string(featuregates.DynamicMIG):         tc.dynamicMIG,
				string(featuregates.PassthroughSupport): tc.passthrough,
			})
			config := &pluginconfigapi.KubeletPluginConfig{Gpu: tc.gpuSection}
			require.NoError(t, config.Normalize())
			err := config.Validate()
			if err == nil {
				err = config.Gpu.ValidateFeatureGates()
			}
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestKubeletPluginConfigStrictDecode(t *testing.T) {
	tests := map[string]struct {
		raw     string
		want    pluginconfigapi.GpuResourceConfig
		wantErr string
	}{
		"object resources": {
			raw: `{"apiVersion":"config.resource.nvidia.com/v1alpha1","kind":"KubeletPluginConfig",` +
				`"gpu":{"resources":{"fullGpu":{"enabled":true},"mig":{"mode":"dynamic"},"vfio":{"enabled":true}}}}`,
			want: pluginconfigapi.GpuResourceConfig{
				FullGPU: pluginconfigapi.GpuResourceAdvertisement{Enabled: true},
				Mig:     pluginconfigapi.MigResourceAdvertisement{Mode: pluginconfigapi.MigModeDynamic},
				Vfio:    pluginconfigapi.VfioResourceAdvertisement{Enabled: true},
			},
		},
		"scalar resource is rejected": {
			raw:     `{"apiVersion":"config.resource.nvidia.com/v1alpha1","kind":"KubeletPluginConfig","gpu":{"resources":{"fullGpu":true}}}`,
			wantErr: "cannot unmarshal bool",
		},
		"unknown resource field": {
			raw:     `{"apiVersion":"config.resource.nvidia.com/v1alpha1","kind":"KubeletPluginConfig","gpu":{"resources":{"vgpu":{"enabled":true}}}}`,
			wantErr: `unknown field "gpu.resources.vgpu"`,
		},
		"claim API group is not decodable": {
			raw:     `{"apiVersion":"resource.nvidia.com/v1beta1","kind":"GpuConfig"}`,
			wantErr: "no kind",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			obj, err := runtime.Decode(pluginconfigapi.StrictDecoder, []byte(tc.raw))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			config, ok := obj.(*pluginconfigapi.KubeletPluginConfig)
			require.True(t, ok, "decoded %T", obj)
			require.NotNil(t, config.Gpu)
			require.Equal(t, tc.want, config.Gpu.Resources)
		})
	}
}

func TestGpuResourceEnabledOmissionSemantics(t *testing.T) {
	inputs := map[string]string{
		"omitted": `{"apiVersion":"config.resource.nvidia.com/v1alpha1","kind":"KubeletPluginConfig",` +
			`"gpu":{"resources":{"mig":{"mode":"static"}}}}`,
		"explicit false": `{"apiVersion":"config.resource.nvidia.com/v1alpha1","kind":"KubeletPluginConfig",` +
			`"gpu":{"resources":{"fullGpu":{"enabled":false},"mig":{"mode":"static"},"vfio":{"enabled":false}}}}`,
	}
	want := pluginconfigapi.GpuResourceConfig{
		Mig: pluginconfigapi.MigResourceAdvertisement{Mode: pluginconfigapi.MigModeStatic},
	}

	for name, raw := range inputs {
		t.Run(name, func(t *testing.T) {
			obj, err := runtime.Decode(pluginconfigapi.StrictDecoder, []byte(raw))
			require.NoError(t, err)
			config, ok := obj.(*pluginconfigapi.KubeletPluginConfig)
			require.True(t, ok, "decoded %T", obj)
			require.NoError(t, config.Normalize())
			require.NoError(t, config.Validate())
			require.Equal(t, want, config.Gpu.Resources)
		})
	}
}

func TestExplicitMigModeIsIndependentOfDynamicMIGFeatureGate(t *testing.T) {
	for _, gateEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("DynamicMIG=%t", gateEnabled), func(t *testing.T) {
			setGates(t, map[string]bool{
				string(featuregates.DynamicMIG):         gateEnabled,
				string(featuregates.PassthroughSupport): false,
			})
			for _, mode := range []pluginconfigapi.MigMode{
				pluginconfigapi.MigModeStatic,
				pluginconfigapi.MigModeDynamic,
			} {
				config := &pluginconfigapi.GpuPluginConfig{Resources: pluginconfigapi.GpuResourceConfig{
					Mig: pluginconfigapi.MigResourceAdvertisement{Mode: mode},
				}}
				require.NoError(t, config.Validate())
				require.NoError(t, config.ValidateFeatureGates())
			}
		})
	}
}

func TestGpuPluginConfigValidateIgnoresFeatureGates(t *testing.T) {
	setGates(t, map[string]bool{
		string(featuregates.DynamicMIG):         true,
		string(featuregates.PassthroughSupport): false,
	})
	config := &pluginconfigapi.GpuPluginConfig{Resources: pluginconfigapi.GpuResourceConfig{
		Mig:  pluginconfigapi.MigResourceAdvertisement{Mode: pluginconfigapi.MigModeStatic},
		Vfio: pluginconfigapi.VfioResourceAdvertisement{Enabled: true},
	}}
	require.NoError(t, config.Validate())
	require.Error(t, config.ValidateFeatureGates())
}
