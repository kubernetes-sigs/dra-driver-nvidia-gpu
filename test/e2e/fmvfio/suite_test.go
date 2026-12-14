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

// Package fmvfio runs the VFIO passthrough (vfio.gpu.nvidia.com) and KubeVirt
// VM cases of the FabricManagerPartitioning test plan against the cluster in
// KUBECONFIG. It needs the group B gates PassthroughSupport,
// FabricManagerPartitioning, and DeviceMetadata, and KubeVirt with the Root
// and GPUsWithDRA feature gates.
package fmvfio

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"sigs.k8s.io/dra-driver-nvidia-gpu/test/e2e/framework"
)

var (
	c      *framework.Cluster
	topo   framework.Topology
	fmLog  framework.FMLog
	sshKey string

	gates = framework.GatePresets["vfio"]

	kubevirtNS         = framework.Env("KUBEVIRT_NS", "kubevirt")
	fmLogPath          = framework.Env("FM_LOG", "/var/log/fabricmanager.log")
	fmCfgPath          = framework.Env("FM_CFG", "/usr/share/nvidia/nvswitch/fabricmanager.cfg")
	vmImage            = framework.Env("VM_IMAGE", "quay.io/containerdisks/fedora:44")
	vmMemory           = framework.Env("VM_MEMORY", "64Gi")
	vmCPUs             = framework.EnvInt("VM_CPUS", 16)
	vmDataDisk         = framework.Env("VM_DATA_DISK", "100Gi")
	vmFirmware         = framework.Env("VM_FIRMWARE", "bios")
	guestMode          = framework.Env("GUEST_MODE", "full")
	guestDriverVersion = framework.Env("GUEST_DRIVER_VERSION", "")
	guestNVBWImage     = framework.Env("GUEST_NVBW_IMAGE", "docker.io/gilbertfl/nvbandwidth:latest")
	partitionID        = framework.Env("PARTITION_ID", "")
	releaseTimeout     = framework.EnvDuration("RELEASE_TIMEOUT", 300*time.Second)
	vmBootTimeout      = framework.EnvDuration("VM_BOOT_TIMEOUT", 900*time.Second)
	guestSetupTimeout  = framework.EnvDuration("GUEST_SETUP_TIMEOUT", 2700*time.Second)
)

func TestFMVFIO(t *testing.T) {
	RegisterFailHandler(Fail)
	suiteConfig, reporterConfig := GinkgoConfiguration()
	if suiteConfig.LabelFilter == "" {
		suiteConfig.LabelFilter = framework.DefaultLabelFilter
	}
	RunSpecs(t, "FabricManagerPartitioning VFIO and KubeVirt suite", suiteConfig, reporterConfig)
}

var _ = BeforeSuite(func(ctx SpecContext) {
	var err error
	c, err = framework.Connect(ctx, framework.LoadConfig(framework.Config{
		TestNamespace:             "fm-vfio-test",
		AppLabel:                  "fm-vfio-test",
		OutDir:                    "fmvfio",
		PullSecretSourceNamespace: framework.Env("DRA_NS", "dra-driver-nvidia-gpu"),
		PodTimeout:                600 * time.Second,
	}), GinkgoWriter)
	Expect(err).NotTo(HaveOccurred())
	Expect(c.EnsureTestNamespace(ctx)).To(Succeed())
	fmLog = framework.FMLog{Cluster: c, Path: fmLogPath}
	captureTopology(ctx)

	if _, err := exec.LookPath("ssh-keygen"); err == nil {
		sshKey = c.Artifacts.Path("vm-ssh-key")
		out, err := exec.CommandContext(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "fm-vfio-test", "-f", sshKey).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "ssh-keygen: %s", out)
	}
	if guestDriverVersion == "" {
		guestDriverVersion = c.HostDriverVersion(ctx)
	}
	AddReportEntry("drivers", fmt.Sprintf("host driver %s, guest driver %s, GUEST_MODE=%s",
		c.HostDriverVersion(ctx), or(guestDriverVersion, "latest"), guestMode))
})

var _ = AfterSuite(func(ctx SpecContext) {
	if c != nil {
		Expect(c.Cleanup(ctx)).To(Succeed())
	}
})

// captureTopology records the node's GPUs. Run it while no GPU is allocated,
// because a device's siblings are hidden while it is allocated.
func captureTopology(ctx context.Context) {
	devs, err := c.Devices(ctx)
	Expect(err).NotTo(HaveOccurred())
	topo = framework.NewTopology(devs)
	data, _ := json.MarshalIndent(topo, "", "  ")
	c.Artifacts.Write("topology.json", string(data))

	states := fmLog.LastStates(ctx)
	var b strings.Builder
	for _, g := range topo {
		fmt.Fprintf(&b, "%s module=%d gpu=%s vfio=%s partitions=%v\n", g.PCI, g.Module, g.GPUDevice, g.VFIODevice, g.Partitions)
	}
	for _, s := range topo.Sizes() {
		for _, id := range topo.IDs(s) {
			fmt.Fprintf(&b, "partition%d id=%d modules=[%s] fm=%s\n", s, id, topo.Members(s, id).Modules(), states[id])
		}
	}
	AddReportEntry("partitions", b.String())
}

func or(v, def string) string {
	if v != "" {
		return v
	}
	return def
}

// pickID returns PARTITION_ID, or the first size-size partition, or skips.
func pickID(size int) int64 {
	if partitionID != "" {
		id, err := strconv.ParseInt(partitionID, 10, 64)
		Expect(err).NotTo(HaveOccurred(), "PARTITION_ID")
		return id
	}
	return firstID(size)
}

// firstID returns the first size-size partition, or skips the spec.
func firstID(size int) int64 {
	ids := topo.IDs(size)
	if len(ids) == 0 {
		Skip(fmt.Sprintf("no size-%d partitions published", size))
	}
	return ids[0]
}

// deferDelete deletes the workload called name when the spec ends.
func deferDelete(name string) {
	DeferCleanup(func(ctx SpecContext) {
		Expect(c.DeleteWorkload(ctx, name)).To(Succeed())
	})
}

// claimPCIs returns the PCI bus IDs of the devices allocated to pod's claim.
func claimPCIs(ctx context.Context, pod string) []string {
	devs, err := c.ClaimDevices(ctx, pod)
	Expect(err).NotTo(HaveOccurred())
	var gpus framework.Topology
	for _, d := range devs {
		g, ok := topo.ByDevice(d)
		Expect(ok).To(BeTrue(), "allocated device %s is not in the topology", d)
		gpus = append(gpus, g)
	}
	return gpus.PCIs()
}

// verifyActive checks that pcis are passed through and that size-N partition
// id was activated after mark.
func verifyActive(ctx context.Context, pcis []string, id int64, mark int) {
	for _, p := range pcis {
		Expect(c.PCIDriver(ctx, p)).To(Equal("vfio-pci"), "GPU %s bound to vfio-pci", p)
		published, err := c.GPUDevicePublished(ctx, p)
		Expect(err).NotTo(HaveOccurred())
		Expect(published).To(BeFalse(), "gpu device of passed-through GPU %s hidden from the ResourceSlice", p)
	}
	Expect(fmLog.EventSince(ctx, mark, id, "activated")).To(BeTrue(), "Fabric Manager activated partition %d (%s)", id, fmLogPath)
}

// verifyReleased checks that pcis are back on nvidia with their gpu devices
// published again and persistence mode on, and, when id is not nil, that the
// partition was deactivated after mark.
func verifyReleased(ctx context.Context, pcis []string, id *int64, mark int) {
	Eventually(ctx, func(g Gomega, ctx context.Context) {
		for _, p := range pcis {
			g.Expect(c.PCIDriver(ctx, p)).To(Equal("nvidia"), "GPU %s rebound to nvidia", p)
			published, err := c.GPUDevicePublished(ctx, p)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(published).To(BeTrue(), "gpu device of GPU %s published again", p)
		}
	}).WithTimeout(releaseTimeout).WithPolling(10 * time.Second).Should(Succeed())
	for _, p := range pcis {
		Expect(c.PersistenceMode(ctx, p)).To(Equal("Enabled"), "persistence mode restored on %s", p)
	}
	if id != nil {
		Expect(fmLog.EventSince(ctx, mark, *id, "deactivated")).To(BeTrue(), "Fabric Manager deactivated partition %d (%s)", *id, fmLogPath)
	}
}

// runVFIOPod runs a VFIO pod on size-size partition id and checks the vfio-pci
// bind, the partition activation, and, unless keep is set, the release. It
// returns the PCI bus IDs of the allocated GPUs.
func runVFIOPod(ctx context.Context, name string, size int, id int64, keep bool) []string {
	deferDelete(name)
	Expect(c.DeleteWorkload(ctx, name)).To(Succeed())
	mark := fmLog.Mark(ctx)
	Expect(c.CreateWorkload(ctx, name, c.ClaimTemplate(name, framework.VFIOPartitionClaim(size, id)), c.WorkloadPod(name))).To(Succeed())
	Expect(c.WaitPodReady(ctx, name)).To(Succeed())

	pcis := claimPCIs(ctx, name)
	Expect(pcis).To(Equal(topo.Members(size, id).PCIs()), "allocated the %d GPUs of partition%d=%d", size, size, id)
	out, err := c.ExecWorkload(ctx, name, "ls", "/dev/vfio")
	Expect(err).NotTo(HaveOccurred())
	groups := 0
	for _, f := range strings.Fields(out) {
		if _, err := strconv.Atoi(f); err == nil {
			groups++
		}
	}
	Expect(groups).To(Equal(size), "VFIO groups in the container: %s", out)
	verifyActive(ctx, pcis, id, mark)
	if keep {
		return pcis
	}
	mark = fmLog.Mark(ctx)
	Expect(c.DeleteWorkload(ctx, name)).To(Succeed())
	verifyReleased(ctx, pcis, &id, mark)
	return pcis
}

// requireGPUsFree fails when a host process holds a GPU open, because
// unbinding such a GPU from nvidia hangs and leaves it without a driver until
// the process exits.
func requireGPUsFree(ctx context.Context) {
	holders, err := c.GPUHolders(ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(holders).To(BeEmpty(), "GPUs are held open on %s; VFIO passthrough unbinds GPUs from nvidia, so stop these processes first. "+
		"For the GPU Operator dcgm-exporter: kubectl label node %s nvidia.com/gpu.deploy.dcgm-exporter=false", c.Node, c.Node)
}

// requireLocalTools fails when a command the VM specs run locally is missing.
func requireLocalTools() {
	for _, tool := range []string{"ssh", "ssh-keygen", "virtctl"} {
		_, err := exec.LookPath(tool)
		Expect(err).NotTo(HaveOccurred(), "%s is not installed locally", tool)
	}
	Expect(sshKey).NotTo(BeEmpty())
	_, err := os.Stat(sshKey)
	Expect(err).NotTo(HaveOccurred())
}
