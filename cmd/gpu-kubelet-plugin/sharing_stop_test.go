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

package main

import (
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
)

// newStoppableMpsControlDaemon returns a daemon whose Deployment and directories exist.
func newStoppableMpsControlDaemon(t *testing.T, smi fakeSMI) (*MpsControlDaemon, *k8sfake.Clientset) {
	t.Helper()

	cfg := &Config{flags: &Flags{nodeName: "node-a", namespace: "dra-driver", kubeletPluginsDirectoryPath: t.TempDir()}}
	manager := NewMpsManager(cfg, &deviceLib{nvidiaSMIPath: smi.path, driverLibraryPath: smi.libPath}, "/", "")
	daemon := manager.NewMpsControlDaemon("claim-uid", AllocatableDevices{"gpu-0": &AllocatableDevice{Gpu: &GpuInfo{UUID: "GPU-0000"}}})
	for _, dir := range []string{daemon.pipeDir, daemon.shmDir, daemon.logDir} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}

	client := k8sfake.NewClientset(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: daemon.name, Namespace: daemon.namespace}})
	cfg.clientsets.Core = client
	return daemon, client
}

func TestMpsControlDaemonStopKeepsStateUntilDeploymentIsGone(t *testing.T) {
	t.Run("fails until the deployment is gone", func(t *testing.T) {
		t.Setenv("LD_PRELOAD", "")
		smi := newFakeSMI(t, 0)
		daemon, client := newStoppableMpsControlDaemon(t, smi)
		// A foreground delete keeps the Deployment while its pod terminates.
		terminating := true
		client.PrependReactor("delete", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
			return terminating, nil, nil
		})

		require.ErrorContains(t, daemon.Stop(t.Context()), "to be deleted")
		require.Empty(t, smi.invocations(t))
		require.DirExists(t, daemon.shmDir)

		terminating = false
		require.NoError(t, daemon.Stop(t.Context()))
		require.Equal(t, []string{smi.libPath + "|-i GPU-0000 -c DEFAULT"}, smi.invocations(t))
		require.NoDirExists(t, daemon.rootDir)

		require.NoError(t, daemon.Stop(t.Context()))
		require.Len(t, smi.invocations(t), 1)
	})

	t.Run("keeps the local state when the deployment cannot be read", func(t *testing.T) {
		t.Setenv("LD_PRELOAD", "")
		smi := newFakeSMI(t, 0)
		daemon, client := newStoppableMpsControlDaemon(t, smi)
		client.PrependReactor("get", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("connection refused")
		})

		require.ErrorContains(t, daemon.Stop(t.Context()), "connection refused")
		require.Empty(t, smi.invocations(t))
		require.DirExists(t, daemon.shmDir)
	})
}

func TestUnprepareAsksEveryMpsControlDaemonToStop(t *testing.T) {
	setVfioTestFeatureGate(t, featuregates.MPSSupport, true)
	t.Setenv("LD_PRELOAD", "")
	smi := newFakeSMI(t, 0)
	cfg := &Config{flags: &Flags{nodeName: "node-a", namespace: "dra-driver", kubeletPluginsDirectoryPath: t.TempDir()}}
	lib := &deviceLib{nvidiaSMIPath: smi.path, driverLibraryPath: smi.libPath}
	state := &DeviceState{config: cfg, nvdevlib: lib, mpsManager: NewMpsManager(cfg, lib, "/", "")}

	// A claim with two MPS configs on full GPUs has two groups, each with its own daemon.
	groups := PreparedDevices{
		&PreparedDeviceGroup{Devices: PreparedDeviceList{newPreparedGpu("gpu-0", "GPU-0000")}, ConfigState: DeviceConfigState{TimeSliceApplied: ptr.To(false)}},
		&PreparedDeviceGroup{Devices: PreparedDeviceList{newPreparedGpu("gpu-1", "GPU-0001")}, ConfigState: DeviceConfigState{TimeSliceApplied: ptr.To(false)}},
	}
	var names []string
	var deployments []runtime.Object
	for _, group := range groups {
		daemon := state.mpsManager.NewMpsControlDaemon("claim-uid", group)
		require.NoError(t, os.MkdirAll(daemon.shmDir, 0o755))
		names = append(names, daemon.name)
		deployments = append(deployments, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: daemon.name, Namespace: daemon.namespace}})
	}
	client := k8sfake.NewClientset(deployments...)
	cfg.clientsets.Core = client
	terminating := true
	client.PrependReactor("delete", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return terminating, nil, nil
	})
	claimRef := kubeletplugin.NamespacedObject{UID: "claim-uid"}
	claim := &PreparedClaim{PreparedDevices: groups}

	_, err := state.unprepareDevices(t.Context(), claimRef, claim, &Checkpoint{})
	require.ErrorContains(t, err, "to be deleted")
	var deleted []string
	for _, action := range client.Actions() {
		if del, ok := action.(k8stesting.DeleteAction); ok {
			deleted = append(deleted, del.GetName())
		}
	}
	require.ElementsMatch(t, names, deleted, "both daemons get the delete in the first call")

	terminating = false
	_, err = state.unprepareDevices(t.Context(), claimRef, claim, &Checkpoint{})
	require.NoError(t, err)
	require.Equal(t, []string{
		smi.libPath + "|-i GPU-0000 -c DEFAULT",
		smi.libPath + "|-i GPU-0001 -c DEFAULT",
	}, smi.invocations(t))
}
