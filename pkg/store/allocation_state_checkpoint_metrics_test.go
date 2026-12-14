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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/checkpoint"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/cpuset"
)

// Kernel boot ID fixtures, generated with uuidgen.
const (
	metricsBootID         = "9e3fc7cc-f38f-428b-8653-66ffea9f4b08"
	metricsPreviousBootID = "cd9476fd-7dc1-428d-a5f9-5a6a88cdc3ae"
)

type metricsObservation struct {
	err     error
	elapsed time.Duration
}

type storeMetricsRecorder struct {
	writes []metricsObservation
	stores []metricsObservation
	loads  []metricsObservation
}

func (r *storeMetricsRecorder) RecordCheckpointWrite(err error, elapsed time.Duration) {
	r.writes = append(r.writes, metricsObservation{err: err, elapsed: elapsed})
}

func (r *storeMetricsRecorder) RecordCheckpointSerialize(error, time.Duration) {}

func (r *storeMetricsRecorder) RecordCheckpointStore(err error, elapsed time.Duration) {
	r.stores = append(r.stores, metricsObservation{err: err, elapsed: elapsed})
}

func (r *storeMetricsRecorder) RecordCheckpointLoad(err error, elapsed time.Duration) {
	r.loads = append(r.loads, metricsObservation{err: err, elapsed: elapsed})
}

// metricsManager is a checkpoint manager whose recorder the test can inspect.
type metricsManager struct {
	checkpoint.Manager
	recorder *storeMetricsRecorder
}

func (m *metricsManager) Recorder() checkpoint.Recorder {
	return m.recorder
}

// newMetricsTestManager returns a real file-backed manager with a faked kernel
// boot ID, so the test does not need a real procfs.
func newMetricsTestManager(t *testing.T) *metricsManager {
	t.Helper()

	root := t.TempDir()
	t.Setenv("HOST_ROOT", root)
	bootIDPath := filepath.Join(root, "proc", "sys", "kernel", "random", "boot_id")
	require.NoError(t, os.MkdirAll(filepath.Dir(bootIDPath), 0o755))
	require.NoError(t, os.WriteFile(bootIDPath, []byte(metricsBootID+"\n"), 0o600))

	manager, err := checkpoint.NewManager(testr.New(t), t.TempDir())
	require.NoError(t, err)

	return &metricsManager{Manager: manager, recorder: &storeMetricsRecorder{}}
}

func TestStoreStateRecordsStoreMetric(t *testing.T) {
	manager := newMetricsTestManager(t)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-store-metric",
		ReservedCPUs: cpuset.New(3),
	})

	require.NoError(t, state.StoreState(testr.New(t), manager))

	require.Len(t, manager.recorder.stores, 1)
	require.NoError(t, manager.recorder.stores[0].err)
	require.GreaterOrEqual(t, manager.recorder.stores[0].elapsed, time.Duration(0))
}

func TestReserveRecordsStoreMetric(t *testing.T) {
	manager := newMetricsTestManager(t)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-reserve-metric",
		ReservedCPUs: cpuset.New(3),
	})

	require.NoError(t, state.Reserve(testr.New(t), manager, ClaimIdentifier{
		UID:   types.UID("claim-1"),
		Claim: types.NamespacedName{Namespace: "workloads", Name: "claim-claim-1"},
	}, map[string]cpuset.CPUSet{"": cpuset.New(0, 1)}, false))

	require.Len(t, manager.recorder.stores, 1)
	require.NoError(t, manager.recorder.stores[0].err)
}

func TestStoreStateRecordsStoreMetricOnFailure(t *testing.T) {
	manager := newMetricsTestManager(t)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-store-failure",
		ReservedCPUs: cpuset.New(3),
	})

	failing := &failingStoreRecorderManager{
		Manager:  manager.Manager,
		recorder: manager.recorder,
		err:      errors.New("injected checkpoint write failure"),
	}

	require.Error(t, state.StoreState(testr.New(t), failing))

	require.Len(t, manager.recorder.stores, 1)
	require.Error(t, manager.recorder.stores[0].err)
}

// failingStoreRecorderManager fails the checkpoint write while still exposing the
// test recorder, so the failure can be observed.
type failingStoreRecorderManager struct {
	checkpoint.Manager
	recorder *storeMetricsRecorder
	err      error
}

func (m *failingStoreRecorderManager) CreateCheckpoint(string, checkpoint.Checkpoint) error {
	return m.err
}

func (m *failingStoreRecorderManager) Recorder() checkpoint.Recorder {
	return m.recorder
}

func TestLoadStateDoesNotRecordMetricWithoutCheckpoint(t *testing.T) {
	manager := newMetricsTestManager(t)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-load-missing",
		ReservedCPUs: cpuset.New(3),
	})

	loaded, err := state.LoadState(testr.New(t), manager)
	require.NoError(t, err)
	require.False(t, loaded)

	require.Empty(t, manager.recorder.loads)
}

func TestLoadStateDoesNotRecordMetricForPreviousBoot(t *testing.T) {
	manager := newMetricsTestManager(t)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-load-previous-boot",
		ReservedCPUs: cpuset.New(3),
	})

	require.NoError(t, manager.CreateCheckpoint(allocationCheckpointName, &AllocationStateCheckpoint{
		checkpointData: allocationStateCheckpointData{
			Meta: allocationStateCheckpointMeta{
				Version:             allocationStateCheckpointVersion,
				NodeName:            state.nodeName,
				ReservedCPUs:        state.reservedCPUs.String(),
				TopologyFingerprint: state.topologyFingerprint,
				BootID:              metricsPreviousBootID,
			},
		},
	}))

	loaded, err := state.LoadState(testr.New(t), manager)
	require.NoError(t, err)
	require.False(t, loaded)

	require.Empty(t, manager.recorder.loads)
}

func TestLoadStateRecordsLoadMetric(t *testing.T) {
	manager := newMetricsTestManager(t)
	const nodeName = "test-node-load-metric"

	source := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     nodeName,
		ReservedCPUs: cpuset.New(3),
	})
	require.NoError(t, source.Reserve(testr.New(t), manager, ClaimIdentifier{
		UID:   types.UID("claim-1"),
		Claim: types.NamespacedName{Namespace: "workloads", Name: "claim-claim-1"},
	}, map[string]cpuset.CPUSet{"": cpuset.New(0, 1)}, false))

	target := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     nodeName,
		ReservedCPUs: cpuset.New(3),
	})

	loaded, err := target.LoadState(testr.New(t), manager)
	require.NoError(t, err)
	require.True(t, loaded)

	require.Len(t, manager.recorder.loads, 1)
	require.NoError(t, manager.recorder.loads[0].err)
	require.GreaterOrEqual(t, manager.recorder.loads[0].elapsed, time.Duration(0))
}

func TestLoadStateRecordsLoadMetricOnTopologyChange(t *testing.T) {
	manager := newMetricsTestManager(t)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-load-topology",
		ReservedCPUs: cpuset.New(3),
	})

	require.NoError(t, manager.CreateCheckpoint(allocationCheckpointName, &AllocationStateCheckpoint{
		checkpointData: allocationStateCheckpointData{
			Meta: allocationStateCheckpointMeta{
				Version:             allocationStateCheckpointVersion,
				NodeName:            state.nodeName,
				ReservedCPUs:        state.reservedCPUs.String(),
				TopologyFingerprint: "not-the-current-fingerprint",
				BootID:              metricsBootID,
			},
		},
	}))

	_, err := state.LoadState(testr.New(t), manager)
	require.ErrorIs(t, err, ErrTopologyChanged)

	require.Len(t, manager.recorder.loads, 1)
	require.ErrorIs(t, manager.recorder.loads[0].err, ErrTopologyChanged)
}

func TestLoadStateRecordsLoadMetricOnReadFailure(t *testing.T) {
	manager := newMetricsTestManager(t)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-load-read-failure",
		ReservedCPUs: cpuset.New(3),
	})

	chkPath := filepath.Join(manager.CheckpointPath(), allocationCheckpointName)
	require.NoError(t, os.WriteFile(chkPath, []byte("not a checkpoint"), 0o600))

	_, err := state.LoadState(testr.New(t), manager)
	require.Error(t, err)

	require.Len(t, manager.recorder.loads, 1)
	require.Error(t, manager.recorder.loads[0].err)
}

// newManagerWithSharedRecorder builds a real manager which reports to recorder,
// and a wrapper which exposes the same recorder to the store layer. That way a
// single observation stream captures both the write and the store level.
func newManagerWithSharedRecorder(t *testing.T, recorder *storeMetricsRecorder) *sharedRecorderManager {
	t.Helper()

	root := t.TempDir()
	t.Setenv("HOST_ROOT", root)
	bootIDPath := filepath.Join(root, "proc", "sys", "kernel", "random", "boot_id")
	require.NoError(t, os.MkdirAll(filepath.Dir(bootIDPath), 0o755))
	require.NoError(t, os.WriteFile(bootIDPath, []byte(metricsBootID+"\n"), 0o600))

	dir := t.TempDir()
	manager, err := checkpoint.NewManager(testr.New(t), dir, checkpoint.WithRecorder(recorder))
	require.NoError(t, err)

	return &sharedRecorderManager{Manager: manager, recorder: recorder, dir: dir}
}

// sharedRecorderManager lets a test break the checkpoint directory while keeping
// the recorder visible.
type sharedRecorderManager struct {
	checkpoint.Manager
	recorder *storeMetricsRecorder
	dir      string
}

func (m *sharedRecorderManager) Recorder() checkpoint.Recorder {
	return m.recorder
}

func TestStoreFailureRecordsBothWriteAndStore(t *testing.T) {
	recorder := &storeMetricsRecorder{}
	manager := newManagerWithSharedRecorder(t, recorder)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-nested-failure",
		ReservedCPUs: cpuset.New(3),
	})

	// Replace the checkpoint directory with a regular file, so creating the
	// temporary file fails regardless of the user the test runs as.
	require.NoError(t, os.RemoveAll(manager.dir))
	require.NoError(t, os.WriteFile(manager.dir, nil, 0o600))

	require.Error(t, state.StoreState(testr.New(t), manager))

	require.Len(t, recorder.stores, 1)
	require.Error(t, recorder.stores[0].err)
	// The write level reports the same failure: the two metrics nest by design.
	require.Len(t, recorder.writes, 1)
	require.Error(t, recorder.writes[0].err)
}
