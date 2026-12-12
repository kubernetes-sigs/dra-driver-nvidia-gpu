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
	"strconv"
	"strings"
	"time"
)

func timestamp() string { return time.Now().Format("150405") }

// PCIDriver returns the kernel driver bound to the GPU at pci ("nvidia",
// "vfio-pci", or "none").
func (c *Cluster) PCIDriver(ctx context.Context, pci string) string {
	out, err := c.DriverExec(ctx, fmt.Sprintf("basename $(readlink /sys/bus/pci/devices/%s/driver) 2>/dev/null || echo none", pci))
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(out)
}

// PersistenceMode returns nvidia-smi's persistence_mode for the GPU at pci.
func (c *Cluster) PersistenceMode(ctx context.Context, pci string) string {
	out, _ := c.DriverExec(ctx, fmt.Sprintf("nvidia-smi -i %s --query-gpu=persistence_mode --format=csv,noheader", pci))
	return strings.TrimSpace(out)
}

// HostDriverVersion returns the NVIDIA driver version on the node.
func (c *Cluster) HostDriverVersion(ctx context.Context) string {
	out, _ := c.DriverExec(ctx, "nvidia-smi --query-gpu=driver_version --format=csv,noheader | head -1")
	return strings.TrimSpace(out)
}

// GPUHolders returns one "pid cmd: nodes" line per host process with a GPU
// device node (/dev/nvidia<N>) open. Containers open their own copy of the
// node, which the plugin's fuser check on the driver root's node doesn't see.
// Unbinding such a GPU from nvidia hangs in the kernel ("Attempting to remove
// device ... with non-zero usage count") until the process exits.
func (c *Cluster) GPUHolders(ctx context.Context) ([]string, error) {
	out, err := c.DriverExec(ctx, `for f in /proc/[0-9]*/fd/*; do
		l=$(readlink "$f" 2>/dev/null) || continue
		case "$l" in */dev/nvidia[0-9]*) ;; *) continue ;; esac
		p=${f#/proc/}; p=${p%%/*}
		echo "$p $(tr "\0" " " </proc/$p/cmdline 2>/dev/null | cut -d" " -f1) ${l##*/}"
	done`)
	if err != nil {
		return nil, err
	}
	type proc struct {
		pid   int
		cmd   string
		nodes map[string]bool
	}
	procs := map[string]*proc{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		pid, _ := strconv.Atoi(f[0])
		cmd, node := "", f[len(f)-1]
		if len(f) >= 3 {
			cmd = f[1]
		}
		key := f[0] + " " + cmd
		if procs[key] == nil {
			procs[key] = &proc{pid: pid, cmd: cmd, nodes: map[string]bool{}}
		}
		procs[key].nodes[node] = true
	}
	var list []*proc
	for _, p := range procs {
		list = append(list, p)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].pid < list[j].pid })
	var holders []string
	for _, p := range list {
		var nodes []string
		for n := range p.nodes {
			nodes = append(nodes, n)
		}
		sort.Strings(nodes)
		holders = append(holders, fmt.Sprintf("%d %s: %s", p.pid, p.cmd, strings.Join(nodes, ",")))
	}
	return holders, nil
}

var fmPartitionEvent = regexp.MustCompile(`partition id ([0-9]+) is (activated|deactivated)`)

// FMLog reads the Fabric Manager log in the driver container. The driver
// container has no fmpm, so partition state comes from the "NodeId 0
// partition id <id> is activated|deactivated" lines.
type FMLog struct {
	Cluster *Cluster
	Path    string
}

// Mark returns the current line count, for Since and EventSince.
func (l FMLog) Mark(ctx context.Context) int {
	out, err := l.Cluster.DriverExec(ctx, "wc -l < "+l.Path)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(out))
	return n
}

// Since returns the log lines after mark.
func (l FMLog) Since(ctx context.Context, mark int) string {
	out, _ := l.Cluster.DriverExec(ctx, fmt.Sprintf("tail -n +%d %s", mark+1, l.Path))
	return out
}

// EventSince reports whether partition id was activated or deactivated
// (event) after mark.
func (l FMLog) EventSince(ctx context.Context, mark int, id int64, event string) bool {
	return strings.Contains(l.Since(ctx, mark), fmt.Sprintf("partition id %d is %s", id, event))
}

// LastStates returns the last logged state (activated or deactivated) of each
// partition ID.
func (l FMLog) LastStates(ctx context.Context) map[int64]string {
	out, _ := l.Cluster.DriverExec(ctx, fmt.Sprintf("grep -E 'partition id [0-9]+ is (activated|deactivated)' %s", l.Path))
	states := map[int64]string{}
	for _, m := range fmPartitionEvent.FindAllStringSubmatch(out, -1) {
		id, _ := strconv.ParseInt(m[1], 10, 64)
		states[id] = m[2]
	}
	return states
}
