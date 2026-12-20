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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager/checksum"
	"k8s.io/mount-utils"

	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/featuregates"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flags"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flock"
)

func TestCheckpointBootIDBeforeRecoveryValidation(t *testing.T) {
	const currentBootID = "current-boot"
	tests := map[string]struct {
		payload     string
		corrupt     bool
		wantError   bool
		wantDiscard bool
	}{
		"previous boot unknown state":       {payload: `{"nodeBootID":"previous-boot","preparedClaims":{"uid":{"checkpointState":"FutureState"}}}`, wantDiscard: true},
		"previous boot unknown device":      {payload: `{"nodeBootID":"previous-boot","preparedClaims":{"uid":{"checkpointState":"PrepareCompleted","preparedDevices":[{"devices":[{"futureDevice":{"device":{"DeviceName":"device"}}}]}]}}}`, wantDiscard: true},
		"previous boot incompatible claims": {payload: `{"nodeBootID":"previous-boot","preparedClaims":"future representation"}`, wantDiscard: true},
		"same boot unknown state":           {payload: `{"nodeBootID":"current-boot","preparedClaims":{"uid":{"checkpointState":"FutureState"}}}`, wantError: true},
		"same boot unknown device":          {payload: `{"nodeBootID":"current-boot","preparedClaims":{"uid":{"checkpointState":"PrepareCompleted","preparedDevices":[{"devices":[{"futureDevice":{"device":{"DeviceName":"device"}}}]}]}}}`, wantError: true},
		"missing boot ID unknown state":     {payload: `{"preparedClaims":{"uid":{"checkpointState":"FutureState"}}}`, wantError: true},
		"empty boot ID unknown state":       {payload: `{"nodeBootID":"","preparedClaims":{"uid":{"checkpointState":"FutureState"}}}`, wantError: true},
		"invalid boot ID":                   {payload: `{"nodeBootID":123}`, wantError: true},
		"previous boot corrupt checksum":    {payload: `{"nodeBootID":"previous-boot"}`, corrupt: true, wantError: true},
		"previous boot invalid JSON":        {payload: `{"nodeBootID":"previous-boot",`, wantError: true},
		"non-object payload":                {payload: `null`, wantError: true},
		"same boot valid claims":            {payload: `{"nodeBootID":"current-boot","preparedClaims":{"uid":{"checkpointState":"PrepareCompleted"}}}`},
		"missing boot ID valid claims":      {payload: `{"preparedClaims":{"uid":{"checkpointState":"PrepareCompleted"}}}`},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			config := &Config{flags: &Flags{kubeletPluginsDirectoryPath: root}}
			dir := config.DriverPluginPath()
			require.NoError(t, os.MkdirAll(dir, 0755))
			manager, err := checkpointmanager.NewCheckpointManager(dir)
			require.NoError(t, err)
			state := &DeviceState{config: config, checkpointManager: manager}
			state.deviceCpLock = flock.NewFlock(filepath.Join(dir, "cp.lock"))

			v3 := CheckpointV3{Data: tc.payload, Checksum: checksum.New([]byte(tc.payload))}
			if tc.corrupt {
				v3.Data += " "
			}
			// Keep valid downgrade projections to ensure invalid V3 never falls back.
			data, err := (&Checkpoint{V3: checkpointTestState()}).MarshalCheckpoint()
			require.NoError(t, err)
			var envelope map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &envelope))
			envelope["v3"], err = json.Marshal(v3)
			require.NoError(t, err)
			data, err = json.Marshal(envelope)
			require.NoError(t, err)
			path := filepath.Join(dir, DriverPluginCheckpointFileBasename)
			require.NoError(t, os.WriteFile(path, data, 0600))

			cp, err := state.getDeviceCheckpointForBoot(context.Background(), currentBootID)
			if tc.wantError {
				require.Error(t, err)
				require.Nil(t, cp)
				if tc.corrupt {
					require.ErrorIs(t, err, errV3Checksum)
				}
			} else {
				require.NoError(t, err)
				if tc.wantDiscard {
					require.Equal(t, "previous-boot", cp.GetNodeBootID())
					require.Empty(t, cp.V3.PreparedClaims)
					// Ordinary reads must still reject the unsupported recovery state.
					_, err := state.getDeviceCheckpoint(context.Background())
					require.Error(t, err)
				} else {
					require.Contains(t, cp.V3.PreparedClaims, "uid")
				}
			}
			saved, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, data, saved, "reading must not rewrite the saved checkpoint")

			if tc.wantDiscard {
				// Startup follows a boot mismatch by writing a fresh checkpoint.
				fresh := &Checkpoint{V3: &CheckpointV3{NodeBootID: currentBootID}}
				require.NoError(t, state.createDeviceCheckpoint(context.Background(), fresh))
				cp, err := state.getDeviceCheckpoint(context.Background())
				require.NoError(t, err)
				require.Equal(t, currentBootID, cp.GetNodeBootID())
				require.Empty(t, cp.V3.PreparedClaims)
			}
		})
	}
}

func TestStartupCheckpointLegacy(t *testing.T) {
	for _, version := range []string{"v1", "v2"} {
		t.Run(version, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", "checkpoint-"+version+".json"))
			require.NoError(t, err)
			var original Checkpoint
			require.NoError(t, original.UnmarshalCheckpoint(data))
			require.NoError(t, original.VerifyChecksum())
			expected, err := original.ToLatestVersion()
			require.NoError(t, err)

			currentBootID := expected.GetNodeBootID()
			if currentBootID == "" {
				currentBootID = "current-boot"
			}
			cp := &startupCheckpoint{currentBootID: currentBootID}
			require.NoError(t, cp.UnmarshalCheckpoint(data))
			require.NoError(t, cp.VerifyChecksum())
			actual, err := cp.ToLatestVersion()
			require.NoError(t, err)
			require.Equal(t, expected, actual)
		})
	}
}

func TestReconcileDeviceCheckpointCleansUpNodeMpsDeploymentsOnReboot(t *testing.T) {
	const (
		namespace     = "nvidia-dra-driver-gpu"
		nodeName      = "node-1"
		otherNodeName = "node-2"
		currentBootID = "current-boot"
	)

	makeDeployment := func(name, targetNode string) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						NodeName: targetNode,
					},
				},
			},
		}
	}

	setup := func(t *testing.T, storedBootID string) (*DeviceState, *fake.Clientset, string) {
		t.Helper()
		root := t.TempDir()
		clientset := fake.NewSimpleClientset(
			makeDeployment("mps-control-daemon-claim-a", nodeName),
			makeDeployment("mps-control-daemon-claim-b", otherNodeName),
			makeDeployment("unrelated-deployment", nodeName),
		)
		config := &Config{
			flags: &Flags{
				namespace:                   namespace,
				nodeName:                    nodeName,
				kubeletPluginsDirectoryPath: root,
			},
			clientsets: flags.ClientSets{
				Core: clientset,
			},
		}
		dir := config.DriverPluginPath()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, MpsControlFilesDirName, "claim-a", "shm"), 0755))
		manager, err := checkpointmanager.NewCheckpointManager(dir)
		require.NoError(t, err)
		state := &DeviceState{
			config:            config,
			checkpointManager: manager,
			localIPCManager:   NewLocalIPCManager(dir, mount.NewFakeMounter(nil)),
			deviceCpLock:      flock.NewFlock(filepath.Join(dir, "cp.lock")),
		}
		require.NoError(t, state.createDeviceCheckpoint(context.Background(), &Checkpoint{
			V3: &CheckpointV3{NodeBootID: storedBootID},
		}))
		return state, clientset, dir
	}

	t.Run("cleans up node MPS deployments and mps directory on reboot", func(t *testing.T) {
		setVfioTestFeatureGate(t, featuregates.MPSSupport, true)
		ctx := context.Background()
		state, clientset, dir := setup(t, "previous-boot")

		cp, err := state.reconcileDeviceCheckpoint(ctx, []string{DriverPluginCheckpointFileBasename}, currentBootID)
		require.NoError(t, err)
		require.Equal(t, currentBootID, cp.GetNodeBootID())

		_, err = clientset.AppsV1().Deployments(namespace).Get(ctx, "mps-control-daemon-claim-a", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "expected node MPS deployment to be deleted, got err=%v", err)

		_, err = clientset.AppsV1().Deployments(namespace).Get(ctx, "mps-control-daemon-claim-b", metav1.GetOptions{})
		require.NoError(t, err, "expected other-node MPS deployment to remain")

		_, err = clientset.AppsV1().Deployments(namespace).Get(ctx, "unrelated-deployment", metav1.GetOptions{})
		require.NoError(t, err, "expected unrelated deployment on same node to remain")

		_, err = os.Stat(filepath.Join(dir, MpsControlFilesDirName))
		require.True(t, os.IsNotExist(err), "expected stale mps directory to be removed, got err=%v", err)
	})

	t.Run("preserves node MPS deployments when boot ID is unchanged", func(t *testing.T) {
		ctx := context.Background()
		state, clientset, dir := setup(t, currentBootID)

		cp, err := state.reconcileDeviceCheckpoint(ctx, []string{DriverPluginCheckpointFileBasename}, currentBootID)
		require.NoError(t, err)
		require.Equal(t, currentBootID, cp.GetNodeBootID())

		_, err = clientset.AppsV1().Deployments(namespace).Get(ctx, "mps-control-daemon-claim-a", metav1.GetOptions{})
		require.NoError(t, err, "expected same-boot MPS deployment to remain")

		_, err = os.Stat(filepath.Join(dir, MpsControlFilesDirName, "claim-a", "shm"))
		require.NoError(t, err, "expected same-boot mps directory to remain")
	})

	t.Run("starts after reboot when MPSSupport is off", func(t *testing.T) {
		setVfioTestFeatureGate(t, featuregates.MPSSupport, false)
		state, clientset, _ := setup(t, "previous-boot")
		// Without MPSSupport the chart grants no access to Deployments.
		clientset.PrependReactor("list", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(appsv1.Resource("deployments"), "", nil)
		})

		for range 2 {
			cp, err := state.reconcileDeviceCheckpoint(context.Background(), []string{DriverPluginCheckpointFileBasename}, currentBootID)
			require.NoError(t, err)
			require.Equal(t, currentBootID, cp.GetNodeBootID())
		}
	})

	t.Run("waits for a deployment that is still being deleted", func(t *testing.T) {
		setVfioTestFeatureGate(t, featuregates.MPSSupport, true)
		state, clientset, dir := setup(t, "previous-boot")
		gets := 0
		clientset.PrependReactor("get", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
			gets++
			if gets <= 3 {
				return true, makeDeployment("mps-control-daemon-claim-a", nodeName), nil
			}
			return false, nil, nil
		})

		_, err := state.reconcileDeviceCheckpoint(context.Background(), []string{DriverPluginCheckpointFileBasename}, currentBootID)
		require.NoError(t, err)
		require.Greater(t, gets, 3)
		_, err = os.Stat(filepath.Join(dir, MpsControlFilesDirName))
		require.True(t, os.IsNotExist(err), "expected stale mps directory to be removed, got err=%v", err)
	})

	t.Run("keeps the old boot ID when the deployment is not gone in time", func(t *testing.T) {
		setVfioTestFeatureGate(t, featuregates.MPSSupport, true)
		state, clientset, dir := setup(t, "previous-boot")
		clientset.PrependReactor("get", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, makeDeployment("mps-control-daemon-claim-a", nodeName), nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()

		_, err := state.reconcileDeviceCheckpoint(ctx, []string{DriverPluginCheckpointFileBasename}, currentBootID)
		require.Error(t, err)
		// The next start must run the cleanup again.
		cp, err := state.getDeviceCheckpointForBoot(context.Background(), currentBootID)
		require.NoError(t, err)
		require.Equal(t, "previous-boot", cp.GetNodeBootID())
		_, err = os.Stat(filepath.Join(dir, MpsControlFilesDirName))
		require.NoError(t, err, "expected mps directory to remain until the deployment is gone")
	})
}
