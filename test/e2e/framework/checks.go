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
	"regexp"
	"sort"
	"strings"
)

var (
	cudaError        = regexp.MustCompile(`CUDA_ERROR[A-Z_]*`)
	nvidiaSMIGPULine = regexp.MustCompile(`(?m)^GPU [0-9]+: .*UUID`)
	numPartitions    = regexp.MustCompile(`"numPartitions"\s*:\s*([0-9]+)`)
)

// NVBandwidthTest is the nvbandwidth test for count GPUs: peer copies for 2 or
// more, host-to-device for 1.
func NVBandwidthTest(count int) string {
	if count == 1 {
		return "host_to_device_memcpy_ce"
	}
	return "device_to_device_memcpy_read_sm"
}

// ParseNVBandwidth returns the GB/s on the "SUM <test>" line of nvbandwidth
// output, or an error naming the CUDA error or the missing line.
func ParseNVBandwidth(out, test string) (string, error) {
	if m := cudaError.FindString(out); m != "" {
		return "", fmt.Errorf("nvbandwidth %s: %s", test, m)
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[0] == "SUM" && f[1] == test {
			return f[2], nil
		}
	}
	return "", fmt.Errorf("nvbandwidth %s: no SUM line", test)
}

// CountGPULines counts the distinct "GPU N: ... (UUID: ...)" lines of nvidia-smi -L.
func CountGPULines(out string) int {
	set := map[string]bool{}
	for _, l := range nvidiaSMIGPULine.FindAllString(out, -1) {
		set[l] = true
	}
	return len(set)
}

// NVBandwidth runs nvbandwidth test in the workload pod, saves the output as
// <pod>.nvbandwidth.txt, and returns the output and the GB/s.
func (c *Cluster) NVBandwidth(ctx context.Context, pod, test string) (string, string, error) {
	out, _ := c.ExecWorkload(ctx, pod, c.NVBandwidthBin, "-t", test)
	c.Artifacts.Write(pod+".nvbandwidth.txt", out)
	gbps, err := ParseNVBandwidth(out, test)
	if err != nil {
		return out, "", fmt.Errorf("%w, see %s.nvbandwidth.txt", err, pod)
	}
	return out, gbps, nil
}

// CheckGPUWorkload checks that the workload pod sees expected GPUs and that
// nvbandwidth passes (peer copies for 2 or more GPUs). It returns the GB/s.
func (c *Cluster) CheckGPUWorkload(ctx context.Context, pod string, expected int) (string, error) {
	out, _ := c.ExecWorkload(ctx, pod, "nvidia-smi", "-L")
	c.Artifacts.Write(pod+".nvidia-smi.txt", out)
	if seen := CountGPULines(out); seen != expected {
		return "", fmt.Errorf("container sees %d GPUs, want %d, see %s.nvidia-smi.txt", seen, expected, pod)
	}
	_, gbps, err := c.NVBandwidth(ctx, pod, NVBandwidthTest(expected))
	return gbps, err
}

// FMPartitionList runs fmpmCmd in the driver container and returns the number
// of partitions it lists. available is false when the command can't run (for
// example, fmpm isn't in the driver container).
func (c *Cluster) FMPartitionList(ctx context.Context, fmpmCmd string) (n string, available bool, err error) {
	out, execErr := c.DriverExec(ctx, fmpmCmd)
	if execErr != nil {
		return "", false, execErr
	}
	c.Artifacts.Write("fmpm-"+timestamp()+".json", out)
	m := numPartitions.FindStringSubmatch(out)
	if m == nil {
		return "", true, fmt.Errorf("fmpm output has no numPartitions")
	}
	return m[1], true, nil
}

// DeviceTaints returns "<device>: <key>=<value>/<effect>,..." for every
// tainted device on the node.
func (c *Cluster) DeviceTaints(ctx context.Context) ([]string, error) {
	devs, err := c.Devices(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, d := range devs {
		if len(d.Taints) == 0 {
			continue
		}
		var t []string
		for _, taint := range d.Taints {
			t = append(t, fmt.Sprintf("%s=%s/%s", taint.Key, taint.Value, taint.Effect))
		}
		out = append(out, d.Name+": "+strings.Join(t, ","))
	}
	sort.Strings(out)
	return out, nil
}
