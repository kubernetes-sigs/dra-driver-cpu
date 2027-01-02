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

// newMetricsTestManager returns a real file-backed manager with a faked kernel
// boot ID, so the test does not need a real procfs.
func newMetricsTestManager(t *testing.T, recorder *storeMetricsRecorder) checkpoint.Manager {
	t.Helper()

	root := t.TempDir()
	t.Setenv("HOST_ROOT", root)
	bootIDPath := filepath.Join(root, "proc", "sys", "kernel", "random", "boot_id")
	require.NoError(t, os.MkdirAll(filepath.Dir(bootIDPath), 0o755))
	require.NoError(t, os.WriteFile(bootIDPath, []byte(metricsBootID+"\n"), 0o600))

	manager, err := checkpoint.NewManager(testr.New(t), t.TempDir(), "allocation_state", checkpoint.WithRecorder(recorder))
	require.NoError(t, err)
	return manager
}

func TestStoreStateRecordsStoreMetric(t *testing.T) {
	recorder := &storeMetricsRecorder{}
	manager := newMetricsTestManager(t, recorder)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-store-metric",
		ReservedCPUs: cpuset.New(3),
	})

	require.NoError(t, state.StoreState(testr.New(t), manager))

	require.Len(t, recorder.stores, 1)
	require.NoError(t, recorder.stores[0].err)
	require.GreaterOrEqual(t, recorder.stores[0].elapsed, time.Duration(0))
}

func TestReserveRecordsStoreMetric(t *testing.T) {
	recorder := &storeMetricsRecorder{}
	manager := newMetricsTestManager(t, recorder)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-reserve-metric",
		ReservedCPUs: cpuset.New(3),
	})

	require.NoError(t, state.Reserve(testr.New(t), manager, ClaimIdentifier{
		UID:   types.UID("claim-1"),
		Claim: types.NamespacedName{Namespace: "workloads", Name: "claim-claim-1"},
	}, map[string]cpuset.CPUSet{"": cpuset.New(0, 1)}, false))

	require.Len(t, recorder.stores, 1)
	require.NoError(t, recorder.stores[0].err)
}

func TestStoreStateRecordsStoreMetricOnFailure(t *testing.T) {
	recorder := &storeMetricsRecorder{}
	manager := newMetricsTestManager(t, recorder)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-store-failure",
		ReservedCPUs: cpuset.New(3),
	})

	failing := &failingStoreRecorderManager{
		Manager: manager,
		err:     errors.New("injected checkpoint write failure"),
	}

	require.Error(t, state.StoreState(testr.New(t), failing))

	require.Len(t, recorder.stores, 1)
	require.Error(t, recorder.stores[0].err)
}

// failingStoreRecorderManager fails the checkpoint write so the failure can be
// observed.
type failingStoreRecorderManager struct {
	checkpoint.Manager
	err error
}

func (m *failingStoreRecorderManager) Save(checkpoint.Checkpoint) error {
	return m.err
}

func TestLoadStateDoesNotRecordMetricWithoutCheckpoint(t *testing.T) {
	recorder := &storeMetricsRecorder{}
	manager := newMetricsTestManager(t, recorder)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-load-missing",
		ReservedCPUs: cpuset.New(3),
	})

	loaded, err := state.LoadState(testr.New(t), manager)
	require.NoError(t, err)
	require.False(t, loaded)

	require.Empty(t, recorder.loads)
}

func TestLoadStateDoesNotRecordMetricForPreviousBoot(t *testing.T) {
	recorder := &storeMetricsRecorder{}
	manager := newMetricsTestManager(t, recorder)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-load-previous-boot",
		ReservedCPUs: cpuset.New(3),
	})

	cp := newAllocationStateCheckpoint()
	cp.Meta = allocationStateCheckpointMeta{
		Version:             allocationStateCheckpointVersion,
		NodeName:            state.nodeName,
		ReservedCPUs:        state.reservedCPUs.String(),
		TopologyFingerprint: state.topologyFingerprint,
		BootID:              metricsPreviousBootID,
	}
	require.NoError(t, manager.Save(cp))

	loaded, err := state.LoadState(testr.New(t), manager)
	require.NoError(t, err)
	require.False(t, loaded)

	require.Empty(t, recorder.loads)
}

func TestLoadStateRecordsLoadMetric(t *testing.T) {
	recorder := &storeMetricsRecorder{}
	manager := newMetricsTestManager(t, recorder)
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

	require.Len(t, recorder.loads, 1)
	require.NoError(t, recorder.loads[0].err)
	require.GreaterOrEqual(t, recorder.loads[0].elapsed, time.Duration(0))
}

func TestLoadStateRecordsLoadMetricOnTopologyChange(t *testing.T) {
	recorder := &storeMetricsRecorder{}
	manager := newMetricsTestManager(t, recorder)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-load-topology",
		ReservedCPUs: cpuset.New(3),
	})

	cp := newAllocationStateCheckpoint()
	cp.Meta = allocationStateCheckpointMeta{
		Version:             allocationStateCheckpointVersion,
		NodeName:            state.nodeName,
		ReservedCPUs:        state.reservedCPUs.String(),
		TopologyFingerprint: "not-the-current-fingerprint",
		BootID:              metricsBootID,
	}
	require.NoError(t, manager.Save(cp))

	_, err := state.LoadState(testr.New(t), manager)
	require.ErrorIs(t, err, ErrTopologyChanged)

	require.Len(t, recorder.loads, 1)
	require.ErrorIs(t, recorder.loads[0].err, ErrTopologyChanged)
}

func TestLoadStateRecordsLoadMetricOnReadFailure(t *testing.T) {
	recorder := &storeMetricsRecorder{}
	manager := newMetricsTestManager(t, recorder)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-load-read-failure",
		ReservedCPUs: cpuset.New(3),
	})

	require.NoError(t, os.WriteFile(manager.GetPath(), []byte("not a checkpoint"), 0o600))

	_, err := state.LoadState(testr.New(t), manager)
	require.Error(t, err)

	require.Len(t, recorder.loads, 1)
	require.Error(t, recorder.loads[0].err)
}

func TestStoreFailureRecordsBothWriteAndStore(t *testing.T) {
	recorder := &storeMetricsRecorder{}
	manager := newMetricsTestManager(t, recorder)
	state := NewAllocationState(newLoadStateTestTopology(), AllocationStateConfig{
		NodeName:     "test-node-nested-failure",
		ReservedCPUs: cpuset.New(3),
	})

	// Replace the checkpoint directory with a regular file, so creating the
	// temporary file fails regardless of the user the test runs as.
	dir := filepath.Dir(manager.GetPath())
	require.NoError(t, os.RemoveAll(dir))
	require.NoError(t, os.WriteFile(dir, nil, 0o600))

	require.Error(t, state.StoreState(testr.New(t), manager))

	require.Len(t, recorder.stores, 1)
	require.Error(t, recorder.stores[0].err)
	// The write level reports the same failure: the two metrics nest by design.
	require.Len(t, recorder.writes, 1)
	require.Error(t, recorder.writes[0].err)
}
