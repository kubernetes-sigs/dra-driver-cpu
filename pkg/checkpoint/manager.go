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
// - pkg/kubelet/checkpointmanager/errors.

package checkpoint

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/cpuinfo"
)

// Checkpoint provides the process checkpoint data.
type Checkpoint interface {
	MarshalCheckpoint() ([]byte, error)
	UnmarshalCheckpoint(blob []byte) error
}

// Recorder receives checkpoint persistence observations. Defining it here,
// where the observations are reported, keeps this package independent of the
// metrics implementation and follows Go's consumer-defined interface
// convention. Implementations must be safe for concurrent use.
type Recorder interface {
	// RecordCheckpointWrite reports one checkpoint write, from the checkpoint
	// serialization to the completed file write.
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

// NoopRecorder returns a Recorder which discards every observation.
func NoopRecorder() Recorder {
	return noopRecorder{}
}

// Manager persists a single checkpoint.
type Manager interface {
	// Save replaces the persisted checkpoint.
	Save(checkpoint Checkpoint) error
	// Load loads the persisted checkpoint.
	Load(checkpoint Checkpoint) error
	// GetPath returns the checkpoint file path, or an empty
	// string when checkpoint persistence is disabled.
	GetPath() string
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

func (mgr noopImpl) Save(checkpoint Checkpoint) error {
	return nil
}

func (mgr noopImpl) Load(checkpoint Checkpoint) error {
	return ErrCheckpointNotFound
}

func (mgr noopImpl) GetPath() string {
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
	name     string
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

// NewManager binds a manager to one checkpoint name in checkpointDir.
// Without options the manager reports no persistence metrics.
func NewManager(logger logr.Logger, checkpointDir, checkpointName string, opts ...Option) (Manager, error) {
	if err := validateName(checkpointName); err != nil {
		return nil, fmt.Errorf("invalid checkpoint name; use 1-%d alphanumeric, dash, underscore or dot characters, starting and ending with an alphanumeric character: %w", nameMaxLength, err)
	}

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
		path:     filepath.Join(checkpointDir, checkpointName),
		name:     checkpointName,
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

// Save replaces the persisted checkpoint.
func (manager *impl) Save(checkpoint Checkpoint) error {
	manager.mutex.Lock()
	defer manager.mutex.Unlock()

	// The write metric intentionally ignores lock wait time. The serialization
	// is timed separately so a slow write can be told apart from a slow encoder.
	start := time.Now()
	blob, err := checkpoint.MarshalCheckpoint()
	manager.recorder.RecordCheckpointSerialize(err, time.Since(start))
	if err != nil {
		manager.recorder.RecordCheckpointWrite(err, time.Since(start))
		return err
	}
	err = manager.store.Write(manager.name, append([]byte(Magic), blob...))
	manager.recorder.RecordCheckpointWrite(err, time.Since(start))
	return err
}

// Load loads the persisted checkpoint.
func (manager *impl) Load(checkpoint Checkpoint) error {
	manager.mutex.Lock()
	defer manager.mutex.Unlock()

	blob, err := manager.store.Read(manager.name)
	if err != nil {
		if errors.Is(err, errNameNotFound) {
			return ErrCheckpointNotFound
		}
		return err
	}

	if len(blob) < MagicSize || !isMagicMatching(string(blob[:MagicSize])) {
		return fmt.Errorf("load checkpoint %q: %w", manager.path, ErrBadMagic)
	}

	return checkpoint.UnmarshalCheckpoint(blob[MagicSize:])
}

func (manager *impl) GetPath() string {
	return manager.path
}

// ErrCheckpointNotFound is reported when no checkpoint has been persisted.
var ErrCheckpointNotFound = fmt.Errorf("checkpoint is not found")

// ErrBadMagic identifies a file without the checkpoint format marker.
var ErrBadMagic = errors.New("checkpoint has bad magic; restore a valid driver checkpoint before restarting")

func isMagicMatching(cand string) bool {
	if len(cand) != MagicSize {
		return false
	}
	return strings.HasPrefix(cand, MagicPrefix) && strings.HasSuffix(cand, MagicSuffix)
}
