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

// Package errors defines the errors returned by the checkpoint store and codec.
package errors

import "errors"

// ErrCorruptCheckpoint indicates that a checkpoint's checksum did not match.
var ErrCorruptCheckpoint = errors.New("checkpoint is corrupted")

// CheckpointReplacedError reports a write failure after the new checkpoint
// replaced the old file. The new contents are visible to subsequent reads.
type CheckpointReplacedError struct {
	Err error
}

// Error returns the underlying write failure's message.
func (err *CheckpointReplacedError) Error() string { return err.Err.Error() }

// Unwrap returns the underlying write failure for errors.Is and errors.As.
func (err *CheckpointReplacedError) Unwrap() error { return err.Err }
