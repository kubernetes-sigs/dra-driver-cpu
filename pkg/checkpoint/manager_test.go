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
// - pkg/kubelet/checkpointmanager/checkpoint_manager_test.go.
//
// Local changes:
// - use real temporary directory, our borrowed code uses only the file store
// - use only a single version fake checkpoint, the borrowed checkpoint data
//   format is extensible (cpumanager checkpoint layout v4) so it is not necessary.

package checkpoint

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type FakeCheckpoint interface {
	Checkpoint
	GetData() ([]*PortMapping, bool)
}

// Data contains all types of data that can be stored in the checkpoint.
type Data struct {
	PortMappings []*PortMapping `json:"port_mappings,omitempty"`
	HostNetwork  bool           `json:"host_network,omitempty"`
}

type protocol string

// PortMapping is the port mapping configurations of a sandbox.
type PortMapping struct {
	// protocol of the port mapping.
	Protocol *protocol
	// Port number within the container.
	ContainerPort *int32
	// Port number on the host.
	HostPort *int32
	// Host ip to expose.
	HostIP string
}

// CheckpointData is a sample example structure to be used in test cases for checkpointing
type CheckpointData struct {
	Name     string
	Data     *Data
	Checksum Checksum
}

func newFakeCheckpoint(name string, portMappings []*PortMapping, hostNetwork bool) FakeCheckpoint {
	return &CheckpointData{
		Name: name,
		Data: &Data{
			PortMappings: portMappings,
			HostNetwork:  hostNetwork,
		},
	}
}

func (cp *CheckpointData) MarshalCheckpoint() ([]byte, error) {
	cp.Checksum = NewChecksum(*cp.Data)
	return json.Marshal(*cp)
}

func (cp *CheckpointData) UnmarshalCheckpoint(blob []byte) error {
	return json.Unmarshal(blob, cp)
}

func (cp *CheckpointData) VerifyChecksum() error {
	return cp.Checksum.Verify(*cp.Data)
}

func (cp *CheckpointData) GetData() ([]*PortMapping, bool) {
	return cp.Data.PortMappings, cp.Data.HostNetwork
}

func newTestCheckpointManagerWithDir(t *testing.T) (Manager, string) {
	t.Helper()
	dir := t.TempDir()
	manager, err := NewManager(testr.New(t), dir, "allocation_state")
	require.NoError(t, err)
	return manager, dir
}

func requireNoTemporaryFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, strings.HasPrefix(entry.Name(), "."), "temporary file %q was left behind", entry.Name())
	}
}

// tests borrowed from k/k

func TestCheckpointManagerBasicAPIs(t *testing.T) {
	port80 := int32(80)
	port443 := int32(443)
	proto := protocol("tcp")
	ip1234 := "1.2.3.4"
	portMappings := []*PortMapping{
		{Protocol: &proto, ContainerPort: &port80, HostPort: &port80, HostIP: ip1234},
		{Protocol: &proto, ContainerPort: &port443, HostPort: &port443, HostIP: ip1234},
	}

	for _, tc := range []struct {
		name       string
		checkpoint FakeCheckpoint
	}{
		{name: "port mappings", checkpoint: newFakeCheckpoint("check1", portMappings, true)},
		{name: "empty", checkpoint: newFakeCheckpoint("check2", nil, false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, dir := newTestCheckpointManagerWithDir(t)
			require.Equal(t, filepath.Join(dir, "allocation_state"), manager.CheckpointPath())

			out := &CheckpointData{}
			require.ErrorIs(t, manager.GetCheckpoint(out), ErrCheckpointNotFound)
			require.NoError(t, manager.CreateCheckpoint(tc.checkpoint))
			require.FileExists(t, manager.CheckpointPath())
			require.NoError(t, manager.GetCheckpoint(out))
			actualPortMappings, actualHostNetwork := out.GetData()
			expPortMappings, expHostNetwork := tc.checkpoint.GetData()
			assert.Equal(t, expPortMappings, actualPortMappings)
			assert.Equal(t, expHostNetwork, actualHostNetwork)
		})
	}
}

func TestCheckpointManagerCorruptChecksum(t *testing.T) {
	manager, _ := newTestCheckpointManagerWithDir(t)
	cp := &CheckpointData{Name: "corrupt", Data: &Data{HostNetwork: true}}
	_, err := cp.MarshalCheckpoint()
	require.NoError(t, err)
	cp.Checksum ^= 1
	blob, err := json.Marshal(cp)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(manager.CheckpointPath(), blob, 0600))

	err = manager.GetCheckpoint(&CheckpointData{})
	require.ErrorIs(t, err, CorruptCheckpointError{})
}

// original tests, not borrowed from k/k

func TestNOOPPCheckpointManagerBasicAPIs(t *testing.T) {
	manager := NewNOOPManager()
	require.Empty(t, manager.CheckpointPath())

	port80 := int32(80)
	port443 := int32(443)
	proto := protocol("tcp")
	ip1234 := "1.2.3.4"
	portMappings := []*PortMapping{
		{
			Protocol:      &proto,
			ContainerPort: &port80,
			HostPort:      &port80,
			HostIP:        ip1234,
		},
		{
			Protocol:      &proto,
			ContainerPort: &port443,
			HostPort:      &port443,
			HostIP:        ip1234,
		},
	}
	checkpoint := newFakeCheckpoint("noop1", portMappings, true)

	// must always fail
	chkpt1 := &CheckpointData{}
	err := manager.GetCheckpoint(chkpt1)
	assert.ErrorIs(t, err, ErrCheckpointNotFound)
	assert.Nil(t, chkpt1.Data)

	err = manager.CreateCheckpoint(checkpoint)
	require.NoError(t, err)

	chkpt2 := &CheckpointData{}
	err = manager.GetCheckpoint(chkpt2)
	assert.ErrorIs(t, err, ErrCheckpointNotFound)
	assert.Nil(t, chkpt2.Data)
}

func TestCheckpointManagerMalformedCheckpoint(t *testing.T) {
	manager, _ := newTestCheckpointManagerWithDir(t)

	// intentionally write malformed json
	require.NoError(t, os.WriteFile(manager.CheckpointPath(), []byte(`{"Name":"partial"`), 0600))

	out := &CheckpointData{}
	err := manager.GetCheckpoint(out)

	require.Error(t, err)
	var syntaxErr *json.SyntaxError
	require.ErrorAs(t, err, &syntaxErr)
	require.NotErrorIs(t, err, ErrCheckpointNotFound)
	require.Empty(t, out.Name, "a malformed checkpoint must not be partially decoded")
	require.Nil(t, out.Data, "a malformed checkpoint must not be partially decoded")
}

func TestCheckpointManagerOverwriteData(t *testing.T) {
	manager, dir := newTestCheckpointManagerWithDir(t)

	port80 := int32(80)
	port443 := int32(443)
	proto := protocol("tcp")
	ip1234 := "1.2.3.4"
	portMappings := []*PortMapping{
		{
			Protocol:      &proto,
			ContainerPort: &port80,
			HostPort:      &port80,
			HostIP:        ip1234,
		},
		{
			Protocol:      &proto,
			ContainerPort: &port443,
			HostPort:      &port443,
			HostIP:        ip1234,
		},
	}
	first := newFakeCheckpoint("first", portMappings, false)
	second := newFakeCheckpoint("second", nil, true)
	require.NoError(t, manager.CreateCheckpoint(first))
	require.NoError(t, manager.CreateCheckpoint(second))

	out := &CheckpointData{}
	require.NoError(t, manager.GetCheckpoint(out))
	require.Equal(t, "second", out.Name)
	require.True(t, out.Data.HostNetwork)
	require.Empty(t, out.Data.PortMappings)

	want, err := second.MarshalCheckpoint()
	require.NoError(t, err)
	got, err := os.ReadFile(manager.CheckpointPath())
	require.NoError(t, err)
	require.Equal(t, want, got)
	requireNoTemporaryFiles(t, dir)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, filepath.Base(manager.CheckpointPath()), entries[0].Name())
}

func TestCheckpointManagerWriteFailureCleansTemporaryFile(t *testing.T) {
	manager, dir := newTestCheckpointManagerWithDir(t)

	// this kinda violates the blackbox testing principles because
	// we abuse the implementation detail of the checkpoint manager
	// which uses `os.Rename` to ensure atomic writes. The idea here
	// is that `rename` cannot handle existing directories with the
	// same name of the target file. While this indeed leverage an
	// implementation detail, it's also a cheap and easy way to simulate
	// a write error. Alternatives like injecting a faulty fileStore
	// will require more API changes.
	require.NoError(t, os.Mkdir(manager.CheckpointPath(), 0755))

	err := manager.CreateCheckpoint(newFakeCheckpoint("blocked", nil, false))

	var linkErr *os.LinkError
	require.ErrorAs(t, err, &linkErr)
	require.Equal(t, "rename", linkErr.Op)
	requireNoTemporaryFiles(t, dir)
}

type marshalFailingCheckpoint struct {
	Checkpoint
	err error
}

func (cp marshalFailingCheckpoint) MarshalCheckpoint() ([]byte, error) {
	return nil, cp.err
}

func TestCheckpointManagerMarshalFailureDoesNotMutateWrittenCheckpoint(t *testing.T) {
	port80 := int32(80)
	proto := protocol("tcp")
	ip1234 := "1.2.3.4"
	portMappings := []*PortMapping{
		{
			Protocol:      &proto,
			ContainerPort: &port80,
			HostPort:      &port80,
			HostIP:        ip1234,
		},
	}
	manager, dir := newTestCheckpointManagerWithDir(t)
	require.NoError(t, manager.CreateCheckpoint(newFakeCheckpoint("original", portMappings, true)))
	cause := errors.New("injected serialization failure")

	err := manager.CreateCheckpoint(marshalFailingCheckpoint{err: cause})
	require.ErrorIs(t, err, cause)

	out := &CheckpointData{}
	require.NoError(t, manager.GetCheckpoint(out))
	require.Equal(t, "original", out.Name)
	require.NotNil(t, out.Data)
	require.True(t, out.Data.HostNetwork)
	require.Equal(t, out.Data.PortMappings, portMappings)
	requireNoTemporaryFiles(t, dir)
}

func TestNewManagerValidatesBootID(t *testing.T) {
	const bootID = "7e7883d6-b5fa-4d57-a298-ff7540ffc0dc" // random valid UUIDv4. No special meaning.
	for _, tc := range []struct {
		name      string
		data      string
		wantError bool
	}{
		{
			name: "valid",
			data: bootID,
		},
		{
			name: "trailing newline",
			data: bootID + "\n",
		},
		{
			name:      "empty",
			wantError: true,
		},
		{
			name:      "whitespace only",
			data:      " \n\t",
			wantError: true,
		},
		{
			name:      "malformed",
			data:      "not-a-uuid\n",
			wantError: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("HOST_ROOT", root)
			path := filepath.Join(root, "proc", "sys", "kernel", "random", "boot_id")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(tc.data), 0o600))

			manager, err := NewManager(testr.New(t), t.TempDir(), "allocation_state")
			if tc.wantError {
				require.ErrorContains(t, err, "invalid kernel boot ID")
				require.ErrorContains(t, err, path)
				require.Nil(t, manager)
			} else {
				require.NoError(t, err)
				require.Equal(t, bootID, manager.GetBootID())
			}
		})
	}
}

func TestNewManagerUnreadableBootID(t *testing.T) {
	t.Setenv("HOST_ROOT", t.TempDir())
	manager, err := NewManager(testr.New(t), t.TempDir(), "allocation_state")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "boot_id")
	require.Nil(t, manager)
}

func TestNewManagerCheckpointName(t *testing.T) {
	for _, tc := range []struct {
		name           string
		checkpointName string
		wantError      bool
	}{
		{name: "custom", checkpointName: "custom-checkpoint.v1"},
		{name: "single character", checkpointName: "a"},
		{name: "empty", wantError: true},
		{name: "absolute", checkpointName: "/checkpoint", wantError: true},
		{name: "traversal", checkpointName: "../checkpoint", wantError: true},
		{name: "too long", checkpointName: strings.Repeat("a", 251), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "checkpoints")
			manager, err := NewManager(testr.New(t), dir, tc.checkpointName)
			if tc.wantError {
				require.ErrorContains(t, err, "invalid checkpoint name")
				require.Nil(t, manager)
				require.NoDirExists(t, dir)
				return
			}
			require.NoError(t, err)
			require.Equal(t, filepath.Join(dir, tc.checkpointName), manager.CheckpointPath())
			require.NoError(t, manager.CreateCheckpoint(newFakeCheckpoint("custom", nil, true)))
			require.FileExists(t, manager.CheckpointPath())

			reopened, err := NewManager(testr.New(t), dir, tc.checkpointName)
			require.NoError(t, err)
			out := &CheckpointData{}
			require.NoError(t, reopened.GetCheckpoint(out))
			require.Equal(t, "custom", out.Name)
			require.True(t, out.Data.HostNetwork)
		})
	}
}
