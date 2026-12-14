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
	"fmt"
	"sort"
	"strconv"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
)

const (
	// GPUDriver is the DRA driver name of the GPU kubelet plugin.
	GPUDriver = "gpu.nvidia.com"
	// VFIODeviceClass is the DeviceClass of VFIO passthrough devices.
	VFIODeviceClass = "vfio.gpu.nvidia.com"

	pciBusIDAttribute = "resource.kubernetes.io/pciBusID"
)

// Device is one gpu or vfio device that the plugin publishes on the node.
type Device struct {
	Name       string
	Type       string
	PCI        string
	Module     int64 // gpuModuleID, -1 when not published
	Partitions map[int]int64
	Taints     []resourcev1.DeviceTaint
}

// Devices lists the gpu and vfio devices in the node's gpu.nvidia.com
// ResourceSlices.
func (c *Cluster) Devices(ctx context.Context) ([]Device, error) {
	slices, err := c.Client.ResourceV1().ResourceSlices().List(ctx, metav1.ListOptions{
		FieldSelector: fields.AndSelectors(
			fields.OneTermEqualSelector("spec.driver", GPUDriver),
			fields.OneTermEqualSelector("spec.nodeName", c.Node),
		).String(),
	})
	if err != nil {
		return nil, fmt.Errorf("list ResourceSlices on %s: %w", c.Node, err)
	}
	var devs []Device
	for _, s := range slices.Items {
		for _, d := range s.Spec.Devices {
			dev := Device{Name: d.Name, Module: -1, Partitions: map[int]int64{}, Taints: d.Taints}
			for k, v := range d.Attributes {
				key := strings.TrimPrefix(string(k), GPUDriver+"/")
				switch {
				case key == "type" && v.StringValue != nil:
					dev.Type = *v.StringValue
				case key == pciBusIDAttribute && v.StringValue != nil:
					dev.PCI = *v.StringValue
				case key == "gpuModuleID" && v.IntValue != nil:
					dev.Module = *v.IntValue
				case strings.HasPrefix(key, "partition") && v.IntValue != nil:
					if size, err := strconv.Atoi(strings.TrimPrefix(key, "partition")); err == nil {
						dev.Partitions[size] = *v.IntValue
					}
				}
			}
			if dev.Type == "gpu" || dev.Type == "vfio" {
				devs = append(devs, dev)
			}
		}
	}
	sort.Slice(devs, func(i, j int) bool { return devs[i].Name < devs[j].Name })
	return devs, nil
}

// GPUDevicePublished reports whether the gpu device of the GPU at pci is in
// the node's ResourceSlices. It is hidden while the GPU is passed through.
func (c *Cluster) GPUDevicePublished(ctx context.Context, pci string) (bool, error) {
	devs, err := c.Devices(ctx)
	if err != nil {
		return false, err
	}
	for _, d := range devs {
		if d.Type == "gpu" && d.PCI == pci {
			return true, nil
		}
	}
	return false, nil
}

// GPU is one physical GPU, merged from its gpu and vfio devices.
type GPU struct {
	PCI        string        `json:"pci"`
	GPUDevice  string        `json:"gpu,omitempty"`
	VFIODevice string        `json:"vfio,omitempty"`
	Module     int64         `json:"module"`
	Partitions map[int]int64 `json:"partitions"`
}

// Topology is the set of GPUs on the node. Capture it while no GPU is
// allocated, because a device's siblings are hidden while it is allocated.
type Topology []GPU

// NewTopology merges devices by PCI bus ID (or by name when a device has no
// bus ID), sorted by module ID.
func NewTopology(devs []Device) Topology {
	byKey := map[string]*GPU{}
	var keys []string
	for _, d := range devs {
		key := d.PCI
		if key == "" {
			key = d.Name
		}
		g, ok := byKey[key]
		if !ok {
			g = &GPU{PCI: d.PCI, Module: -1, Partitions: map[int]int64{}}
			byKey[key] = g
			keys = append(keys, key)
		}
		switch d.Type {
		case "gpu":
			g.GPUDevice = d.Name
		case "vfio":
			g.VFIODevice = d.Name
		}
		if d.Module >= 0 {
			g.Module = d.Module
		}
		for s, id := range d.Partitions {
			g.Partitions[s] = id
		}
	}
	t := Topology{}
	for _, k := range keys {
		t = append(t, *byKey[k])
	}
	sort.Slice(t, func(i, j int) bool {
		if t[i].Module != t[j].Module {
			return t[i].Module < t[j].Module
		}
		return t[i].PCI < t[j].PCI
	})
	return t
}

// Sizes returns the published partition sizes, ascending.
func (t Topology) Sizes() []int {
	set := map[int]bool{}
	for _, g := range t {
		for s := range g.Partitions {
			set[s] = true
		}
	}
	var sizes []int
	for s := range set {
		sizes = append(sizes, s)
	}
	sort.Ints(sizes)
	return sizes
}

// IDs returns the IDs of the size-size partitions, ascending.
func (t Topology) IDs(size int) []int64 {
	set := map[int64]bool{}
	for _, g := range t {
		if id, ok := g.Partitions[size]; ok {
			set[id] = true
		}
	}
	var ids []int64
	for id := range set {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// Members returns the GPUs of size-size partition id, by module ID.
func (t Topology) Members(size int, id int64) Topology {
	var m Topology
	for _, g := range t {
		if pid, ok := g.Partitions[size]; ok && pid == id {
			m = append(m, g)
		}
	}
	return m
}

// PCIs returns the PCI bus IDs of the GPUs, sorted.
func (t Topology) PCIs() []string {
	var p []string
	for _, g := range t {
		p = append(p, g.PCI)
	}
	sort.Strings(p)
	return p
}

// Modules returns the module IDs as "1,2,3".
func (t Topology) Modules() string {
	var m []string
	for _, g := range t {
		m = append(m, strconv.FormatInt(g.Module, 10))
	}
	return strings.Join(m, ",")
}

// ByDevice returns the GPU that has a gpu or vfio device named name.
func (t Topology) ByDevice(name string) (GPU, bool) {
	for _, g := range t {
		if g.GPUDevice == name || g.VFIODevice == name {
			return g, true
		}
	}
	return GPU{}, false
}

// ByModule returns the GPU with module ID m.
func (t Topology) ByModule(m int64) (GPU, bool) {
	for _, g := range t {
		if g.Module == m {
			return g, true
		}
	}
	return GPU{}, false
}
