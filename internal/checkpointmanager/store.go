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

// Package checkpointmanager stores node-local kubelet plugin checkpoints.
package checkpointmanager

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	cperrors "sigs.k8s.io/dra-driver-nvidia-gpu/internal/checkpointmanager/errors"
)

const (
	checkpointDirMode  os.FileMode = 0o755
	checkpointFileMode os.FileMode = 0o600

	rootPath             = "."
	hiddenFilePrefix     = "."
	tempCheckpointPrefix = hiddenFilePrefix + "checkpoint-"

	createDirectoryErrorFormat = "create checkpoint directory: %w"
	openDirectoryErrorFormat   = "open checkpoint directory: %w"
)

// Checkpoint defines how a plugin encodes and verifies its persisted state.
type Checkpoint interface {
	// MarshalCheckpoint returns the data and checksum to persist.
	MarshalCheckpoint() ([]byte, error)
	// UnmarshalCheckpoint decodes the persisted data.
	UnmarshalCheckpoint([]byte) error
	// VerifyChecksum verifies the decoded checkpoint.
	VerifyChecksum() error
}

// CheckpointManager manages checkpoint files by name in a single directory.
type CheckpointManager interface {
	// CreateCheckpoint atomically replaces the checkpoint. A
	// [cperrors.CheckpointReplacedError] means the new file is visible despite the error.
	CreateCheckpoint(string, Checkpoint) error
	// GetCheckpoint decodes and verifies the checkpoint before returning success.
	GetCheckpoint(string, Checkpoint) error
	// ListCheckpoints returns the names of non-hidden directory entries.
	ListCheckpoints() ([]string, error)
}

type store struct {
	dir string
	mu  sync.Mutex
}

// NewCheckpointManager returns a store for dir, creating the directory if needed.
func NewCheckpointManager(dir string) (CheckpointManager, error) {
	if err := os.MkdirAll(dir, checkpointDirMode); err != nil {
		return nil, fmt.Errorf(createDirectoryErrorFormat, err)
	}
	return &store{dir: dir}, nil
}

func (s *store) CreateCheckpoint(key string, cp Checkpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := validateKey(key); err != nil {
		return err
	}
	data, err := cp.MarshalCheckpoint()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, checkpointDirMode); err != nil {
		return fmt.Errorf(createDirectoryErrorFormat, err)
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return fmt.Errorf(openDirectoryErrorFormat, err)
	}
	defer root.Close()
	return writeCheckpoint(root, key, data)
}

func (s *store) GetCheckpoint(key string, cp Checkpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := ReadCheckpointFile(s.dir, key)
	if err != nil {
		return fmt.Errorf("read checkpoint: %w", err)
	}
	if err := cp.UnmarshalCheckpoint(data); err != nil {
		return err
	}
	return cp.VerifyChecksum()
}

func (s *store) ListCheckpoints() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return nil, fmt.Errorf(openDirectoryErrorFormat, err)
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), rootPath)
	if err != nil {
		return nil, fmt.Errorf("list checkpoints: %w", err)
	}
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), hiddenFilePrefix) {
			keys = append(keys, entry.Name())
		}
	}
	return keys, nil
}

// ReadCheckpointFile returns the raw bytes without decoding or verifying them.
// Reads are scoped to the checkpoint directory.
func ReadCheckpointFile(dir, key string) ([]byte, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf(openDirectoryErrorFormat, err)
	}
	defer root.Close()
	return root.ReadFile(key)
}

// validateKey accepts only non-hidden basenames.
func validateKey(key string) error {
	if !filepath.IsLocal(key) || filepath.Base(key) != key || strings.HasPrefix(key, hiddenFilePrefix) {
		return fmt.Errorf("invalid checkpoint key %q", key)
	}
	return nil
}

// writeCheckpoint syncs the contents before replacing the file, then syncs the
// directory to make the replacement durable.
func writeCheckpoint(root *os.Root, key string, data []byte) (retErr error) {
	dir, err := root.Open(rootPath)
	if err != nil {
		return fmt.Errorf(openDirectoryErrorFormat, err)
	}
	renamed := false
	defer func() {
		if err := dir.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close checkpoint directory: %w", err))
		}
		if renamed && retErr != nil {
			retErr = &cperrors.CheckpointReplacedError{Err: retErr}
		}
	}()

	// Root has no CreateTemp method. O_EXCL reserves the random name without
	// opening an existing file or following an existing symbolic link.
	tempName := tempCheckpointPrefix + rand.Text()
	file, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, checkpointFileMode)
	if err != nil {
		return fmt.Errorf("create temporary checkpoint: %w", err)
	}
	defer func() {
		if renamed {
			return
		}
		if err := root.Remove(tempName); err != nil && !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, fmt.Errorf("remove temporary checkpoint: %w", err))
		}
	}()

	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("persist temporary checkpoint: %w", err)
	}
	if err := root.Rename(tempName, key); err != nil {
		return fmt.Errorf("replace checkpoint: %w", err)
	}
	renamed = true

	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync checkpoint directory after replacement: %w", err)
	}
	return nil
}
