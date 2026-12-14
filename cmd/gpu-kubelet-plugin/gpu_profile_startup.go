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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	coreapi "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	coreclientset "k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
	cperrors "k8s.io/kubernetes/pkg/kubelet/checkpointmanager/errors"
	"k8s.io/kubernetes/pkg/kubelet/util/store"
	utilfs "k8s.io/kubernetes/pkg/util/filesystem"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/bootid"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flock"
)

const gpuProfileRecordFile = "gpu-profile.json"

type appliedGPUProfile struct {
	NodeUID types.UID  `json:"nodeUID"`
	Profile gpuProfile `json:"profile"`
}

type gpuProfileSelection struct {
	key     string
	present bool
}

func nodeGPUProfileSelection(node *coreapi.Node, mounted bool) gpuProfileSelection {
	if !mounted {
		return gpuProfileSelection{}
	}
	key, present := node.Labels[gpuProfileLabel]
	return gpuProfileSelection{key: key, present: present}
}

type gpuProfileStartup struct {
	store     store.Store
	pluginDir string
	mounted   bool
	nodeName  string
	record    appliedGPUProfile
	requested gpuProfileSelection
	pending   error
}

func loadGPUProfileAtStartup(ctx context.Context, config *Config, dir string) (*gpuProfileStartup, error) {
	_, mountErr := os.Stat(dir)
	if mountErr != nil && !errors.Is(mountErr, os.ErrNotExist) {
		return nil, fmt.Errorf("check GPU profile mount: %w", mountErr)
	}
	mounted := mountErr == nil

	pluginDir := config.DriverPluginPath()
	var old appliedGPUProfile
	data, err := os.ReadFile(filepath.Join(pluginDir, gpuProfileRecordFile))
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &old); err != nil {
			return nil, fmt.Errorf("decode saved GPU profile: %w", err)
		}
		if old.NodeUID == "" || old.Profile.MIG == "" {
			return nil, fmt.Errorf("saved GPU profile is missing Node UID or MIG mode")
		}
	case errors.Is(err, os.ErrNotExist):
		if !mounted {
			return nil, nil
		}
	default:
		return nil, fmt.Errorf("read saved GPU profile: %w", err)
	}

	fs, err := store.NewFileStore(pluginDir, &utilfs.DefaultFs{})
	if err != nil {
		return nil, fmt.Errorf("open GPU profile store: %w", err)
	}
	if !mounted && old.Profile.Key == "" {
		// Helm can change its settings while profile support is disabled, so
		// this snapshot cannot be trusted on a future opt-in.
		return nil, persistGPUProfile(pluginDir, fs, nil)
	}

	node, err := config.clientsets.Core.CoreV1().Nodes().Get(ctx, config.flags.nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get Node for GPU profile: %w", err)
	}
	if node.UID == "" {
		return nil, fmt.Errorf("node %q has no UID for GPU profile selection", node.Name)
	}
	// A replaced Node cannot reuse the old policy, but it still needs to
	// check for claims before abandoning a previously selected profile.
	hadExplicitProfile := old.Profile.selected()
	if old.NodeUID != node.UID {
		old = appliedGPUProfile{}
	}
	requested := nodeGPUProfileSelection(node, mounted)
	next := helmGPUProfile()
	var pending error
	if requested.present {
		next, pending = readGPUProfile(dir, requested.key)
	}
	// Starting with Helm settings (with or without a previous Helm baseline)
	// is unchanged. Only guard adoption or replacement of a selected profile.
	if pending == nil && (requested.present || hadExplicitProfile) &&
		(old.NodeUID == "" || !sameGPUSettings(old.Profile, next)) {
		pending = checkGPUProfileClaims(ctx, config)
	}
	if pending != nil {
		if old.NodeUID == "" {
			if !requested.present {
				return nil, fmt.Errorf("cannot restore Helm GPU settings without a trusted saved profile: %w", pending)
			}
			return nil, fmt.Errorf("GPU profile %q cannot be applied without a saved baseline: %w; revert the label and restart under unchanged Helm settings", requested.key, pending)
		}
		if err := old.Profile.validate(); err != nil {
			return nil, fmt.Errorf("requested GPU profile is pending (%v), and the saved profile is not authorized: %w", pending, err)
		}
		next = old.Profile
	}
	return &gpuProfileStartup{
		store: fs, pluginDir: pluginDir, mounted: mounted, nodeName: node.Name,
		record: appliedGPUProfile{NodeUID: node.UID, Profile: next}, requested: requested, pending: pending,
	}, nil
}

func sameGPUSettings(a, b gpuProfile) bool {
	// Selection and removal are transitions, even when the settings look
	// alike (for example, unlabeled dynamic mode keeps upstream fallback).
	if a.selected() != b.selected() {
		return false
	}
	a.Key, b.Key = "", ""
	return a == b
}

func checkGPUProfileClaims(ctx context.Context, config *Config) error {
	dir := config.DriverPluginPath()
	manager, err := checkpointmanager.NewCheckpointManager(dir)
	if err != nil {
		return fmt.Errorf("open GPU claim checkpoint: %w", err)
	}
	reader := &DeviceState{config: config, checkpointManager: manager, cplock: flock.NewFlock(filepath.Join(dir, "cp.lock"))}
	checkpoint, err := reader.getCheckpoint(ctx)
	if err != nil && !errors.Is(err, cperrors.ErrCheckpointNotFound) {
		return fmt.Errorf("read GPU claim checkpoint: %w", err)
	}
	if err == nil && len(checkpoint.V2.PreparedClaims) > 0 {
		currentBoot, err := bootid.GetCurrentBootID()
		if err != nil {
			return fmt.Errorf("read node boot ID: %w", err)
		}
		if storedBoot := checkpoint.GetNodeBootID(); storedBoot == "" || storedBoot == currentBoot {
			return fmt.Errorf("GPU claim preparation still exists in the local checkpoint")
		}
	}
	opts := metav1.ListOptions{Limit: 500}
	for {
		page, err := config.clientsets.Resource.ResourceClaims(metav1.NamespaceAll).List(ctx, opts)
		if err != nil {
			return fmt.Errorf("check GPU claim allocations: %w", err)
		}
		for _, claim := range page.Items {
			if claim.Status.Allocation == nil {
				continue
			}
			for _, result := range claim.Status.Allocation.Devices.Results {
				if result.Driver == DriverName && result.Pool == config.flags.nodeName {
					return fmt.Errorf("GPU claim %s/%s is still allocated to this node", claim.Namespace, claim.Name)
				}
			}
		}
		opts.Continue = page.Continue
		if opts.Continue == "" {
			return nil
		}
	}
}

func (s *gpuProfileStartup) activate() error {
	if s.pending != nil {
		return nil
	}
	if !s.mounted && s.record.Profile.Key == "" {
		return persistGPUProfile(s.pluginDir, s.store, nil)
	}
	return persistGPUProfile(s.pluginDir, s.store, &s.record)
}

func persistGPUProfile(dir string, fs store.Store, record *appliedGPUProfile) error {
	parent, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open GPU profile directory: %w", err)
	}
	defer parent.Close()

	if record == nil {
		if err := fs.Delete(gpuProfileRecordFile); err != nil {
			return fmt.Errorf("remove saved GPU profile: %w", err)
		}
	} else {
		data, err := json.Marshal(record)
		if err != nil {
			return fmt.Errorf("encode GPU profile: %w", err)
		}
		if err := fs.Write(gpuProfileRecordFile, data); err != nil {
			return fmt.Errorf("write GPU profile: %w", err)
		}
	}
	// FileStore syncs the temporary file before rename. Sync the parent so
	// the rename or removal is durable before this policy can act on GPUs.
	if err := parent.Sync(); err != nil {
		return fmt.Errorf("sync GPU profile directory: %w", err)
	}
	return nil
}

func (s *gpuProfileStartup) status(request gpuProfileSelection) (string, string) {
	p := s.record.Profile
	switch {
	case s.pending != nil && request == s.requested:
		return "pending", s.pending.Error()
	case request != (gpuProfileSelection{key: p.Key, present: p.Key != ""}):
		return "pending", "label changed; restart required"
	case request.present:
		return "applied", ""
	default:
		return "", ""
	}
}

// Observe only the selector label, never the profile file or claim state.
func (s *gpuProfileStartup) observe(ctx context.Context, client coreclientset.Interface) {
	nodes := client.CoreV1().Nodes()
	var reported struct {
		request gpuProfileSelection
		state   string
	}
	wait.UntilWithContext(ctx, func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		node, err := nodes.Get(ctx, s.nodeName, metav1.GetOptions{})
		if err != nil {
			klog.Warningf("GPU profile status: get Node: %v", err)
			return
		}
		if node.UID != s.record.NodeUID {
			return
		}
		request := nodeGPUProfileSelection(node, s.mounted)
		state, reason := s.status(request)
		if request != reported.request || state != reported.state {
			if state == "pending" {
				p := s.record.Profile
				klog.Infof("GPU profile: %s is pending; still using %s (MIG mode %s, full GPU %t, VFIO %t): %s",
					request.name(), (gpuProfileSelection{key: p.Key, present: p.selected()}).name(),
					p.MIG, p.FullGPU, p.VFIO, reason)
			} else {
				klog.Infof("GPU profile: %s is applied", request.name())
			}
			reported.request, reported.state = request, state
		}
		current, present := node.Labels[gpuProfileStateLabel]
		if current == state && present == (state != "") {
			return
		}
		var label *string
		if state != "" {
			label = &state
		}
		patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
			"resourceVersion": node.ResourceVersion,
			"labels":          map[string]*string{gpuProfileStateLabel: label},
		}})
		if err == nil {
			_, err = nodes.Patch(ctx, s.nodeName, types.MergePatchType, patch, metav1.PatchOptions{})
		}
		if err != nil {
			klog.Warningf("GPU profile status: patch Node: %v", err)
		}
	}, 30*time.Second)
}

func (s gpuProfileSelection) name() string {
	if !s.present {
		return "Helm settings"
	}
	return fmt.Sprintf("%q", s.key)
}
