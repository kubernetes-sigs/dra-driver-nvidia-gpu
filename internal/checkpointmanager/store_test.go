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

package checkpointmanager

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	cperrors "sigs.k8s.io/dra-driver-nvidia-gpu/internal/checkpointmanager/errors"
)

const testCheckpointKey = "checkpoint.json"

type testCheckpoint struct {
	data      []byte
	decodeErr error
	verifyErr error
}

func (cp *testCheckpoint) MarshalCheckpoint() ([]byte, error) {
	return cp.data, nil
}

func (cp *testCheckpoint) UnmarshalCheckpoint(data []byte) error {
	cp.data = data
	return cp.decodeErr
}

func (cp *testCheckpoint) VerifyChecksum() error {
	return cp.verifyErr
}

func TestStoreWriteRetry(t *testing.T) {
	const (
		firstContents     = "first"
		secondContents    = "second"
		abandonedTempName = tempCheckpointPrefix + "abandoned"
	)
	dir := t.TempDir()
	store, err := NewCheckpointManager(dir)
	require.NoError(t, err)

	path := filepath.Join(dir, testCheckpointKey)
	require.NoError(t, os.Mkdir(path, checkpointDirMode))
	require.ErrorContains(t, store.CreateCheckpoint(testCheckpointKey, &testCheckpoint{data: []byte(firstContents)}), "replace checkpoint")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "failed rename should clean up its temporary file")
	require.True(t, entries[0].IsDir(), "failed rename should preserve the destination")
	require.NoError(t, os.Remove(path))

	require.NoError(t, store.CreateCheckpoint(testCheckpointKey, &testCheckpoint{data: []byte(firstContents)}))
	require.NoError(t, store.CreateCheckpoint(testCheckpointKey, &testCheckpoint{data: []byte(secondContents)}))
	require.NoError(t, os.WriteFile(filepath.Join(dir, abandonedTempName), nil, checkpointFileMode))

	reopened, err := NewCheckpointManager(dir)
	require.NoError(t, err)
	keys, err := reopened.ListCheckpoints()
	require.NoError(t, err)
	require.Equal(t, []string{testCheckpointKey}, keys)
	var recovered testCheckpoint
	require.NoError(t, reopened.GetCheckpoint(testCheckpointKey, &recovered))
	require.Equal(t, secondContents, string(recovered.data))
}

func TestStoreReadErrors(t *testing.T) {
	store, err := NewCheckpointManager(t.TempDir())
	require.NoError(t, err)
	require.ErrorIs(t, store.GetCheckpoint(testCheckpointKey, &testCheckpoint{}), os.ErrNotExist)

	require.NoError(t, store.CreateCheckpoint(testCheckpointKey, &testCheckpoint{data: []byte("data")}))
	require.ErrorIs(t, store.GetCheckpoint(testCheckpointKey, &testCheckpoint{verifyErr: cperrors.ErrCorruptCheckpoint}), cperrors.ErrCorruptCheckpoint)
	decodeErr := errors.New("invalid checkpoint")
	require.ErrorIs(t, store.GetCheckpoint(testCheckpointKey, &testCheckpoint{decodeErr: decodeErr, verifyErr: cperrors.ErrCorruptCheckpoint}), decodeErr)
}

func TestStoreConfinesCheckpointAccess(t *testing.T) {
	const (
		outsideFilename         = "outside.json"
		outsideContents         = "outside"
		checkpointContents      = "new"
		checkpointDirectoryName = "checkpoints"
		parentPath              = ".."
	)
	parent := t.TempDir()
	dir := filepath.Join(parent, checkpointDirectoryName)
	store, err := NewCheckpointManager(dir)
	require.NoError(t, err)

	outside := filepath.Join(parent, outsideFilename)
	require.NoError(t, os.WriteFile(outside, []byte(outsideContents), checkpointFileMode))
	outsideKey := filepath.Join(parentPath, outsideFilename)
	require.NoError(t, os.Symlink(outsideKey, filepath.Join(dir, testCheckpointKey)))

	require.Error(t, store.GetCheckpoint(testCheckpointKey, &testCheckpoint{}))
	_, err = ReadCheckpointFile(dir, testCheckpointKey)
	require.Error(t, err, "diagnostics must also keep reads inside the checkpoint directory")
	require.Error(t, store.CreateCheckpoint(outsideKey, &testCheckpoint{data: []byte(checkpointContents)}))
	require.NoError(t, store.CreateCheckpoint(testCheckpointKey, &testCheckpoint{data: []byte(checkpointContents)}))

	var recovered testCheckpoint
	require.NoError(t, store.GetCheckpoint(testCheckpointKey, &recovered))
	require.Equal(t, checkpointContents, string(recovered.data))
	data, err := os.ReadFile(outside)
	require.NoError(t, err)
	require.Equal(t, outsideContents, string(data))
}
