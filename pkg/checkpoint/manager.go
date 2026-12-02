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
}

type noopImpl struct {
	bootID string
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

func NewNOOPManager() Manager {
	return noopImpl{
		bootID: uuid.New().String(),
	}
}

type impl struct {
	path   string
	name   string
	bootID string
	store  *fileStore
	mutex  sync.Mutex
}

// NewManager binds a manager to one checkpoint name in checkpointDir.
func NewManager(logger logr.Logger, checkpointDir, checkpointName string) (Manager, error) {
	if err := validateName(checkpointName); err != nil {
		return nil, fmt.Errorf("invalid checkpoint name; use 1-%d alphanumeric, dash, underscore or dot characters, starting and ending with an alphanumeric character: %w", nameMaxLength, err)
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
		bootID: bootID,
		path:   filepath.Join(checkpointDir, checkpointName),
		name:   checkpointName,
		store:  store,
	}, nil
}

func (manager *impl) GetBootID() string {
	return manager.bootID
}

// Save replaces the persisted checkpoint.
func (manager *impl) Save(checkpoint Checkpoint) error {
	manager.mutex.Lock()
	defer manager.mutex.Unlock()

	blob, err := checkpoint.MarshalCheckpoint()
	if err != nil {
		return err
	}
	return manager.store.Write(manager.name, append([]byte(Magic), blob...))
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
		return fmt.Errorf("load checkpoint %q: %w", manager.path, &BadMagicError{})
	}

	err = checkpoint.UnmarshalCheckpoint(blob[MagicSize:])
	if err == nil {
		err = checkpoint.VerifyChecksum()
	}
	return err
}

func (manager *impl) GetPath() string {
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

// ErrCheckpointNotFound is reported when no checkpoint has been persisted.
var ErrCheckpointNotFound = fmt.Errorf("checkpoint is not found")

// BadMagicError identifies a file without the checkpoint format marker.
// Use errors.As or errors.Is to distinguish it from payload corruption.
type BadMagicError struct{}

func (BadMagicError) Error() string {
	return "checkpoint has bad magic; restore a valid driver checkpoint before restarting"
}

func (BadMagicError) Is(target error) bool {
	switch target.(type) {
	case BadMagicError, *BadMagicError:
		return true
	default:
		return false
	}
}

func isMagicMatching(cand string) bool {
	if len(cand) != MagicSize {
		return false
	}
	return strings.HasPrefix(cand, MagicPrefix) && strings.HasSuffix(cand, MagicSuffix)
}
