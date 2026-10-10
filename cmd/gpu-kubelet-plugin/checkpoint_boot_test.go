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

	"github.com/stretchr/testify/require"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager/checksum"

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
