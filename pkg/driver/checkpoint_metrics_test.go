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

package driver

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/cpuinfo"
	cpumetrics "github.com/kubernetes-sigs/dra-driver-cpu/pkg/metrics"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/store"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/cpuset"
)

// checkpointRecorder is a Recorder which counts the persistence observations,
// so a test can assert the driver wired it through to the checkpoint manager.
type checkpointRecorder struct {
	Recorder
	writes     int
	serializes int
	stores     int
	loads      int
}

func (r *checkpointRecorder) RecordCheckpointWrite(error, time.Duration)     { r.writes++ }
func (r *checkpointRecorder) RecordCheckpointSerialize(error, time.Duration) { r.serializes++ }
func (r *checkpointRecorder) RecordCheckpointStore(error, time.Duration)     { r.stores++ }
func (r *checkpointRecorder) RecordCheckpointLoad(error, time.Duration)      { r.loads++ }

func newCheckpointMetricsDriver(t *testing.T, recorder Recorder) *CPUDriver {
	t.Helper()

	infos := mockCPUInfos_SingleSocket_4CPUS_HT
	providers := Providers{
		CPUInfo: &cpuinfo.MockCPUInfoProvider{CPUInfos: infos},
		SysFS:   testSysFS(infos),
	}
	drv, err := New(testr.New(t), providers, &Config{
		DriverName:    testDriverName,
		NodeName:      testNodeName,
		CheckpointDir: filepath.Join(t.TempDir(), "checkpoints"),
		Metrics:       recorder,
	})
	require.NoError(t, err)
	return drv
}

func TestNewWiresMetricsRecorderIntoCheckpointManager(t *testing.T) {
	setTestBootID(t)
	recorder := &checkpointRecorder{Recorder: cpumetrics.Noop()}

	drv := newCheckpointMetricsDriver(t, recorder)

	require.Same(t, recorder, drv.checkpointMgr.Recorder(), "the checkpoint manager must report to the driver recorder")

	require.NoError(t, drv.allocationState.Reserve(testr.New(t), drv.checkpointMgr, store.ClaimIdentifier{UID: "claim-1"}, fullClaimRequest(cpuset.New(0, 1)), false))
	require.Positive(t, recorder.stores, "reserving a claim must be observed by the injected recorder")
	require.Positive(t, recorder.writes, "the checkpoint write must be observed by the injected recorder")
	require.Positive(t, recorder.serializes, "the checkpoint serialization must be observed by the injected recorder")
}

func TestNewFallsBackToNoopRecorderWithoutMetrics(t *testing.T) {
	setTestBootID(t)

	drv := newCheckpointMetricsDriver(t, nil)

	require.NotNil(t, drv.checkpointMgr.Recorder())
	require.NotPanics(t, func() {
		require.NoError(t, drv.allocationState.Reserve(testr.New(t), drv.checkpointMgr, store.ClaimIdentifier{UID: "claim-1"}, fullClaimRequest(cpuset.New(0, 1)), false))
	})
}
