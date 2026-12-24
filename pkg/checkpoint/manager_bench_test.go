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
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
)

// benchCheckpoint isolates Manager Save/Load I/O and framing overhead for fixed payload sizes.
type benchCheckpoint struct {
	data []byte
}

func newBenchCheckpoint(size int) *benchCheckpoint {
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i)
	}
	return &benchCheckpoint{data: payload}
}

func (cp *benchCheckpoint) MarshalCheckpoint() ([]byte, error) {
	cs := NewChecksum(cp.data)
	buf := make([]byte, 8+len(cp.data))
	binary.LittleEndian.PutUint64(buf[:8], uint64(cs))
	copy(buf[8:], cp.data)
	return buf, nil
}

func (cp *benchCheckpoint) UnmarshalCheckpoint(blob []byte) error {
	if len(blob) < 8 {
		return fmt.Errorf("checkpoint payload too short: %d bytes", len(blob))
	}
	expected := Checksum(binary.LittleEndian.Uint64(blob[:8]))
	payload := blob[8:]
	if err := expected.Verify(payload); err != nil {
		return err
	}
	cp.data = append(cp.data[:0], payload...)
	return nil
}

func (cp *benchCheckpoint) VerifyChecksum() error {
	return nil
}

var checkpointBenchSizes = []struct {
	name string
	size int
}{
	{name: "512B", size: 512},
	{name: "4KiB", size: 4 * 1024},
	{name: "32KiB", size: 32 * 1024},
}

func BenchmarkCheckpointManagerSave(b *testing.B) {
	for _, sc := range checkpointBenchSizes {
		b.Run(sc.name, func(b *testing.B) {
			mgr, err := NewManager(logr.Discard(), b.TempDir())
			if err != nil {
				b.Fatalf("NewManager: %v", err)
			}
			cp := newBenchCheckpoint(sc.size)
			serialized, err := cp.MarshalCheckpoint()
			if err != nil {
				b.Fatalf("MarshalCheckpoint: %v", err)
			}

			b.SetBytes(int64(len(serialized)))
			b.ReportAllocs()
			for b.Loop() {
				if err := mgr.CreateCheckpoint("allocation_state", cp); err != nil {
					b.Fatalf("CreateCheckpoint: %v", err)
				}
			}
			b.ReportMetric(float64(len(serialized)), "payload-bytes")
		})
	}
}

func BenchmarkCheckpointManagerLoad(b *testing.B) {
	for _, sc := range checkpointBenchSizes {
		b.Run(sc.name, func(b *testing.B) {
			mgr, err := NewManager(logr.Discard(), b.TempDir())
			if err != nil {
				b.Fatalf("NewManager: %v", err)
			}
			src := newBenchCheckpoint(sc.size)
			if err := mgr.CreateCheckpoint("allocation_state", src); err != nil {
				b.Fatalf("CreateCheckpoint: %v", err)
			}
			serialized, err := src.MarshalCheckpoint()
			if err != nil {
				b.Fatalf("MarshalCheckpoint: %v", err)
			}
			dst := &benchCheckpoint{}

			b.SetBytes(int64(len(serialized)))
			b.ReportAllocs()
			for b.Loop() {
				if err := mgr.GetCheckpoint("allocation_state", dst); err != nil {
					b.Fatalf("GetCheckpoint: %v", err)
				}
			}
			b.ReportMetric(float64(len(serialized)), "payload-bytes")
			if !bytes.Equal(src.data, dst.data) {
				b.Fatal("loaded checkpoint payload does not match written payload")
			}
		})
	}
}
