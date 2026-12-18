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

package store

import (
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/checkpoint"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/cpuinfo"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/cpuset"
)

type benchmarkScale struct {
	name       string
	claims     int
	containers int
}

var benchmarkScales = []benchmarkScale{
	{name: "1Claim_1Container", claims: 1, containers: 1},
	{name: "16Claims_2Containers", claims: 16, containers: 2},
	{name: "64Claims_4Containers", claims: 64, containers: 4},
}

func benchmarkTopology(b *testing.B, numCPUs int) *cpuinfo.CPUTopology {
	b.Helper()
	infos := make([]cpuinfo.CPUInfo, 0, numCPUs)
	numaNodes := 4
	sockets := 2
	for cpuID := range numCPUs {
		infos = append(infos, cpuinfo.CPUInfo{
			CpuID:      cpuID,
			CoreID:     cpuID / 2,
			SocketID:   cpuID * sockets / numCPUs,
			NUMANodeID: cpuID * numaNodes / numCPUs,
		})
	}
	provider := &cpuinfo.MockCPUInfoProvider{CPUInfos: infos}
	topo, err := provider.GetCPUTopology(logr.Discard())
	if err != nil {
		b.Fatalf("build benchmark CPU topology: %v", err)
	}
	return topo
}

func mustNewFileCheckpointManager(b *testing.B) checkpoint.Manager {
	b.Helper()
	mgr, err := checkpoint.NewManager(logr.Discard(), b.TempDir())
	if err != nil {
		b.Fatalf("create checkpoint manager: %v", err)
	}
	return mgr
}

// buildRequests allocates disjoint single-CPU requests plus matching bind inputs for a claim.
func buildRequests(claimIdx, containers int, nextCPU *int) (map[string]cpuset.CPUSet, map[ClaimRequest]cpuset.CPUSet, []ClaimRequest) {
	reqs := make(map[string]cpuset.CPUSet, containers)
	bindReqs := make(map[ClaimRequest]cpuset.CPUSet, containers)
	unbindReqs := make([]ClaimRequest, 0, containers)
	claimUID := types.UID(fmt.Sprintf("claim-uid-%03d", claimIdx))
	for c := range containers {
		reqName := fmt.Sprintf("req-%d", c)
		cpuSet := cpuset.New(*nextCPU)
		*nextCPU++
		reqs[reqName] = cpuSet
		cr := ClaimRequest{ClaimUID: claimUID, Request: reqName}
		bindReqs[cr] = cpuSet
		unbindReqs = append(unbindReqs, cr)
	}
	return reqs, bindReqs, unbindReqs
}

func makeClaimIdent(idx int) ClaimIdentifier {
	return ClaimIdentifier{
		UID: types.UID(fmt.Sprintf("claim-uid-%03d", idx)),
		Claim: types.NamespacedName{
			Namespace: "default",
			Name:      fmt.Sprintf("claim-%03d", idx),
		},
	}
}

// setupBenchState creates an AllocationState seeded with activeClaims already reserved and bound.
func setupBenchState(b *testing.B, totalClaims, containers, activeClaims int, mgr checkpoint.Manager) (*AllocationState, int) {
	b.Helper()
	// Leave spare CPUs beyond all claims * containers so shared-pool checks never fail.
	numCPUs := max(16, totalClaims*containers+8)
	topo := benchmarkTopology(b, numCPUs)
	state := NewAllocationState(topo, AllocationStateConfig{
		NodeName:     "bench-node",
		ReservedCPUs: cpuset.New(0, 1),
	})
	logger := logr.Discard()
	noopMgr := checkpoint.NewNOOPManager()
	nextCPU := 2
	for i := range activeClaims {
		claimIdent := makeClaimIdent(i)
		reqs, bindReqs, _ := buildRequests(i, containers, &nextCPU)
		if err := state.Reserve(logger, noopMgr, claimIdent, reqs, true); err != nil {
			b.Fatalf("reserve background claim %d: %v", i, err)
		}
		podUID := types.UID(fmt.Sprintf("pod-uid-%03d", i))
		for c := range containers {
			cr := ClaimRequest{ClaimUID: claimIdent.UID, Request: fmt.Sprintf("req-%d", c)}
			if _, err := state.Bind(logger, noopMgr, podUID, fmt.Sprintf("container-%d", c), map[ClaimRequest]cpuset.CPUSet{cr: bindReqs[cr]}); err != nil {
				b.Fatalf("bind background claim %d container %d: %v", i, c, err)
			}
		}
	}
	if activeClaims > 0 {
		if err := state.StoreState(logger, mgr); err != nil {
			b.Fatalf("store initial benchmark state: %v", err)
		}
	}
	return state, nextCPU
}

func BenchmarkAllocationStateTransitions(b *testing.B) {
	logger := logr.Discard()
	modes := []struct {
		name       string
		newManager func(b *testing.B) checkpoint.Manager
	}{
		{
			name:       "NoopCheckpoint",
			newManager: func(_ *testing.B) checkpoint.Manager { return checkpoint.NewNOOPManager() },
		},
		{
			name:       "FileCheckpoint",
			newManager: mustNewFileCheckpointManager,
		},
	}

	for _, mode := range modes {
		b.Run(mode.name, func(b *testing.B) {
			for _, sc := range benchmarkScales {
				b.Run(sc.name, func(b *testing.B) {
					mgr := mode.newManager(b)
					// Keep claims-1 active claims populated so each cycle reflects full-state copies and rewrites.
					state, nextCPU := setupBenchState(b, sc.claims, sc.containers, sc.claims-1, mgr)
					targetIdx := sc.claims - 1
					claimIdent := makeClaimIdent(targetIdx)
					podUID := types.UID(fmt.Sprintf("pod-uid-%03d", targetIdx))
					reqs, bindReqs, unbindReqs := buildRequests(targetIdx, sc.containers, &nextCPU)
					singleBind := make(map[ClaimRequest]cpuset.CPUSet, 1)

					b.ReportAllocs()
					for b.Loop() {
						if err := state.Reserve(logger, mgr, claimIdent, reqs, true); err != nil {
							b.Fatalf("Reserve: %v", err)
						}
						for c, cr := range unbindReqs {
							clear(singleBind)
							singleBind[cr] = bindReqs[cr]
							if _, err := state.Bind(logger, mgr, podUID, fmt.Sprintf("container-%d", c), singleBind); err != nil {
								b.Fatalf("Bind: %v", err)
							}
						}
						for c, cr := range unbindReqs {
							if err := state.Unbind(logger, mgr, podUID, fmt.Sprintf("container-%d", c), cr); err != nil {
								b.Fatalf("Unbind: %v", err)
							}
						}
						if err := state.Release(logger, mgr, claimIdent.UID); err != nil {
							b.Fatalf("Release: %v", err)
						}
					}
				})
			}
		})
	}
}

func BenchmarkAllocationStateCheckpointMarshal(b *testing.B) {
	for _, sc := range benchmarkScales {
		b.Run(sc.name, func(b *testing.B) {
			state, _ := setupBenchState(b, sc.claims, sc.containers, sc.claims, checkpoint.NewNOOPManager())
			cp := state.checkpointLocked("bench-boot-id")
			sampleBlob, err := cp.MarshalCheckpoint()
			if err != nil {
				b.Fatalf("marshal sample checkpoint: %v", err)
			}

			b.SetBytes(int64(len(sampleBlob)))
			b.ReportAllocs()
			for b.Loop() {
				out, err := cp.MarshalCheckpoint()
				if err != nil {
					b.Fatalf("MarshalCheckpoint: %v", err)
				}
				if len(out) == 0 {
					b.Fatal("empty checkpoint output")
				}
			}
			b.ReportMetric(float64(len(sampleBlob)), "payload-bytes")
		})
	}
}

func BenchmarkAllocationStateCheckpointUnmarshal(b *testing.B) {
	for _, sc := range benchmarkScales {
		b.Run(sc.name, func(b *testing.B) {
			state, _ := setupBenchState(b, sc.claims, sc.containers, sc.claims, checkpoint.NewNOOPManager())
			cp := state.checkpointLocked("bench-boot-id")
			blob, err := cp.MarshalCheckpoint()
			if err != nil {
				b.Fatalf("marshal checkpoint: %v", err)
			}

			b.SetBytes(int64(len(blob)))
			b.ReportAllocs()
			for b.Loop() {
				decoded := newAllocationStateCheckpoint()
				if err := decoded.UnmarshalCheckpoint(blob); err != nil {
					b.Fatalf("UnmarshalCheckpoint: %v", err)
				}
				if err := decoded.VerifyChecksum(); err != nil {
					b.Fatalf("VerifyChecksum: %v", err)
				}
			}
			b.ReportMetric(float64(len(blob)), "payload-bytes")
		})
	}
}

func BenchmarkAllocationStateStoreLoad(b *testing.B) {
	logger := logr.Discard()
	for _, sc := range benchmarkScales {
		b.Run("StoreState/"+sc.name, func(b *testing.B) {
			mgr := mustNewFileCheckpointManager(b)
			state, _ := setupBenchState(b, sc.claims, sc.containers, sc.claims, mgr)
			cp := state.checkpointLocked(mgr.GetBootID())
			blob, err := cp.MarshalCheckpoint()
			if err != nil {
				b.Fatalf("marshal sample checkpoint: %v", err)
			}

			b.SetBytes(int64(len(blob)))
			b.ReportAllocs()
			for b.Loop() {
				if err := state.StoreState(logger, mgr); err != nil {
					b.Fatalf("StoreState: %v", err)
				}
			}
			b.ReportMetric(float64(len(blob)), "payload-bytes")
		})

		b.Run("LoadState/"+sc.name, func(b *testing.B) {
			mgr := mustNewFileCheckpointManager(b)
			srcState, _ := setupBenchState(b, sc.claims, sc.containers, sc.claims, mgr)
			cp := srcState.checkpointLocked(mgr.GetBootID())
			blob, err := cp.MarshalCheckpoint()
			if err != nil {
				b.Fatalf("marshal sample checkpoint: %v", err)
			}
			target := NewAllocationState(benchmarkTopology(b, max(16, sc.claims*sc.containers+8)), AllocationStateConfig{
				NodeName:     "bench-node",
				ReservedCPUs: cpuset.New(0, 1),
			})

			b.SetBytes(int64(len(blob)))
			b.ReportAllocs()
			for b.Loop() {
				loaded, err := target.LoadState(logger, mgr)
				if err != nil || !loaded {
					b.Fatalf("LoadState loaded=%v err=%v", loaded, err)
				}
			}
			b.ReportMetric(float64(len(blob)), "payload-bytes")
		})
	}
}
