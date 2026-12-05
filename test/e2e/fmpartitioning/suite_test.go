//go:build e2e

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

// Package fmpartitioning runs the full-GPU (gpu.nvidia.com) cases of the
// FabricManagerPartitioning test plan against the cluster in KUBECONFIG.
// GROUP (A, B, or C) selects the feature gates that preflight expects.
package fmpartitioning

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/dra-driver-nvidia-gpu/test/e2e/framework"
)

var (
	c    *framework.Cluster
	topo framework.Topology

	gates        = mustPreset(framework.Env("GROUP", "A"))
	fmpmCmd      = framework.Env("FMPM_CMD", "fmpm -l --unix-domain-socket "+framework.Env("FM_SOCKET", "/run/nvidia-fabricmanager/socket"))
	fmRestartCmd = framework.Env("FM_RESTART_CMD", "")
)

func mustPreset(name string) framework.GatePreset {
	p, err := framework.LookupGatePreset(name)
	if err != nil {
		panic(err)
	}
	return p
}

func TestFMPartitioning(t *testing.T) {
	RegisterFailHandler(Fail)
	suiteConfig, reporterConfig := GinkgoConfiguration()
	if suiteConfig.LabelFilter == "" {
		suiteConfig.LabelFilter = framework.DefaultLabelFilter
	}
	RunSpecs(t, "FabricManagerPartitioning full-GPU suite (group "+gates.Name+")", suiteConfig, reporterConfig)
}

var _ = BeforeSuite(func(ctx SpecContext) {
	var err error
	c, err = framework.Connect(ctx, framework.LoadConfig(framework.Config{
		TestNamespace: "fm-test",
		AppLabel:      "fm-partitioning-test",
		OutDir:        "fmpartitioning",
	}), GinkgoWriter)
	Expect(err).NotTo(HaveOccurred())
	Expect(c.EnsureTestNamespace(ctx)).To(Succeed())

	devs, err := c.Devices(ctx)
	Expect(err).NotTo(HaveOccurred())
	topo = framework.NewTopology(devs)
	data, _ := json.MarshalIndent(topo, "", "  ")
	c.Artifacts.Write("topology.json", string(data))
	AddReportEntry("partitions", describePartitions(topo))
})

var _ = AfterSuite(func(ctx SpecContext) {
	if c != nil {
		Expect(c.Cleanup(ctx)).To(Succeed())
	}
})

func describePartitions(t framework.Topology) string {
	var b strings.Builder
	for _, g := range t {
		fmt.Fprintf(&b, "%s module=%d partitions=%v\n", g.GPUDevice, g.Module, g.Partitions)
	}
	for _, s := range t.Sizes() {
		for _, id := range t.IDs(s) {
			fmt.Fprintf(&b, "partition%d id=%d modules=[%s]\n", s, id, t.Members(s, id).Modules())
		}
	}
	return b.String()
}

func listByApp() metav1.ListOptions {
	return metav1.ListOptions{LabelSelector: "app=" + c.AppLabel}
}

// deferDelete deletes the workload called name when the spec ends.
func deferDelete(name string) {
	DeferCleanup(func(ctx SpecContext) {
		Expect(c.DeleteWorkload(ctx, name)).To(Succeed())
	})
}

// runPartitionWorkload runs an nvbandwidth pod on size GPUs that share a
// size-size partition (partition id when id is not nil) and checks it.
func runPartitionWorkload(ctx context.Context, name string, size int, id *int64) {
	runWorkload(ctx, name, size, framework.GPUPartitionClaim(size, id))
}

// runWorkload runs an nvbandwidth pod with claim and checks that it sees size
// GPUs and passes nvbandwidth.
func runWorkload(ctx context.Context, name string, size int, claim resourcev1.DeviceClaim) {
	deferDelete(name)
	Expect(c.DeleteWorkload(ctx, name)).To(Succeed())
	Expect(c.CreateWorkload(ctx, name, c.ClaimTemplate(name, claim), c.WorkloadPod(name))).To(Succeed())
	Expect(c.WaitPodReady(ctx, name)).To(Succeed())
	checkWorkload(ctx, name, size)
}

// checkWorkload checks that the running pod sees size GPUs and passes nvbandwidth.
func checkWorkload(ctx context.Context, name string, size int) {
	gbps, err := c.CheckGPUWorkload(ctx, name, size)
	Expect(err).NotTo(HaveOccurred(), "workload %s", name)
	AddReportEntry(name, fmt.Sprintf("%d GPUs visible, nvbandwidth %s %s GB/s", size, framework.NVBandwidthTest(size), gbps))
}

// sweepPartitions runs a workload on every size-size partition, and fails
// with every partition that failed.
func sweepPartitions(ctx context.Context, size int) {
	ids := topo.IDs(size)
	if len(ids) == 0 {
		Skip(fmt.Sprintf("no size-%d partitions published", size))
	}
	var failures []string
	for _, id := range ids {
		name := fmt.Sprintf("fm-p%d-id%d", size, id)
		By(fmt.Sprintf("partition%d id=%d modules=[%s]", size, id, topo.Members(size, id).Modules()))
		if err := InterceptGomegaFailure(func() { runPartitionWorkload(ctx, name, size, &id) }); err != nil {
			failures = append(failures, fmt.Sprintf("partition%d id=%d: %v", size, id, err))
		}
		Expect(c.DeleteWorkload(ctx, name)).To(Succeed())
	}
	Expect(failures).To(BeEmpty())
}

// fmpmList checks that fmpm lists the Fabric Manager partitions. It records
// a report entry instead when fmpm can't run.
func fmpmList(ctx context.Context, when string) {
	n, available, err := c.FMPartitionList(ctx, fmpmCmd)
	if !available {
		AddReportEntry("fmpm "+when, fmt.Sprintf("fmpm unavailable: %v", err))
		return
	}
	Expect(err).NotTo(HaveOccurred(), "fmpm %s", when)
	AddReportEntry("fmpm "+when, n+" partitions")
}

// reportTaints records the device taints that NVMLDeviceHealthCheck published.
func reportTaints(ctx SpecContext) {
	taints, err := c.DeviceTaints(ctx)
	if err == nil && len(taints) > 0 {
		c.Artifacts.Write("taints.txt", strings.Join(taints, "\n"))
		AddReportEntry("device taints (NVMLDeviceHealthCheck)", strings.Join(taints, "\n"))
	}
}
