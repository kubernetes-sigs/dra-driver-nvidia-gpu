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

package fmpartitioning

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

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
		checks = append(checks, check{fmt.Sprintf("plugin runs with feature gate %s=%t", g, want), func(ctx context.Context) error {
			got, raw, err := c.PluginFeatureGates(ctx)
			if err != nil {
				return err
			}
			if got[g] != want {
				return fmt.Errorf("FEATURE_GATES=%q; run: go run ./test/e2e/fgctl enable-gates %s", raw, gates.Name)
			}
			return nil
		}})
	}
	return append(checks,
		check{"driver CR sets NVFM_CONFIG_FABRIC_MODE=1", func(ctx context.Context) error {
			env, err := c.DriverEnv(ctx)
			if err != nil {
				return err
			}
			if env["NVFM_CONFIG_FABRIC_MODE"] != "1" {
				return fmt.Errorf("%s env: %v; run: go run ./test/e2e/fgctl fm-mode 1", c.Driver, env)
			}
			return nil
		}},
		check{"nv-fabricmanager runs in the driver container", func(ctx context.Context) error {
			out, _ := c.DriverExec(ctx, "pidof nv-fabricmanager || true")
			if strings.TrimSpace(out) == "" {
				return errors.New("no nv-fabricmanager process")
			}
			cfg, _ := c.DriverExec(ctx, "env | grep '^NVFM_' ; grep -E '^FABRIC_MODE' /usr/share/nvidia/nvswitch/fabricmanager.cfg 2>/dev/null")
			c.Artifacts.Write("fm-config.txt", cfg)
			return nil
		}},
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
		check{"ResourceSlices publish gpu.nvidia.com/partitionN attributes", func(ctx context.Context) error {
			devs, err := c.Devices(ctx)
			if err != nil {
				return err
			}
			if sizes := framework.NewTopology(devs).Sizes(); len(sizes) == 0 {
				return fmt.Errorf("no partition attributes on %s", c.Node)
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

// firstID returns the first size-size partition, or skips the spec.
func firstID(size int) int64 {
	ids := topo.IDs(size)
	if len(ids) == 0 {
		Skip(fmt.Sprintf("no size-%d partitions published", size))
	}
	return ids[0]
}

var _ = Describe("FabricManagerPartitioning full-GPU", Serial, func() {
	Describe("preflight", Label("preflight"), func() {
		for _, chk := range preflightChecks() {
			It(chk.name, func(ctx SpecContext) {
				if err := chk.run(ctx); err != nil {
					Fail(err.Error())
				}
			})
		}

		It("fmpm lists the Fabric Manager partitions", func(ctx SpecContext) {
			fmpmList(ctx, "at start")
		})
	})

	Describe("workloads", Label("workload"), Ordered, ContinueOnFailure, func() {
		BeforeAll(func(ctx SpecContext) {
			Expect(runPreflight(ctx)).To(Succeed(), "preflight failed; fix it before running workload tests")
		})
		AfterEach(reportTaints)

		It("runs a 1-GPU workload", Label("single"), func(ctx SpecContext) {
			runPartitionWorkload(ctx, "fm-single", 1, nil)
		})

		DescribeTable("runs nvbandwidth on every partition of a size", Label("partition"),
			func(ctx SpecContext, size int) { sweepPartitions(ctx, size) },
			Entry("size 1", Label("partition-1"), 1),
			Entry("size 2", Label("partition-2"), 2),
			Entry("size 4", Label("partition-4"), 4),
			Entry("size 8", Label("partition-8"), 8),
		)

		// Two GPUs that are each in a different size-2 partition form a set
		// that matches no partition, so Prepare must fail and leave no
		// partition active.
		It("fails Prepare for 2 GPUs from different size-2 partitions", Label("cross-partition"), func(ctx SpecContext) {
			ids := topo.IDs(2)
			if len(ids) < 2 {
				Skip("fewer than two size-2 partitions")
			}
			a, b := ids[0], ids[1]
			ma, mb := topo.Members(2, a)[0].Module, topo.Members(2, b)[0].Module
			name := "fm-cross"
			deferDelete(name)
			Expect(c.DeleteWorkload(ctx, name)).To(Succeed())
			Expect(c.CreateWorkload(ctx, name, c.ClaimTemplate(name, framework.GPUModuleClaim(ma, mb)), c.WorkloadPod(name))).To(Succeed())

			By(fmt.Sprintf("modules %d (partition2=%d) + %d (partition2=%d) fail Prepare", ma, a, mb, b))
			_, err := c.WaitPrepareFailure(ctx, name)
			if errors.Is(err, framework.ErrPodRunning) {
				out, _, _ := c.NVBandwidth(ctx, name, framework.NVBandwidthTest(2))
				if strings.Contains(out, "CUDA_ERROR_CONTAINED") {
					AddReportEntry("cross-partition", "peer access fails with CUDA_ERROR_CONTAINED")
				}
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(c.DeleteWorkload(ctx, name)).To(Succeed())

			By(fmt.Sprintf("partition2=%d is usable after the failed Prepare", a))
			runPartitionWorkload(ctx, "fm-cross-after", 2, &a)
		})

		It("reuses a GPU of a 1-GPU partition in a 2-GPU partition", Label("partition-switch"), func(ctx SpecContext) {
			p2 := firstID(2)
			gpuA := topo.Members(2, p2)[0]
			p1, ok := gpuA.Partitions[1]
			if !ok {
				Skip(fmt.Sprintf("module %d has no size-1 partition", gpuA.Module))
			}
			By(fmt.Sprintf("GPU-A is module %d (partition1=%d, partition2=%d [%s])", gpuA.Module, p1, p2, topo.Members(2, p2).Modules()))
			runPartitionWorkload(ctx, "fm-switch-1", 1, &p1)
			Expect(c.DeleteWorkload(ctx, "fm-switch-1")).To(Succeed())
			fmpmList(ctx, fmt.Sprintf("after deactivating partition %d", p1))

			runPartitionWorkload(ctx, "fm-switch-2", 2, &p2)
			Expect(c.DeleteWorkload(ctx, "fm-switch-2")).To(Succeed())
			fmpmList(ctx, fmt.Sprintf("after deactivating partition %d", p2))
		})

		It("activates and deactivates the largest partition", Label("largest"), func(ctx SpecContext) {
			sizes := topo.Sizes()
			if len(sizes) == 0 {
				Skip("no partitions published")
			}
			size := sizes[len(sizes)-1]
			id := firstID(size)
			By(fmt.Sprintf("largest partition: %d GPUs, id=%d", size, id))
			runPartitionWorkload(ctx, "fm-largest", size, &id)
			Expect(c.DeleteWorkload(ctx, "fm-largest")).To(Succeed())
			fmpmList(ctx, fmt.Sprintf("after deactivating partition %d", id))
		})

		It("keeps a running workload when the GPU kubelet plugin restarts", Label("plugin-restart"), func(ctx SpecContext) {
			id := firstID(2)
			name := "fm-plugin-restart"
			runPartitionWorkload(ctx, name, 2, &id)

			pod, err := c.RestartPlugin(ctx)
			Expect(err).NotTo(HaveOccurred())
			if logs, err := c.PluginLogs(ctx, pod.Name, 0); err == nil {
				c.Artifacts.Write("plugin-after-restart.log", logs)
			}

			By("the running workload is unaffected")
			checkWorkload(ctx, name, 2)
			Expect(c.DeleteWorkload(ctx, name)).To(Succeed())

			By(fmt.Sprintf("partition %d is reusable after the restart", id))
			runPartitionWorkload(ctx, name+"-2", 2, &id)
		})
	})

	Describe("disruptive", Label("disruptive"), func() {
		It("runs single and multi-GPU workloads with FABRIC_MODE=0, then returns to FABRIC_MODE=1", Label("mode-revert"), func(ctx SpecContext) {
			Expect(c.SetFabricMode(ctx, 0)).To(Succeed())
			restored := false
			DeferCleanup(func(ctx SpecContext) {
				if !restored {
					Expect(c.SetFabricMode(ctx, 1)).To(Succeed())
				}
			})

			By("FABRIC_MODE=0: single GPU")
			runWorkload(ctx, "fm-mode0-single", 1, framework.GPUCountClaim(1))
			Expect(c.DeleteWorkload(ctx, "fm-mode0-single")).To(Succeed())

			n := len(topo)
			By(fmt.Sprintf("FABRIC_MODE=0: %d-GPU connectivity", n))
			runWorkload(ctx, "fm-mode0-multi", n, framework.GPUCountClaim(n))
			Expect(c.DeleteWorkload(ctx, "fm-mode0-multi")).To(Succeed())

			Expect(c.SetFabricMode(ctx, 1)).To(Succeed())
			restored = true
			Expect(runPreflight(ctx)).To(Succeed())
		})

		It("runs a new workload after the driver container restarts", Label("driver-restart"), func(ctx SpecContext) {
			id := firstID(2)
			name := "fm-driver-restart"
			runPartitionWorkload(ctx, name, 2, &id)

			By("restarting the driver container through a driver CR env change")
			Expect(c.RestartDriver(ctx)).To(Succeed())
			AddReportEntry("workload pod after driver restart", c.PodPhase(ctx, name))
			Expect(c.DeleteWorkload(ctx, name)).To(Succeed())

			_, err := c.WaitPluginReady(ctx)
			Expect(err).NotTo(HaveOccurred())
			runPartitionWorkload(ctx, name+"-2", 2, &id)
			Expect(runPreflight(ctx)).To(Succeed())
		})

		It("keeps a running workload when Fabric Manager restarts", Label("fm-restart"), func(ctx SpecContext) {
			if fmRestartCmd == "" {
				Skip("set FM_RESTART_CMD, for example 'ssh <node> sudo systemctl restart nvidia-fabricmanager' (pre-installed driver)")
			}
			id := firstID(2)
			name := "fm-fm-restart"
			runPartitionWorkload(ctx, name, 2, &id)

			By("running " + fmRestartCmd)
			out, err := exec.CommandContext(ctx, "bash", "-c", fmRestartCmd).CombinedOutput()
			c.Artifacts.Write("fm-restart.txt", string(out))
			Expect(err).NotTo(HaveOccurred(), "FM_RESTART_CMD: %s", out)
			time.Sleep(30 * time.Second)

			By("the running workload is not disrupted")
			checkWorkload(ctx, name, 2)
			Expect(c.DeleteWorkload(ctx, name)).To(Succeed())
			fmpmList(ctx, "after the Fabric Manager restart")
			runPartitionWorkload(ctx, name+"-2", 2, &id)
		})
	})

	Describe("after a manual node reboot", Label("manual", "after-reboot"), func() {
		It("brings the plugin and the partitions back", func(ctx SpecContext) {
			_, err := c.WaitPluginReady(ctx)
			Expect(err).NotTo(HaveOccurred())
			pods, err := c.Client.CoreV1().Pods(c.TestNamespace).List(ctx, listByApp())
			Expect(err).NotTo(HaveOccurred())
			var names []string
			for _, p := range pods.Items {
				names = append(names, p.Name+"="+string(p.Status.Phase))
			}
			AddReportEntry("test pods after reboot", strings.Join(names, " "))
			Expect(runPreflight(ctx)).To(Succeed())
			sweepPartitions(ctx, 2)
		})
	})
})
