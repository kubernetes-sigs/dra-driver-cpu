/*
Copyright 2025 The Kubernetes Authors.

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

package cpuinfo

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/utils/cpuset"
)

var testCPUDetails = CPUDetails{
	0: {CpuID: 0, CoreID: 0, SocketID: 0, NUMANodeID: 0, UncoreCacheID: 0},
	1: {CpuID: 1, CoreID: 0, SocketID: 0, NUMANodeID: 0, UncoreCacheID: 0},
	2: {CpuID: 2, CoreID: 1, SocketID: 0, NUMANodeID: 0, UncoreCacheID: 0},
	3: {CpuID: 3, CoreID: 1, SocketID: 0, NUMANodeID: 0, UncoreCacheID: 0},
	4: {CpuID: 4, CoreID: 2, SocketID: 1, NUMANodeID: 1, UncoreCacheID: 1},
	5: {CpuID: 5, CoreID: 2, SocketID: 1, NUMANodeID: 1, UncoreCacheID: 1},
	6: {CpuID: 6, CoreID: 3, SocketID: 1, NUMANodeID: 1, UncoreCacheID: 1},
	7: {CpuID: 7, CoreID: 3, SocketID: 1, NUMANodeID: 1, UncoreCacheID: 1},
}

func TestKeepOnly(t *testing.T) {
	tests := []struct {
		name string
		cpus cpuset.CPUSet
		want CPUDetails
	}{
		{
			name: "partial overlap",
			cpus: cpuset.New(0, 1, 4, 5, 12),
			want: CPUDetails{
				0: testCPUDetails[0],
				1: testCPUDetails[1],
				4: testCPUDetails[4],
				5: testCPUDetails[5],
			},
		},
		{
			name: "no overlap",
			cpus: cpuset.New(100, 101),
			want: CPUDetails{},
		},
		{
			name: "empty set",
			cpus: cpuset.New(),
			want: CPUDetails{},
		},
		{
			name: "full overlap",
			cpus: testCPUDetails.CPUs(),
			want: testCPUDetails,
		},
		{
			name: "superset",
			cpus: testCPUDetails.CPUs().Union(cpuset.New(8, 9, 10, 11)),
			want: testCPUDetails,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := testCPUDetails.KeepOnly(tt.cpus)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("KeepOnly() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCPUs(t *testing.T) {
	assert.True(t, cpuset.New(0, 1, 2, 3, 4, 5, 6, 7).Equals(testCPUDetails.CPUs()))
}

func TestCPUsInNUMANodes(t *testing.T) {
	assert.True(t, cpuset.New(0, 1, 2, 3).Equals(testCPUDetails.CPUsInNUMANodes(0)))
	assert.True(t, cpuset.New(4, 5, 6, 7).Equals(testCPUDetails.CPUsInNUMANodes(1)))
	assert.True(t, cpuset.New(0, 1, 2, 3, 4, 5, 6, 7).Equals(testCPUDetails.CPUsInNUMANodes(0, 1)))
	assert.True(t, cpuset.New().Equals(testCPUDetails.CPUsInNUMANodes(2)))
}

func TestCPUsInCores(t *testing.T) {
	assert.True(t, cpuset.New(0, 1).Equals(testCPUDetails.CPUsInCores(0)))
	assert.True(t, cpuset.New(4, 5).Equals(testCPUDetails.CPUsInCores(2)))
	assert.True(t, cpuset.New(0, 1, 4, 5).Equals(testCPUDetails.CPUsInCores(0, 2)))
	assert.True(t, cpuset.New().Equals(testCPUDetails.CPUsInCores(10)))
}

func TestCPUsInSockets(t *testing.T) {
	assert.True(t, cpuset.New(0, 1, 2, 3).Equals(testCPUDetails.CPUsInSockets(0)))
	assert.True(t, cpuset.New(4, 5, 6, 7).Equals(testCPUDetails.CPUsInSockets(1)))
	assert.True(t, cpuset.New().Equals(testCPUDetails.CPUsInSockets(2)))
}

func TestCPUsInUncoreCaches(t *testing.T) {
	assert.True(t, cpuset.New(0, 1, 2, 3).Equals(testCPUDetails.CPUsInUncoreCaches(0)))
	assert.True(t, cpuset.New(4, 5, 6, 7).Equals(testCPUDetails.CPUsInUncoreCaches(1)))
	assert.True(t, cpuset.New().Equals(testCPUDetails.CPUsInUncoreCaches(2)))
}

func TestNUMANodes(t *testing.T) {
	assert.True(t, cpuset.New(0, 1).Equals(testCPUDetails.NUMANodes()))
}

func TestSockets(t *testing.T) {
	assert.True(t, cpuset.New(0, 1).Equals(testCPUDetails.Sockets()))
}

func TestUnCoresInNUMANodes(t *testing.T) {
	assert.True(t, cpuset.New(0).Equals(testCPUDetails.UncoreInNUMANodes(0)))
	assert.True(t, cpuset.New(1).Equals(testCPUDetails.UncoreInNUMANodes(1)))
	assert.True(t, cpuset.New().Equals(testCPUDetails.UncoreInNUMANodes(2)))
}

func TestSocketsInNUMANodes(t *testing.T) {
	assert.True(t, cpuset.New(0).Equals(testCPUDetails.SocketsInNUMANodes(0)))
	assert.True(t, cpuset.New(1).Equals(testCPUDetails.SocketsInNUMANodes(1)))
}

func TestCoresInSockets(t *testing.T) {
	assert.True(t, cpuset.New(0, 1).Equals(testCPUDetails.CoresInSockets(0)))
	assert.True(t, cpuset.New(2, 3).Equals(testCPUDetails.CoresInSockets(1)))
	assert.True(t, cpuset.New().Equals(testCPUDetails.CoresInSockets(2)))
}

func TestNUMANodesInSockets(t *testing.T) {
	assert.True(t, cpuset.New(0).Equals(testCPUDetails.NUMANodesInSockets(0)))
	assert.True(t, cpuset.New(1).Equals(testCPUDetails.NUMANodesInSockets(1)))
}

func TestCoresInNUMANodes(t *testing.T) {
	assert.True(t, cpuset.New(0, 1).Equals(testCPUDetails.CoresInNUMANodes(0)))
	assert.True(t, cpuset.New(2, 3).Equals(testCPUDetails.CoresInNUMANodes(1)))
}

func TestCoresNeededInUncoreCache(t *testing.T) {
	assert.True(t, cpuset.New(0, 1).Equals(testCPUDetails.CoresNeededInUncoreCache(5, 0)))
	assert.True(t, cpuset.New(0).Equals(testCPUDetails.CoresNeededInUncoreCache(1, 0)))
	assert.True(t, cpuset.New(2, 3).Equals(testCPUDetails.CoresNeededInUncoreCache(2, 1)))
	// Non-existent uncore ID
	assert.True(t, cpuset.New().Equals(testCPUDetails.CoresNeededInUncoreCache(3, 2)))
}

func TestCoresInUncoreCache(t *testing.T) {
	assert.True(t, cpuset.New(0, 1).Equals(testCPUDetails.coresInUncoreCache(0)))
	assert.True(t, cpuset.New(2, 3).Equals(testCPUDetails.coresInUncoreCache(1)))
	assert.True(t, cpuset.New().Equals(testCPUDetails.coresInUncoreCache(2)))
}

// Copied from TestCPUDetailsAreNUMANodesInSameSocket in
// https://github.com/kubernetes/kubernetes/blob/v1.38.0-alpha.2/pkg/kubelet/cm/cpumanager/topology/topology_test.go
func TestAreNUMANodesInSameSocket(t *testing.T) {
	details := CPUDetails{
		0: {CoreID: 0, SocketID: 0, NUMANodeID: 0},
		4: {CoreID: 4, SocketID: 0, NUMANodeID: 0},
		1: {CoreID: 1, SocketID: 1, NUMANodeID: 1},
		5: {CoreID: 5, SocketID: 1, NUMANodeID: 1},
		2: {CoreID: 2, SocketID: 0, NUMANodeID: 2},
		6: {CoreID: 6, SocketID: 0, NUMANodeID: 2},
		3: {CoreID: 3, SocketID: 1, NUMANodeID: 3},
		7: {CoreID: 7, SocketID: 1, NUMANodeID: 3},
	}

	tests := []struct {
		name      string
		NUMANodes []int
		want      bool
	}{
		{name: "empty NUMANodes in same socket", NUMANodes: []int{}, want: true},
		{name: "1 NUMANode in same socket", NUMANodes: []int{3}, want: true},
		{name: "same NUMANodes in same socket", NUMANodes: []int{2, 2}, want: true},
		{name: "two NUMANodes in same socket", NUMANodes: []int{0, 2}, want: true},
		{name: "two NUMANodes not in same socket", NUMANodes: []int{0, 1}, want: false},
		{name: "all NUMANodes not in same socket", NUMANodes: []int{0, 1, 2, 3}, want: false},
		{name: "NUMANodes out of range not in same socket", NUMANodes: []int{0, 2, 5}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := details.AreNUMANodesInSameSocket(tt.NUMANodes)
			if got != tt.want {
				t.Errorf("AreNUMANodesInSameSocket() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCPUDetailsSMT(t *testing.T) {
	tests := []struct {
		name         string
		details      CPUDetails
		wantHasSMT   bool
		wantMaxLevel int
	}{
		{
			name:         "empty",
			details:      CPUDetails{},
			wantHasSMT:   false,
			wantMaxLevel: 0,
		},
		{
			name: "1-way only",
			details: CPUDetails{
				0: {CpuID: 0, CoreID: 0},
				1: {CpuID: 1, CoreID: 1},
			},
			wantHasSMT:   false,
			wantMaxLevel: 1,
		},
		{
			name: "mixed 2-way and 1-way",
			details: CPUDetails{
				0: {CpuID: 0, CoreID: 0, SiblingCPUs: cpuset.New(1)},
				1: {CpuID: 1, CoreID: 0, SiblingCPUs: cpuset.New(0)},
				2: {CpuID: 2, CoreID: 1},
			},
			wantHasSMT:   true,
			wantMaxLevel: 2,
		},
		{
			name: "4-way SMT",
			details: CPUDetails{
				0: {CpuID: 0, CoreID: 0, SiblingCPUs: cpuset.New(1, 2, 3)},
				1: {CpuID: 1, CoreID: 0, SiblingCPUs: cpuset.New(0, 2, 3)},
				2: {CpuID: 2, CoreID: 0, SiblingCPUs: cpuset.New(0, 1, 3)},
				3: {CpuID: 3, CoreID: 0, SiblingCPUs: cpuset.New(0, 1, 2)},
			},
			wantHasSMT:   true,
			wantMaxLevel: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.details.HasSMT(); got != tt.wantHasSMT {
				t.Errorf("HasSMT() = %v, want %v", got, tt.wantHasSMT)
			}
			if got := tt.details.MaxSMTLevel(); got != tt.wantMaxLevel {
				t.Errorf("MaxSMTLevel() = %d, want %d", got, tt.wantMaxLevel)
			}
		})
	}
}
