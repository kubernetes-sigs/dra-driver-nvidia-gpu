/*
Copyright The Kubernetes Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"text/template"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/urfave/cli/v2"

	nvapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/v1beta1"
	"sigs.k8s.io/dra-driver-nvidia-gpu/internal/common"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
	pkgflags "sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flags"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/imex"
)

const (
	imexDaemonConfigDirPath   = "/imexd"
	imexDaemonConfigPath      = imexDaemonConfigDirPath + "/imexd.cfg"
	imexDaemonConfigTmplPath  = imexDaemonConfigDirPath + "/imexd.cfg.tmpl"
	imexDaemonNodesConfigPath = imexDaemonConfigDirPath + "/nodes.cfg"
	imexDaemonBinaryName      = "nvidia-imex"
	imexCtlBinaryName         = "nvidia-imex-ctl"
)

type Flags struct {
	cliqueID               string
	nodeLocalFabricIPC     bool
	computeDomainUUID      string
	computeDomainName      string
	computeDomainNamespace string
	computeDomainDaemonSet string
	nodeName               string
	podIP                  string
	podUID                 string
	podName                string
	podNamespace           string
	maxNodesPerIMEXDomain  int
	imexConfigOverrides    string
	httpEndpoint           string
	metricsPath            string
	klogVerbosity          int
}

type IMEXConfigTemplateData struct {
	IMEXCmdBindInterfaceIP    string
	IMEXDaemonNodesConfigPath string
}

func main() {
	if err := newApp().Run(os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func newApp() *cli.App {
	loggingConfig := pkgflags.NewLoggingConfig()
	featureGateConfig := pkgflags.NewFeatureGateConfig()
	flags := &Flags{}

	// Create a wrapper that will be used to gracefully shut down all subcommands
	wrapper := func(ctx context.Context, f func(ctx context.Context, cancel context.CancelFunc, flags *Flags) error) error {
		// Create a cancelable context from the one passed in
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, syscall.SIGTERM)
		go func() {
			<-sigChan
			klog.Infof("Received SIGTERM, initiate shutdown")
			cancel()
		}()

		// Call the wrapped function
		return f(ctx, cancel, flags)
	}

	cliFlags := []cli.Flag{
		&cli.StringFlag{
			Name:        "cliqueid",
			Usage:       "The clique ID for this node.",
			EnvVars:     []string{"CLIQUE_ID"},
			Destination: &flags.cliqueID,
		},
		&cli.BoolFlag{
			Name:        "node-local-fabric-ipc-enabled",
			Usage:       "Whether the kubelet plugin enabled node-local IMEX for this daemon.",
			EnvVars:     []string{"NODE_LOCAL_FABRIC_IPC_ENABLED"},
			Destination: &flags.nodeLocalFabricIPC,
		},
		&cli.StringFlag{
			Name:        "compute-domain-uuid",
			Usage:       "The UUID of the ComputeDomain to manage.",
			EnvVars:     []string{"COMPUTE_DOMAIN_UUID"},
			Destination: &flags.computeDomainUUID,
		},
		&cli.StringFlag{
			Name:        "compute-domain-name",
			Usage:       "The name of the ComputeDomain to manage.",
			EnvVars:     []string{"COMPUTE_DOMAIN_NAME"},
			Destination: &flags.computeDomainName,
		},
		&cli.StringFlag{
			Name:        "compute-domain-namespace",
			Usage:       "The namespace of the ComputeDomain to manage.",
			Value:       "default",
			EnvVars:     []string{"COMPUTE_DOMAIN_NAMESPACE"},
			Destination: &flags.computeDomainNamespace,
		},
		&cli.StringFlag{
			Name:        "compute-domain-daemonset-uid",
			Usage:       "The UID of the ComputeDomainDaemonSet whose static IMEX daemon to run, instead of a ComputeDomain's.",
			EnvVars:     []string{"COMPUTE_DOMAIN_DAEMONSET_UID"},
			Destination: &flags.computeDomainDaemonSet,
		},
		&cli.StringFlag{
			Name:        "node-name",
			Usage:       "The name of this Kubernetes node.",
			EnvVars:     []string{"NODE_NAME"},
			Destination: &flags.nodeName,
		},
		&cli.StringFlag{
			Name:        "pod-ip",
			Usage:       "The IP address of this pod.",
			EnvVars:     []string{"POD_IP"},
			Destination: &flags.podIP,
		},
		&cli.StringFlag{
			Name:        "pod-uid",
			Usage:       "The UID of this pod.",
			EnvVars:     []string{"POD_UID"},
			Destination: &flags.podUID,
		},
		&cli.StringFlag{
			Name:        "pod-name",
			Usage:       "The name of this pod.",
			EnvVars:     []string{"POD_NAME"},
			Destination: &flags.podName,
		},
		&cli.StringFlag{
			Name:        "pod-namespace",
			Usage:       "The namespace of this pod.",
			EnvVars:     []string{"POD_NAMESPACE"},
			Destination: &flags.podNamespace,
		},
		&cli.IntFlag{
			Name:        "max-nodes-per-imex-domain",
			Usage:       "The maximum number of possible nodes per IMEX domain",
			EnvVars:     []string{"MAX_NODES_PER_IMEX_DOMAIN"},
			Destination: &flags.maxNodesPerIMEXDomain,
		},
		&cli.StringFlag{
			Name:        "imex-config-overrides",
			Usage:       "Comma-separated KEY=VALUE overrides for arbitrary nvidia-imex daemon config file settings generated with the perComputeDomain IMEX daemon lifecycle.",
			Destination: &flags.imexConfigOverrides,
			EnvVars:     []string{"IMEX_CONFIG_OVERRIDES"},
		},
	}
	cliFlags = append(cliFlags, featureGateConfig.Flags()...)
	cliFlags = append(cliFlags, loggingConfig.Flags()...)

	// Create the app
	app := &cli.App{
		Name:  "compute-domain-daemon",
		Usage: "compute-domain-daemon manages the IMEX daemon for NVIDIA compute domains.",
		Flags: cliFlags,
		Before: func(c *cli.Context) error {
			// `loggingConfig` must be applied before doing any logging
			err := loggingConfig.Apply()

			// Store klog's log verbosity setting in this program's config for
			// later runtime inspection (it's otherwise not accessible anymore
			// because we do not expose the raw `cliFlags`.
			flags.klogVerbosity = int(loggingConfig.Config.Verbosity)
			return err
		},
		Commands: []*cli.Command{
			{
				Name:  "run",
				Usage: "Run the compute domain daemon",
				Before: func(c *cli.Context) error {
					// `check` (e.g. startupProbe) does not use this hook — avoid noisy logs on every probe.
					pkgflags.LogStartupConfig(flags, loggingConfig)
					return nil
				},
				Action: func(c *cli.Context) error {
					return wrapper(c.Context, run)
				},
			},
			{
				Name:  "check",
				Usage: "Check if the node is IMEX capable and if the IMEX daemon is ready",
				Action: func(c *cli.Context) error {
					return wrapper(c.Context, check)
				},
			},
		},
	}

	return app
}

// Run invokes the IMEX daemon and manages its lifecycle.
func run(ctx context.Context, cancel context.CancelFunc, flags *Flags) error {
	// Verify that CDI container edits were applied by the container runtime by
	// checking for COMPUTE_DOMAIN_UUID or COMPUTE_DOMAIN_DAEMONSET_UID, one of
	// which is always injected as part of the CDI edits. If both are missing,
	// CDI is likely disabled and the daemon cannot function correctly (e.g. the
	// /imexd mount will be missing).
	if flags.computeDomainUUID == "" && flags.computeDomainDaemonSet == "" {
		return fmt.Errorf("CDI container edits did not apply -- is CDI enabled in your container runtime?")
	}

	common.StartDebugSignalHandlers()

	// Validate feature gate dependencies
	if err := featuregates.ValidateFeatureGates(); err != nil {
		return fmt.Errorf("feature gate validation failed: %w", err)
	}

	// A static IMEX daemon forms its IMEX domain per clique from the
	// cliques of the ComputeDomainDaemonSet, with no ComputeDomain.
	domainUID, domainLabelKey := flags.computeDomainUUID, computeDomainLabelKey
	if flags.computeDomainDaemonSet != "" {
		if !featuregates.Enabled(featuregates.ComputeDomainCliques) {
			return fmt.Errorf("static IMEX daemons require the %s feature gate", featuregates.ComputeDomainCliques)
		}
		domainUID, domainLabelKey = flags.computeDomainDaemonSet, computeDomainDaemonSetLabelKey
	}

	imexConfigOverrides, err := imex.ParseConfigOverrides(flags.imexConfigOverrides)
	if err != nil {
		return fmt.Errorf("invalid imex-config-overrides: %w", err)
	}
	if err := imex.ValidateConfigOverrides(imexConfigOverrides); err != nil {
		return fmt.Errorf("invalid imex-config-overrides: %w", err)
	}

	// Create clientsets for Kubernetes API access
	kubeConfig := &pkgflags.KubeClientConfig{}
	clientsets, err := kubeConfig.NewClientSets()
	if err != nil {
		return fmt.Errorf("failed to create client sets: %w", err)
	}

	// Add compute domain clique label to this pod
	if err := addComputeDomainCliqueLabel(ctx, clientsets, flags); err != nil {
		return fmt.Errorf("failed to add compute domain clique label to pod: %w", err)
	}

	// A node-local domain has no NVML clique, but fabric handles still need a
	// running IMEX service to broker export and import metadata.
	if flags.cliqueID == "" {
		if flags.nodeLocalFabricIPC && flags.computeDomainDaemonSet == "" {
			return runNodeLocalIMEX(ctx, flags, imexConfigOverrides)
		}
		klog.Infof("no cliqueID: skipping controller and IMEX daemon management")
		<-ctx.Done()
		klog.Infof("Exiting")
		return nil
	}

	config := &ControllerConfig{
		httpEndpoint:           flags.httpEndpoint,
		metricsPath:            flags.metricsPath,
		clientsets:             clientsets,
		cliqueID:               flags.cliqueID,
		computeDomainUUID:      domainUID,
		computeDomainName:      flags.computeDomainName,
		computeDomainNamespace: flags.computeDomainNamespace,
		nodeName:               flags.nodeName,
		podIP:                  flags.podIP,
		podUID:                 flags.podUID,
		podName:                flags.podName,
		podNamespace:           flags.podNamespace,
		maxNodesPerIMEXDomain:  flags.maxNodesPerIMEXDomain,
		domainLabelKey:         domainLabelKey,
	}

	// Render and write the IMEX daemon config with the current pod IP
	if err := writeIMEXConfig(flags.podIP, imexConfigOverrides); err != nil {
		return fmt.Errorf("failed to write IMEX daemon config: %w", err)
	}

	// Prepare IMEX daemon process manager (not invoking the process yet).
	var dnsNameManager *DNSNameManager
	if featuregates.Enabled(featuregates.IMEXDaemonsWithDNSNames) {
		// Prepare DNS name manager
		dnsNameManager = NewDNSNameManager(flags.cliqueID, flags.maxNodesPerIMEXDomain, imexDaemonNodesConfigPath, domainUID)

		// Create static nodes config file with DNS names
		if err := dnsNameManager.WriteNodesConfig(); err != nil {
			return fmt.Errorf("failed to create static nodes config: %w", err)
		}
	}

	// Prepare IMEX daemon process manager.
	daemonCommandLine := []string{imexDaemonBinaryName, "-c", imexDaemonConfigPath}
	processManager := NewProcessManager(daemonCommandLine)

	// Prepare controller with CD manager (not invoking the controller yet).
	controller, err := NewController(config)
	if err != nil {
		return fmt.Errorf("error creating controller: %w", err)
	}

	var wg sync.WaitGroup

	// Start controller in goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := controller.Run(ctx); err != nil {
			klog.Errorf("controller failed, initiate shutdown: %s", err)
			cancel()
		}
		klog.Infof("Terminated: controller task")
	}()

	// Start IMEX daemon update loop in goroutine (watches for CD status
	// changes and manages IMEX daemon updates).
	wg.Add(1)
	go func() {
		defer wg.Done()
		if featuregates.Enabled(featuregates.IMEXDaemonsWithDNSNames) {
			// Use new DNS name-based functionality
			if err := IMEXDaemonUpdateLoopWithDNSNames(ctx, controller, processManager, dnsNameManager); err != nil {
				klog.Errorf("IMEXDaemonUpdateLoop failed, initiate shutdown: %s", err)
				cancel()
			}
		} else {
			// Use original IP-based functionality
			if err := IMEXDaemonUpdateLoopWithIPs(ctx, controller, flags.cliqueID, processManager); err != nil {
				klog.Errorf("IMEXDaemonUpdateLoop failed, initiate shutdown: %s", err)
				cancel()
			}
		}
		klog.Infof("Terminated: IMEX daemon update task")
	}()

	// Start child process watchdog in goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Watchdog restarts the IMEX daemon upon unexpected termination, and
		// shuts it down gracefully upon our own shutdown.
		if err := processManager.Watchdog(ctx); err != nil {
			klog.Errorf("watch failed, initiate shutdown: %s", err)
			cancel()
		}
		klog.Infof("Terminated: process manager")
	}()

	// Start IMEX peer status loop in goroutine. It reports in this node's
	// daemon info whether the local IMEX daemon has disabled communication
	// with any peer (e.g. on a driver version mismatch). This is kept out of
	// the readiness probe: the daemon itself is fine, and restarting it or
	// taking it out of service would not resolve such a mismatch.
	wg.Add(1)
	go func() {
		defer wg.Done()
		IMEXPeerStatusLoop(ctx, imexPeerStatusInterval, queryIMEXPeerStatus, controller.UpdatePeerStatus)
		klog.Infof("Terminated: IMEX peer status task")
	}()

	wg.Wait()

	// Let's not yet try to make exit code promises.
	klog.Infof("Exiting")
	return nil
}

func runNodeLocalIMEX(ctx context.Context, flags *Flags, configOverrides map[string]string) error {
	if err := writeIMEXConfig(flags.podIP, configOverrides); err != nil {
		return fmt.Errorf("failed to write node-local IMEX daemon config: %w", err)
	}
	daemons := []*nvapi.ComputeDomainDaemonInfo{{IPAddress: flags.podIP}}
	if err := writeDaemonsConfig("", daemons); err != nil {
		return fmt.Errorf("failed to write node-local IMEX nodes config: %w", err)
	}

	processManager := NewProcessManager([]string{imexDaemonBinaryName, "-c", imexDaemonConfigPath})
	if _, err := processManager.EnsureStarted(); err != nil {
		return fmt.Errorf("failed to start node-local IMEX daemon: %w", err)
	}
	klog.Infof("started node-local IMEX daemon for pod IP %s", flags.podIP)
	return processManager.Watchdog(ctx)
}

// IMEXDaemonUpdateLoopWithIPs reacts to ComputeDomain status changes by updating the
// IMEX daemon nodes config file and (re)starting the IMEX daemon process.
func IMEXDaemonUpdateLoopWithIPs(ctx context.Context, controller *Controller, cliqueID string, pm *ProcessManager) error {
	for {
		klog.V(1).Infof("Wait for updated ComputeDomainDaemonInfo list")
		select {
		case <-ctx.Done():
			klog.Infof("shutdown: stop IMEXDaemonUpdateLoopWithIPs")
			return nil
		case daemons := <-controller.GetDaemonInfoUpdateChan():
			if err := writeDaemonsConfig(cliqueID, daemons); err != nil {
				return fmt.Errorf("failed to update IMEX daemon nodes config: %w", err)
			}

			if cliqueID == "" {
				klog.V(1).Infof("empty cliqueID: do not start IMEX daemon")
				break
			}

			klog.Infof("Got update, (re)start IMEX daemon")
			if err := pm.Restart(); err != nil {
				// This might be a permanent problem, and retrying upon next update
				// might be pointless. Terminate us.
				return fmt.Errorf("error (re)starting IMEX daemon: %w", err)
			}
		}
	}
}

// IMEXDaemonUpdateLoopWithDNSNames reacts to ComputeDomain status changes by
// updating the /etc/hosts file with IP to DNS name mappings. This relies on
// the IMEX daemon to pick up these changes automatically (and quickly) --
// which it seems to do via grpc-based health-checking of individual
// connections. We only restart the IMEX daemon if it crashes (both
// unexpectedly and expectedly).
func IMEXDaemonUpdateLoopWithDNSNames(ctx context.Context, controller *Controller, processManager *ProcessManager, dnsNameManager *DNSNameManager) error {
	for {
		klog.V(1).Infof("Wait for updated ComputeDomainDaemonInfo list")

		select {
		case <-ctx.Done():
			klog.Infof("shutdown: stop IMEXDaemonUpdateLoopWithDNSNames")
			return nil
		case daemons := <-controller.GetDaemonInfoUpdateChan():
			updated, err := dnsNameManager.UpdateDNSNameMappings(daemons)
			if err != nil {
				return fmt.Errorf("failed to update DNS name => IP mappings: %w", err)
			}

			if dnsNameManager.cliqueID == "" {
				klog.V(1).Infof("empty cliqueID: do not start IMEX daemon")
				break
			}

			fresh, err := processManager.EnsureStarted()
			if err != nil {
				return fmt.Errorf("failed to ensure IMEX daemon is started: %w", err)
			}

			dnsNameManager.LogDNSNameMappings()

			// Skip sending SIGUSR1 when the process is fresh (has newly been
			// created) or when this was a noop update. TODO: review skipping
			// this also if the new set of IP addresses only strictly removes
			// addresses compared to the old set (then we don't need to force
			// the daemon to re-resolve & re-connect).
			if !updated || fresh {
				break
			}

			// Actively ask the IMEX daemon to re-read its config and to
			// re-connect to its peers (involving DNS name re-resolution).
			klog.Infof("updated DNS/IP mapping, old process: send SIGUSR1")
			if err := processManager.Signal(syscall.SIGUSR1); err != nil {
				// Only log (ignore this error for now: if the process went away
				// unexpectedly, the process manager will handle that. If any
				// other error resulted in bad signal delivery, we may get away
				// with it).
				klog.Errorf("failed to send SIGUSR1 to child process: %s", err)
			}
		}
	}
}

// check verifies if the node is IMEX capable and if so, checks if the IMEX daemon is ready.
// It returns an error if any step fails.
func check(ctx context.Context, cancel context.CancelFunc, flags *Flags) error {
	if flags.cliqueID == "" && (!flags.nodeLocalFabricIPC || flags.computeDomainDaemonSet != "") {
		fmt.Println("check succeeded (noop, clique ID is empty)")
		return nil
	}

	// -q is documented with "Query the status of the IMEX daemon once and
	// return". This probes if the local IMEX daemon is ready (not the entire
	// domain). Reference:
	// https://docs.nvidia.com/multi-node-nvlink-systems/imex-guide/cmdservice.html
	cmd := exec.CommandContext(ctx, imexCtlBinaryName, "-c", imexDaemonConfigPath, "-q")

	// Spawn child, collect standard streams.
	outerr, err := cmd.CombinedOutput()
	if err != nil {
		klog.V(1).Infof("%s failed (%s), stdout/err: %s", imexCtlBinaryName, err, outerr)
		return fmt.Errorf("IMEX daemon check failed: error running %s: %w", imexCtlBinaryName, err)
	}

	if string(outerr) != "READY\n" {
		return fmt.Errorf("IMEX daemon not ready: %s", string(outerr))
	}

	return nil
}

// writeIMEXConfig renders the config template with the pod IP, applies any
// admin-supplied config overrides (resources.computeDomains.imex.config Helm
// value, threaded through as IMEX_CONFIG_OVERRIDES) on top, and writes the
// result to the final config file.
func writeIMEXConfig(podIP string, configOverrides map[string]string) error {
	configTemplateData := IMEXConfigTemplateData{
		IMEXCmdBindInterfaceIP:    podIP,
		IMEXDaemonNodesConfigPath: imexDaemonNodesConfigPath,
	}

	tmpl, err := template.ParseFiles(imexDaemonConfigTmplPath)
	if err != nil {
		return fmt.Errorf("error parsing template file: %w", err)
	}

	var configFile bytes.Buffer
	if err := tmpl.Execute(&configFile, configTemplateData); err != nil {
		return fmt.Errorf("error executing template: %w", err)
	}

	finalConfig := applyIMEXConfigOverrides(configFile.Bytes(), configOverrides)

	// Ensure the directory exists
	dir := filepath.Dir(imexDaemonConfigPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}

	if err := os.WriteFile(imexDaemonConfigPath, finalConfig, 0644); err != nil {
		return fmt.Errorf("error writing config file %s: %w", imexDaemonConfigPath, err)
	}

	klog.Infof("Rendered IMEX daemon config file with: %v, overrides: %v", configTemplateData, configOverrides)
	return nil
}

// applyIMEXConfigOverrides overrides, or appends, KEY=VALUE settings in a
// rendered nvidia-imex config file's contents.
func applyIMEXConfigOverrides(config []byte, overrides map[string]string) []byte {
	if len(overrides) == 0 {
		return config
	}

	remaining := make(map[string]string, len(overrides))
	for k, v := range overrides {
		remaining[k] = v
	}

	lines := strings.Split(string(config), "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		key, _, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		if value, ok := remaining[key]; ok {
			lines[i] = key + "=" + value
			delete(remaining, key)
		}
	}

	// Anything left in `remaining` didn't match an existing "KEY=" line, so
	// append it as a new setting. Sorted for deterministic output.
	newKeys := make([]string, 0, len(remaining))
	for k := range remaining {
		newKeys = append(newKeys, k)
	}
	sort.Strings(newKeys)
	for _, key := range newKeys {
		lines = append(lines, key+"="+remaining[key])
	}

	return []byte(strings.Join(lines, "\n"))
}

// writeNodesConfig creates a nodesConfig file with IPs for nodes in the same clique.
func writeDaemonsConfig(cliqueID string, daemons []*nvapi.ComputeDomainDaemonInfo) error {
	// Ensure the directory exists
	dir := filepath.Dir(imexDaemonNodesConfigPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}

	// Create or overwrite the nodesConfig file
	f, err := os.Create(imexDaemonNodesConfigPath)
	if err != nil {
		return fmt.Errorf("failed to create nodes config file: %w", err)
	}
	defer f.Close()

	// Write IPs for daemons in the same clique
	//
	// Note(JP): do we need to apply this type of filtering also in the logic
	// that checks if an IMEX daemon restart is required?
	for _, daemon := range daemons {
		if daemon.CliqueID == cliqueID {
			if _, err := fmt.Fprintf(f, "%s\n", daemon.IPAddress); err != nil {
				return fmt.Errorf("failed to write to nodes config file: %w", err)
			}
		}
	}

	if err := logNodesConfig(); err != nil {
		return fmt.Errorf("failed to read nodes config for logging: %w", err)
	}
	return nil
}

// Read and log the contents of the nodes configuration file. Return an error if
// the file cannot be read.
func logNodesConfig() error {
	content, err := os.ReadFile(imexDaemonNodesConfigPath)
	if err != nil {
		return fmt.Errorf("failed to read nodes config: %w", err)
	}
	klog.V(2).Infof("Current %s:\n%s", imexDaemonNodesConfigPath, string(content))
	return nil
}

// addComputeDomainCliqueLabel adds the compute domain clique label to this daemon pod.
func addComputeDomainCliqueLabel(ctx context.Context, clientsets pkgflags.ClientSets, flags *Flags) error {
	patch := map[string]any{
		"metadata": map[string]any{
			"labels": map[string]string{
				computeDomainCliqueLabelKey: flags.cliqueID,
			},
		},
	}

	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("failed to marshal patch: %w", err)
	}

	_, err = clientsets.Core.CoreV1().Pods(flags.podNamespace).Patch(
		ctx,
		flags.podName,
		types.MergePatchType,
		patchBytes,
		metav1.PatchOptions{},
	)
	if err != nil {
		return fmt.Errorf("failed to patch pod: %w", err)
	}

	return nil
}
