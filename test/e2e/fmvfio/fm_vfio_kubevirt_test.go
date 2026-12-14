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

package fmvfio

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/dra-driver-nvidia-gpu/test/e2e/framework"
)

const fmDisabledPattern = "disabling Fabric Manager partitioning"

type check struct {
	name string
	run  func(ctx context.Context) error
}

func preflightChecks() []check {
	var checks []check
	for _, g := range framework.SortedGates(gates.Check) {
		want := gates.Check[g]
		name := fmt.Sprintf("plugin runs with feature gate %s=%t", g, want)
		if !want {
			name += " (mutually exclusive with PassthroughSupport)"
		}
		checks = append(checks, check{name, func(ctx context.Context) error {
			got, raw, err := c.PluginFeatureGates(ctx)
			if err != nil {
				return err
			}
			if got[g] != want {
				return fmt.Errorf("FEATURE_GATES=%q; run: go run ./test/e2e/fgctl enable-gates vfio", raw)
			}
			return nil
		}})
	}
	return append(checks,
		check{"plugin keeps FabricManagerPartitioning enabled", func(ctx context.Context) error {
			pod, err := c.PluginPod(ctx)
			if err != nil {
				return err
			}
			logs, _ := c.PluginLogs(ctx, pod.Name, 0)
			for _, line := range strings.Split(logs, "\n") {
				if strings.Contains(line, fmDisabledPattern) {
					return errors.New(line)
				}
			}
			return nil
		}},
		check{"nv-fabricmanager runs in the driver container", func(ctx context.Context) error {
			if out, _ := c.DriverExec(ctx, "pidof nv-fabricmanager || true"); strings.TrimSpace(out) == "" {
				return errors.New("no nv-fabricmanager process")
			}
			return nil
		}},
		check{"Fabric Manager config has FABRIC_MODE=1", func(ctx context.Context) error {
			out, _ := c.DriverExec(ctx, fmt.Sprintf("grep -E '^FABRIC_MODE=' %s", fmCfgPath))
			if mode := strings.TrimSpace(out); mode != "FABRIC_MODE=1" {
				return fmt.Errorf("%s: %q; run: go run ./test/e2e/fgctl fm-mode 1", fmCfgPath, mode)
			}
			return nil
		}},
		check{"IOMMU is enabled", func(ctx context.Context) error {
			out, err := c.DriverExec(ctx, "ls /sys/kernel/iommu_groups | wc -l")
			if err != nil {
				return err
			}
			if n, _ := strconv.Atoi(strings.TrimSpace(out)); n == 0 {
				return fmt.Errorf("no IOMMU groups on %s", c.Node)
			}
			return nil
		}},
		check{"no host process holds a GPU open", func(ctx context.Context) error {
			holders, err := c.GPUHolders(ctx)
			if err != nil {
				return err
			}
			if len(holders) > 0 {
				return fmt.Errorf("held open by: %s; for the GPU Operator dcgm-exporter: kubectl label node %s nvidia.com/gpu.deploy.dcgm-exporter=false",
					strings.Join(holders, "; "), c.Node)
			}
			return nil
		}},
		check{"MIG mode is disabled on every GPU", func(ctx context.Context) error {
			out, err := c.DriverExec(ctx, "nvidia-smi --query-gpu=pci.bus_id,mig.mode.current --format=csv,noheader")
			if err != nil {
				return err
			}
			var on []string
			for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
				if l != "" && !strings.Contains(l, "Disabled") {
					on = append(on, l)
				}
			}
			if len(on) > 0 {
				return fmt.Errorf("MIG enabled: %s", strings.Join(on, "; "))
			}
			return nil
		}},
		check{"every GPU has a vfio device with the same partition attributes", func(ctx context.Context) error {
			devs, err := c.Devices(ctx)
			if err != nil {
				return err
			}
			gpuParts := map[string]map[int]int64{}
			nGPU, nVFIO := 0, 0
			for _, d := range devs {
				if d.Type == "gpu" {
					nGPU++
					gpuParts[d.PCI] = d.Partitions
				}
			}
			var mismatch []string
			for _, d := range devs {
				if d.Type != "vfio" {
					continue
				}
				nVFIO++
				if gp, ok := gpuParts[d.PCI]; len(d.Partitions) == 0 || (ok && !maps.Equal(gp, d.Partitions)) {
					mismatch = append(mismatch, fmt.Sprintf("%s=%v", d.Name, d.Partitions))
				}
			}
			if nVFIO == 0 || nVFIO != nGPU {
				return fmt.Errorf("%d vfio devices, %d gpu devices", nVFIO, nGPU)
			}
			if len(mismatch) > 0 {
				return fmt.Errorf("vfio partition attributes: %s", strings.Join(mismatch, " "))
			}
			return nil
		}},
		check{"KubeVirt is ready for VFIO VMs", func(ctx context.Context) error {
			if p := kubevirtProblems(ctx); len(p) > 0 {
				return errors.New(strings.Join(p, "; "))
			}
			return nil
		}},
	)
}

// runPreflight runs every preflight check and returns their failures.
func runPreflight(ctx context.Context) error {
	var errs []error
	for _, chk := range preflightChecks() {
		if err := chk.run(ctx); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", chk.name, err))
		}
	}
	return errors.Join(errs...)
}

var _ = Describe("FabricManagerPartitioning VFIO and KubeVirt", Serial, func() {
	Describe("preflight", Label("preflight"), func() {
		for _, chk := range preflightChecks() {
			It(chk.name, func(ctx SpecContext) {
				if err := chk.run(ctx); err != nil {
					Fail(err.Error())
				}
			})
		}

		It("has ssh, ssh-keygen, and virtctl installed locally", func() {
			requireLocalTools()
		})
	})

	Describe("workloads", Label("workload"), Ordered, ContinueOnFailure, func() {
		BeforeAll(func(ctx SpecContext) {
			Expect(runPreflight(ctx)).To(Succeed(), "preflight failed; fix it before running workload tests")
		})

		DescribeTable("binds a VFIO pod's GPUs to vfio-pci, activates the partition, and releases it", Label("vfio-pod"),
			func(ctx SpecContext, size int) {
				id := pickID(size)
				By(fmt.Sprintf("VFIO pod on partition%d=%d modules=[%s]", size, id, topo.Members(size, id).Modules()))
				runVFIOPod(ctx, fmt.Sprintf("fm-vfio-p%d-id%d", size, id), size, id, false)
			},
			Entry("size 1", Label("vfio-pod-1"), 1),
			Entry("size 2", Label("vfio-pod-2"), 2),
			Entry("size 4", Label("vfio-pod-4"), 4),
			Entry("size 8", Label("vfio-pod-8"), 8),
		)

		// Two VFIO GPUs from different size-2 partitions form a set that
		// matches no partition. Prepare resolves the partition before
		// unbinding any GPU, so it must fail with the GPUs still on nvidia and
		// nothing activated.
		It("fails Prepare cleanly for 2 VFIO GPUs from different size-2 partitions", Label("cross-partition"), func(ctx SpecContext) {
			ids := topo.IDs(2)
			if len(ids) < 2 {
				Skip("fewer than two size-2 partitions")
			}
			a, b := ids[0], ids[1]
			ga, gb := topo.Members(2, a)[0], topo.Members(2, b)[0]
			name := "fm-vfio-cross"
			deferDelete(name)
			Expect(c.DeleteWorkload(ctx, name)).To(Succeed())
			mark := fmLog.Mark(ctx)
			claim := framework.VFIOClaim(0, framework.ModuleSelector(ga.Module), framework.ModuleSelector(gb.Module))
			Expect(c.CreateWorkload(ctx, name, c.ClaimTemplate(name, claim), c.WorkloadPod(name))).To(Succeed())

			By(fmt.Sprintf("modules %d (partition2=%d) + %d (partition2=%d) fail Prepare", ga.Module, a, gb.Module, b))
			msg, err := c.WaitPrepareFailure(ctx, name)
			Expect(err).NotTo(HaveOccurred())
			Expect(fmLog.Since(ctx, mark)).NotTo(ContainSubstring("is activated"), "no partition activated")
			Expect(c.PCIDriver(ctx, ga.PCI)).To(Equal("nvidia"), "GPU %s stays on nvidia during the failed Prepare", ga.PCI)
			Expect(c.PCIDriver(ctx, gb.PCI)).To(Equal("nvidia"), "GPU %s stays on nvidia during the failed Prepare", gb.PCI)
			Expect(msg).To(ContainSubstring("does not match any FM partition"), "the error says the GPU set matches no Fabric Manager partition")

			mark = fmLog.Mark(ctx)
			Expect(c.DeleteWorkload(ctx, name)).To(Succeed())
			verifyReleased(ctx, []string{ga.PCI, gb.PCI}, nil, mark)

			By(fmt.Sprintf("partition2=%d is usable after the failed Prepare", a))
			runVFIOPod(ctx, "fm-vfio-cross-after", 2, a, false)
		})

		DescribeTable("runs a KubeVirt VM on a partition with the guest driver and nvbandwidth", Label("vm"),
			func(ctx SpecContext, size int) {
				id := pickID(size)
				By(fmt.Sprintf("VM on partition%d=%d modules=[%s]", size, id, topo.Members(size, id).Modules()))
				runVM(ctx, fmt.Sprintf("fm-vm-p%d-id%d", size, id), size, id, false, guestMode)
			},
			Entry("2 GPUs", Label("vm-2"), 2),
			Entry("1 GPU", Label("vm-1", "extended"), 1),
			Entry("4 GPUs", Label("vm-4", "extended"), 4),
			Entry("8 GPUs", Label("vm-8", "extended"), 8),
		)

		It("reuses a GPU of a 1-GPU VFIO partition in a 2-GPU partition VM", Label("partition-switch"), func(ctx SpecContext) {
			p2 := firstID(2)
			gpuA := topo.Members(2, p2)[0]
			p1, ok := gpuA.Partitions[1]
			if !ok {
				Skip(fmt.Sprintf("module %d has no size-1 partition", gpuA.Module))
			}
			By(fmt.Sprintf("GPU-A is module %d (%s, partition1=%d, partition2=%d [%s])", gpuA.Module, gpuA.PCI, p1, p2, topo.Members(2, p2).Modules()))
			runVFIOPod(ctx, "fm-vfio-switch-1", 1, p1, false)
			runVM(ctx, "fm-vm-switch-2", 2, p2, false, guestMode)
		})

		It("activates another partition after a VM on the largest partition", Label("largest"), func(ctx SpecContext) {
			sizes := topo.Sizes()
			if len(sizes) == 0 {
				Skip("no partitions published")
			}
			size := sizes[len(sizes)-1]
			id := firstID(size)
			runVM(ctx, "fm-vm-largest", size, id, false, guestMode)
			p2 := firstID(2)
			By(fmt.Sprintf("partition2=%d activates after deactivating %d", p2, id))
			runVFIOPod(ctx, "fm-vfio-after-largest", 2, p2, false)
		})

		It("runs a VFIO VM and a GPU pod on different size-4 partitions at once", Label("mixed"), func(ctx SpecContext) {
			ids := topo.IDs(4)
			if len(ids) < 2 {
				Skip("fewer than two size-4 partitions")
			}
			a, b := ids[0], ids[1]
			vm, pod := "fm-vm-mixed", "fm-gpu-mixed"
			pcis := runVM(ctx, vm, 4, a, true, guestMode)

			deferDelete(pod)
			Expect(c.DeleteWorkload(ctx, pod)).To(Succeed())
			mark := fmLog.Mark(ctx)
			Expect(c.CreateWorkload(ctx, pod, c.ClaimTemplate(pod, framework.GPUPartitionClaim(4, &b)), c.WorkloadPod(pod))).To(Succeed())
			Expect(c.WaitPodReady(ctx, pod)).To(Succeed(), "GPU pod on partition4=%d next to the VM", b)
			Expect(fmLog.EventSince(ctx, mark, b, "activated")).To(BeTrue(), "Fabric Manager activated partition %d while %d is active", b, a)
			_, gbps, err := c.NVBandwidth(ctx, pod, framework.NVBandwidthTest(4))
			Expect(err).NotTo(HaveOccurred())
			AddReportEntry(pod+" nvbandwidth", gbps+" GB/s")
			if guestMode == "full" {
				By("the VM still has NVLink with the GPU pod running")
				guestNVBandwidth(ctx, vm, 4)
			}

			mark = fmLog.Mark(ctx)
			Expect(c.DeleteWorkload(ctx, pod)).To(Succeed())
			Expect(c.DeleteWorkload(ctx, vm)).To(Succeed())
			verifyReleased(ctx, pcis, &a, mark)
		})

		It("keeps a VM on an active partition when the GPU kubelet plugin restarts", Label("plugin-restart"), func(ctx SpecContext) {
			id := firstID(2)
			name := "fm-vm-plugin-restart"
			pcis := runVM(ctx, name, 2, id, true, guestMode)
			before := launcherPod(ctx, name)
			Expect(before).NotTo(BeNil())

			mark := fmLog.Mark(ctx)
			pod, err := c.RestartPlugin(ctx)
			Expect(err).NotTo(HaveOccurred())
			time.Sleep(30 * time.Second)
			if logs, err := c.PluginLogs(ctx, pod.Name, 0); err == nil {
				c.Artifacts.Write("plugin-after-restart.log", logs)
			}

			after := launcherPod(ctx, name)
			Expect(after).NotTo(BeNil(), "virt-launcher pod after the restart")
			Expect(after.UID).To(Equal(before.UID), "VMI still runs on the same virt-launcher pod")
			Expect(vmiPhase(ctx, name)).To(Equal("Running"))
			for _, p := range pcis {
				Expect(c.PCIDriver(ctx, p)).To(Equal("vfio-pci"), "GPU %s still on vfio-pci", p)
			}
			Expect(fmLog.EventSince(ctx, mark, id, "deactivated")).To(BeFalse(), "partition %d stays active during the restart", id)
			if guestMode == "full" {
				guestNVBandwidth(ctx, name, 2)
			} else {
				Expect(guestGPUCount(ctx, name)).To(Equal(2), "guest still sees 2 GPUs")
			}

			mark = fmLog.Mark(ctx)
			Expect(c.DeleteWorkload(ctx, name)).To(Succeed())
			verifyReleased(ctx, pcis, &id, mark)
		})

		It("releases the partition when the virt-launcher pod is force-deleted", Label("launcher-delete"), func(ctx SpecContext) {
			id := firstID(2)
			name := "fm-vm-launcher-delete"
			pcis := runVM(ctx, name, 2, id, true, "lspci")
			launcher := launcherPod(ctx, name)
			Expect(launcher).NotTo(BeNil())

			mark := fmLog.Mark(ctx)
			zero := int64(0)
			Expect(c.Client.CoreV1().Pods(c.TestNamespace).Delete(ctx, launcher.Name, metav1.DeleteOptions{GracePeriodSeconds: &zero})).To(Succeed())
			verifyReleased(ctx, pcis, &id, mark)
		})
	})

	Describe("disruptive", Label("disruptive"), func() {
		It("switches from FABRIC_MODE=0 to 1 and validates with VFIO and GPU workloads", Label("mode-switch"), func(ctx SpecContext) {
			requireKubeVirt(ctx)
			requireGPUsFree(ctx)

			Expect(c.SetFabricMode(ctx, 0)).To(Succeed())
			restored := false
			DeferCleanup(func(ctx SpecContext) {
				if !restored {
					Expect(c.SetFabricMode(ctx, 1)).To(Succeed())
				}
			})

			By("FABRIC_MODE=0: 1-GPU VFIO pod")
			name := "fm-vfio-mode0"
			deferDelete(name)
			Expect(c.CreateWorkload(ctx, name, c.ClaimTemplate(name, framework.VFIOClaim(0, "")), c.WorkloadPod(name))).To(Succeed())
			Expect(c.WaitPodReady(ctx, name)).To(Succeed())
			Expect(c.DeleteWorkload(ctx, name)).To(Succeed())

			Expect(c.SetFabricMode(ctx, 1)).To(Succeed())
			restored = true
			Expect(runPreflight(ctx)).To(Succeed())
			captureTopology(ctx)
			ids := topo.IDs(2)
			Expect(ids).NotTo(BeEmpty(), "FABRIC_MODE=1: size-2 partitions published")
			p2 := ids[0]

			By(fmt.Sprintf("FABRIC_MODE=1: VFIO VM on partition2=%d", p2))
			runVM(ctx, "fm-vm-mode1", 2, p2, false, guestMode)

			By(fmt.Sprintf("FABRIC_MODE=1: GPU pod nvbandwidth on partition2=%d", p2))
			pod := "fm-gpu-mode1"
			deferDelete(pod)
			Expect(c.CreateWorkload(ctx, pod, c.ClaimTemplate(pod, framework.GPUPartitionClaim(2, &p2)), c.WorkloadPod(pod))).To(Succeed())
			Expect(c.WaitPodReady(ctx, pod)).To(Succeed())
			_, _, err := c.NVBandwidth(ctx, pod, framework.NVBandwidthTest(2))
			Expect(err).NotTo(HaveOccurred())
		})
	})
})
