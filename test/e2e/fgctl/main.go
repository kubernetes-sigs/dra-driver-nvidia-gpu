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

// Command fgctl prepares the cluster for the FabricManagerPartitioning e2e
// suites: it sets the DRA driver feature gates and the Fabric Manager mode,
// lists the partitions, and cleans up test workloads. Run it from the
// repository root so that the default DRA_CHART resolves.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"sigs.k8s.io/dra-driver-nvidia-gpu/test/e2e/framework"
)

const usage = `Usage: go run ./test/e2e/fgctl [-y] <command> [args]

Read-only:
  list-partitions        Show the node's GPUs, partitions, and Fabric Manager state

Disruptive:
  enable-gates <preset>  helm upgrade the DRA driver with a gate preset: A, B, C, or vfio.
                         Saves the current gates to $GATES_STATE first.
  restore-gates          helm upgrade the DRA driver back to the gates in $GATES_STATE
  fm-mode <0|1>          Set NVFM_CONFIG_FABRIC_MODE on the driver CR, wait for the driver
                         on every node it targets to restart, then restart the plugin
  cleanup                Delete the test VMIs, pods, and claim templates of both suites

-y skips the confirmation prompt for disruptive commands.
`

func main() {
	yes := flag.Bool("y", false, "skip confirmation prompts")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	if flag.NArg() == 0 {
		flag.Usage()
		os.Exit(1)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, *yes, flag.Arg(0), flag.Args()[1:])
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ERROR:", err)
		os.Exit(2)
	}
}

func run(ctx context.Context, yes bool, cmd string, args []string) error {
	cfg := framework.LoadConfig(framework.Config{OutDir: "fgctl"})
	c, err := framework.Connect(ctx, cfg, os.Stderr)
	if err != nil {
		return err
	}
	statePath := framework.Env("GATES_STATE", filepath.Join(framework.TestsOutDir(), "fgctl", "gates-before.json"))
	confirm := func(prompt string) error {
		if yes {
			return nil
		}
		fmt.Fprintf(os.Stderr, "%s [y/N] ", prompt)
		reply, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if r := strings.TrimSpace(reply); r != "y" && r != "Y" {
			return errors.New("aborted")
		}
		return nil
	}

	switch cmd {
	case "list-partitions":
		return listPartitions(ctx, c)
	case "enable-gates":
		if len(args) != 1 {
			return errors.New("enable-gates takes a preset: A, B, C, or vfio")
		}
		p, err := framework.LookupGatePreset(args[0])
		if err != nil {
			return err
		}
		var set []string
		for _, g := range framework.SortedGates(p.Helm) {
			set = append(set, fmt.Sprintf("%s=%t", g, p.Helm[g]))
		}
		if err := confirm(fmt.Sprintf("helm upgrade %s with %s (restarts the GPU kubelet plugin)?", c.DRARelease, strings.Join(set, " "))); err != nil {
			return err
		}
		if err := c.EnableGates(ctx, p, statePath); err != nil {
			return err
		}
		return printGates(ctx, c)
	case "restore-gates":
		if err := confirm(fmt.Sprintf("helm upgrade %s back to the gates in %s?", c.DRARelease, statePath)); err != nil {
			return err
		}
		if err := c.RestoreGates(ctx, statePath); err != nil {
			return err
		}
		return printGates(ctx, c)
	case "fm-mode":
		if len(args) != 1 {
			return errors.New("fm-mode takes 0 or 1")
		}
		mode, err := strconv.Atoi(args[0])
		if err != nil {
			return err
		}
		if err := confirm(fmt.Sprintf("Set NVFM_CONFIG_FABRIC_MODE=%d on %s? This restarts the GPU driver on every node it targets.", mode, c.Driver)); err != nil {
			return err
		}
		return c.SetFabricMode(ctx, mode)
	case "cleanup":
		var errs []error
		for ns, app := range map[string]string{"fm-test": "fm-partitioning-test", "fm-vfio-test": "fm-vfio-test"} {
			s := *c
			s.TestNamespace, s.AppLabel = framework.Env("TEST_NS", ns), app
			errs = append(errs, s.Cleanup(ctx))
		}
		return errors.Join(errs...)
	default:
		flag.Usage()
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func printGates(ctx context.Context, c *framework.Cluster) error {
	_, raw, err := c.PluginFeatureGates(ctx)
	if err != nil {
		return err
	}
	fmt.Println("FEATURE_GATES=" + raw)
	return nil
}

func listPartitions(ctx context.Context, c *framework.Cluster) error {
	devs, err := c.Devices(ctx)
	if err != nil {
		return err
	}
	topo := framework.NewTopology(devs)
	states := framework.FMLog{Cluster: c, Path: framework.Env("FM_LOG", "/var/log/fabricmanager.log")}.LastStates(ctx)
	fmt.Printf("GPUs on %s:\n", c.Node)
	for _, g := range topo {
		fmt.Printf("  %s  module=%d  gpu=%s  vfio=%s  partitions=%v\n", g.PCI, g.Module, g.GPUDevice, g.VFIODevice, g.Partitions)
	}
	for _, s := range topo.Sizes() {
		for _, id := range topo.IDs(s) {
			state := states[id]
			if state == "" {
				state = "-"
			}
			fmt.Printf("  partition%d id=%d modules=[%s] fm=%s\n", s, id, topo.Members(s, id).Modules(), state)
		}
	}
	fmpm := framework.Env("FMPM_CMD", "fmpm -l --unix-domain-socket "+c.FMSocket)
	if n, available, err := c.FMPartitionList(ctx, fmpm); !available {
		fmt.Printf("fmpm unavailable: %v\n", err)
	} else if err != nil {
		return err
	} else {
		fmt.Printf("fmpm lists %s partitions\n", n)
	}
	return nil
}
