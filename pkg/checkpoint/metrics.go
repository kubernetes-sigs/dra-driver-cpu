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

import "time"

// Recorder receives observations about the checkpoint persistence path. It is
// defined here, in the package which reports the observations, so that this
// package does not depend on the metrics implementation; the implementation
// lives in pkg/metrics and is injected through NewManagerWithRecorder.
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
