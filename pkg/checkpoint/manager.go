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

// taken from k/k @ 975cf3742dec751d579f525c490b281fe927fa5d:
// includes code from
// - pkg/kubelet/checkpointmanager
// - pkg/kubelet/checkpointmanager/checksum
// - pkg/kubelet/checkpointmanager/errors.

package checkpoint

import (
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/cpuinfo"
	"k8s.io/utils/dump"
)

// Checkpoint provides the process checkpoint data.
type Checkpoint interface {
	MarshalCheckpoint() ([]byte, error)
	UnmarshalCheckpoint(blob []byte) error
	VerifyChecksum() error
}

// Recorder receives observations about the checkpoint persistence path. It is
// defined here, in the package which reports the observations, so that this
// package does not depend on the metrics implementation; the implementation
// lives in pkg/metrics and is injected through WithRecorder.
//
// Implementations must be safe for concurrent use: the manager reports while
// holding its own mutex, and the allocation state reports while holding its
// state mutex.
type Recorder interface {
	// RecordCheckpointWrite reports one checkpoint write, from the checkpoint
	// serialization to the completed file write. The wait for the manager mutex
	// is excluded.
	RecordCheckpointWrite(err error, elapsed time.Duration)
	// RecordCheckpointSerialize reports the serialization part of one checkpoint
	// write, so the encoding cost stays separable from the storage cost.
	RecordCheckpointSerialize(err error, elapsed time.Duration)
	// RecordCheckpointStore reports one allocation state store operation, which
	// includes the boot ID check, the checkpoint construction, the serialization
	// and the file write.
	RecordCheckpointStore(err error, elapsed time.Duration)
	// RecordCheckpointLoad reports one attempt to load the allocation state
	// checkpoint.
	RecordCheckpointLoad(err error, elapsed time.Duration)
}

// noopRecorder discards every observation.
type noopRecorder struct{}

func (noopRecorder) RecordCheckpointWrite(error, time.Duration)     {}
func (noopRecorder) RecordCheckpointSerialize(error, time.Duration) {}
func (noopRecorder) RecordCheckpointStore(error, time.Duration)     {}
func (noopRecorder) RecordCheckpointLoad(error, time.Duration)      {}

// NoopRecorder returns a Recorder which discards every observation. It is what
// the manager reports to when persistence metrics are not wanted, which is the
// case for the disabled-persistence manager and for most tests.
func NoopRecorder() Recorder {
	return noopRecorder{}
}

// Manager provides the interface to manage checkpoints.
type Manager interface {
	// CreateCheckpoint persists checkpoint in CheckpointStore. checkpointKey is the key for utilstore to locate checkpoint.
	// For file backed utilstore, checkpointKey is the file name to write the checkpoint data.
	CreateCheckpoint(checkpointKey string, checkpoint Checkpoint) error
	// GetCheckpoint retrieves checkpoint from CheckpointStore.
	GetCheckpoint(checkpointKey string, checkpoint Checkpoint) error
	// RemoveCheckpoint will not return error if checkpoint does not exist.
	RemoveCheckpoint(checkpointKey string) error
	// ListCheckpoints returns the list of existing checkpoints.
	ListCheckpoints() ([]string, error)
	// CheckpointPath returns the directory backing the manager, or an empty
	// string when checkpoint persistence is disabled.
	CheckpointPath() string
	// GetBootID returns the kernel boot ID, or an empty string if it could not be read.
	GetBootID() string
	// Recorder returns the recorder persistence observations are reported to.
	// It never returns nil.
	Recorder() Recorder
}

type noopImpl struct {
	bootID   string
	recorder Recorder
}

func (mgr noopImpl) CreateCheckpoint(checkpointKey string, checkpoint Checkpoint) error {
	return nil
}

func (mgr noopImpl) GetCheckpoint(checkpointKey string, checkpoint Checkpoint) error {
	return ErrCheckpointNotFound
}

func (mgr noopImpl) RemoveCheckpoint(checkpointKey string) error {
	return nil
}

func (mgr noopImpl) ListCheckpoints() ([]string, error) {
	return nil, nil
}

func (mgr noopImpl) CheckpointPath() string {
	return ""
}

func (mgr noopImpl) GetBootID() string {
	return mgr.bootID
}

func (mgr noopImpl) Recorder() Recorder {
	return mgr.recorder
}

func NewNOOPManager() Manager {
	return noopImpl{
		bootID:   uuid.New().String(),
		recorder: NoopRecorder(),
	}
}

type impl struct {
	path     string
	bootID   string
	store    *fileStore
	recorder Recorder
	mutex    sync.Mutex
}

// Option configures the checkpoint manager returned by NewManager.
type Option func(*managerOptions)

type managerOptions struct {
	recorder Recorder
}

// WithRecorder makes the manager report persistence observations to recorder.
// A nil recorder is ignored, which leaves the default no-op recorder in place.
func WithRecorder(recorder Recorder) Option {
	return func(opts *managerOptions) {
		if recorder != nil {
			opts.recorder = recorder
		}
	}
}

// NewManager returns a new instance of a checkpoint manager. Without options
// the manager reports no persistence metrics.
func NewManager(logger logr.Logger, checkpointDir string, opts ...Option) (Manager, error) {
	options := managerOptions{
		recorder: NoopRecorder(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}

	bootIDPath := filepath.Join(cpuinfo.ProcfsRoot(), "sys", "kernel", "random", "boot_id")
	data, err := os.ReadFile(bootIDPath)
	if err != nil {
		return nil, fmt.Errorf("cannot read the kernel bootID in %q: %w", bootIDPath, err)
	}
	bootID := strings.TrimSpace(string(data))
	if err := uuid.Validate(bootID); err != nil {
		return nil, fmt.Errorf("invalid kernel boot ID in %q: %w", bootIDPath, err)
	}
	logger.Info("read kernel bootID", "value", bootID)

	store, err := newFileStore(checkpointDir)
	if err != nil {
		return nil, err
	}

	return &impl{
		bootID:   bootID,
		path:     checkpointDir,
		store:    store,
		recorder: options.recorder,
	}, nil
}

func (manager *impl) GetBootID() string {
	return manager.bootID
}

func (manager *impl) Recorder() Recorder {
	return manager.recorder
}

// CreateCheckpoint persists checkpoint in CheckpointStore.
func (manager *impl) CreateCheckpoint(checkpointKey string, checkpoint Checkpoint) error {
	manager.mutex.Lock()
	defer manager.mutex.Unlock()

	// The write metric covers the serialization and the file write but not the
	// wait for the manager mutex, so the clock starts once the mutex is held. The
	// serialization is timed separately as well, so a slow write can be told
	// apart from a slow encoder.
	start := time.Now()
	serializeStart := start
	blob, err := checkpoint.MarshalCheckpoint()
	manager.recorder.RecordCheckpointSerialize(err, time.Since(serializeStart))
	if err != nil {
		manager.recorder.RecordCheckpointWrite(err, time.Since(start))
		return err
	}
	err = manager.store.Write(checkpointKey, blob)
	manager.recorder.RecordCheckpointWrite(err, time.Since(start))
	return err
}

// GetCheckpoint retrieves checkpoint from CheckpointStore.
func (manager *impl) GetCheckpoint(checkpointKey string, checkpoint Checkpoint) error {
	manager.mutex.Lock()
	defer manager.mutex.Unlock()

	blob, err := manager.store.Read(checkpointKey)
	if err != nil {
		if errors.Is(err, errKeyNotFound) {
			return ErrCheckpointNotFound
		}
		return err
	}

	err = checkpoint.UnmarshalCheckpoint(blob)
	if err == nil {
		err = checkpoint.VerifyChecksum()
	}
	return err
}

// RemoveCheckpoint will not return error if checkpoint does not exist.
func (manager *impl) RemoveCheckpoint(checkpointKey string) error {
	manager.mutex.Lock()
	defer manager.mutex.Unlock()

	return manager.store.Delete(checkpointKey)
}

// ListCheckpoints returns the list of existing checkpoints.
func (manager *impl) ListCheckpoints() ([]string, error) {
	manager.mutex.Lock()
	defer manager.mutex.Unlock()

	keys, err := manager.store.List()
	if err != nil {
		return []string{}, fmt.Errorf("failed to list checkpoint store: %w", err)
	}
	return keys, nil
}

func (manager *impl) CheckpointPath() string {
	return manager.path
}

// Checksum is the data to be stored as checkpoint.
type Checksum uint64

// Verify verifies that passed checksum is same as calculated checksum.
func (cs Checksum) Verify(data any) error {
	actualCS := NewChecksum(data)
	if cs != actualCS {
		return &CorruptCheckpointError{ActualCS: uint64(actualCS), ExpectedCS: uint64(cs)}
	}
	return nil
}

// New returns the Checksum of checkpoint data.
func NewChecksum(data any) Checksum {
	return Checksum(getChecksum(data))
}

// Get returns calculated checksum of checkpoint data.
func getChecksum(data any) uint64 {
	hash := fnv.New32a()
	fmt.Fprintf(hash, "%v", dump.ForHash(data))
	return uint64(hash.Sum32())
}

// ErrCorruptCheckpoint error is reported when checksum does not match.
// Check for it with:
//
//	var csErr *CorruptCheckpointError
//	if errors.As(err, &csErr) { ... }
//	if errors.Is(err, CorruptCheckpointError{}) { ... }
type CorruptCheckpointError struct {
	ActualCS, ExpectedCS uint64
}

func (err CorruptCheckpointError) Error() string {
	return "checkpoint is corrupted"
}

func (err CorruptCheckpointError) Is(target error) bool {
	switch target.(type) {
	case *CorruptCheckpointError, CorruptCheckpointError:
		return true
	default:
		return false
	}
}

// ErrCheckpointNotFound is reported when checkpoint is not found for a given key.
var ErrCheckpointNotFound = fmt.Errorf("checkpoint is not found")
