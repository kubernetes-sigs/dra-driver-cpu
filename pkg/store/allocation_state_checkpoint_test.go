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

package store

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/checkpoint"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/cpuinfo"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/cpuset"
)

type failingCheckpointManager struct {
	err error
}

func (m failingCheckpointManager) Save(checkpoint.Checkpoint) error {
	return m.err
}

func (m failingCheckpointManager) Load(checkpoint.Checkpoint) error {
	return m.err
}

func (m failingCheckpointManager) GetPath() string {
	return ""
}

func (m failingCheckpointManager) GetBootID() string {
	return "67318ffa-61f1-4450-8e1d-2a8e6688c683" // random valid UUIDv4. No special meaning.
}

func (m failingCheckpointManager) Recorder() checkpoint.Recorder {
	return checkpoint.NoopRecorder()
}

type recordingCheckpointManager struct {
	checkpoint.Manager
	createAttempts int
	failingMgr     checkpoint.Manager
}

func newRecordingCheckpointManager(t *testing.T) *recordingCheckpointManager {
	t.Helper()
	manager, err := checkpoint.NewManager(testr.New(t), t.TempDir(), "allocation_state")
	require.NoError(t, err)
	return &recordingCheckpointManager{Manager: manager}
}

func (m *recordingCheckpointManager) Save(cp checkpoint.Checkpoint) error {
	m.createAttempts++
	if m.failingMgr != nil {
		return m.failingMgr.Save(cp)
	}
	return m.Manager.Save(cp)
}

func readAllocationCheckpoint(t *testing.T, manager checkpoint.Manager) AllocationStateCheckpoint {
	t.Helper()
	cp := &AllocationStateCheckpoint{}
	require.NoError(t, manager.Load(cp))
	return *cp
}

func fullClaimRequest(cpus ...int) map[string]cpuset.CPUSet {
	return map[string]cpuset.CPUSet{
		"": cpuset.New(cpus...),
	}
}

func TestAllocationStateReserveKeepsStateWhenCheckpointWriteFails(t *testing.T) {
	logger := testr.New(t)
	storage := newRecordingCheckpointManager(t)
	allCPUs := cpuset.New(0, 1, 2, 3)
	store := newTestAllocationState(t, logger, allCPUs, cpuset.New())

	// add a sentinel which pre-exists and is not mutated by the binding under tests, so we check no unrelated overwrites
	require.NoError(t, store.Reserve(logger, storage, ClaimIdentifier{UID: "sentinel"}, fullClaimRequest(3), false))
	checkpointBefore := readAllocationCheckpoint(t, storage)
	createAttemptsBefore := storage.createAttempts
	allocStateBefore := store.Clone()

	manager := failingCheckpointManager{
		err: errors.New("checkpoint write failed"),
	}

	storage.failingMgr = manager
	err := store.Reserve(logger, storage, ClaimIdentifier{UID: "claim"}, fullClaimRequest(0), false)
	require.ErrorContains(t, err, "checkpoint write failed")
	require.ErrorIs(t, err, manager.err)

	require.Equal(t, createAttemptsBefore+1, storage.createAttempts)
	require.Equal(t, checkpointBefore, readAllocationCheckpoint(t, storage))
	require.Equal(t, allocStateBefore.Snapshot(), store.Snapshot())
	_, ok := store.GetResourceClaimAllocation("claim")
	require.False(t, ok)
}

func TestAllocationStateBindKeepsStateWhenCheckpointWriteFails(t *testing.T) {
	logger := testr.New(t)
	storage := newRecordingCheckpointManager(t)
	allCPUs := cpuset.New(0, 1, 2, 3)
	store := newTestAllocationState(t, logger, allCPUs, cpuset.New())

	require.NoError(t, store.Reserve(logger, storage, ClaimIdentifier{UID: "claim"}, fullClaimRequest(0), false))
	require.NoError(t, store.Reserve(logger, storage, ClaimIdentifier{UID: "second"}, fullClaimRequest(1), false))

	// add a sentinel which pre-exists and is not mutated by the binding under tests, so we check no unrelated overwrites
	require.NoError(t, store.Reserve(logger, storage, ClaimIdentifier{UID: "sentinel"}, fullClaimRequest(3), false))
	_, err := store.Bind(logger, storage, "other-pod", "other-app", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "sentinel"}: cpuset.New(3)})
	require.NoError(t, err)
	checkpointBefore := readAllocationCheckpoint(t, storage)
	createAttemptsBefore := storage.createAttempts
	allocStateBefore := store.Clone()

	manager := failingCheckpointManager{
		err: errors.New("checkpoint write failed"),
	}

	storage.failingMgr = manager
	// prefer to exercise multiple claims in a single bind, as it's the most complex scenario
	// because it could expose partial binding claims. Claims should always be bound in all-or-nothing fashion.
	updated, err := store.Bind(logger, storage, "pod", "container", map[ClaimRequest]cpuset.CPUSet{
		{ClaimUID: "claim"}:  cpuset.New(0),
		{ClaimUID: "second"}: cpuset.New(1),
	})
	require.Empty(t, updated)
	require.ErrorContains(t, err, "checkpoint write failed")
	require.ErrorIs(t, err, manager.err)

	require.Equal(t, createAttemptsBefore+1, storage.createAttempts)
	require.Equal(t, checkpointBefore, readAllocationCheckpoint(t, storage))
	require.Equal(t, allocStateBefore.resourceClaimAllocations, store.resourceClaimAllocations)
	require.False(t, store.IsOwner("pod", "container", ClaimRequest{ClaimUID: "claim"}))
	require.False(t, store.IsOwner("pod", "container", ClaimRequest{ClaimUID: "second"}))
	require.True(t, store.IsOwner("other-pod", "other-app", ClaimRequest{ClaimUID: "sentinel"}))
}

func TestAllocationStateUnbindKeepsStateWhenCheckpointWriteFails(t *testing.T) {
	logger := testr.New(t)
	storage := newRecordingCheckpointManager(t)
	allCPUs := cpuset.New(0, 1, 2, 3)
	store := newTestAllocationState(t, logger, allCPUs, cpuset.New())

	require.NoError(t, store.Reserve(logger, storage, ClaimIdentifier{UID: "claim"}, fullClaimRequest(0), false))
	_, err := store.Bind(logger, storage, "pod", "container", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "claim"}: cpuset.New(0)})
	require.NoError(t, err)
	checkpointBefore := readAllocationCheckpoint(t, storage)
	createAttemptsBefore := storage.createAttempts
	allocStateBefore := store.Clone()

	writeErr := errors.New("checkpoint write failed")
	storage.failingMgr = failingCheckpointManager{
		err: writeErr,
	}

	err = store.Unbind(logger, storage, "pod", "container", ClaimRequest{ClaimUID: "claim"})
	require.ErrorContains(t, err, "checkpoint write failed")
	require.ErrorIs(t, err, writeErr)

	require.Equal(t, createAttemptsBefore+1, storage.createAttempts)
	require.Equal(t, checkpointBefore, readAllocationCheckpoint(t, storage))
	require.Equal(t, allocStateBefore.resourceClaimAllocations, store.resourceClaimAllocations)
	require.True(t, store.IsOwner("pod", "container", ClaimRequest{ClaimUID: "claim"}))
}

func TestAllocationStateUnbindBatchKeepsStateWhenCheckpointWriteFails(t *testing.T) {
	logger := testr.New(t)
	storage := newRecordingCheckpointManager(t)
	state := newTestAllocationState(t, logger, cpuset.New(0, 1, 2, 3), cpuset.New())

	// add a sentinel which pre-exists and is not mutated by the unbinding being exercised, so we check no unrelated overwrites
	require.NoError(t, state.Reserve(logger, storage, ClaimIdentifier{UID: "sentinel"}, fullClaimRequest(3), false))
	_, err := state.Bind(logger, storage, "other-pod", "other-app", map[ClaimRequest]cpuset.CPUSet{
		{ClaimUID: "sentinel"}: cpuset.New(3),
	})
	require.NoError(t, err)

	require.NoError(t, state.Reserve(logger, storage, ClaimIdentifier{UID: "first"}, fullClaimRequest(0), false))
	require.NoError(t, state.Reserve(logger, storage, ClaimIdentifier{UID: "second"}, fullClaimRequest(1), false))
	_, err = state.Bind(logger, storage, "pod", "container", map[ClaimRequest]cpuset.CPUSet{
		{ClaimUID: "first"}:  cpuset.New(0),
		{ClaimUID: "second"}: cpuset.New(1),
	})
	require.NoError(t, err)
	wantClaims := map[string]claimAllocationCheckpoint{
		"first": {
			OwnerPod: "pod",
			CPUs:     "0",
			Requests: map[string]requestAllocationCheckpoint{
				"": {
					CPUs:       "0",
					Containers: []string{"container"},
				},
			},
		},
		"second": {
			OwnerPod: "pod",
			CPUs:     "1",
			Requests: map[string]requestAllocationCheckpoint{
				"": {
					CPUs:       "1",
					Containers: []string{"container"},
				},
			},
		},
		"sentinel": {
			OwnerPod: "other-pod",
			CPUs:     "3",
			Requests: map[string]requestAllocationCheckpoint{
				"": {
					CPUs:       "3",
					Containers: []string{"other-app"},
				},
			},
		},
	}
	checkpointBefore := readAllocationCheckpoint(t, storage)
	require.Equal(t, wantClaims, checkpointBefore.Payload.ClaimInfo)
	writes := storage.createAttempts

	writeErr := errors.New("checkpoint write failed")
	storage.failingMgr = failingCheckpointManager{
		err: writeErr,
	}

	err = state.Unbind(logger, storage, "pod", "container", ClaimRequest{ClaimUID: "first"}, ClaimRequest{ClaimUID: "second"})
	require.ErrorIs(t, err, writeErr)
	// one attempt
	require.Equal(t, writes+1, storage.createAttempts)
	// but no changes
	require.Equal(t, checkpointBefore, readAllocationCheckpoint(t, storage))

	// check no changes, in detail
	cpus, ok := state.GetResourceClaimAllocation("first")
	require.True(t, ok)
	require.Equal(t, "0", cpus.String())
	require.True(t, state.IsOwner("pod", "container", ClaimRequest{ClaimUID: "first"}))

	cpus, ok = state.GetResourceClaimAllocation("second")
	require.True(t, ok)
	require.Equal(t, "1", cpus.String())
	require.True(t, state.IsOwner("pod", "container", ClaimRequest{ClaimUID: "second"}))

	cpus, ok = state.GetResourceClaimAllocation("sentinel")
	require.True(t, ok)
	require.Equal(t, "3", cpus.String())
	require.True(t, state.IsOwner("other-pod", "other-app", ClaimRequest{ClaimUID: "sentinel"}))

	require.Equal(t, "0-1,3", state.GetPreparedCPUs().String())
	require.Equal(t, "2", state.GetSharedCPUs().String())
	require.Equal(t, AllocationSnapshot{AllocatedCPUs: 3, AvailableCPUs: 1, ActiveResourceClaims: 3}, state.Snapshot())
}

func TestAllocationStateUnbindBatch(t *testing.T) {
	logger := testr.New(t)
	storage := newRecordingCheckpointManager(t)
	state := newTestAllocationState(t, logger, cpuset.New(0, 1, 2, 3), cpuset.New())
	allocations := map[types.UID]cpuset.CPUSet{
		"claim":    cpuset.New(0),
		"claim2":   cpuset.New(1),
		"vacant":   cpuset.New(2),
		"sentinel": cpuset.New(3),
	}
	for uid, cpus := range allocations {
		require.NoError(t, state.Reserve(logger, storage, ClaimIdentifier{UID: uid}, fullClaimRequest(cpus.UnsortedList()...), false))
	}
	_, err := state.Bind(logger, storage, "pod", "container", map[ClaimRequest]cpuset.CPUSet{
		{ClaimUID: "claim"}:    cpuset.New(0),
		{ClaimUID: "claim2"}:   cpuset.New(1),
		{ClaimUID: "sentinel"}: cpuset.New(3),
	})
	require.NoError(t, err)
	writes := storage.createAttempts

	// note: "claim" repeated, "vacant" never bound, intentionally, "missing" never registered
	require.NoError(t, state.Unbind(logger, storage, "pod", "container",
		ClaimRequest{ClaimUID: "claim"}, ClaimRequest{ClaimUID: "claim2"}, ClaimRequest{ClaimUID: "claim"}, ClaimRequest{ClaimUID: "missing"}, ClaimRequest{ClaimUID: "vacant"}))

	require.Equal(t, writes+1, storage.createAttempts)
	require.Equal(t, map[string]claimAllocationCheckpoint{
		// successfully unbound, duplicated entry ignored
		"claim": {
			CPUs: "0",
			Requests: map[string]requestAllocationCheckpoint{
				"": {
					CPUs:       "0",
					Containers: []string{},
				},
			},
		},
		// successfully unbound
		"claim2": {
			CPUs: "1",
			Requests: map[string]requestAllocationCheckpoint{
				"": {
					CPUs:       "1",
					Containers: []string{},
				},
			},
		},
		// never bound
		"vacant": {
			CPUs: "2",
			Requests: map[string]requestAllocationCheckpoint{
				"": {
					CPUs:       "2",
					Containers: []string{},
				},
			},
		},
		// still bound
		"sentinel": {
			OwnerPod: "pod",
			CPUs:     "3",
			Requests: map[string]requestAllocationCheckpoint{
				"": {
					CPUs:       "3",
					Containers: []string{"container"},
				},
			},
		},
	}, readAllocationCheckpoint(t, storage).Payload.ClaimInfo)

	for uid, want := range allocations {
		cpus, ok := state.GetResourceClaimAllocation(uid)
		require.True(t, ok)
		require.True(t, want.Equals(cpus))
		require.Equal(t, uid == "sentinel", state.IsOwner("pod", "container", ClaimRequest{ClaimUID: uid}))
	}
	require.Equal(t, "0-3", state.GetPreparedCPUs().String())
	require.Empty(t, state.GetSharedCPUs().String())
}

func TestAllocationStateReleaseKeepsStateWhenCheckpointWriteFails(t *testing.T) {
	logger := testr.New(t)
	storage := newRecordingCheckpointManager(t)
	allCPUs := cpuset.New(0, 1, 2, 3)
	store := newTestAllocationState(t, logger, allCPUs, cpuset.New())

	require.NoError(t, store.Reserve(logger, storage, ClaimIdentifier{UID: "claim"}, fullClaimRequest(0), false))
	checkpointBefore := readAllocationCheckpoint(t, storage)
	createAttemptsBefore := storage.createAttempts
	allocStateBefore := store.Clone()

	writeErr := errors.New("checkpoint write failed")
	storage.failingMgr = failingCheckpointManager{
		err: writeErr,
	}

	err := store.Release(logger, storage, "claim")
	require.ErrorIs(t, err, writeErr)

	require.Equal(t, createAttemptsBefore+1, storage.createAttempts)
	require.Equal(t, checkpointBefore, readAllocationCheckpoint(t, storage))
	require.Equal(t, allocStateBefore.Snapshot(), store.Snapshot())
	_, ok := store.GetResourceClaimAllocation("claim")
	require.True(t, ok)
}

func TestAllocationStateReleaseKeepsStateWhenCheckpointWriteFailsAfterBindUnbindPair(t *testing.T) {
	logger := testr.New(t)
	storage := newRecordingCheckpointManager(t)
	allCPUs := cpuset.New(0, 1, 2, 3)
	store := newTestAllocationState(t, logger, allCPUs, cpuset.New())

	require.NoError(t, store.Reserve(logger, storage, ClaimIdentifier{UID: "claim"}, fullClaimRequest(0), false))
	updatedClaims, err := store.Bind(logger, storage, "pod", "container", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "claim"}: cpuset.New(0)})
	require.NoError(t, err)
	require.Equal(t, []ClaimRequest{{ClaimUID: "claim"}}, updatedClaims)
	require.True(t, store.IsOwner("pod", "container", ClaimRequest{ClaimUID: "claim"}))
	require.Equal(t, map[string]claimAllocationCheckpoint{
		"claim": {
			OwnerPod: "pod",
			CPUs:     "0",
			Requests: map[string]requestAllocationCheckpoint{
				"": {
					CPUs:       "0",
					Containers: []string{"container"},
				},
			},
		},
	}, readAllocationCheckpoint(t, storage).Payload.ClaimInfo)

	require.NoError(t, store.Unbind(logger, storage, "pod", "container", updatedClaims...))
	require.False(t, store.IsOwner("pod", "container", ClaimRequest{ClaimUID: "claim"}))
	require.Equal(t, map[string]claimAllocationCheckpoint{
		"claim": {
			CPUs: "0",
			Requests: map[string]requestAllocationCheckpoint{
				"": {
					CPUs:       "0",
					Containers: []string{},
				},
			},
		},
	}, readAllocationCheckpoint(t, storage).Payload.ClaimInfo)

	// reserve + bind + unbind = 3
	require.Equal(t, 3, storage.createAttempts)
	checkpointBefore := readAllocationCheckpoint(t, storage)
	createAttemptsBefore := storage.createAttempts
	allocStateBefore := store.Clone()

	writeErr := errors.New("checkpoint write failed")
	storage.failingMgr = failingCheckpointManager{
		err: writeErr,
	}

	err = store.Release(logger, storage, "claim")
	require.ErrorIs(t, err, writeErr)

	require.Equal(t, createAttemptsBefore+1, storage.createAttempts)
	require.Equal(t, checkpointBefore, readAllocationCheckpoint(t, storage))
	require.Equal(t, allocStateBefore.Snapshot(), store.Snapshot())
	cpus, ok := store.GetResourceClaimAllocation("claim")
	require.True(t, ok)
	require.Equal(t, "0", cpus.String())
	require.False(t, store.IsOwner("pod", "container", ClaimRequest{ClaimUID: "claim"}))
	require.Equal(t, "1-3", store.GetSharedCPUs().String())
}

func TestAllocationStateRepeatedMutationsAreNoOpaAndDoNotWriteCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(logr.Logger, *AllocationState, checkpoint.Manager) error
	}{
		{
			name: "reserve existing",
			mutate: func(l logr.Logger, s *AllocationState, m checkpoint.Manager) error {
				return s.Reserve(l, m, ClaimIdentifier{UID: "vacant"}, fullClaimRequest(0), false)
			},
		},
		{
			name: "bind existing owner",
			mutate: func(l logr.Logger, s *AllocationState, m checkpoint.Manager) error {
				updated, err := s.Bind(l, m, "pod", "app", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "owned"}: cpuset.New(1)})
				if len(updated) != 0 {
					return fmt.Errorf("no-op Bind returned newly owned claims: %v", updated)
				}
				return err
			},
		},
		{
			name: "release missing",
			mutate: func(l logr.Logger, s *AllocationState, m checkpoint.Manager) error {
				return s.Release(l, m, "missing")
			},
		},
		{
			name: "unbind no arguments",
			mutate: func(l logr.Logger, s *AllocationState, m checkpoint.Manager) error {
				return s.Unbind(l, m, "pod", "app")
			},
		},
		{
			name: "unbind missing",
			mutate: func(l logr.Logger, s *AllocationState, m checkpoint.Manager) error {
				return s.Unbind(l, m, "pod", "app", ClaimRequest{ClaimUID: "missing"})
			},
		},
		{
			name: "unbind vacant",
			mutate: func(l logr.Logger, s *AllocationState, m checkpoint.Manager) error {
				return s.Unbind(l, m, "pod", "app", ClaimRequest{ClaimUID: "vacant"})
			},
		},
		{
			name: "unbind wrong owner",
			mutate: func(l logr.Logger, s *AllocationState, m checkpoint.Manager) error {
				return s.Unbind(l, m, "other-pod", "other-app", ClaimRequest{ClaimUID: "owned"})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := testr.New(t)
			manager := newRecordingCheckpointManager(t)
			state := newTestAllocationState(t, logger, cpuset.New(0, 1, 2, 3), cpuset.New())
			require.NoError(t, state.Reserve(logger, manager, ClaimIdentifier{UID: "vacant"}, fullClaimRequest(0), false))
			require.NoError(t, state.Reserve(logger, manager, ClaimIdentifier{UID: "owned"}, fullClaimRequest(1), false))
			_, err := state.Bind(logger, manager, "pod", "app", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "owned"}: cpuset.New(1)})
			require.NoError(t, err)

			before := readAllocationCheckpoint(t, manager)
			createAttemptsBefore := manager.createAttempts

			require.NoError(t, tc.mutate(logger, state, manager))
			require.Equal(t, createAttemptsBefore, manager.createAttempts)
			require.Equal(t, before, readAllocationCheckpoint(t, manager))
			require.True(t, state.IsOwner("pod", "app", ClaimRequest{ClaimUID: "owned"}))
			require.False(t, state.IsOwner("pod", "app", ClaimRequest{ClaimUID: "vacant"}))
			require.Equal(t, "0-1", state.GetPreparedCPUs().String())
			require.Equal(t, "2-3", state.GetSharedCPUs().String())
			require.Equal(t, 2, state.Snapshot().ActiveResourceClaims)
			cpus, found := state.GetResourceClaimAllocation("vacant")
			require.True(t, found)
			require.Equal(t, "0", cpus.String())

			cpus, found = state.GetResourceClaimAllocation("owned")
			require.True(t, found)
			require.Equal(t, "1", cpus.String())
		})
	}
}

func TestAllocationStateDetectsAndFailsWithNilManager(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(logr.Logger, *AllocationState) error
	}{
		{
			name: "load",
			mutate: func(l logr.Logger, s *AllocationState) error {
				_, err := s.LoadState(l, nil)
				return err
			},
		},
		{
			name: "reserve",
			mutate: func(l logr.Logger, s *AllocationState) error {
				return s.Reserve(l, nil, ClaimIdentifier{UID: "new"}, fullClaimRequest(2), false)
			},
		},
		{
			name: "bind",
			mutate: func(l logr.Logger, s *AllocationState) error {
				_, err := s.Bind(l, nil, "pod", "app", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "vacant"}: cpuset.New(0)})
				return err
			},
		},
		{
			name: "unbind",
			mutate: func(l logr.Logger, s *AllocationState) error {
				return s.Unbind(l, nil, "pod", "app", ClaimRequest{ClaimUID: "owned"})
			},
		},
		{
			name: "release",
			mutate: func(l logr.Logger, s *AllocationState) error {
				return s.Release(l, nil, "owned")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := testr.New(t)
			manager := newRecordingCheckpointManager(t)
			state := newTestAllocationState(t, logger, cpuset.New(0, 1, 2, 3), cpuset.New())
			require.NoError(t, state.Reserve(logger, manager, ClaimIdentifier{UID: "vacant"}, fullClaimRequest(0), false))
			require.NoError(t, state.Reserve(logger, manager, ClaimIdentifier{UID: "owned"}, fullClaimRequest(1), false))
			_, err := state.Bind(logger, manager, "pod", "app", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "owned"}: cpuset.New(1)})
			require.NoError(t, err)
			checkpointBefore := readAllocationCheckpoint(t, manager)
			createAttemptsBefore := manager.createAttempts

			require.ErrorIs(t, tc.mutate(logger, state), ErrNilCheckpointManager)

			require.Equal(t, createAttemptsBefore, manager.createAttempts)
			require.Equal(t, checkpointBefore, readAllocationCheckpoint(t, manager))
			require.True(t, state.IsOwner("pod", "app", ClaimRequest{ClaimUID: "owned"}))
			require.False(t, state.IsOwner("pod", "app", ClaimRequest{ClaimUID: "vacant"}))
			require.Equal(t, "0-1", state.GetPreparedCPUs().String())
			require.Equal(t, "2-3", state.GetSharedCPUs().String())
			require.Equal(t, AllocationSnapshot{AllocatedCPUs: 2, AvailableCPUs: 2, ActiveResourceClaims: 2}, state.Snapshot())
			cpus, found := state.GetResourceClaimAllocation("vacant")
			require.True(t, found)
			require.Equal(t, "0", cpus.String())

			cpus, found = state.GetResourceClaimAllocation("owned")
			require.True(t, found)
			require.Equal(t, "1", cpus.String())
		})
	}
}

func TestAllocationStatePersistsReserveAndRelease(t *testing.T) {
	logger := testr.New(t)
	storage := newRecordingCheckpointManager(t)
	state := newTestAllocationState(t, logger, cpuset.New(0, 1, 2, 3), cpuset.New())
	// add a sentinel with an owner unrelated to the exercised and which is preserved until the final release empties the checkpoint
	require.NoError(t, state.Reserve(logger, storage, ClaimIdentifier{UID: "sentinel"}, fullClaimRequest(3), false))
	_, err := state.Bind(logger, storage, "other-pod", "other-app", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "sentinel"}: cpuset.New(3)})
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		reserve  bool
		bind     bool
		uid      types.UID
		want     map[string]claimAllocationCheckpoint
		prepared string
		shared   string
	}{
		{
			name:    "reserve preserves unrelated owner",
			reserve: true,
			uid:     "claim",
			want: map[string]claimAllocationCheckpoint{
				"claim": {
					CPUs: "0-1",
					Requests: map[string]requestAllocationCheckpoint{
						"": {
							CPUs:       "0-1",
							Containers: []string{},
						},
					},
				},
				"sentinel": {
					OwnerPod: "other-pod",
					CPUs:     "3",
					Requests: map[string]requestAllocationCheckpoint{
						"": {
							CPUs:       "3",
							Containers: []string{"other-app"},
						},
					},
				},
			},
			prepared: "0-1,3",
			shared:   "2",
		},
		{
			name: "release preserves unrelated owner",
			bind: true,
			uid:  "claim",
			want: map[string]claimAllocationCheckpoint{
				"sentinel": {
					OwnerPod: "other-pod",
					CPUs:     "3",
					Requests: map[string]requestAllocationCheckpoint{
						"": {
							CPUs:       "3",
							Containers: []string{"other-app"},
						},
					},
				},
			},
			prepared: "3",
			shared:   "0-2",
		},
		{
			name:     "release final owned claim",
			uid:      "sentinel",
			want:     map[string]claimAllocationCheckpoint{},
			prepared: "",
			shared:   "0-3",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.bind {
				_, err := state.Bind(logger, storage, "pod", "app", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "claim"}: cpuset.New(0, 1)})
				require.NoError(t, err)
			}
			writes := storage.createAttempts
			if tc.reserve {
				require.NoError(t, state.Reserve(logger, storage, ClaimIdentifier{UID: tc.uid}, fullClaimRequest(0, 1), false))
			} else {
				require.NoError(t, state.Release(logger, storage, tc.uid))
				_, ok := state.GetResourceClaimAllocation(tc.uid)
				require.False(t, ok)
				require.False(t, state.IsOwner("other-pod", "other-app", ClaimRequest{ClaimUID: tc.uid}))
				require.False(t, state.IsOwner("pod", "app", ClaimRequest{ClaimUID: tc.uid}))
			}
			require.Equal(t, writes+1, storage.createAttempts)
			require.Equal(t, tc.want, readAllocationCheckpoint(t, storage).Payload.ClaimInfo)
			for uid, want := range tc.want {
				cpus, ok := state.GetResourceClaimAllocation(types.UID(uid))
				require.True(t, ok)
				require.Equal(t, want.CPUs, cpus.String())
			}
			require.Equal(t, tc.prepared, state.GetPreparedCPUs().String())
			require.Equal(t, tc.shared, state.GetSharedCPUs().String())
			require.Equal(t, len(tc.want), state.Snapshot().ActiveResourceClaims)
			require.Equal(t, tc.uid != "sentinel", state.IsOwner("other-pod", "other-app", ClaimRequest{ClaimUID: "sentinel"}))
		})
	}
}

func TestAllocationStateRejectedReserveDoesNotWriteCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name      string
		claim     ClaimIdentifier
		cpus      cpuset.CPUSet
		wantError string
	}{
		{
			name:      "overlaps another claim",
			claim:     ClaimIdentifier{UID: "claim"},
			wantError: "overlapping CPU assignment",
			cpus:      cpuset.New(0, 1),
		},
		{
			name:      "overlaps reserved CPU",
			claim:     ClaimIdentifier{UID: "claim"},
			wantError: "overlapping CPU assignment",
			cpus:      cpuset.New(3),
		},
		{
			name:      "CPU outside topology",
			claim:     ClaimIdentifier{UID: "claim"},
			wantError: "overlapping CPU assignment",
			cpus:      cpuset.New(4),
		},
		{
			name:      "empty claim UID",
			claim:     ClaimIdentifier{},
			cpus:      cpuset.New(1, 2),
			wantError: "missing claim UID",
		},
		{
			name:      "empty cpuset",
			claim:     ClaimIdentifier{UID: "claim"},
			cpus:      cpuset.New(),
			wantError: "has no CPUs",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := testr.New(t)
			storage := newRecordingCheckpointManager(t)
			state := newTestAllocationState(t, logger, cpuset.New(0, 1, 2, 3), cpuset.New(3))
			// add a sentinel which pre-exists and is not mutated by the binding under tests, so we check no unrelated overwrites
			require.NoError(t, state.Reserve(logger, storage, ClaimIdentifier{UID: "sentinel"}, fullClaimRequest(0), false))
			_, err := state.Bind(logger, storage, "pod", "app", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "sentinel"}: cpuset.New(0)})
			require.NoError(t, err)

			before := readAllocationCheckpoint(t, storage)
			writes := storage.createAttempts

			require.ErrorContains(t, state.Reserve(logger, storage, tc.claim, fullClaimRequest(tc.cpus.UnsortedList()...), false), tc.wantError)
			require.Equal(t, writes, storage.createAttempts)
			require.Equal(t, before, readAllocationCheckpoint(t, storage))

			_, ok := state.GetResourceClaimAllocation("claim")
			require.False(t, ok)

			cpus, ok := state.GetResourceClaimAllocation("sentinel")
			require.True(t, ok)
			require.Equal(t, "0", cpus.String())
			require.True(t, state.IsOwner("pod", "app", ClaimRequest{ClaimUID: "sentinel"}))
			require.Equal(t, "0", state.GetPreparedCPUs().String())
			require.Equal(t, "1-2", state.GetSharedCPUs().String())
			require.Equal(t, AllocationSnapshot{AllocatedCPUs: 1, AvailableCPUs: 2, ReservedCPUs: 1, ActiveResourceClaims: 1}, state.Snapshot())
		})
	}
}

func TestAllocationStateLoadStateDoesNotPartiallyApply(t *testing.T) {
	for _, tc := range []struct {
		name             string
		sentinel         *claimAllocationCheckpoint
		injectedClaimUID string
		injectedCPUs     string
		wantError        string
	}{
		{
			name:             "empty state, malformed record",
			injectedClaimUID: "claim-b",
			injectedCPUs:     "invalid", // will cause parsing error
			wantError:        "restoring claim \"claim-b\"",
		},
		{
			name: "populated state, malformed record",
			sentinel: &claimAllocationCheckpoint{
				Claim: namespacedNameCheckpoint{
					Namespace: "original-ns",
					Name:      "sentinel",
				},
				OwnerPod: "original-pod",
				CPUs:     "3",
				Requests: map[string]requestAllocationCheckpoint{
					"": {
						CPUs:       "3",
						Containers: []string{"original-app"},
					},
				},
			},
			injectedClaimUID: "claim-b",
			injectedCPUs:     "invalid", // will cause parsing error
			wantError:        "restoring claim \"claim-b\"",
		},
		{
			name:             "empty state, overlapping records",
			injectedClaimUID: "claim-b",
			injectedCPUs:     "1-2", // cpu 1 overlaps
			wantError:        "overlap with already prepared CPUs",
		},
		{
			name: "populated state, overlapping records",
			sentinel: &claimAllocationCheckpoint{
				Claim: namespacedNameCheckpoint{
					Namespace: "original-ns",
					Name:      "sentinel",
				},
				OwnerPod: "original-pod",
				CPUs:     "3",
				Requests: map[string]requestAllocationCheckpoint{
					"": {
						CPUs:       "3",
						Containers: []string{"original-app"},
					},
				},
			},
			injectedClaimUID: "claim-b",
			injectedCPUs:     "1-2", // cpu 1 overlaps
			wantError:        "overlap with already prepared CPUs",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := testr.New(t)
			storage := newRecordingCheckpointManager(t)
			allCPUs := cpuset.New(0, 1, 2, 3, 4, 5, 6, 7)
			reservedCPUs := cpuset.New(4)
			source := newTestAllocationState(t, logger, allCPUs, reservedCPUs)
			claim := ClaimIdentifier{
				UID: "claim-a",
				Claim: types.NamespacedName{
					Namespace: "ns",
					Name:      "claim-a",
				},
			}
			require.NoError(t, source.Reserve(logger, storage, claim, fullClaimRequest(0, 1), false))
			_, err := source.Bind(logger, storage, "pod-a", "app", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "claim-a"}: cpuset.New(0, 1)})
			require.NoError(t, err)

			data := readAllocationCheckpoint(t, storage)
			data.Payload.ClaimInfo[tc.injectedClaimUID] = claimAllocationCheckpoint{
				Claim: namespacedNameCheckpoint{
					Namespace: "injected-ns",
					Name:      tc.injectedClaimUID,
				},
				OwnerPod: "other-pod",
				CPUs:     tc.injectedCPUs,
				Requests: map[string]requestAllocationCheckpoint{
					"": {
						CPUs:       tc.injectedCPUs,
						Containers: []string{"other-app"},
					},
				},
			}
			require.NoError(t, storage.Save(&data))
			checkpointBefore := readAllocationCheckpoint(t, storage)
			createAttemptsBefore := storage.createAttempts
			path := storage.GetPath()
			fileBefore, err := os.ReadFile(path)
			require.NoError(t, err)

			target := newTestAllocationState(t, logger, allCPUs, reservedCPUs)
			wantSnapshot := AllocationSnapshot{
				AvailableCPUs: 7,
				ReservedCPUs:  1,
			}
			wantPrepared := ""
			wantShared := "0-3,5-7"
			if tc.sentinel != nil {
				cpus, err := cpuset.Parse(tc.sentinel.CPUs)
				require.NoError(t, err)
				sentinel := ClaimIdentifier{
					UID: "sentinel",
					Claim: types.NamespacedName{
						Namespace: tc.sentinel.Claim.Namespace,
						Name:      tc.sentinel.Claim.Name,
					},
				}
				require.NoError(t, target.Reserve(logger, noop, sentinel, fullClaimRequest(cpus.UnsortedList()...), false))
				_, err = target.Bind(logger, noop, types.UID(tc.sentinel.OwnerPod), tc.sentinel.Requests[""].Containers[0], map[ClaimRequest]cpuset.CPUSet{{ClaimUID: sentinel.UID}: cpus})
				require.NoError(t, err)
				wantSnapshot = AllocationSnapshot{
					AllocatedCPUs:        1,
					AvailableCPUs:        6,
					ReservedCPUs:         1,
					ActiveResourceClaims: 1,
				}
				wantPrepared = "3"
				wantShared = "0-2,5-7"
			}

			_, err = target.LoadState(logger, storage)
			require.ErrorContains(t, err, tc.wantError)
			require.Equal(t, wantSnapshot, target.Snapshot())
			require.Equal(t, wantPrepared, target.GetPreparedCPUs().String())
			require.Equal(t, wantShared, target.GetSharedCPUs().String())
			require.Equal(t, "4", target.GetReservedCPUs().String())
			_, found := target.GetResourceClaimAllocation("claim-a")
			require.False(t, found)
			_, found = target.GetResourceClaimAllocation("claim-b")
			require.False(t, found)
			cpus, found := target.GetResourceClaimAllocation("sentinel")
			require.Equal(t, tc.sentinel != nil, found)
			if tc.sentinel != nil {
				require.Equal(t, "3", cpus.String())
				require.True(t, target.IsOwner("original-pod", "original-app", ClaimRequest{ClaimUID: "sentinel"}))
				require.False(t, target.IsOwner("other-pod", "other-app", ClaimRequest{ClaimUID: "sentinel"}))
			}
			require.Equal(t, createAttemptsBefore, storage.createAttempts)
			fileAfter, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, fileBefore, fileAfter)
			require.Equal(t, checkpointBefore, readAllocationCheckpoint(t, storage))
		})
	}
}

// Forged case. The driver loads checkpoints at startup with empty allocation state.
// We use a deliberately populated target (which is impossible) to verify verifies replacement.
func TestAllocationStateLoadStateReplacesExistingClaim(t *testing.T) {
	logger := testr.New(t)
	storage := newRecordingCheckpointManager(t)
	allCPUs := cpuset.New(0, 1, 2, 3, 4, 5, 6, 7)
	reservedCPUs := cpuset.New(4)

	source := newTestAllocationState(t, logger, allCPUs, reservedCPUs)
	require.NoError(t, source.Reserve(logger, storage, ClaimIdentifier{UID: "claim-a"}, fullClaimRequest(0, 1), false))
	_, err := source.Bind(logger, storage, "pod-a", "app", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "claim-a"}: cpuset.New(0, 1)})
	require.NoError(t, err)
	require.NoError(t, source.Reserve(logger, storage, ClaimIdentifier{
		UID:   "sentinel",
		Claim: types.NamespacedName{Namespace: "restored-ns", Name: "restored-claim"},
	}, fullClaimRequest(3), false))
	_, err = source.Bind(logger, storage, "other-pod", "other-app", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "sentinel"}: cpuset.New(3)})
	require.NoError(t, err)

	checkpointBefore := readAllocationCheckpoint(t, storage)
	createAttemptsBefore := storage.createAttempts
	path := storage.GetPath()
	fileBefore, err := os.ReadFile(path)
	require.NoError(t, err)

	target := newTestAllocationState(t, logger, allCPUs, reservedCPUs)
	// note we intentionally create a different `sentinel` state
	require.NoError(t, target.Reserve(logger, noop, ClaimIdentifier{
		UID:   "sentinel",
		Claim: types.NamespacedName{Namespace: "original-ns", Name: "sentinel"},
	}, fullClaimRequest(3), false))
	_, err = target.Bind(logger, noop, "original-pod", "original-app", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "sentinel"}: cpuset.New(3)})
	require.NoError(t, err)

	restored, err := target.LoadState(logger, storage)
	require.NoError(t, err)
	require.True(t, restored)

	require.Equal(t, AllocationSnapshot{
		AllocatedCPUs:        3,
		AvailableCPUs:        4,
		ReservedCPUs:         1,
		ActiveResourceClaims: 2,
	}, target.Snapshot())
	require.Equal(t, "0-1,3", target.GetPreparedCPUs().String())
	require.Equal(t, "2,5-7", target.GetSharedCPUs().String())
	require.Equal(t, "4", target.GetReservedCPUs().String())
	cpus, found := target.GetResourceClaimAllocation("claim-a")
	require.True(t, found)
	require.Equal(t, "0-1", cpus.String())
	cpus, found = target.GetResourceClaimAllocation("sentinel")
	require.True(t, found)
	require.Equal(t, "3", cpus.String())
	require.True(t, target.IsOwner("pod-a", "app", ClaimRequest{ClaimUID: "claim-a"}))
	require.True(t, target.IsOwner("other-pod", "other-app", ClaimRequest{ClaimUID: "sentinel"}))
	require.False(t, target.IsOwner("original-pod", "original-app", ClaimRequest{ClaimUID: "sentinel"}))

	require.Equal(t, createAttemptsBefore, storage.createAttempts)
	fileAfter, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, fileBefore, fileAfter)
	require.Equal(t, checkpointBefore, readAllocationCheckpoint(t, storage))
}

func TestAllocationStateBindRejectsInvalidOwner(t *testing.T) {
	for _, tc := range []struct {
		name          string
		podUID        types.UID
		containerName string
	}{
		{
			name: "vacant owner",
		},
		{
			name:          "empty pod UID",
			containerName: "app",
		},
		{
			name:   "empty container name",
			podUID: "pod",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := testr.New(t)
			manager := newRecordingCheckpointManager(t)
			state := newTestAllocationState(t, logger, cpuset.New(0, 1, 2, 3), cpuset.New())
			require.NoError(t, state.Reserve(logger, manager, ClaimIdentifier{UID: "vacant"}, fullClaimRequest(0, 1), false))

			// unrelated reserved and bound claim which must not be altered by the test
			require.NoError(t, state.Reserve(logger, manager, ClaimIdentifier{UID: "owned"}, fullClaimRequest(2, 3), false))
			_, err := state.Bind(logger, manager, "other-pod", "other-app", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "owned"}: cpuset.New(2, 3)})
			require.NoError(t, err)
			before := readAllocationCheckpoint(t, manager)
			writes := manager.createAttempts

			updated, err := state.Bind(logger, manager, tc.podUID, tc.containerName, map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "vacant"}: cpuset.New(0, 1)})

			require.ErrorContains(t, err, "provide both a pod UID and container name")
			require.Empty(t, updated)
			require.Equal(t, writes, manager.createAttempts)
			require.Equal(t, before, readAllocationCheckpoint(t, manager))
			require.False(t, state.IsOwner(tc.podUID, tc.containerName, ClaimRequest{ClaimUID: "vacant"}))
			require.True(t, state.IsOwner("other-pod", "other-app", ClaimRequest{ClaimUID: "owned"}))

			cpus, ok := state.GetResourceClaimAllocation("vacant")
			require.True(t, ok)
			require.Equal(t, "0-1", cpus.String())

			cpus, ok = state.GetResourceClaimAllocation("owned")
			require.True(t, ok)
			require.Equal(t, "2-3", cpus.String())

			require.Equal(t, "0-3", state.GetPreparedCPUs().String())
			require.Empty(t, state.GetSharedCPUs().String())
			require.Equal(t, 2, state.Snapshot().ActiveResourceClaims)
		})
	}
}

func newLoadStateTestTopology() *cpuinfo.CPUTopology {
	// no SMT
	return &cpuinfo.CPUTopology{
		NumCPUs:      4,
		NumCores:     4,
		NumSockets:   1,
		NumNUMANodes: 1,
		CPUDetails: cpuinfo.CPUDetails{
			0: {
				CpuID:      0,
				CoreID:     0,
				SocketID:   0,
				NUMANodeID: 0,
			},
			1: {
				CpuID:      1,
				CoreID:     1,
				SocketID:   0,
				NUMANodeID: 0,
			},
			2: {
				CpuID:      2,
				CoreID:     2,
				SocketID:   0,
				NUMANodeID: 0,
			},
			3: {
				CpuID:      3,
				CoreID:     3,
				SocketID:   0,
				NUMANodeID: 0,
			},
		},
	}
}

func TestAllocationStateLoadStateConsistency(t *testing.T) {
	topology := newLoadStateTestTopology()

	for _, tc := range []struct {
		name        string
		mutate      func(*AllocationStateCheckpoint)
		wantErr     error
		wantErrText string
	}{
		{
			name: "wrong topology",
			mutate: func(data *AllocationStateCheckpoint) {
				data.Meta.TopologyFingerprint = "reandom-junk"
			},
			wantErr: ErrTopologyChanged,
		},
		{
			name: "wrong node",
			mutate: func(data *AllocationStateCheckpoint) {
				data.Meta.NodeName = "other-node"
			},
			wantErr: ErrNodeChanged,
		},
		{
			name: "unsupported version",
			mutate: func(data *AllocationStateCheckpoint) {
				data.Meta.Version = 2
			},
			wantErrText: "unsupported allocation state checkpoint version 2",
		},
		{
			name: "unparsable reserved CPUs",
			mutate: func(data *AllocationStateCheckpoint) {
				data.Meta.ReservedCPUs = "invalid"
			},
			wantErrText: "cannot recover checkpointed reserved cpus",
		},
		{
			name: "empty claim UID",
			mutate: func(data *AllocationStateCheckpoint) {
				data.Payload.ClaimInfo[""] = data.Payload.ClaimInfo["owned"]
				delete(data.Payload.ClaimInfo, "owned")
			},
			wantErrText: "restoring claim: missing ident",
		},
		{
			name: "empty claim CPUs",
			mutate: func(data *AllocationStateCheckpoint) {
				claim := data.Payload.ClaimInfo["owned"]
				claim.CPUs = ""
				data.Payload.ClaimInfo["owned"] = claim
			},
			wantErrText: `restoring claim "owned": malformed claim data cpus=`,
		},
		{
			name: "claim CPUs outside topology",
			mutate: func(data *AllocationStateCheckpoint) {
				claim := data.Payload.ClaimInfo["owned"]
				claim.CPUs = "4"
				data.Payload.ClaimInfo["owned"] = claim
			},
			wantErrText: "CPUs outside the available set: 4",
		},
		{
			name: "claim uses reserved CPUs",
			mutate: func(data *AllocationStateCheckpoint) {
				claim := data.Payload.ClaimInfo["owned"]
				claim.CPUs = "3"
				data.Payload.ClaimInfo["owned"] = claim
			},
			wantErrText: "CPUs outside the available set: 3",
		},
		{
			name: "no requests",
			mutate: func(data *AllocationStateCheckpoint) {
				claim := data.Payload.ClaimInfo["owned"]
				claim.Requests = nil
				data.Payload.ClaimInfo["owned"] = claim
			},
			wantErrText: "allocation has no requests",
		},
		{
			name: "empty request CPUs",
			mutate: func(data *AllocationStateCheckpoint) {
				data.Payload.ClaimInfo["owned"].Requests[""] = requestAllocationCheckpoint{CPUs: ""}
			},
			wantErrText: `request "" has no CPUs`,
		},
		{
			name: "overlapping requests",
			mutate: func(data *AllocationStateCheckpoint) {
				data.Payload.ClaimInfo["owned"].Requests["other"] = requestAllocationCheckpoint{CPUs: "1"}
			},
			wantErrText: "overlap another request",
		},
		{
			name: "mixed whole-claim and named requests",
			mutate: func(data *AllocationStateCheckpoint) {
				claim := data.Payload.ClaimInfo["owned"]
				claim.CPUs = "1-2"
				claim.Requests["other"] = requestAllocationCheckpoint{CPUs: "2"}
				data.Payload.ClaimInfo["owned"] = claim
			},
			wantErrText: "cannot mix whole-claim and named requests",
		},
		{
			name: "request CPUs outside claim",
			mutate: func(data *AllocationStateCheckpoint) {
				data.Payload.ClaimInfo["owned"].Requests[""] = requestAllocationCheckpoint{CPUs: "3"}
			},
			wantErrText: `request CPUs "3" differ from claim CPUs "1"`,
		},
		{
			name: "incomplete request CPU union",
			mutate: func(data *AllocationStateCheckpoint) {
				claim := data.Payload.ClaimInfo["owned"]
				claim.CPUs = "1-2"
				data.Payload.ClaimInfo["owned"] = claim
			},
			wantErrText: `request CPUs "1" differ from claim CPUs "1-2"`,
		},
		{
			name: "duplicate container within request",
			mutate: func(data *AllocationStateCheckpoint) {
				claim := data.Payload.ClaimInfo["owned"] // shallow copy; `Requests` refers to the checkpoint map.
				request := claim.Requests[""]
				request.Containers = append(request.Containers, request.Containers[0])
				claim.Requests[""] = request
			},
			wantErrText: `duplicate container "app"`,
		},
		{
			name: "empty container name within request",
			mutate: func(data *AllocationStateCheckpoint) {
				claim := data.Payload.ClaimInfo["owned"]
				claim.Requests[""].Containers[0] = ""
				data.Payload.ClaimInfo["owned"] = claim
			},
			wantErrText: "container name must not be empty",
		},
		{
			name: "bound containers missing owner pod",
			mutate: func(data *AllocationStateCheckpoint) {
				claim := data.Payload.ClaimInfo["owned"]
				claim.OwnerPod = ""
				data.Payload.ClaimInfo["owned"] = claim
			},
			wantErrText: "bound containers require an owner pod",
		},
		{
			name: "owner pod without bound containers",
			mutate: func(data *AllocationStateCheckpoint) {
				claim := data.Payload.ClaimInfo["vacant"]
				claim.OwnerPod = "pod"
				data.Payload.ClaimInfo["vacant"] = claim
			},
			wantErrText: `owner pod "pod" has no bound containers`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := testr.New(t)
			storage := newRecordingCheckpointManager(t)
			chkPath := storage.GetPath()
			data := AllocationStateCheckpoint{
				Meta: allocationStateCheckpointMeta{
					Version:             1,
					NodeName:            "test-node-load-state",
					ReservedCPUs:        "3",
					TopologyFingerprint: MakeTopologyFingerprint(*topology),
					BootID:              storage.GetBootID(),
				},
				Payload: allocationStateCheckpointPayload{
					ClaimInfo: map[string]claimAllocationCheckpoint{
						"vacant": {
							Claim: namespacedNameCheckpoint{
								Namespace: "workloads",
								Name:      "vacant-claim",
							},
							CPUs: "0",
							Requests: map[string]requestAllocationCheckpoint{
								"": {
									CPUs:       "0",
									Containers: []string{},
								},
							},
						},
						"owned": {
							Claim: namespacedNameCheckpoint{
								Namespace: "workloads",
								Name:      "owned-claim",
							},
							OwnerPod: "pod",
							CPUs:     "1",
							Requests: map[string]requestAllocationCheckpoint{
								"": {
									CPUs:       "1",
									Containers: []string{"app"},
								},
							},
						},
					},
				},
			}
			tc.mutate(&data)
			require.NoError(t, storage.Save(&data))
			chkBefore, err := os.ReadFile(chkPath)
			require.NoError(t, err)

			// enforce known values
			storage.createAttempts = 0

			reservedCPUs := cpuset.New(3)
			sharedCPUs := cpuset.New(0, 1, 2)
			target := NewAllocationState(topology, AllocationStateConfig{NodeName: "test-node-load-state", ReservedCPUs: reservedCPUs})
			_, err = target.LoadState(logger, storage)

			switch {
			case tc.wantErr != nil: // precise sentinel error
				require.ErrorIs(t, err, tc.wantErr)
			case tc.wantErrText != "": // necessary evil of error string matching
				require.ErrorContains(t, err, tc.wantErrText)
			default: // test bug
				t.Fail()
			}

			// loading must not write or remove checkpoints
			require.Zero(t, storage.createAttempts)

			chkAfter, err := os.ReadFile(chkPath)
			require.NoError(t, err)
			require.Equal(t, chkBefore, chkAfter)

			// ensure no changes when
			require.Equal(t, reservedCPUs.String(), target.GetReservedCPUs().String())
			require.Equal(t, AllocationSnapshot{
				AvailableCPUs: topology.NumCPUs - reservedCPUs.Size(),
				ReservedCPUs:  reservedCPUs.Size(),
			}, target.Snapshot())
			require.Empty(t, target.GetPreparedCPUs().String())
			require.Equal(t, sharedCPUs.String(), target.GetSharedCPUs().String())
		})
	}
}

func TestAllocationStateLoadStateConsistencyClaims(t *testing.T) {
	const bootID = "bf9731e2-5eae-424d-8b9d-db7955ee523f" // random valid UUIDv4, no special meaning

	root := t.TempDir()
	t.Setenv("HOST_ROOT", root)
	bootIDPath := filepath.Join(root, "proc", "sys", "kernel", "random", "boot_id")
	require.NoError(t, os.MkdirAll(filepath.Dir(bootIDPath), 0o755))
	require.NoError(t, os.WriteFile(bootIDPath, []byte(bootID+"\n"), 0o600))

	topology := newLoadStateTestTopology()
	logger := testr.New(t)
	storage := newRecordingCheckpointManager(t)
	require.Equal(t, bootID, storage.GetBootID())
	chkPath := storage.GetPath()
	data := AllocationStateCheckpoint{
		Meta: allocationStateCheckpointMeta{
			Version:             1,
			NodeName:            "test-node-load-claims",
			ReservedCPUs:        "3",
			TopologyFingerprint: MakeTopologyFingerprint(*topology),
			BootID:              bootID,
		},
		Payload: allocationStateCheckpointPayload{
			ClaimInfo: map[string]claimAllocationCheckpoint{
				"vacant": {
					Claim: namespacedNameCheckpoint{
						Namespace: "workloads",
						Name:      "vacant-claim",
					},
					CPUs: "0",
					Requests: map[string]requestAllocationCheckpoint{
						"": {
							CPUs:       "0",
							Containers: []string{},
						},
					},
				},
				"owned": {
					Claim: namespacedNameCheckpoint{
						Namespace: "workloads",
						Name:      "owned-claim",
					},
					OwnerPod: "pod",
					CPUs:     "1",
					Requests: map[string]requestAllocationCheckpoint{
						"": {
							CPUs:       "1",
							Containers: []string{"app"},
						},
					},
				},
			},
		},
	}
	require.NoError(t, storage.Save(&data))
	chkBefore, err := os.ReadFile(chkPath)
	require.NoError(t, err)
	storage.createAttempts = 0
	target := NewAllocationState(topology, AllocationStateConfig{NodeName: "test-node-load-claims", ReservedCPUs: cpuset.New(3)})

	_, err = target.LoadState(logger, storage)

	require.NoError(t, err)
	require.Zero(t, storage.createAttempts)
	chkAfter, err := os.ReadFile(chkPath)
	require.NoError(t, err)
	require.Equal(t, chkBefore, chkAfter)
	require.Equal(t, "3", target.GetReservedCPUs().String())
	require.Equal(t, AllocationSnapshot{
		AllocatedCPUs:        2,
		AvailableCPUs:        1,
		ReservedCPUs:         1,
		ActiveResourceClaims: 2,
	}, target.Snapshot())
	require.Equal(t, "0-1", target.GetPreparedCPUs().String())
	require.Equal(t, "2", target.GetSharedCPUs().String())

	cpus, found := target.GetResourceClaimAllocation("vacant")
	require.True(t, found)
	require.Equal(t, "0", cpus.String())
	require.False(t, target.IsOwner("pod", "app", ClaimRequest{ClaimUID: "vacant"}))

	cpus, found = target.GetResourceClaimAllocation("owned")
	require.True(t, found)
	require.Equal(t, "1", cpus.String())
	require.True(t, target.IsOwner("pod", "app", ClaimRequest{ClaimUID: "owned"}))
}

func TestAllocationStateLoadStatePreservesRequestOwners(t *testing.T) {
	for _, tc := range []struct {
		name             string
		firstContainers  []string
		secondContainers []string
	}{
		{
			name:             "same container across requests",
			firstContainers:  []string{"app"},
			secondContainers: []string{"app"},
		},
		{
			name:             "different containers across requests",
			firstContainers:  []string{"app"},
			secondContainers: []string{"sidecar"},
		},
		{
			name:             "multiple containers on one request",
			firstContainers:  []string{"app", "sidecar"},
			secondContainers: []string{},
		},
		{
			name:             "bound and vacant requests",
			firstContainers:  []string{"app"},
			secondContainers: []string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := testr.New(t)
			storage := newRecordingCheckpointManager(t)
			topology := newLoadStateTestTopology()
			source := NewAllocationState(topology, AllocationStateConfig{NodeName: "test-node", ReservedCPUs: cpuset.New(3)})
			require.NoError(t, source.Reserve(logger, storage, ClaimIdentifier{UID: "claim"}, map[string]cpuset.CPUSet{
				"first":  cpuset.New(0),
				"second": cpuset.New(1),
			}, false))
			data := readAllocationCheckpoint(t, storage)
			wantRequests := map[string]requestAllocationCheckpoint{
				"first":  {CPUs: "0", Containers: tc.firstContainers},
				"second": {CPUs: "1", Containers: tc.secondContainers},
			}
			claim := data.Payload.ClaimInfo["claim"]
			claim.OwnerPod = "pod"
			claim.Requests = wantRequests
			data.Payload.ClaimInfo["claim"] = claim
			require.NoError(t, storage.Save(&data))

			// fresh state and load/store roundtrip to check the roundtrip didn't introduce unexpected mutations
			target := NewAllocationState(topology, AllocationStateConfig{NodeName: "test-node", ReservedCPUs: cpuset.New(3)})
			loaded, err := target.LoadState(logger, storage)
			require.NoError(t, err)
			require.True(t, loaded)
			require.NoError(t, target.StoreState(logger, storage))
			restored := readAllocationCheckpoint(t, storage)
			require.Equal(t, "pod", restored.Payload.ClaimInfo["claim"].OwnerPod)
			require.Equal(t, wantRequests, restored.Payload.ClaimInfo["claim"].Requests)

			// Verify already-bound containers restored from the checkpoint can re-bind as a no-op
			// even with IntraPodSharingAllowed disabled on target.
			firstBind := map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "claim", Request: "first"}: cpuset.New(0)}
			writesBefore := storage.createAttempts
			for _, ctrName := range tc.firstContainers {
				updated, err := target.Bind(logger, storage, "pod", ctrName, firstBind)
				require.NoError(t, err)
				require.Empty(t, updated)
			}
			require.Equal(t, writesBefore, storage.createAttempts)
		})
	}
}

func newAllocationStateForLoadStateTest(nodeName string, cpuTopology *cpuinfo.CPUTopology, reservedCPUs cpuset.CPUSet) (*AllocationState, func(*testing.T, *AllocationState)) {
	cpuIDs := slices.Collect(maps.Keys(cpuTopology.CPUDetails))
	allCPUs := cpuset.New(cpuIDs...)
	wantReserved := reservedCPUs.String()
	wantShared := allCPUs.Difference(reservedCPUs).String()
	wantSnapshot := AllocationSnapshot{
		AvailableCPUs: cpuTopology.NumCPUs - reservedCPUs.Size(),
		ReservedCPUs:  reservedCPUs.Size(),
	}
	target := NewAllocationState(cpuTopology, AllocationStateConfig{NodeName: nodeName, ReservedCPUs: reservedCPUs})
	return target, func(t *testing.T, as *AllocationState) {
		t.Helper()
		require.Equal(t, wantReserved, as.GetReservedCPUs().String())
		require.Equal(t, wantSnapshot, as.Snapshot())
		require.Empty(t, as.GetPreparedCPUs().String())
		require.Equal(t, wantShared, as.GetSharedCPUs().String())
	}
}

func TestAllocationStateLoadStateMissing(t *testing.T) {
	logger := testr.New(t)
	topology := newLoadStateTestTopology()
	storage := newRecordingCheckpointManager(t)
	chkPath := storage.GetPath()
	_, err := os.Stat(chkPath)
	require.ErrorIs(t, err, os.ErrNotExist)
	target, verifyPristine := newAllocationStateForLoadStateTest("test-node-load-missing", topology, cpuset.New(3))

	restored, err := target.LoadState(logger, storage)
	require.NoError(t, err)
	require.False(t, restored)
	require.Zero(t, storage.createAttempts)

	_, err = os.Stat(chkPath) // LoadState does not create files
	require.ErrorIs(t, err, os.ErrNotExist)

	verifyPristine(t, target)
}

func TestAllocationStateLoadStateReadFailure(t *testing.T) {
	logger := testr.New(t)
	topology := newLoadStateTestTopology()
	storage := newRecordingCheckpointManager(t)
	chkPath := storage.GetPath()
	data := AllocationStateCheckpoint{
		Meta: allocationStateCheckpointMeta{
			Version:             1,
			NodeName:            "read-fail",
			ReservedCPUs:        "3",
			TopologyFingerprint: MakeTopologyFingerprint(*topology),
			BootID:              storage.GetBootID(),
		},
		Payload: allocationStateCheckpointPayload{
			ClaimInfo: map[string]claimAllocationCheckpoint{},
		},
	}
	require.NoError(t, storage.Save(&data))
	chkBefore, err := os.ReadFile(chkPath)
	require.NoError(t, err)

	storage.createAttempts = 0
	readErr := errors.New("injected checkpoint read failure")
	storage.Manager = failingCheckpointManager{
		err: fmt.Errorf("read allocation checkpoint: %w", readErr),
	}
	target, verifyPristine := newAllocationStateForLoadStateTest("read-fail", topology, cpuset.New(3))

	_, err = target.LoadState(logger, storage)
	require.ErrorIs(t, err, readErr)

	// LoadState must do no filesystem changes (read-only)
	require.Zero(t, storage.createAttempts)

	// read error = no mutations on the in-memory state
	chkAfter, err := os.ReadFile(chkPath)
	require.NoError(t, err)
	require.Equal(t, chkBefore, chkAfter)

	verifyPristine(t, target)
}

func TestAllocationStateLoadStateDataCorruption(t *testing.T) {
	logger := testr.New(t)
	topology := newLoadStateTestTopology()
	storage := newRecordingCheckpointManager(t)

	chkPath := storage.GetPath()
	// write garbage instead of CBOR-encoded content
	garbage := append([]byte(checkpoint.Magic), 0xff)
	require.NoError(t, os.WriteFile(chkPath, garbage, 0600))
	target, verifyPristine := newAllocationStateForLoadStateTest("test-node-load-corrupt", topology, cpuset.New(3))

	_, err := target.LoadState(logger, storage)
	require.ErrorContains(t, err, "failed to deserialize allocation state checkpoint:")

	// LoadState must do no filesystem changes (read-only)
	require.Zero(t, storage.createAttempts)

	// LoadState must not mutate the filesystem checkpoint, even on read error.
	garbageReadBack, err := os.ReadFile(chkPath)
	require.NoError(t, err)
	require.Equal(t, garbage, garbageReadBack)

	verifyPristine(t, target)
}

func TestAllocationStateLoadStateGarbageContent(t *testing.T) {
	logger := testr.New(t)
	topology := newLoadStateTestTopology()
	storage := newRecordingCheckpointManager(t)
	chkPath := storage.GetPath()

	// TestAllocationStateLoadStateDataCorruption wrote pure garbage
	// here we CBOR-encode correctly some garbage.
	chkBefore, err := cbor.Marshal(map[string]any{"meta": "not metadata"})
	require.NoError(t, err)
	chkBefore = append([]byte(checkpoint.Magic), chkBefore...)
	require.NoError(t, os.WriteFile(chkPath, chkBefore, 0600))
	target, verifyPristine := newAllocationStateForLoadStateTest("test-node-load-corrupt-encoded", topology, cpuset.New(3))

	_, err = target.LoadState(logger, storage)
	require.ErrorContains(t, err, "failed to deserialize allocation state checkpoint:")

	// LoadState must do no filesystem changes (read-only)
	require.Zero(t, storage.createAttempts)

	// LoadState must not mutate the filesystem checkpoint, even on read error.
	chkAfter, err := os.ReadFile(chkPath)
	require.NoError(t, err)
	require.Equal(t, chkBefore, chkAfter)

	verifyPristine(t, target)
}

func TestAllocationStateLoadStateDirectCBOR(t *testing.T) {
	logger := testr.New(t)
	topology := newLoadStateTestTopology()
	storage := newRecordingCheckpointManager(t)
	blob, err := cbor.Marshal(map[string]any{
		"meta": map[string]any{
			"version":             1,
			"nodeName":            "load-node",
			"reservedCPUs":        "3",
			"topologyFingerprint": MakeTopologyFingerprint(*topology),
			"bootID":              storage.GetBootID(),
		},
		"payload": map[string]any{"claimInfo": map[string]any{}},
	})
	require.NoError(t, err)
	before := append([]byte(checkpoint.Magic), blob...)
	require.NoError(t, os.WriteFile(storage.GetPath(), before, 0600))

	target, verifyPristine := newAllocationStateForLoadStateTest("load-node", topology, cpuset.New(3))
	restored, err := target.LoadState(logger, storage)
	require.NoError(t, err)
	require.True(t, restored)
	require.Zero(t, storage.createAttempts)
	verifyPristine(t, target)
	after, err := os.ReadFile(storage.GetPath())
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAllocationStateCheckpointRejectsIncompleteData(t *testing.T) {
	const bootID = "6eed95c9-b072-49b0-abfe-411c46aa3f1a" // generated locally, no special meaning
	meta := map[string]any{
		"version": 1,
		"bootID":  bootID,
	}
	payload := map[string]any{
		"claimInfo": map[string]any{},
	}
	valid, err := cbor.Marshal(map[string]any{"meta": meta, "payload": payload})
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		data map[string]any
	}{
		{
			name: "missing payload",
			data: map[string]any{
				"meta": meta,
			},
		},
		{
			name: "null payload", data: map[string]any{
				"meta":    meta,
				"payload": nil,
			},
		},
		{
			name: "missing claim map",
			data: map[string]any{
				"meta":    meta,
				"payload": map[string]any{},
			},
		},
		{
			name: "null claim map",
			data: map[string]any{
				"meta": meta,
				"payload": map[string]any{
					"claimInfo": nil,
				},
			},
		},
		{
			name: "missing boot ID",
			data: map[string]any{
				"meta": map[string]any{
					"version": 1,
				},
				"payload": payload,
			},
		},
		{
			name: "null boot ID",
			data: map[string]any{
				"meta": map[string]any{
					"version": 1,
					"bootID":  nil,
				},
				"payload": payload,
			},
		},
		{
			name: "empty boot ID",
			data: map[string]any{
				"meta": map[string]any{
					"version": 1,
					"bootID":  "",
				},
				"payload": payload,
			},
		},
		{
			name: "malformed boot ID",
			data: map[string]any{
				"meta": map[string]any{
					"version": 1,
					"bootID":  "not-a-uuid",
				},
				"payload": payload,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cp AllocationStateCheckpoint
			require.NoError(t, cp.UnmarshalCheckpoint(valid))
			before := cp
			blob, err := cbor.Marshal(tc.data)
			require.NoError(t, err)
			require.ErrorIs(t, cp.UnmarshalCheckpoint(blob), ErrInvalidCheckpoint)
			require.Equal(t, before, cp)
		})
	}
}

func TestAllocationStateCheckpointSavesDirectCBOR(t *testing.T) {
	logger := testr.New(t)
	topology := newLoadStateTestTopology()
	storage := newRecordingCheckpointManager(t)
	state := NewAllocationState(topology, AllocationStateConfig{
		NodeName:     "format-test",
		ReservedCPUs: cpuset.New(3),
	})
	require.NoError(t, state.StoreState(logger, storage))

	blob, err := os.ReadFile(storage.GetPath())
	require.NoError(t, err)
	var data map[string]cbor.RawMessage
	require.NoError(t, cbor.Unmarshal(blob[checkpoint.MagicSize:], &data))
	require.Len(t, data, 2)
	require.Contains(t, data, "meta")
	require.Contains(t, data, "payload")
	var meta map[string]any
	require.NoError(t, cbor.Unmarshal(data["meta"], &meta))
	require.Equal(t, map[string]any{
		"version":             uint64(1),
		"nodeName":            "format-test",
		"reservedCPUs":        "3",
		"topologyFingerprint": MakeTopologyFingerprint(*topology),
		"bootID":              storage.GetBootID(),
	}, meta)
	var payload map[string]map[string]any
	require.NoError(t, cbor.Unmarshal(data["payload"], &payload))
	require.Equal(t, map[string]map[string]any{"claimInfo": {}}, payload)
}

func TestAllocationStateMutationsPreserveCheckpointMetadata(t *testing.T) {
	logger := testr.New(t)
	topology := newLoadStateTestTopology()
	storage := newRecordingCheckpointManager(t)
	state := NewAllocationState(topology, AllocationStateConfig{NodeName: "metadata-node", ReservedCPUs: cpuset.New(3)})
	claim := ClaimIdentifier{
		UID: "claim",
		Claim: types.NamespacedName{
			Namespace: "workloads",
			Name:      "cpu-claim",
		},
	}
	wantMeta := allocationStateCheckpointMeta{
		Version:             1,
		NodeName:            "metadata-node",
		ReservedCPUs:        "3",
		TopologyFingerprint: MakeTopologyFingerprint(*topology),
		BootID:              storage.GetBootID(),
	}

	for _, tc := range []struct {
		name           string
		mutate         func() error
		wantOwnerPod   string
		wantContainers []string
	}{
		{
			name: "reserve",
			mutate: func() error {
				return state.Reserve(logger, storage, claim, fullClaimRequest(0), false)
			},
			wantContainers: []string{},
		},
		{
			name: "bind",
			mutate: func() error {
				_, err := state.Bind(logger, storage, "pod", "app", map[ClaimRequest]cpuset.CPUSet{
					{ClaimUID: "claim"}: cpuset.New(0),
				})
				return err
			},
			wantOwnerPod:   "pod",
			wantContainers: []string{"app"},
		},
		{
			name: "unbind",
			mutate: func() error {
				return state.Unbind(logger, storage, "pod", "app", ClaimRequest{ClaimUID: "claim"})
			},
			wantContainers: []string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := storage.createAttempts
			require.NoError(t, tc.mutate())
			require.Equal(t, writes+1, storage.createAttempts)
			data := readAllocationCheckpoint(t, storage)
			require.Equal(t, wantMeta, data.Meta)
			require.Equal(t, map[string]claimAllocationCheckpoint{
				"claim": {
					Claim: namespacedNameCheckpoint{
						Namespace: "workloads",
						Name:      "cpu-claim",
					},
					OwnerPod: tc.wantOwnerPod,
					CPUs:     "0",
					Requests: map[string]requestAllocationCheckpoint{
						"": {
							CPUs:       "0",
							Containers: tc.wantContainers,
						},
					},
				},
			}, data.Payload.ClaimInfo)
		})
	}
}

func TestAllocationStateLoadStateReservedCPUsChanged(t *testing.T) {
	for _, tc := range []struct {
		name       string
		previous   cpuset.CPUSet
		current    cpuset.CPUSet
		wantShared string
		wantErr    bool
	}{
		{
			name:       "shrink",
			previous:   cpuset.New(2, 3),
			current:    cpuset.New(3),
			wantShared: "2",
		},
		{
			name:       "grow",
			previous:   cpuset.New(),
			current:    cpuset.New(3),
			wantShared: "2",
		},
		{
			name:       "replace",
			previous:   cpuset.New(3),
			current:    cpuset.New(2),
			wantShared: "3",
		},
		{
			name:     "overlap unbound claim",
			previous: cpuset.New(3),
			current:  cpuset.New(0, 3),
			wantErr:  true,
		},
		{
			name:     "overlap bound claim",
			previous: cpuset.New(3),
			current:  cpuset.New(1, 3),
			wantErr:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := testr.New(t)
			manager := newRecordingCheckpointManager(t)
			topology := newLoadStateTestTopology()
			source := NewAllocationState(topology, AllocationStateConfig{NodeName: "node", ReservedCPUs: tc.previous})
			require.NoError(t, source.Reserve(logger, manager, ClaimIdentifier{UID: "vacant"}, fullClaimRequest(0), false))
			require.NoError(t, source.Reserve(logger, manager, ClaimIdentifier{UID: "owned"}, fullClaimRequest(1), false))
			_, err := source.Bind(logger, manager, "pod", "app", map[ClaimRequest]cpuset.CPUSet{{ClaimUID: "owned"}: cpuset.New(1)})
			require.NoError(t, err)
			checkpointBefore := readAllocationCheckpoint(t, manager)
			writes := manager.createAttempts

			target := NewAllocationState(topology, AllocationStateConfig{NodeName: "node", ReservedCPUs: tc.current})
			snapshotBefore := target.Snapshot()
			sharedBefore := target.GetSharedCPUs().String()
			_, err = target.LoadState(logger, manager)
			if tc.wantErr {
				require.ErrorContains(t, err, "CPUs outside the available set")
				require.Equal(t, snapshotBefore, target.Snapshot())
				require.Empty(t, target.GetPreparedCPUs().String())
				require.Equal(t, sharedBefore, target.GetSharedCPUs().String())
				_, found := target.GetResourceClaimAllocation(types.UID("vacant"))
				require.False(t, found)
				_, found = target.GetResourceClaimAllocation(types.UID("owned"))
				require.False(t, found)
			} else {
				require.NoError(t, err)
				require.Equal(t, "0-1", target.GetPreparedCPUs().String())
				require.Equal(t, tc.wantShared, target.GetSharedCPUs().String())
				require.True(t, target.IsOwner("pod", "app", ClaimRequest{ClaimUID: "owned"}))
				require.False(t, target.IsOwner("pod", "app", ClaimRequest{ClaimUID: "vacant"}))
			}
			require.Equal(t, tc.current.String(), target.GetReservedCPUs().String())
			require.Equal(t, writes, manager.createAttempts)
			require.Equal(t, checkpointBefore, readAllocationCheckpoint(t, manager))
		})
	}
}

func TestAllocationStateLoadStateSharedOnlyCPUsChanged(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sharedOnly cpuset.CPUSet
		wantShared string
		wantErr    bool
	}{
		{
			name:       "added on a free CPU",
			sharedOnly: cpuset.New(3),
			wantShared: "2-3",
		},
		{
			name:       "added on a claimed CPU",
			sharedOnly: cpuset.New(1),
			wantErr:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := testr.New(t)
			manager := newRecordingCheckpointManager(t)
			topology := newLoadStateTestTopology()
			source := NewAllocationState(topology, AllocationStateConfig{NodeName: "node"})
			require.NoError(t, source.Reserve(logger, manager, ClaimIdentifier{UID: "claim"}, fullClaimRequest(0, 1), false))

			target := NewAllocationState(topology, AllocationStateConfig{NodeName: "node", SharedOnlyCPUs: tc.sharedOnly})
			_, err := target.LoadState(logger, manager)
			if tc.wantErr {
				require.ErrorContains(t, err, "CPUs outside the available set")
				return
			}
			require.NoError(t, err)
			require.Equal(t, "0-1", target.GetPreparedCPUs().String())
			require.Equal(t, tc.wantShared, target.GetSharedCPUs().String())
		})
	}
}

type unavailableBootIDCheckpointManager struct {
	checkpoint.Manager
}

func (m unavailableBootIDCheckpointManager) GetBootID() string {
	return ""
}

func TestAllocationStateLoadRejectsUnavailableBootID(t *testing.T) {
	logger := testr.New(t)
	manager := unavailableBootIDCheckpointManager{
		Manager: newRecordingCheckpointManager(t),
	}
	state := newTestAllocationState(t, logger, cpuset.New(0, 1, 2, 3), cpuset.New())
	before := state.Snapshot()

	_, err := state.LoadState(logger, manager)
	require.ErrorIs(t, err, ErrBootIDUnavailable)
	require.Equal(t, before, state.Snapshot())
}

func TestAllocationStateStoreRejectsUnavailableBootID(t *testing.T) {
	logger := testr.New(t)
	manager := unavailableBootIDCheckpointManager{
		Manager: newRecordingCheckpointManager(t),
	}
	state := newTestAllocationState(t, logger, cpuset.New(0, 1, 2, 3), cpuset.New())

	require.ErrorIs(t, state.StoreState(logger, manager), ErrBootIDUnavailable)
	files, err := os.ReadDir(filepath.Dir(manager.GetPath()))
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestAllocationStateLoadStateSameBootID(t *testing.T) {
	const initialBootID = "72f32830-fd68-4d12-9986-7d7350e65208" // random valid UUIDv4, no special meaning

	logger := testr.New(t)

	root := t.TempDir()
	t.Setenv("HOST_ROOT", root)
	bootIDPath := filepath.Join(root, "proc", "sys", "kernel", "random", "boot_id")
	require.NoError(t, os.MkdirAll(filepath.Dir(bootIDPath), 0o755))
	require.NoError(t, os.WriteFile(bootIDPath, []byte(initialBootID+"\n"), 0o600))

	dir := t.TempDir()
	writer, err := checkpoint.NewManager(logger, dir, "allocation_state")
	require.NoError(t, err)
	topology := newLoadStateTestTopology()
	source := NewAllocationState(topology, AllocationStateConfig{NodeName: "boot-test", ReservedCPUs: cpuset.New(3)})
	require.NoError(t, source.Reserve(logger, writer, ClaimIdentifier{UID: "claim"}, fullClaimRequest(0, 1), false))
	require.Equal(t, initialBootID, readAllocationCheckpoint(t, writer).Meta.BootID)

	// fake driver restaret
	reader, err := checkpoint.NewManager(logger, dir, "allocation_state")
	require.NoError(t, err)
	require.Equal(t, initialBootID, reader.GetBootID())
	target := NewAllocationState(topology, AllocationStateConfig{NodeName: "boot-test", ReservedCPUs: cpuset.New(3)})
	restored, err := target.LoadState(logger, reader)
	require.NoError(t, err)
	require.True(t, restored)
	cpus, found := target.GetResourceClaimAllocation("claim")
	require.True(t, found)
	require.Equal(t, "0-1", cpus.String())
	require.Equal(t, source.Snapshot(), target.Snapshot())
	require.Equal(t, "0-1", target.GetPreparedCPUs().String())
	require.Equal(t, "2", target.GetSharedCPUs().String())
}

func TestAllocationStateLoadStateDifferentBootID(t *testing.T) {
	const initialBootID = "f8425f61-6408-4e07-8dfe-717b60b682b6" // random valid UUIDv4, no special meaning
	const currentBootID = "ee87c745-2600-4f09-a297-b003a6d28016" // ditto

	logger := testr.New(t)
	root := t.TempDir()
	t.Setenv("HOST_ROOT", root)
	bootIDPath := filepath.Join(root, "proc", "sys", "kernel", "random", "boot_id")
	require.NoError(t, os.MkdirAll(filepath.Dir(bootIDPath), 0o755))
	require.NoError(t, os.WriteFile(bootIDPath, []byte(initialBootID+"\n"), 0o600))

	dir := t.TempDir()
	writer, err := checkpoint.NewManager(logger, dir, "allocation_state")
	require.NoError(t, err)
	topology := newLoadStateTestTopology()
	source := NewAllocationState(topology, AllocationStateConfig{NodeName: "boot-test", ReservedCPUs: cpuset.New(3)})
	require.NoError(t, source.Reserve(logger, writer, ClaimIdentifier{UID: "claim"}, fullClaimRequest(0, 1), false))
	require.Equal(t, initialBootID, readAllocationCheckpoint(t, writer).Meta.BootID)

	// fake node restart
	require.NoError(t, os.WriteFile(bootIDPath, []byte(currentBootID+"\n"), 0o600))
	reader, err := checkpoint.NewManager(logger, dir, "allocation_state")
	require.NoError(t, err)
	require.Equal(t, currentBootID, reader.GetBootID())
	target, verifyPristine := newAllocationStateForLoadStateTest("boot-test", topology, cpuset.New(3))
	restored, err := target.LoadState(logger, reader)
	require.NoError(t, err)
	require.False(t, restored)
	_, found := target.GetResourceClaimAllocation("claim")
	require.False(t, found)
	verifyPristine(t, target)
}
