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
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/wait"

	"sigs.k8s.io/dra-driver-nvidia-gpu/test/e2e/framework"
)

var kubevirtGates = []string{"Root", "GPUsWithDRA"}

// guestSetupScript follows the test plan: a data disk for images, the NVIDIA
// driver from the CUDA repo, and the NVIDIA Container Toolkit. Podman with CDI
// replaces Docker. The caller reboots the guest afterwards.
const guestSetupScript = `set -euxo pipefail
dev=/dev/disk/by-id/virtio-data
if ! mountpoint -q /mnt/data; then
  blkid "$dev" >/dev/null || mkfs.ext4 -q -F "$dev"
  mkdir -p /mnt/data
  grep -q ' /mnt/data ' /etc/fstab || echo "$dev /mnt/data ext4 defaults,noatime 0 2" >>/etc/fstab
  mount /mnt/data
fi
for d in /var/lib/containers /var/cache/libdnf5; do
  mkdir -p "/mnt/data$d" "$d"
  grep -q " $d none bind" /etc/fstab || echo "/mnt/data$d $d none bind 0 0" >>/etc/fstab
  mountpoint -q "$d" || mount --bind "/mnt/data$d" "$d"
done
fv=$(rpm -E %fedora)
curl -fsSL "https://developer.download.nvidia.com/compute/cuda/repos/fedora${fv}/x86_64/cuda-fedora${fv}.repo" \
  -o /etc/yum.repos.d/cuda.repo
curl -fsSL https://nvidia.github.io/libnvidia-container/stable/rpm/nvidia-container-toolkit.repo \
  -o /etc/yum.repos.d/nvidia-container-toolkit.repo
# Build against the running kernel. kernel-devel-matched pulls in a newer
# kernel that the containerdisk's bootloader does not boot into.
kver=$(uname -r)
dnf -y install "kernel-devel-$kver" kernel-headers podman pciutils
suffix=${GUEST_DRIVER_VERSION:+-$GUEST_DRIVER_VERSION}
dnf -y install "nvidia-driver-cuda$suffix" "kmod-nvidia-open-dkms$suffix" nvidia-container-toolkit
grubby --set-default "/boot/vmlinuz-$kver" || true
dkms autoinstall -k "$kver"
`

// kubevirtProblems returns one line per reason KubeVirt can't run the VFIO
// VMs. The suite doesn't install or reconfigure KubeVirt.
func kubevirtProblems(ctx context.Context) []string {
	kv, err := c.Dynamic.Resource(framework.KubeVirtGVR).Namespace(kubevirtNS).Get(ctx, "kubevirt", metav1.GetOptions{})
	if err != nil {
		return []string{fmt.Sprintf("no KubeVirt CR kubevirt in namespace %s", kubevirtNS)}
	}
	var problems []string
	if phase, _, _ := unstructured.NestedString(kv.Object, "status", "phase"); phase != "Deployed" {
		problems = append(problems, fmt.Sprintf("KubeVirt phase is %q, want Deployed", phase))
	}
	conds, _, _ := unstructured.NestedSlice(kv.Object, "status", "conditions")
	available := false
	for _, cond := range conds {
		m, _ := cond.(map[string]any)
		available = available || (m["type"] == "Available" && m["status"] == "True")
	}
	if !available {
		problems = append(problems, "KubeVirt condition Available is not True")
	}
	fg, _, _ := unstructured.NestedStringSlice(kv.Object, "spec", "configuration", "developerConfiguration", "featureGates")
	for _, g := range kubevirtGates {
		if !slices.Contains(fg, g) {
			problems = append(problems, fmt.Sprintf("KubeVirt feature gate %s not in spec.configuration.developerConfiguration.featureGates", g))
		}
	}
	handlers, err := c.Client.CoreV1().Pods(kubevirtNS).List(ctx, metav1.ListOptions{
		LabelSelector: "kubevirt.io=virt-handler",
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", c.Node).String(),
	})
	if err != nil || len(handlers.Items) == 0 || !framework.PodReady(&handlers.Items[0]) {
		problems = append(problems, "virt-handler is not Ready on "+c.Node)
	}
	return problems
}

// requireKubeVirt fails with the patch to run when KubeVirt isn't set up.
func requireKubeVirt(ctx context.Context) {
	Expect(kubevirtProblems(ctx)).To(BeEmpty(),
		"KubeVirt must be installed in %s with the %v feature gates (merge with any gates already set), for example:\n"+
			`  kubectl patch kubevirt -n %s kubevirt --type merge -p '{"spec":{"configuration":{"developerConfiguration":{"featureGates":["Root","GPUsWithDRA"]}}}}'`,
		kubevirtNS, kubevirtGates, kubevirtNS)
}

// vmi is a KubeVirt VMI with count GPUs from the claim template of the same
// name. The data disk holds container images and the dnf cache, because the
// container disk root is about 5 GB.
func vmi(name string, count int) *unstructured.Unstructured {
	pub, err := os.ReadFile(sshKey + ".pub")
	Expect(err).NotTo(HaveOccurred())
	var gpus []any
	for i := 0; i < count; i++ {
		gpus = append(gpus, map[string]any{"name": fmt.Sprintf("gpu%d", i), "claimName": "gpus", "requestName": fmt.Sprintf("gpu%d", i)})
	}
	domain := map[string]any{
		"cpu":       map[string]any{"cores": int64(vmCPUs)},
		"memory":    map[string]any{"guest": vmMemory},
		"resources": map[string]any{"requests": map[string]any{"memory": vmMemory}},
		"devices": map[string]any{
			"logSerialConsole": true,
			"gpus":             gpus,
			"disks": []any{
				map[string]any{"name": "containerdisk", "disk": map[string]any{"bus": "virtio"}},
				map[string]any{"name": "cloudinitdisk", "disk": map[string]any{"bus": "virtio"}},
				map[string]any{"name": "datadisk", "serial": "data", "disk": map[string]any{"bus": "virtio"}},
			},
		},
	}
	if vmFirmware == "efi" {
		domain["firmware"] = map[string]any{"bootloader": map[string]any{"efi": map[string]any{"secureBoot": false}}}
	}
	userData := strings.Join([]string{
		"#cloud-config",
		"user: fedora",
		"password: fedora",
		"chpasswd:",
		"  expire: false",
		"ssh_pwauth: true",
		"ssh_authorized_keys:",
		"- " + strings.TrimSpace(string(pub)),
	}, "\n")
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "VirtualMachineInstance",
		"metadata": map[string]any{
			"name":      name,
			"namespace": c.TestNamespace,
			"labels":    map[string]any{"app": c.AppLabel, framework.VMLabel: name},
		},
		"spec": map[string]any{
			"nodeSelector":   map[string]any{"kubernetes.io/hostname": c.Node},
			"resourceClaims": []any{map[string]any{"name": "gpus", "resourceClaimTemplateName": name}},
			"domain":         domain,
			"volumes": []any{
				map[string]any{"name": "containerdisk", "containerDisk": map[string]any{"image": vmImage}},
				map[string]any{"name": "datadisk", "emptyDisk": map[string]any{"capacity": vmDataDisk}},
				map[string]any{"name": "cloudinitdisk", "cloudInitNoCloud": map[string]any{"userData": userData}},
			},
		},
	}}
}

// launcherPod returns the running virt-launcher pod of VMI name, or "".
func launcherPod(ctx context.Context, name string) *corev1.Pod {
	pods, err := c.Client.CoreV1().Pods(c.TestNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "kubevirt.io=virt-launcher," + framework.VMLabel + "=" + name,
	})
	if err != nil {
		return nil
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.DeletionTimestamp == nil && p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
			return p
		}
	}
	return nil
}

func vmiPhase(ctx context.Context, name string) string {
	obj, err := c.Dynamic.Resource(framework.VMIGVR).Namespace(c.TestNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	return phase
}

// waitVMIRunning waits up to VM_BOOT_TIMEOUT for the VMI to be Running. On
// failure it saves <name>.vmi.txt and the virt-launcher pod.
func waitVMIRunning(ctx context.Context, name string) error {
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, vmBootTimeout, true, func(ctx context.Context) (bool, error) {
		return vmiPhase(ctx, name) == "Running", nil
	})
	if err == nil {
		return nil
	}
	var objs []any
	if obj, err := c.Dynamic.Resource(framework.VMIGVR).Namespace(c.TestNamespace).Get(ctx, name, metav1.GetOptions{}); err == nil {
		objs = append(objs, obj.Object)
	}
	if events, err := c.Client.CoreV1().Events(c.TestNamespace).List(ctx, metav1.ListOptions{}); err == nil {
		objs = append(objs, events)
	}
	c.Artifacts.WriteYAML(name+".vmi.txt", objs...)
	if l := launcherPod(ctx, name); l != nil {
		c.DumpPod(ctx, l.Name)
	}
	return fmt.Errorf("VMI %s not Running within %s, see %s.vmi.txt", name, vmBootTimeout, name)
}

// vmSSH runs cmd in the guest of VMI name through virtctl port-forward.
func vmSSH(ctx context.Context, name string, stdin io.Reader, cmd string) (string, error) {
	args := []string{
		"-i", sshKey, "-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR", "-o", "ConnectTimeout=30", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=8",
		"-o", fmt.Sprintf("ProxyCommand=virtctl port-forward --stdio=true vmi/%s.%s 22", name, c.TestNamespace),
		"fedora@" + name, cmd,
	}
	ssh := exec.CommandContext(ctx, "ssh", args...)
	ssh.Stdin = stdin
	out, err := ssh.CombinedOutput()
	return string(out), err
}

// waitSSH waits for SSH to the guest. On failure it saves the serial console.
func waitSSH(ctx context.Context, name string) error {
	err := wait.PollUntilContextTimeout(ctx, 15*time.Second, vmBootTimeout, true, func(ctx context.Context) (bool, error) {
		_, err := vmSSH(ctx, name, nil, "true")
		return err == nil, nil
	})
	if err != nil {
		saveConsole(ctx, name)
		return fmt.Errorf("no SSH to %s within %s, see %s.console.txt", name, vmBootTimeout, name)
	}
	return nil
}

// saveConsole saves the guest serial console as <name>.console.txt.
func saveConsole(ctx context.Context, name string) {
	l := launcherPod(ctx, name)
	if l == nil {
		return
	}
	out, err := c.Client.CoreV1().Pods(c.TestNamespace).GetLogs(l.Name, &corev1.PodLogOptions{Container: "guest-console-log"}).DoRaw(ctx)
	if err == nil {
		c.Artifacts.Write(name+".console.txt", string(out))
	}
}

// guestGPUCount counts NVIDIA GPUs (class 0x0300 or 0x0302) on the guest PCI bus.
func guestGPUCount(ctx context.Context, name string) int {
	out, _ := vmSSH(ctx, name, nil, `n=0; for d in /sys/bus/pci/devices/*; do
		[ "$(cat $d/vendor)" = 0x10de ] || continue
		case "$(cat $d/class)" in 0x0300*|0x0302*) n=$((n+1));; esac
	done; echo $n`)
	n, _ := strconv.Atoi(strings.TrimSpace(out))
	return n
}

// guestInstall installs the guest driver, reboots, and checks that nvidia-smi
// sees count GPUs.
func guestInstall(ctx context.Context, name string, count int) {
	By(fmt.Sprintf("installing NVIDIA driver %s in the guest (log: %s.guest-setup.log)", or(guestDriverVersion, "latest"), name))
	setupCtx, cancel := context.WithTimeout(ctx, guestSetupTimeout)
	defer cancel()
	out, err := vmSSH(setupCtx, name, strings.NewReader(guestSetupScript), "sudo env GUEST_DRIVER_VERSION="+guestDriverVersion+" bash -s")
	c.Artifacts.Write(name+".guest-setup.log", out)
	Expect(err).NotTo(HaveOccurred(), "guest driver install, see %s.guest-setup.log", name)

	_, _ = vmSSH(ctx, name, nil, "sudo systemctl reboot")
	time.Sleep(30 * time.Second)
	Expect(waitSSH(ctx, name)).To(Succeed(), "guest back after reboot")

	out, _ = vmSSH(ctx, name, nil, `sudo modprobe nvidia || { sudo dkms autoinstall && sudo modprobe nvidia; }
		sudo systemctl restart nvidia-persistenced || true
		nvidia-smi; nvidia-smi -L; nvidia-smi topo -m; nvidia-smi nvlink -s`)
	c.Artifacts.Write(name+".guest-nvidia-smi.txt", out)
	Expect(framework.CountGPULines(out)).To(Equal(count), "guest driver sees %d GPUs, see %s.guest-nvidia-smi.txt", count, name)
	version, _ := vmSSH(ctx, name, nil, "nvidia-smi --query-gpu=driver_version --format=csv,noheader | head -1")
	AddReportEntry(name+" guest driver", strings.TrimSpace(version))
}

// guestNVBandwidth runs nvbandwidth in the guest. Peer copies across the
// partition need the NVLink fabric that Fabric Manager set up for it.
func guestNVBandwidth(ctx context.Context, name string, count int) {
	test := framework.NVBandwidthTest(count)
	out, _ := vmSSH(ctx, name, nil, fmt.Sprintf(`sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml >/dev/null 2>&1;
		sudo podman run --rm --device nvidia.com/gpu=all --security-opt=label=disable %s nvbandwidth -t %s`, guestNVBWImage, test))
	c.Artifacts.Write(name+".guest-nvbandwidth.txt", out)
	gbps, err := framework.ParseNVBandwidth(out, test)
	Expect(err).NotTo(HaveOccurred(), "guest nvbandwidth, see %s.guest-nvbandwidth.txt", name)
	AddReportEntry(name+" guest nvbandwidth", fmt.Sprintf("%s %s GB/s", test, gbps))
}

// guestValidate checks that the guest sees count GPUs and, with mode "full",
// installs the guest driver and runs nvbandwidth.
func guestValidate(ctx context.Context, name string, count int, mode string) {
	Expect(waitSSH(ctx, name)).To(Succeed())
	Expect(guestGPUCount(ctx, name)).To(Equal(count), "NVIDIA GPUs on the guest PCI bus")
	if mode != "full" {
		return
	}
	guestInstall(ctx, name, count)
	guestNVBandwidth(ctx, name, count)
}

// runVM starts a VM on size-size partition id, checks the allocation, the
// partition activation, and the guest (mode "full" or "lspci"), and, unless
// keep is set, deletes it and checks the release. It returns the PCI bus IDs
// of the VM's GPUs.
func runVM(ctx context.Context, name string, size int, id int64, keep bool, mode string) []string {
	requireLocalTools()
	deferDelete(name)
	Expect(c.DeleteWorkload(ctx, name)).To(Succeed())
	mark := fmLog.Mark(ctx)
	Expect(c.CreateWorkload(ctx, name, c.ClaimTemplate(name, framework.VFIOPartitionClaim(size, id)), vmi(name, size))).To(Succeed())
	DeferCleanup(saveConsole, name)
	Expect(waitVMIRunning(ctx, name)).To(Succeed())

	launcher := launcherPod(ctx, name)
	Expect(launcher).NotTo(BeNil(), "virt-launcher pod of %s", name)
	pcis := claimPCIs(ctx, launcher.Name)
	Expect(pcis).To(Equal(topo.Members(size, id).PCIs()), "allocated the %d GPUs of partition%d=%d", size, size, id)
	verifyActive(ctx, pcis, id, mark)
	guestValidate(ctx, name, size, mode)
	saveConsole(ctx, name)
	if keep {
		return pcis
	}
	mark = fmLog.Mark(ctx)
	Expect(c.DeleteWorkload(ctx, name)).To(Succeed())
	verifyReleased(ctx, pcis, &id, mark)
	return pcis
}
