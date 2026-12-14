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

// metricsBootID is a valid UUID used to fake the kernel boot ID. No special meaning.
const metricsBootID = "0b0a4c3d-6d9e-4f4c-9f6c-1d0a5b2e7c11"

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

func newMetricsTestState(nodeName string) *AllocationState {
	return NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     nodeName,
		ReservedCPUs: cpuset.New(3),
	})
}

func reserveTestClaim(t *testing.T, state *AllocationState, manager checkpoint.Manager, uid string) {
	t.Helper()

	claim := ClaimIdentifier{
		UID:   types.UID(uid),
		Claim: types.NamespacedName{Namespace: "workloads", Name: "claim-" + uid},
	}
	require.NoError(t, state.Reserve(testr.New(t), manager, claim, map[string]cpuset.CPUSet{"": cpuset.New(0, 1)}, false))
}

func TestStoreStateRecordsStoreMetric(t *testing.T) {
	manager := newMetricsTestManager(t)
	state := newMetricsTestState("test-node-store-metric")

	reserveTestClaim(t, state, manager, "claim-1")
	manager.recorder.stores = nil // drop the sample recorded by Reserve

	require.NoError(t, state.StoreState(testr.New(t), manager))

	require.Len(t, manager.recorder.stores, 1)
	require.NoError(t, manager.recorder.stores[0].err)
	require.GreaterOrEqual(t, manager.recorder.stores[0].elapsed, time.Duration(0))
}

func TestReserveRecordsStoreMetric(t *testing.T) {
	manager := newMetricsTestManager(t)
	state := newMetricsTestState("test-node-reserve-metric")

	reserveTestClaim(t, state, manager, "claim-1")

	require.Len(t, manager.recorder.stores, 1)
	require.NoError(t, manager.recorder.stores[0].err)
}

func TestStoreStateRecordsStoreMetricOnFailure(t *testing.T) {
	manager := newMetricsTestManager(t)
	state := newMetricsTestState("test-node-store-failure")
	reserveTestClaim(t, state, manager, "claim-1")
	manager.recorder.stores = nil

	failing := &failingStoreRecorderManager{
		Manager:  manager.Manager,
		recorder: manager.recorder,
		err:      errors.New("disk is on fire"),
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
	state := newMetricsTestState("test-node-load-missing")

	loaded, err := state.LoadState(testr.New(t), manager)
	require.NoError(t, err)
	require.False(t, loaded)

	require.Empty(t, manager.recorder.loads)
}

func TestLoadStateDoesNotRecordMetricForPreviousBoot(t *testing.T) {
	manager := newMetricsTestManager(t)
	state := newMetricsTestState("test-node-load-previous-boot")

	writeCheckpointForTest(t, manager, allocationStateCheckpointData{
		Meta: allocationStateCheckpointMeta{
			Version:             allocationStateCheckpointVersion,
			NodeName:            state.nodeName,
			ReservedCPUs:        state.reservedCPUs.String(),
			TopologyFingerprint: state.topologyFingerprint,
			BootID:              "bf9731e2-5eae-424d-8b9d-db7955ee523f", // a different boot
		},
	})

	loaded, err := state.LoadState(testr.New(t), manager)
	require.NoError(t, err)
	require.False(t, loaded)

	require.Empty(t, manager.recorder.loads)
}

func TestLoadStateRecordsLoadMetric(t *testing.T) {
	manager := newMetricsTestManager(t)
	nodeName := "test-node-load-metric"

	source := newMetricsTestState(nodeName)
	reserveTestClaim(t, source, manager, "claim-1")

	target := newMetricsTestState(nodeName)
	manager.recorder.loads = nil

	loaded, err := target.LoadState(testr.New(t), manager)
	require.NoError(t, err)
	require.True(t, loaded)

	require.Len(t, manager.recorder.loads, 1)
	require.NoError(t, manager.recorder.loads[0].err)
	require.GreaterOrEqual(t, manager.recorder.loads[0].elapsed, time.Duration(0))
}

func TestLoadStateRecordsLoadMetricOnTopologyChange(t *testing.T) {
	manager := newMetricsTestManager(t)
	state := newMetricsTestState("test-node-load-topology")

	writeCheckpointForTest(t, manager, allocationStateCheckpointData{
		Meta: allocationStateCheckpointMeta{
			Version:             allocationStateCheckpointVersion,
			NodeName:            state.nodeName,
			ReservedCPUs:        state.reservedCPUs.String(),
			TopologyFingerprint: "not-the-current-fingerprint",
			BootID:              metricsBootID,
		},
	})

	_, err := state.LoadState(testr.New(t), manager)
	require.ErrorIs(t, err, ErrTopologyChanged)

	require.Len(t, manager.recorder.loads, 1)
	require.ErrorIs(t, manager.recorder.loads[0].err, ErrTopologyChanged)
}

func TestLoadStateRecordsLoadMetricOnReadFailure(t *testing.T) {
	manager := newMetricsTestManager(t)
	state := newMetricsTestState("test-node-load-read-failure")

	chkPath := filepath.Join(manager.CheckpointPath(), allocationCheckpointName)
	require.NoError(t, os.WriteFile(chkPath, []byte("not a checkpoint"), 0o600))

	_, err := state.LoadState(testr.New(t), manager)
	require.Error(t, err)

	require.Len(t, manager.recorder.loads, 1)
	require.Error(t, manager.recorder.loads[0].err)
}

func writeCheckpointForTest(t *testing.T, manager checkpoint.Manager, data allocationStateCheckpointData) {
	t.Helper()

	require.NoError(t, manager.CreateCheckpoint(allocationCheckpointName, &AllocationStateCheckpoint{
		checkpointData: data,
	}))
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
	manager, err := checkpoint.NewManagerWithRecorder(testr.New(t), dir, recorder)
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
	state := newMetricsTestState("test-node-nested-failure")
	reserveTestClaim(t, state, manager, "claim-1")
	recorder.writes = nil
	recorder.stores = nil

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
