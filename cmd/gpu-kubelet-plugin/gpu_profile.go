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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/yaml"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
)

const (
	gpuProfileDir        = "/available-configs"
	gpuProfileLabel      = "resource.nvidia.com/kubelet-plugin.config"
	gpuProfileStateLabel = "resource.nvidia.com/kubelet-plugin.config.state"
	migNone              = "none"
	migStatic            = "static"
	migDynamic           = "dynamic"
)

// An empty key denotes Helm behavior, including the upstream fallback on
// devices that do not support dynamic MIG.
type gpuProfile struct {
	Key     string `json:"key"`
	FullGPU bool   `json:"fullGpu"`
	MIG     string `json:"mig"`
	VFIO    bool   `json:"vfio"`
}

func helmGPUProfile() gpuProfile {
	p := gpuProfile{FullGPU: true, MIG: migStatic, VFIO: featuregates.Enabled(featuregates.PassthroughSupport)}
	if featuregates.Enabled(featuregates.DynamicMIG) {
		p.MIG = migDynamic
	}
	return p
}

func (p *gpuProfile) dynamicMIG() bool {
	if p == nil {
		return featuregates.Enabled(featuregates.DynamicMIG)
	}
	return p.MIG == migDynamic
}

func (p *gpuProfile) passthrough() bool {
	if p == nil {
		return featuregates.Enabled(featuregates.PassthroughSupport)
	}
	return p.VFIO
}

func (p *gpuProfile) selected() bool {
	return p != nil && p.Key != ""
}

func (p *gpuProfile) advertises(device *AllocatableDevice) bool {
	if !p.selected() {
		return true
	}
	switch device.Type() {
	case GpuDeviceType:
		return p.FullGPU
	case MigStaticDeviceType:
		return p.MIG == migStatic
	case MigDynamicDeviceType:
		return p.MIG == migDynamic
	case VfioDeviceType:
		return p.VFIO
	default:
		return false
	}
}

func (p gpuProfile) validate() error {
	switch p.MIG {
	case migNone, migStatic:
	case migDynamic:
		if !featuregates.Enabled(featuregates.DynamicMIG) {
			return fmt.Errorf("mig.mode dynamic requires feature gate %s", featuregates.DynamicMIG)
		}
	default:
		return fmt.Errorf("invalid mig.mode %q", p.MIG)
	}
	if p.VFIO && !featuregates.Enabled(featuregates.PassthroughSupport) {
		return fmt.Errorf("vfio.enabled requires feature gate %s", featuregates.PassthroughSupport)
	}
	if !p.FullGPU && p.MIG == migNone && !p.VFIO {
		return fmt.Errorf("profile must enable at least one GPU device type")
	}
	return nil
}

// Only the selected key is decoded, and this file is not an opaque claim API.
func readGPUProfile(dir, key string) (gpuProfile, error) {
	if problems := validation.IsConfigMapKey(key); len(problems) > 0 {
		return gpuProfile{}, fmt.Errorf("invalid GPU profile key %q: %s", key, strings.Join(problems, "; "))
	}
	data, err := os.ReadFile(filepath.Join(dir, key))
	if err != nil {
		return gpuProfile{}, fmt.Errorf("read GPU profile %q: %w", key, err)
	}
	var config struct {
		metav1.TypeMeta `json:",inline"`
		GPU             struct {
			Resources struct {
				FullGPU struct {
					Enabled bool `json:"enabled"`
				} `json:"fullGpu"`
				MIG struct {
					Mode string `json:"mode"`
				} `json:"mig"`
				VFIO struct {
					Enabled bool `json:"enabled"`
				} `json:"vfio"`
			} `json:"resources"`
		} `json:"gpu"`
	}
	if err := yaml.UnmarshalStrict(data, &config); err != nil {
		return gpuProfile{}, fmt.Errorf("decode GPU profile %q: %w", key, err)
	}
	if config.APIVersion != "config.resource.nvidia.com/v1alpha1" || config.Kind != "KubeletPluginConfig" {
		return gpuProfile{}, fmt.Errorf("unexpected apiVersion %q or kind %q in GPU profile %q", config.APIVersion, config.Kind, key)
	}
	p := gpuProfile{Key: key, FullGPU: config.GPU.Resources.FullGPU.Enabled, MIG: config.GPU.Resources.MIG.Mode, VFIO: config.GPU.Resources.VFIO.Enabled}
	if p.MIG == "" {
		p.MIG = migNone
	}
	return p, p.validate()
}
