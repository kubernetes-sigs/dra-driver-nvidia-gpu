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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
)

// WorkloadContainer is the container name of the workload pods.
const WorkloadContainer = "test"

// PartitionSelector is the CEL expression that selects GPUs in size-size
// partition id.
func PartitionSelector(size int, id int64) string {
	return fmt.Sprintf(`device.attributes["gpu.nvidia.com"].partition%d == %d`, size, id)
}

// ModuleSelector is the CEL expression that selects the GPU with module ID m.
func ModuleSelector(m int64) string {
	return fmt.Sprintf(`device.attributes["gpu.nvidia.com"].gpuModuleID == %d`, m)
}

func partitionAttribute(size int) *resourcev1.FullyQualifiedName {
	return ptr.To(resourcev1.FullyQualifiedName(fmt.Sprintf("gpu.nvidia.com/partition%d", size)))
}

func exactRequest(name, class string, count int64, selectors ...string) resourcev1.DeviceRequest {
	r := resourcev1.DeviceRequest{
		Name: name,
		Exactly: &resourcev1.ExactDeviceRequest{
			DeviceClassName: class,
			AllocationMode:  resourcev1.DeviceAllocationModeExactCount,
			Count:           count,
		},
	}
	for _, s := range selectors {
		if s != "" {
			r.Exactly.Selectors = append(r.Exactly.Selectors, resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: s}})
		}
	}
	return r
}

// GPUCountClaim is one request for count full GPUs, without Fabric Manager
// attributes.
func GPUCountClaim(count int) resourcev1.DeviceClaim {
	return resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{exactRequest("gpu", GPUDriver, int64(count))}}
}

// GPUPartitionClaim is one request for size full GPUs that share a size-size
// partition, pinned to partition id when id is not nil.
func GPUPartitionClaim(size int, id *int64) resourcev1.DeviceClaim {
	sel := ""
	if id != nil {
		sel = PartitionSelector(size, *id)
	}
	return resourcev1.DeviceClaim{
		Requests:    []resourcev1.DeviceRequest{exactRequest("gpu", GPUDriver, int64(size), sel)},
		Constraints: []resourcev1.DeviceConstraint{{Requests: []string{"gpu"}, MatchAttribute: partitionAttribute(size)}},
	}
}

// GPUModuleClaim is one 1-GPU request per module ID, without a partition
// constraint.
func GPUModuleClaim(modules ...int64) resourcev1.DeviceClaim {
	dc := resourcev1.DeviceClaim{}
	for i, m := range modules {
		dc.Requests = append(dc.Requests, exactRequest(fmt.Sprintf("gpu%d", i), GPUDriver, 1, ModuleSelector(m)))
	}
	return dc
}

// VFIOClaim is one 1-GPU VFIO request per selector (gpu0..gpuN-1, so each maps
// to one entry in a VM's domain.devices.gpus), with a VfioDeviceConfig. An
// empty selector selects any GPU. When matchSize is not 0, all requests must
// share the size-matchSize partition.
func VFIOClaim(matchSize int, selectors ...string) resourcev1.DeviceClaim {
	params := []byte(`{"apiVersion":"resource.nvidia.com/v1beta1","kind":"VfioDeviceConfig",` +
		`"iommu":{"backendPolicy":"LegacyOnly","enableAPIDevice":true}}`)
	dc := resourcev1.DeviceClaim{
		Config: []resourcev1.DeviceClaimConfiguration{{
			DeviceConfiguration: resourcev1.DeviceConfiguration{
				Opaque: &resourcev1.OpaqueDeviceConfiguration{Driver: GPUDriver, Parameters: runtime.RawExtension{Raw: params}},
			},
		}},
	}
	var names []string
	for i, s := range selectors {
		name := fmt.Sprintf("gpu%d", i)
		names = append(names, name)
		dc.Requests = append(dc.Requests, exactRequest(name, VFIODeviceClass, 1, s))
	}
	if matchSize != 0 {
		dc.Constraints = []resourcev1.DeviceConstraint{{Requests: names, MatchAttribute: partitionAttribute(matchSize)}}
	}
	return dc
}

// VFIOPartitionClaim is size VFIO GPUs that all belong to size-size partition id.
func VFIOPartitionClaim(size int, id int64) resourcev1.DeviceClaim {
	sels := make([]string, size)
	for i := range sels {
		sels[i] = PartitionSelector(size, id)
	}
	return VFIOClaim(size, sels...)
}

func (c *Cluster) objectMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: c.TestNamespace, Labels: map[string]string{"app": c.AppLabel}}
}

// ClaimTemplate wraps a DeviceClaim in a ResourceClaimTemplate in the test
// namespace.
func (c *Cluster) ClaimTemplate(name string, dc resourcev1.DeviceClaim) *resourcev1.ResourceClaimTemplate {
	return &resourcev1.ResourceClaimTemplate{
		TypeMeta:   metav1.TypeMeta{APIVersion: "resource.k8s.io/v1", Kind: "ResourceClaimTemplate"},
		ObjectMeta: c.objectMeta(name),
		Spec: resourcev1.ResourceClaimTemplateSpec{
			Spec: resourcev1.ResourceClaimSpec{Devices: dc},
		},
	}
}

// WorkloadPod is an nvbandwidth pod on the node under test that uses the claim
// created from the template with the same name.
func (c *Cluster) WorkloadPod(name string) *corev1.Pod {
	return &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: c.objectMeta(name),
		Spec: corev1.PodSpec{
			RestartPolicy:    corev1.RestartPolicyNever,
			NodeSelector:     map[string]string{"kubernetes.io/hostname": c.Node},
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: c.PullSecret}},
			Tolerations: []corev1.Toleration{{
				Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule,
			}},
			Containers: []corev1.Container{{
				Name:      WorkloadContainer,
				Image:     c.NVBandwidthImage,
				Command:   []string{"sleep", "infinity"},
				Resources: corev1.ResourceRequirements{Claims: []corev1.ResourceClaim{{Name: "gpus"}}},
			}},
			ResourceClaims: []corev1.PodResourceClaim{{Name: "gpus", ResourceClaimTemplateName: ptr.To(name)}},
		},
	}
}
