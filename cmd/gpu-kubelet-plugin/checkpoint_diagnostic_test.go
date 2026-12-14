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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/klog/v2"

	"sigs.k8s.io/dra-driver-nvidia-gpu/internal/checkpointmanager"
	cperrors "sigs.k8s.io/dra-driver-nvidia-gpu/internal/checkpointmanager/errors"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flock"
)

func TestCheckpointChecksumDiagnostics(t *testing.T) {
	saved := klog.CaptureState()
	t.Cleanup(saved.Restore)
	var logs bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&logs)

	root := t.TempDir()
	config := &Config{flags: &Flags{kubeletPluginsDirectoryPath: root}}
	dir := config.DriverPluginPath()
	require.NoError(t, os.MkdirAll(dir, 0755))
	manager, err := checkpointmanager.NewCheckpointManager(dir)
	require.NoError(t, err)
	state := &DeviceState{config: config, checkpointManager: manager}
	state.cplock = flock.NewFlock(filepath.Join(dir, "cp.lock"))

	v3, err := (&Checkpoint{V3: checkpointTestState()}).MarshalCheckpoint()
	require.NoError(t, err)
	var envelope map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(v3, &envelope))
	var wire CheckpointV3
	require.NoError(t, json.Unmarshal(envelope["v3"], &wire))
	wire.Data += " "
	envelope["v3"], err = json.Marshal(wire)
	require.NoError(t, err)
	v3, err = json.Marshal(envelope)
	require.NoError(t, err)

	legacy, err := os.ReadFile(filepath.Join("testdata", "checkpoint-v1.json"))
	require.NoError(t, err)
	envelope = nil
	require.NoError(t, json.Unmarshal(legacy, &envelope))
	envelope["checksum"] = json.RawMessage("0")
	legacy, err = json.Marshal(envelope)
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		data []byte
		v3   bool
	}{{"v3", v3, true}, {"legacy", legacy, false}} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			require.NoError(t, os.WriteFile(filepath.Join(dir, DriverPluginCheckpointFileBasename), tc.data, 0600))
			cp, err := state.getCheckpoint(context.Background())
			require.Nil(t, cp)
			require.ErrorIs(t, err, cperrors.ErrCorruptCheckpoint)
			klog.Flush()
			if tc.v3 {
				require.ErrorIs(t, err, errV3Checksum)
				require.Contains(t, logs.String(), "verify v3 payload")
				require.NotContains(t, logs.String(), "unified diff")
			} else {
				require.NotErrorIs(t, err, errV3Checksum)
				require.Contains(t, logs.String(), "unified diff")
			}
		})
	}
}
