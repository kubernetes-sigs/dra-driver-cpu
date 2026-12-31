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
	return cp.data, nil
}

func (cp *benchCheckpoint) UnmarshalCheckpoint(blob []byte) error {
	cp.data = append(cp.data[:0], blob...)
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
			mgr, err := NewManager(logr.Discard(), b.TempDir(), "allocation_state")
			if err != nil {
				b.Fatalf("NewManager: %v", err)
			}
			cp := newBenchCheckpoint(sc.size)

			b.SetBytes(int64(len(cp.data)))
			b.ReportAllocs()
			for b.Loop() {
				if err := mgr.Save(cp); err != nil {
					b.Fatalf("Save: %v", err)
				}
			}
			b.ReportMetric(float64(len(cp.data)), "payload-bytes")
		})
	}
}

func BenchmarkCheckpointManagerLoad(b *testing.B) {
	for _, sc := range checkpointBenchSizes {
		b.Run(sc.name, func(b *testing.B) {
			mgr, err := NewManager(logr.Discard(), b.TempDir(), "allocation_state")
			if err != nil {
				b.Fatalf("NewManager: %v", err)
			}
			src := newBenchCheckpoint(sc.size)
			if err := mgr.Save(src); err != nil {
				b.Fatalf("Save: %v", err)
			}
			dst := &benchCheckpoint{}

			b.SetBytes(int64(len(src.data)))
			b.ReportAllocs()
			for b.Loop() {
				if err := mgr.Load(dst); err != nil {
					b.Fatalf("Load: %v", err)
				}
			}
			b.ReportMetric(float64(len(src.data)), "payload-bytes")
			if !bytes.Equal(src.data, dst.data) {
				b.Fatal("loaded checkpoint payload does not match written payload")
			}
		})
	}
}
