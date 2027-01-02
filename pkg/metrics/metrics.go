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

package metrics

import (
	"encoding/json"
	"io"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const stability = "ALPHA"

// Result is the bounded label domain for operation result metrics.
type Result string

const (
	ResultSuccess Result = "success"
	ResultError   Result = "error"
	ResultUnknown Result = "unknown"
)

func (r Result) String() string {
	switch r {
	case ResultSuccess:
		return string(ResultSuccess)
	case ResultError:
		return string(ResultError)
	case ResultUnknown:
		return string(ResultUnknown)
	default:
		return string(ResultUnknown)
	}
}

type CPUAllocation string

const (
	CPUAllocationUnknown   CPUAllocation = "unknown"
	CPUAllocationShared    CPUAllocation = "shared"
	CPUAllocationExclusive CPUAllocation = "exclusive"
)

func (c CPUAllocation) String() string {
	switch c {
	case CPUAllocationShared:
		return string(CPUAllocationShared)
	case CPUAllocationExclusive:
		return string(CPUAllocationExclusive)
	case CPUAllocationUnknown:
		return string(CPUAllocationUnknown)
	default:
		return string(CPUAllocationUnknown)
	}
}

// Descriptor describes a custom driver metric for programmatic introspection.
type Descriptor struct {
	Name      string   `json:"name"`
	Type      string   `json:"type"`
	Stability string   `json:"stability"`
	Help      string   `json:"help"`
	Labels    []string `json:"labels"`
}

// AllocationState is the allocation state represented by CPU allocation gauges.
type AllocationState struct {
	AllocatedCPUs        int
	AvailableCPUs        int
	ReservedCPUs         int
	ActiveResourceClaims int
}

// Metrics owns all custom Prometheus collectors for the CPU driver.
type Metrics struct {
	allocatedCPUs               prometheus.Gauge
	availableCPUs               prometheus.Gauge
	reservedCPUs                prometheus.Gauge
	activeResourceClaims        prometheus.Gauge
	prepareClaims               *prometheus.CounterVec
	unprepareClaims             *prometheus.CounterVec
	prepareClaimDuration        prometheus.Histogram
	unprepareClaimDuration      prometheus.Histogram
	claimAllocatedCPUs          prometheus.Histogram
	nriSynchronizeDuration      *prometheus.HistogramVec
	nriCreateContainerDuration  *prometheus.HistogramVec
	nriStopContainerDuration    *prometheus.HistogramVec
	nriRemoveContainerDuration  *prometheus.HistogramVec
	checkpointWriteDuration     *prometheus.HistogramVec
	checkpointSerializeDuration *prometheus.HistogramVec
	checkpointStoreDuration     *prometheus.HistogramVec
	checkpointLoads             *prometheus.CounterVec
	checkpointLoadDuration      prometheus.Gauge
}

type metricKind string

const (
	metricGauge     metricKind = "gauge"
	metricCounter   metricKind = "counter"
	metricHistogram metricKind = "histogram"
)

type metricSpec struct {
	name    string
	kind    metricKind
	help    string
	labels  []string
	buckets []float64
}

// nriBuckets are the histogram buckets for NRI hook duration.
// - 100us-1ms: expected steady state of in-memory operations. We expect the vast majority of samples to land here.
// - 2.5ms-50ms: estimated range for Synchronize call with a non-trivial container count.
// - 100ms-500ms: heavy load for any hook, would require further investigation.
// - 1s, 1.5s, 2s: coarser and coarser before the hard deadline, precursor of hard disconnect which we hit if we cross the hard deadline.
// - 5s: overflow bucket for pathological cases. Tracks "how bad it was".
var nriBuckets = []float64{0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 1.5, 2, 5}

// checkpointBuckets are the histogram buckets for the checkpoint persistence durations.
// The checkpoint write runs inside the NRI callbacks, so these buckets follow the NRI
// deadline: the expected steady state is the 100us-1ms range on tmpfs and the 2.5ms-10ms
// range on an SSD, the coarser buckets around 1-2s track the approach to the NRI request
// deadline, and 5s and beyond only put pathological cases on the map.
var checkpointBuckets = []float64{0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 1.5, 2, 5, 10, 30}

var (
	allocatedCPUsSpec = metricSpec{
		name: "dra_cpu_allocated_cpus",
		kind: metricGauge,
		help: "Number of CPUs currently allocated to prepared resource claims.",
	}
	availableCPUsSpec = metricSpec{
		name: "dra_cpu_available_cpus",
		kind: metricGauge,
		help: "Number of CPUs available for allocation after reserved, shared-only and active claim CPUs are excluded.",
	}
	reservedCPUsSpec = metricSpec{
		name: "dra_cpu_reserved_cpus",
		kind: metricGauge,
		help: "Number of CPUs reserved and excluded from DRA management.",
	}
	activeResourceClaimsSpec = metricSpec{
		name: "dra_cpu_resource_claims_active",
		kind: metricGauge,
		help: "Number of resource claims currently recorded as active by the allocation store.",
	}
	prepareClaimsSpec = metricSpec{
		name:   "dra_cpu_prepare_claims_total",
		kind:   metricCounter,
		help:   "Total number of per-claim PrepareResourceClaims results.",
		labels: []string{"result"},
	}
	unprepareClaimsSpec = metricSpec{
		name:   "dra_cpu_unprepare_claims_total",
		kind:   metricCounter,
		help:   "Total number of per-claim UnprepareResourceClaims results.",
		labels: []string{"result"},
	}
	prepareClaimDurationSpec = metricSpec{
		name:    "dra_cpu_prepare_claim_duration_seconds",
		kind:    metricHistogram,
		help:    "Duration of per-claim prepare operations in seconds.",
		buckets: prometheus.DefBuckets,
	}
	unprepareClaimDurationSpec = metricSpec{
		name:    "dra_cpu_unprepare_claim_duration_seconds",
		kind:    metricHistogram,
		help:    "Duration of per-claim unprepare operations in seconds.",
		buckets: prometheus.DefBuckets,
	}
	claimAllocatedCPUsSpec = metricSpec{
		name:    "dra_cpu_claim_allocated_cpus",
		kind:    metricHistogram,
		help:    "Number of CPUs allocated for each newly successful claim allocation.",
		buckets: []float64{1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 1024},
	}
	nriSynchronizeDurationSpec = metricSpec{
		name:    "dra_cpu_nri_synchronize_duration_seconds",
		kind:    metricHistogram,
		help:    "Duration of the NRI Synchronize callbacks in seconds.",
		labels:  []string{"result"},
		buckets: nriBuckets,
	}
	nriCreateContainerDurationSpec = metricSpec{
		name:    "dra_cpu_nri_create_container_duration_seconds",
		kind:    metricHistogram,
		help:    "Duration of the NRI CreateContainer callbacks in seconds.",
		labels:  []string{"result", "cpu_allocation_mode"},
		buckets: nriBuckets,
	}
	nriStopContainerDurationSpec = metricSpec{
		name:    "dra_cpu_nri_stop_container_duration_seconds",
		kind:    metricHistogram,
		help:    "Duration of the NRI StopContainer callbacks in seconds.",
		labels:  []string{"result", "cpu_allocation_mode"},
		buckets: nriBuckets,
	}
	nriRemoveContainerDurationSpec = metricSpec{
		name:    "dra_cpu_nri_remove_container_duration_seconds",
		kind:    metricHistogram,
		help:    "Duration of the NRI RemoveContainer callbacks in seconds.",
		labels:  []string{"result", "cpu_allocation_mode"},
		buckets: nriBuckets,
	}
	checkpointWriteDurationSpec = metricSpec{
		name:    "dra_cpu_checkpoint_write_duration_seconds",
		kind:    metricHistogram,
		help:    "Duration of the allocation state checkpoint writes in seconds, including the serialization and the file write.",
		labels:  []string{"result"},
		buckets: checkpointBuckets,
	}
	checkpointSerializeDurationSpec = metricSpec{
		name:    "dra_cpu_checkpoint_serialize_duration_seconds",
		kind:    metricHistogram,
		help:    "Duration of the allocation state checkpoint serialization in seconds, the encoding part of a checkpoint write.",
		labels:  []string{"result"},
		buckets: checkpointBuckets,
	}
	checkpointStoreDurationSpec = metricSpec{
		name:    "dra_cpu_checkpoint_store_duration_seconds",
		kind:    metricHistogram,
		help:    "Duration of the allocation state store operations in seconds, from the boot ID check to the completed checkpoint write.",
		labels:  []string{"result"},
		buckets: checkpointBuckets,
	}
	checkpointLoadsSpec = metricSpec{
		name:   "dra_cpu_checkpoint_loads_total",
		kind:   metricCounter,
		help:   "Total number of allocation state checkpoint loads, by result. A missing checkpoint and a checkpoint from a previous boot are not counted.",
		labels: []string{"result"},
	}
	checkpointLoadDurationSpec = metricSpec{
		name: "dra_cpu_checkpoint_load_duration_seconds",
		kind: metricGauge,
		help: "Duration of the last allocation state checkpoint load in seconds.",
	}
)

var metricSpecs = []metricSpec{
	allocatedCPUsSpec,
	availableCPUsSpec,
	reservedCPUsSpec,
	activeResourceClaimsSpec,
	prepareClaimsSpec,
	unprepareClaimsSpec,
	prepareClaimDurationSpec,
	unprepareClaimDurationSpec,
	claimAllocatedCPUsSpec,
	nriSynchronizeDurationSpec,
	nriCreateContainerDurationSpec,
	nriStopContainerDurationSpec,
	nriRemoveContainerDurationSpec,
	checkpointWriteDurationSpec,
	checkpointSerializeDurationSpec,
	checkpointStoreDurationSpec,
	checkpointLoadsSpec,
	checkpointLoadDurationSpec,
}

// Descriptors returns metadata for custom CPU driver metrics.
func Descriptors() []Descriptor {
	out := make([]Descriptor, len(metricSpecs))
	for i, spec := range metricSpecs {
		out[i] = Descriptor{
			Name:      spec.name,
			Type:      string(spec.kind),
			Stability: stability,
			Help:      spec.help,
			Labels:    append([]string{}, spec.labels...),
		}
	}
	return out
}

// WriteJSON writes custom metric metadata as deterministic JSON.
func WriteJSON(w io.Writer) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(Descriptors())
}

// New creates and registers the CPU driver custom metrics.
func New(reg prometheus.Registerer) *Metrics {
	if reg == nil {
		reg = prometheus.DefaultRegisterer
	}

	m := &Metrics{
		allocatedCPUs:               newGauge(allocatedCPUsSpec),
		availableCPUs:               newGauge(availableCPUsSpec),
		reservedCPUs:                newGauge(reservedCPUsSpec),
		activeResourceClaims:        newGauge(activeResourceClaimsSpec),
		prepareClaims:               newCounterVec(prepareClaimsSpec),
		unprepareClaims:             newCounterVec(unprepareClaimsSpec),
		prepareClaimDuration:        newHistogram(prepareClaimDurationSpec),
		unprepareClaimDuration:      newHistogram(unprepareClaimDurationSpec),
		claimAllocatedCPUs:          newHistogram(claimAllocatedCPUsSpec),
		nriSynchronizeDuration:      newHistogramVec(nriSynchronizeDurationSpec),
		nriCreateContainerDuration:  newHistogramVec(nriCreateContainerDurationSpec),
		nriStopContainerDuration:    newHistogramVec(nriStopContainerDurationSpec),
		nriRemoveContainerDuration:  newHistogramVec(nriRemoveContainerDurationSpec),
		checkpointWriteDuration:     newHistogramVec(checkpointWriteDurationSpec),
		checkpointSerializeDuration: newHistogramVec(checkpointSerializeDurationSpec),
		checkpointStoreDuration:     newHistogramVec(checkpointStoreDurationSpec),
		checkpointLoads:             newCounterVec(checkpointLoadsSpec),
		checkpointLoadDuration:      newGauge(checkpointLoadDurationSpec),
	}

	reg.MustRegister(
		m.allocatedCPUs,
		m.availableCPUs,
		m.reservedCPUs,
		m.activeResourceClaims,
		m.prepareClaims,
		m.unprepareClaims,
		m.prepareClaimDuration,
		m.unprepareClaimDuration,
		m.claimAllocatedCPUs,
		m.nriSynchronizeDuration,
		m.nriCreateContainerDuration,
		m.nriStopContainerDuration,
		m.nriRemoveContainerDuration,
		m.checkpointWriteDuration,
		m.checkpointSerializeDuration,
		m.checkpointStoreDuration,
		m.checkpointLoads,
		m.checkpointLoadDuration,
	)
	for _, result := range []Result{ResultSuccess, ResultError, ResultUnknown} {
		m.prepareClaims.WithLabelValues(result.String())
		m.unprepareClaims.WithLabelValues(result.String())
		m.nriSynchronizeDuration.WithLabelValues(result.String())
		m.checkpointWriteDuration.WithLabelValues(result.String())
		m.checkpointSerializeDuration.WithLabelValues(result.String())
		m.checkpointStoreDuration.WithLabelValues(result.String())
		m.checkpointLoads.WithLabelValues(result.String())
	}
	for _, result := range []Result{ResultSuccess, ResultError, ResultUnknown} {
		for _, alloc := range []CPUAllocation{CPUAllocationShared, CPUAllocationExclusive} {
			m.nriCreateContainerDuration.WithLabelValues(result.String(), alloc.String())
			m.nriStopContainerDuration.WithLabelValues(result.String(), alloc.String())
			m.nriRemoveContainerDuration.WithLabelValues(result.String(), alloc.String())
		}
	}
	return m
}

func newGauge(spec metricSpec) prometheus.Gauge {
	return prometheus.NewGauge(prometheus.GaugeOpts{
		Name: spec.name,
		Help: spec.help,
	})
}

func newCounterVec(spec metricSpec) *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: spec.name,
		Help: spec.help,
	}, spec.labels)
}

func newHistogram(spec metricSpec) prometheus.Histogram {
	return prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    spec.name,
		Help:    spec.help,
		Buckets: spec.buckets,
	})
}

func newHistogramVec(spec metricSpec) *prometheus.HistogramVec {
	return prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    spec.name,
		Help:    spec.help,
		Buckets: spec.buckets,
	}, spec.labels)
}

func (m *Metrics) SetAllocationState(state AllocationState) {
	m.allocatedCPUs.Set(float64(state.AllocatedCPUs))
	m.availableCPUs.Set(float64(state.AvailableCPUs))
	m.reservedCPUs.Set(float64(state.ReservedCPUs))
	m.activeResourceClaims.Set(float64(state.ActiveResourceClaims))
}

func (m *Metrics) RecordPrepare(result Result, duration time.Duration) {
	m.prepareClaims.WithLabelValues(result.String()).Inc()
	m.prepareClaimDuration.Observe(duration.Seconds())
}

func (m *Metrics) RecordUnprepare(result Result, duration time.Duration) {
	m.unprepareClaims.WithLabelValues(result.String()).Inc()
	m.unprepareClaimDuration.Observe(duration.Seconds())
}

func (m *Metrics) RecordClaimAllocatedCPUs(cpus int) {
	m.claimAllocatedCPUs.Observe(float64(cpus))
}

func (m *Metrics) RecordNRISynchronize(err error, elapsed time.Duration) {
	res := determineResult(err)
	m.nriSynchronizeDuration.WithLabelValues(res.String()).Observe(elapsed.Seconds())
}

func (m *Metrics) RecordNRICreateContainer(err error, claimCount int, elapsed time.Duration) {
	res := determineResult(err)
	alloc := determineAllocation(claimCount)
	m.nriCreateContainerDuration.WithLabelValues(res.String(), alloc.String()).Observe(elapsed.Seconds())
}

func (m *Metrics) RecordNRIStopContainer(err error, claimCount int, elapsed time.Duration) {
	res := determineResult(err)
	alloc := determineAllocation(claimCount)
	m.nriStopContainerDuration.WithLabelValues(res.String(), alloc.String()).Observe(elapsed.Seconds())
}

func (m *Metrics) RecordNRIRemoveContainer(err error, claimCount int, elapsed time.Duration) {
	res := determineResult(err)
	alloc := determineAllocation(claimCount)
	m.nriRemoveContainerDuration.WithLabelValues(res.String(), alloc.String()).Observe(elapsed.Seconds())
}

// RecordCheckpointWrite records one allocation state checkpoint write.
func (m *Metrics) RecordCheckpointWrite(err error, elapsed time.Duration) {
	m.checkpointWriteDuration.WithLabelValues(determineResult(err).String()).Observe(elapsed.Seconds())
}

// RecordCheckpointSerialize records the serialization part of one checkpoint write.
func (m *Metrics) RecordCheckpointSerialize(err error, elapsed time.Duration) {
	m.checkpointSerializeDuration.WithLabelValues(determineResult(err).String()).Observe(elapsed.Seconds())
}

// RecordCheckpointStore records one allocation state store operation.
func (m *Metrics) RecordCheckpointStore(err error, elapsed time.Duration) {
	m.checkpointStoreDuration.WithLabelValues(determineResult(err).String()).Observe(elapsed.Seconds())
}

// RecordCheckpointLoad records one allocation state checkpoint load attempt.
// The outcome is a counter and the duration is the last observed load: the
// driver loads at most once per process, so a histogram would carry a single
// sample and reset on restart.
func (m *Metrics) RecordCheckpointLoad(err error, elapsed time.Duration) {
	m.checkpointLoads.WithLabelValues(determineResult(err).String()).Inc()
	m.checkpointLoadDuration.Set(elapsed.Seconds())
}

func determineResult(err error) Result {
	if err != nil {
		return ResultError
	}
	return ResultSuccess
}

func determineAllocation(claimCount int) CPUAllocation {
	if claimCount < 0 {
		return CPUAllocationUnknown
	}
	if claimCount == 0 {
		return CPUAllocationShared
	}
	return CPUAllocationExclusive
}

type noopRecorder struct{}

// Noop returns a recorder that discards all metric observations.
func Noop() noopRecorder {
	return noopRecorder{}
}

func (noopRecorder) SetAllocationState(AllocationState)                 {}
func (noopRecorder) RecordPrepare(Result, time.Duration)                {}
func (noopRecorder) RecordUnprepare(Result, time.Duration)              {}
func (noopRecorder) RecordClaimAllocatedCPUs(int)                       {}
func (noopRecorder) RecordNRISynchronize(error, time.Duration)          {}
func (noopRecorder) RecordNRICreateContainer(error, int, time.Duration) {}
func (noopRecorder) RecordNRIStopContainer(error, int, time.Duration)   {}
func (noopRecorder) RecordNRIRemoveContainer(error, int, time.Duration) {}
func (noopRecorder) RecordCheckpointWrite(error, time.Duration)         {}
func (noopRecorder) RecordCheckpointSerialize(error, time.Duration)     {}
func (noopRecorder) RecordCheckpointStore(error, time.Duration)         {}
func (noopRecorder) RecordCheckpointLoad(error, time.Duration)          {}
