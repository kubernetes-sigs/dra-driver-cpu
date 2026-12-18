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

package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"
)

// testBootID is a valid UUID used to fake the kernel boot ID. No special meaning.
const testBootID = "67318ffa-61f1-4450-8e1d-2a8e6688c683"

type writeObservation struct {
	err     error
	elapsed time.Duration
}

type recordingRecorder struct {
	writes     []writeObservation
	serialized []writeObservation
	stores     int
	loads      int
}

func (r *recordingRecorder) RecordCheckpointWrite(err error, elapsed time.Duration) {
	r.writes = append(r.writes, writeObservation{err: err, elapsed: elapsed})
}

func (r *recordingRecorder) RecordCheckpointStore(error, time.Duration) { r.stores++ }

func (r *recordingRecorder) RecordCheckpointSerialize(err error, elapsed time.Duration) {
	r.serialized = append(r.serialized, writeObservation{err: err, elapsed: elapsed})
}
func (r *recordingRecorder) RecordCheckpointLoad(error, time.Duration) { r.loads++ }

// stubCheckpoint is a checkpoint whose serialization outcome the test controls.
type stubCheckpoint struct {
	marshalErr error
}

func (c stubCheckpoint) MarshalCheckpoint() ([]byte, error) {
	if c.marshalErr != nil {
		return nil, c.marshalErr
	}
	return []byte("payload"), nil
}

func (stubCheckpoint) UnmarshalCheckpoint([]byte) error { return nil }
func (stubCheckpoint) VerifyChecksum() error            { return nil }

// setFakeProcfs points the boot ID lookup at a temporary procfs-like tree, so the
// manager can be constructed on a host without /proc.
func setFakeProcfs(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOST_ROOT", root)
	bootIDPath := filepath.Join(root, "proc", "sys", "kernel", "random", "boot_id")
	require.NoError(t, os.MkdirAll(filepath.Dir(bootIDPath), 0o755))
	require.NoError(t, os.WriteFile(bootIDPath, []byte(testBootID+"\n"), 0o600))
}

func TestCreateCheckpointRecordsWrite(t *testing.T) {
	setFakeProcfs(t)
	recorder := &recordingRecorder{}
	manager, err := NewManagerWithRecorder(testr.New(t), t.TempDir(), recorder)
	require.NoError(t, err)

	require.NoError(t, manager.CreateCheckpoint("test-key", stubCheckpoint{}))

	require.Len(t, recorder.writes, 1)
	require.NoError(t, recorder.writes[0].err)
	require.GreaterOrEqual(t, recorder.writes[0].elapsed, time.Duration(0))

	// The serialization is measured separately, and cannot outlast the write.
	require.Len(t, recorder.serialized, 1)
	require.NoError(t, recorder.serialized[0].err)
	require.LessOrEqual(t, recorder.serialized[0].elapsed, recorder.writes[0].elapsed)
}

func TestCreateCheckpointRecordsWriteOnSerializationFailure(t *testing.T) {
	setFakeProcfs(t)
	recorder := &recordingRecorder{}
	manager, err := NewManagerWithRecorder(testr.New(t), t.TempDir(), recorder)
	require.NoError(t, err)

	err = manager.CreateCheckpoint("test-key", stubCheckpoint{marshalErr: errors.New("cannot serialize")})
	require.Error(t, err)

	require.Len(t, recorder.writes, 1)
	require.Error(t, recorder.writes[0].err)
	require.Len(t, recorder.serialized, 1)
	require.Error(t, recorder.serialized[0].err)
}

func TestCreateCheckpointRecordsWriteOnStoreFailure(t *testing.T) {
	setFakeProcfs(t)
	recorder := &recordingRecorder{}
	manager, err := NewManagerWithRecorder(testr.New(t), t.TempDir(), recorder)
	require.NoError(t, err)

	// The key charset is validated before the write reaches the file store.
	err = manager.CreateCheckpoint("../invalid", stubCheckpoint{})
	require.Error(t, err)

	require.Len(t, recorder.writes, 1)
	require.Error(t, recorder.writes[0].err)
}

func TestManagerWithoutRecorderDoesNotPanic(t *testing.T) {
	setFakeProcfs(t)
	manager, err := NewManager(testr.New(t), t.TempDir())
	require.NoError(t, err)
	require.NotNil(t, manager.Recorder())

	require.NoError(t, manager.CreateCheckpoint("test-key", stubCheckpoint{}))
}

func TestNoopManagerReportsToNoopRecorder(t *testing.T) {
	manager := NewNOOPManager()
	require.NotNil(t, manager.Recorder())

	require.NoError(t, manager.CreateCheckpoint("test-key", stubCheckpoint{}))
}

func TestNewManagerWithRecorderTreatsNilAsNoop(t *testing.T) {
	setFakeProcfs(t)
	manager, err := NewManagerWithRecorder(testr.New(t), t.TempDir(), nil)
	require.NoError(t, err)
	require.NotNil(t, manager.Recorder())
}

func TestGetCheckpointDoesNotRecordWrite(t *testing.T) {
	setFakeProcfs(t)
	recorder := &recordingRecorder{}
	manager, err := NewManagerWithRecorder(testr.New(t), t.TempDir(), recorder)
	require.NoError(t, err)

	require.NoError(t, manager.CreateCheckpoint("test-key", stubCheckpoint{}))
	recorder.writes = nil
	recorder.serialized = nil

	err = manager.GetCheckpoint("test-key", &stubCheckpoint{})
	require.NoError(t, err)

	require.Empty(t, recorder.writes, "reads must not be reported as writes")
	require.Empty(t, recorder.serialized, "reads must not be reported as serializations")
}

func TestCreateCheckpointRecordsEveryConcurrentWrite(t *testing.T) {
	setFakeProcfs(t)
	recorder := &recordingRecorder{}
	manager, err := NewManagerWithRecorder(testr.New(t), t.TempDir(), recorder)
	require.NoError(t, err)

	const writers = 16
	done := make(chan struct{}, writers)
	for range writers {
		go func() {
			defer func() { done <- struct{}{} }()
			// The key is the same on purpose: the manager serializes the writes.
			_ = manager.CreateCheckpoint("test-key", stubCheckpoint{})
		}()
	}
	for range writers {
		<-done
	}

	require.Len(t, recorder.writes, writers)
}
