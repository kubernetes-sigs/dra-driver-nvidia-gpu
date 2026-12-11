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
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
	draclient "k8s.io/dynamic-resource-allocation/client"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
)

func TestCleanupRetriesCDIDeletionBeforeMarkingClaimAborted(t *testing.T) {
	const claimUID = "claim-uid"
	state := testCheckpointDeviceState(checkpointWithClaims(map[string]PreparedClaim{
		claimUID: {
			CheckpointState: ClaimCheckpointStatePrepareStarted,
			Status:          resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{}},
			Name:            "claim",
			Namespace:       "default",
		},
	}))

	cdiDir := t.TempDir()
	cache, err := cdiapi.NewCache(cdiapi.WithSpecDirs(cdiDir), cdiapi.WithAutoRefresh(false))
	require.NoError(t, err)
	state.cdi = &CDIHandler{cache: cache, vendor: cdiVendor, claimClass: cdiClaimClass}
	specName := cdiapi.GenerateTransientSpecName(cdiVendor, cdiClaimClass, claimUID)
	specPath := filepath.Join(cdiDir, specName+".yaml")
	// A non-empty directory at the spec path makes deletion fail even as root.
	const testDirMode = 0o700
	require.NoError(t, os.Mkdir(specPath, testDirMode))
	blocker, err := os.CreateTemp(specPath, "blocker-*")
	require.NoError(t, err)
	require.NoError(t, blocker.Close())

	manager := NewCheckpointCleanupManager(state, draclient.New(kubefake.NewSimpleClientset()))
	var unprepareErr error
	manager.unprepfunc = func(ctx context.Context, claimRef kubeletplugin.NamespacedObject) (bool, error) {
		unprepareErr = state.Unprepare(ctx, claimRef)
		return unprepareErr == nil, unprepareErr
	}
	manager.expiredEntryCleanupFn = func(_ context.Context, now time.Time, ttl time.Duration) (int, error) {
		return state.deleteExpiredPrepareAbortedClaimsFromCheckpoint(now, ttl)
	}

	manager.cleanup(t.Context())
	checkpoint := requireFakeCheckpointManager(t, state)
	require.ErrorContains(t, unprepareErr, "unable to delete CDI spec file")
	require.Equal(t, ClaimCheckpointStatePrepareStarted, checkpoint.checkpoint.V3.PreparedClaims[claimUID].CheckpointState)
	require.FileExists(t, blocker.Name())

	require.NoError(t, os.Remove(blocker.Name()))
	manager.cleanup(t.Context())
	require.NoError(t, unprepareErr)
	require.Equal(t, ClaimCheckpointStatePrepareAborted, checkpoint.checkpoint.V3.PreparedClaims[claimUID].CheckpointState)
	_, err = os.Stat(specPath)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestCleanupDeletesExpiredPrepareAbortedEntries(t *testing.T) {
	now := time.Now()
	oldAbortedAt := metav1.NewTime(now.Add(-PrepareAbortedClaimEntryTTL - time.Second))
	freshAbortedAt := metav1.NewTime(now.Add(-PrepareAbortedClaimEntryTTL / 2))
	state := testCheckpointDeviceState(checkpointWithClaims(map[string]PreparedClaim{
		"old-aborted": {
			CheckpointState: ClaimCheckpointStatePrepareAborted,
			AbortedAt:       &oldAbortedAt,
		},
		"fresh-aborted": {
			CheckpointState: ClaimCheckpointStatePrepareAborted,
			AbortedAt:       &freshAbortedAt,
		},
	}))

	manager := NewCheckpointCleanupManager(state, (*draclient.Client)(nil))
	expiredCleanupCalled := false
	manager.expiredEntryCleanupFn = func(ctx context.Context, now time.Time, ttl time.Duration) (int, error) {
		expiredCleanupCalled = true
		assert.Equal(t, PrepareAbortedClaimEntryTTL, ttl)
		return state.deleteExpiredPrepareAbortedClaimsFromCheckpoint(now, ttl)
	}

	manager.cleanup(context.Background())

	require.True(t, expiredCleanupCalled)
	stored := requireFakeCheckpointManager(t, state).checkpoint.V3.PreparedClaims
	assert.NotContains(t, stored, "old-aborted")
	assert.Contains(t, stored, "fresh-aborted")
}
