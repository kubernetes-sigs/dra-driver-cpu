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

package driver

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/containerd/nri/pkg/api"
	"github.com/go-logr/logr/testr"
	dracpuapi "github.com/kubernetes-sigs/dra-driver-cpu/api"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/cpuinfo"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/device"
	cpumetrics "github.com/kubernetes-sigs/dra-driver-cpu/pkg/metrics"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/store"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/utils/cpuset"
)

func TestParseDRAEnvToClaimAllocations(t *testing.T) {
	logger := testr.New(t)
	testCases := []struct {
		name                  string
		envs                  []string
		expectedAllocations   map[store.ClaimRequest]cpuset.CPUSet
		expectedErrorContains string
	}{
		{
			name: "single valid env",
			envs: []string{fmt.Sprintf("%s_claim-uid-1=%s", cdiEnvVarPrefix, "0-1")},
			expectedAllocations: map[store.ClaimRequest]cpuset.CPUSet{
				{ClaimUID: "claim-uid-1"}: cpuset.New(0, 1),
			},
		},
		{
			name: "single request-qualified env",
			envs: []string{fmt.Sprintf("%s_claim-uid-1_req-a=%s", cdiEnvVarPrefix, "0-1")},
			expectedAllocations: map[store.ClaimRequest]cpuset.CPUSet{
				{ClaimUID: "claim-uid-1", Request: "req-a"}: cpuset.New(0, 1),
			},
		},
		{
			name: "multiple requests from the same claim",
			envs: []string{
				fmt.Sprintf("%s_claim-uid-1_req-a=%s", cdiEnvVarPrefix, "0,1"),
				fmt.Sprintf("%s_claim-uid-1_req-b=%s", cdiEnvVarPrefix, "2,3"),
			},
			expectedAllocations: map[store.ClaimRequest]cpuset.CPUSet{
				{ClaimUID: "claim-uid-1", Request: "req-a"}: cpuset.New(0, 1),
				{ClaimUID: "claim-uid-1", Request: "req-b"}: cpuset.New(2, 3),
			},
		},
		{
			name: "multiple valid envs",
			envs: []string{
				fmt.Sprintf("%s_claim-uid-1=%s", cdiEnvVarPrefix, "0,1"),
				fmt.Sprintf("%s_claim-uid-2=%s", cdiEnvVarPrefix, "2,3"),
			},
			expectedAllocations: map[store.ClaimRequest]cpuset.CPUSet{
				{ClaimUID: "claim-uid-1"}: cpuset.New(0, 1),
				{ClaimUID: "claim-uid-2"}: cpuset.New(2, 3),
			},
		},
		{
			name: "container-wide assigned cpuset is not a claim",
			envs: []string{
				fmt.Sprintf("%s_claim-uid-1=0-1", cdiEnvVarPrefix),
				dracpuapi.EnvVarExclusiveAssignedCPUSet + "=0-1",
			},
			expectedAllocations: map[store.ClaimRequest]cpuset.CPUSet{
				{ClaimUID: "claim-uid-1"}: cpuset.New(0, 1),
			},
		},
		{
			name:                "no relevant envs",
			envs:                []string{"OTHER_ENV=value"},
			expectedAllocations: map[store.ClaimRequest]cpuset.CPUSet{},
		},
		{
			name:                  "malformed env - no equals",
			envs:                  []string{fmt.Sprintf("%s_claim-uid-1", cdiEnvVarPrefix)},
			expectedErrorContains: "malformed DRA env entry",
		},
		{
			name:                  "malformed env - empty claim UID",
			envs:                  []string{fmt.Sprintf("%s_=0-1", cdiEnvVarPrefix)},
			expectedErrorContains: "malformed DRA env key",
		},
		{
			name:                  "malformed env - empty request name",
			envs:                  []string{fmt.Sprintf("%s_claim-uid-1_=0-1", cdiEnvVarPrefix)},
			expectedErrorContains: "malformed DRA env key",
		},
		{
			name:                  "malformed env - empty claim UID with request",
			envs:                  []string{fmt.Sprintf("%s__req-a=0-1", cdiEnvVarPrefix)},
			expectedErrorContains: "malformed DRA env key",
		},
		{
			name:                  "malformed env - too many components",
			envs:                  []string{fmt.Sprintf("%s_claim-uid-1_req_extra=0-1", cdiEnvVarPrefix)},
			expectedErrorContains: "malformed DRA env key",
		},
		{
			name: "identical duplicate request env entries are deduplicated",
			envs: []string{
				fmt.Sprintf("%s_claim-uid-1_req-a=0-1", cdiEnvVarPrefix),
				fmt.Sprintf("%s_claim-uid-1_req-a=0,1", cdiEnvVarPrefix),
			},
			expectedAllocations: map[store.ClaimRequest]cpuset.CPUSet{
				{ClaimUID: "claim-uid-1", Request: "req-a"}: cpuset.New(0, 1),
			},
		},
		{
			name: "conflicting duplicate request env entries",
			envs: []string{
				fmt.Sprintf("%s_claim-uid-1_req-a=0-1", cdiEnvVarPrefix),
				fmt.Sprintf("%s_claim-uid-1_req-a=2-3", cdiEnvVarPrefix),
			},
			expectedErrorContains: "conflicting DRA env entries",
		},
		{
			name: "conflicting legacy and per-request env entries for same claim",
			envs: []string{
				fmt.Sprintf("%s_claim-uid-1=0-3", cdiEnvVarPrefix),
				fmt.Sprintf("%s_claim-uid-1_req-a=0-1", cdiEnvVarPrefix),
			},
			expectedErrorContains: "conflicting legacy and per-request DRA env entries",
		},
		{
			name: "legacy and per-request env entries for different claims",
			envs: []string{
				fmt.Sprintf("%s_claim-uid-1=0-1", cdiEnvVarPrefix),
				fmt.Sprintf("%s_claim-uid-2_req-a=2-3", cdiEnvVarPrefix),
			},
			expectedAllocations: map[store.ClaimRequest]cpuset.CPUSet{
				{ClaimUID: "claim-uid-1"}:                   cpuset.New(0, 1),
				{ClaimUID: "claim-uid-2", Request: "req-a"}: cpuset.New(2, 3),
			},
		},
		{
			name:                  "malformed env - empty cpuset",
			envs:                  []string{fmt.Sprintf("%s_claim-uid-1_req-a=", cdiEnvVarPrefix)},
			expectedErrorContains: "empty cpuset value",
		},
		{
			name:                  "malformed env - invalid cpuset",
			envs:                  []string{fmt.Sprintf("%s_claim-uid-1=%s", cdiEnvVarPrefix, "a-b")},
			expectedErrorContains: "failed to parse cpuset value",
		},
		{
			name:                "empty env",
			envs:                []string{},
			expectedAllocations: map[store.ClaimRequest]cpuset.CPUSet{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			allocations, err := parseDRAEnvToClaimAllocations(logger, tc.envs)
			if tc.expectedErrorContains != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.expectedErrorContains)
			} else {
				require.NoError(t, err)
				require.Equal(t, len(tc.expectedAllocations), len(allocations))
				for claimReq, expectedCpus := range tc.expectedAllocations {
					actualCpus, ok := allocations[claimReq]
					require.True(t, ok, "missing claim request %+v", claimReq)
					require.True(t, expectedCpus.Equals(actualCpus))
				}
			}
		})
	}
}

func TestCreateContainer(t *testing.T) {
	allCPUs := cpuset.New(0, 1, 2, 3, 4, 5, 6, 7)
	pod := &api.PodSandbox{Id: "pod-id-1", Name: "my-pod", Namespace: "my-ns", Uid: "pod-uid-1"}
	claimUID := types.UID("claim-uid-1")

	var infos []cpuinfo.CPUInfo
	for _, cpuID := range allCPUs.UnsortedList() {
		infos = append(infos, cpuinfo.CPUInfo{CpuID: cpuID, CoreID: cpuID, SocketID: 0, NUMANodeID: 0})
	}
	logger := testr.New(t)
	mockProvider := &cpuinfo.MockCPUInfoProvider{CPUInfos: infos}
	topo, _ := mockProvider.GetCPUTopology(logger)

	// newTestContainer is a local helper to simplify test case definitions.
	newTestContainer := func(claimUID types.UID, cpus string) *api.Container {
		var envs []string
		if cpus != "" {
			envs = append(envs, fmt.Sprintf("%s_%s=%s", cdiEnvVarPrefix, claimUID, cpus))
		}
		return &api.Container{
			Id:           "ctr-id-1",
			PodSandboxId: pod.Id,
			Name:         "my-ctr",
			Env:          envs,
		}
	}

	testCases := []struct {
		name                        string
		podState                    *store.PodState
		allocationState             *store.AllocationState
		container                   *api.Container
		expectedContainerAdjustment *api.ContainerAdjustment
		expectedContainerUpdates    []*api.ContainerUpdate
		expectedErrorContains       string
	}{
		{
			name:     "guaranteed container triggers container adjustment with cpus in resource claim",
			podState: store.NewPodState(),
			allocationState: func() *store.AllocationState {
				allocationState := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName})
				require.NoError(t, allocationState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(cpuset.New(0, 1, 2, 3)), false))
				return allocationState
			}(),
			container: newTestContainer(claimUID, "0-3"),
			expectedContainerAdjustment: &api.ContainerAdjustment{
				Env:   []*api.KeyValue{{Key: dracpuapi.EnvVarExclusiveAssignedCPUSet, Value: "0-3"}},
				Linux: &api.LinuxContainerAdjustment{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-3"}}},
			},
			expectedContainerUpdates: []*api.ContainerUpdate{},
		},
		{
			name:            "shared container triggers container adjustment with all cpus",
			podState:        store.NewPodState(),
			allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
			container:       newTestContainer("", ""),
			expectedContainerAdjustment: &api.ContainerAdjustment{
				Linux: &api.LinuxContainerAdjustment{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-7"}}},
			},
			expectedContainerUpdates: []*api.ContainerUpdate{},
		},
		{
			name:     "shared container created after guaranteed allocation uses shared pool",
			podState: store.NewPodState(),
			allocationState: func() *store.AllocationState {
				allocationState := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName})
				require.NoError(t, allocationState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(cpuset.New(0, 1, 2, 3)), false))
				return allocationState
			}(),
			container: newTestContainer("", ""),
			expectedContainerAdjustment: &api.ContainerAdjustment{
				Linux: &api.LinuxContainerAdjustment{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "4-7"}}},
			},
			expectedContainerUpdates: []*api.ContainerUpdate{},
		},
		{
			name:     "shared container is rejected when shared pool is empty",
			podState: store.NewPodState(),
			allocationState: func() *store.AllocationState {
				allocation := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName})
				require.NoError(t, allocation.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(allCPUs), false))
				return allocation
			}(),
			container:             newTestContainer("", ""),
			expectedErrorContains: "no shared CPUs available",
		},
		{
			name: "guaranteed container triggers container adjustment and update for other shared container",
			podState: func() *store.PodState {
				conf := store.NewPodState()
				conf.SetContainerState("shared-pod-1", store.NewContainerState("shared-ctr-1", "shared-uid-1"))
				conf.SetContainerState("shared-pod-2", store.NewContainerState("shared-ctr-2", "shared-uid-2"))
				return conf
			}(),
			allocationState: func() *store.AllocationState {
				allocationState := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName})
				require.NoError(t, allocationState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(cpuset.New(2, 3)), false))
				return allocationState
			}(),
			container: newTestContainer(claimUID, "2-3"),
			expectedContainerAdjustment: &api.ContainerAdjustment{
				Env:   []*api.KeyValue{{Key: dracpuapi.EnvVarExclusiveAssignedCPUSet, Value: "2-3"}},
				Linux: &api.LinuxContainerAdjustment{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "2-3"}}},
			},
			expectedContainerUpdates: []*api.ContainerUpdate{
				{
					ContainerId: "shared-uid-1",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-1,4-7"}}},
				},
				{
					ContainerId: "shared-uid-2",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-1,4-7"}}},
				},
			},
		},
		{
			name: "guaranteed container is rejected when it would empty an existing shared pool",
			podState: func() *store.PodState {
				conf := store.NewPodState()
				conf.SetContainerState("shared-pod", store.NewContainerState("shared-ctr", "shared-uid"))
				return conf
			}(),
			allocationState: func() *store.AllocationState {
				allocation := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName})
				require.NoError(t, allocation.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(allCPUs), false))
				return allocation
			}(),
			container:             newTestContainer(claimUID, "0-7"),
			expectedErrorContains: "no shared CPUs available",
		},
		{
			name:     "guaranteed container may consume the full pool when no shared containers exist",
			podState: store.NewPodState(),
			allocationState: func() *store.AllocationState {
				allocation := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName})
				require.NoError(t, allocation.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(allCPUs), false))
				return allocation
			}(),
			container: newTestContainer(claimUID, "0-7"),
			expectedContainerAdjustment: &api.ContainerAdjustment{
				Env:   []*api.KeyValue{{Key: dracpuapi.EnvVarExclusiveAssignedCPUSet, Value: "0-7"}},
				Linux: &api.LinuxContainerAdjustment{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-7"}}},
			},
			expectedContainerUpdates: []*api.ContainerUpdate{},
		},
		{
			name:            "guaranteed container with malformed env fails closed",
			podState:        store.NewPodState(),
			allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
			container: &api.Container{
				Id:           "ctr-id-1",
				PodSandboxId: pod.Id,
				Name:         "my-ctr",
				Env:          []string{fmt.Sprintf("%s_%s=%s", cdiEnvVarPrefix, claimUID, "a-b")},
			},
			expectedErrorContains: "failed to parse cpuset value",
		},
		{
			name:            "container with DRA env for unprepared claim fails closed",
			podState:        store.NewPodState(),
			allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
			container:       newTestContainer(claimUID, "0-3"),
			expectedErrorContains: fmt.Sprintf(
				"claim %q is not prepared by this driver",
				claimUID,
			),
		},
		{
			name:     "shared container gets the shared-only CPUs when claims hold every allocatable CPU",
			podState: store.NewPodState(),
			allocationState: func() *store.AllocationState {
				allocationState := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName, ReservedCPUs: cpuset.New(0), SharedOnlyCPUs: cpuset.New(1)})
				require.NoError(t, allocationState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(cpuset.New(2, 3, 4, 5, 6, 7)), true))
				return allocationState
			}(),
			container: newTestContainer("", ""),
			expectedContainerAdjustment: &api.ContainerAdjustment{
				Linux: &api.LinuxContainerAdjustment{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "1"}}},
			},
			expectedContainerUpdates: []*api.ContainerUpdate{},
		},
		{
			name: "guaranteed container taking every allocatable CPU moves other shared containers to the shared-only CPUs",
			podState: func() *store.PodState {
				conf := store.NewPodState()
				conf.SetContainerState("shared-pod-1", store.NewContainerState("shared-ctr-1", "shared-uid-1"))
				return conf
			}(),
			allocationState: func() *store.AllocationState {
				allocationState := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName, ReservedCPUs: cpuset.New(0), SharedOnlyCPUs: cpuset.New(1)})
				require.NoError(t, allocationState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(cpuset.New(2, 3, 4, 5, 6, 7)), true))
				return allocationState
			}(),
			container: newTestContainer(claimUID, "2-7"),
			expectedContainerAdjustment: &api.ContainerAdjustment{
				Env:   []*api.KeyValue{{Key: dracpuapi.EnvVarExclusiveAssignedCPUSet, Value: "2-7"}},
				Linux: &api.LinuxContainerAdjustment{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "2-7"}}},
			},
			expectedContainerUpdates: []*api.ContainerUpdate{
				{
					ContainerId: "shared-uid-1",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "1"}}},
				},
			},
		},
		{
			name:     "container with DRA env that differs from prepared allocation fails closed",
			podState: store.NewPodState(),
			allocationState: func() *store.AllocationState {
				allocationState := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName})
				require.NoError(t, allocationState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(cpuset.New(0, 1)), false))
				return allocationState
			}(),
			container: newTestContainer(claimUID, "0-3"),
			expectedErrorContains: fmt.Sprintf(
				"validation failed for claim %q: cpuset mismatch (expected %q, got %q)",
				claimUID,
				"0-1",
				"0-3",
			),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			driver := &CPUDriver{
				podState:        tc.podState,
				allocationState: tc.allocationState,
				checkpointMgr:   noop,
				metrics:         cpumetrics.Noop(),
			}
			before := tc.allocationState.Snapshot()
			adjust, updates, err := driver.CreateContainer(context.Background(), pod, tc.container)
			if tc.expectedErrorContains != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.expectedErrorContains)
				require.Nil(t, adjust)
				require.Nil(t, updates)
				require.Equal(t, before, tc.allocationState.Snapshot(), "failed CreateContainer must retain prepared allocations")
				require.False(t, tc.allocationState.IsOwner(types.UID(pod.Uid), tc.container.Name, store.ClaimRequest{ClaimUID: claimUID}), "failed CreateContainer must not retain claim owners")
				require.Nil(t, tc.podState.GetContainerState(types.UID(pod.Uid), tc.container.Name), "failed CreateContainer must not retain container state")
				return
			}

			require.NoError(t, err)
			require.Equal(t, tc.expectedContainerAdjustment, adjust)
			require.ElementsMatch(t, tc.expectedContainerUpdates, updates)
		})
	}
}

func TestCreateContainerMultiRequest(t *testing.T) {
	logger := testr.New(t)
	allCPUs := cpuset.New(0, 1, 2, 3, 4, 5, 6, 7)
	var infos []cpuinfo.CPUInfo
	for _, cpuID := range allCPUs.UnsortedList() {
		infos = append(infos, cpuinfo.CPUInfo{CpuID: cpuID, CoreID: cpuID, SocketID: 0, NUMANodeID: 0})
	}
	topo, err := (&cpuinfo.MockCPUInfoProvider{CPUInfos: infos}).GetCPUTopology(logger)
	require.NoError(t, err)

	pod := &api.PodSandbox{Id: "pod-id-1", Name: "my-pod", Namespace: "my-ns", Uid: "pod-uid-1"}
	otherPod := &api.PodSandbox{Id: "pod-id-2", Name: "other-pod", Namespace: "my-ns", Uid: "pod-uid-2"}
	claimUID := types.UID("claim-uid-1")

	type reqOwner struct {
		podUID    types.UID
		container string
	}
	myCtrOwner := reqOwner{podUID: types.UID(pod.Uid), container: "my-ctr"}
	otherCtrOwner := reqOwner{podUID: types.UID(pod.Uid), container: "other-ctr"}

	defaultRequests := map[string]cpuset.CPUSet{
		"req-a": cpuset.New(0, 1),
		"req-b": cpuset.New(2, 3),
	}
	fullPoolRequests := map[string]cpuset.CPUSet{
		"req-a": cpuset.New(0, 1, 2, 3),
		"req-b": cpuset.New(4, 5, 6, 7),
	}

	testCases := []struct {
		name                   string
		requests               map[string]cpuset.CPUSet
		preBound               map[string]reqOwner
		withSharedCtr          bool
		pod                    *api.PodSandbox
		envs                   []string
		expectedCPUs           string
		expectedErr            string
		expectedOwners         map[string][]reqOwner
		intraPodSharingAllowed bool
	}{
		{
			name:           "binds single request",
			envs:           []string{"DRA_CPUSET_claim-uid-1_req-a=0-1"},
			expectedCPUs:   "0-1",
			expectedOwners: map[string][]reqOwner{"req-a": {myCtrOwner}},
		},
		{
			name:           "second container binds sibling request",
			preBound:       map[string]reqOwner{"req-a": otherCtrOwner},
			envs:           []string{"DRA_CPUSET_claim-uid-1_req-b=2-3"},
			expectedCPUs:   "2-3",
			expectedOwners: map[string][]reqOwner{"req-a": {otherCtrOwner}, "req-b": {myCtrOwner}},
		},
		{
			name:           "container binds multiple requests of same claim",
			envs:           []string{"DRA_CPUSET_claim-uid-1_req-a=0-1", "DRA_CPUSET_claim-uid-1_req-b=2-3"},
			expectedCPUs:   "0-3",
			expectedOwners: map[string][]reqOwner{"req-a": {myCtrOwner}, "req-b": {myCtrOwner}},
		},
		{
			name:           "rejects already-owned request",
			preBound:       map[string]reqOwner{"req-a": otherCtrOwner},
			envs:           []string{"DRA_CPUSET_claim-uid-1_req-a=0-1"},
			expectedErr:    fmt.Sprintf("claimUID %q is already bound to pod %q container %q on request %q", claimUID, pod.Uid, otherCtrOwner.container, "req-a"),
			expectedOwners: map[string][]reqOwner{"req-a": {otherCtrOwner}},
		},
		{
			name:           "rejects cross-pod sibling request",
			preBound:       map[string]reqOwner{"req-a": otherCtrOwner},
			pod:            otherPod,
			envs:           []string{"DRA_CPUSET_claim-uid-1_req-b=2-3"},
			expectedErr:    fmt.Sprintf("claimUID %q is already bound to pod %q", claimUID, pod.Uid),
			expectedOwners: map[string][]reqOwner{"req-a": {otherCtrOwner}},
		},
		{
			name:           "multi-request bind fails atomically when one request is already owned",
			preBound:       map[string]reqOwner{"req-a": otherCtrOwner},
			envs:           []string{"DRA_CPUSET_claim-uid-1_req-a=0-1", "DRA_CPUSET_claim-uid-1_req-b=2-3"},
			expectedErr:    fmt.Sprintf("claimUID %q is already bound to pod %q container %q on request %q", claimUID, pod.Uid, otherCtrOwner.container, "req-a"),
			expectedOwners: map[string][]reqOwner{"req-a": {otherCtrOwner}},
		},
		{
			name:           "rollback unbinds failing sibling request and preserves existing owner",
			requests:       fullPoolRequests,
			preBound:       map[string]reqOwner{"req-a": otherCtrOwner},
			withSharedCtr:  true,
			envs:           []string{"DRA_CPUSET_claim-uid-1_req-b=4-7"},
			expectedErr:    "no shared CPUs available",
			expectedOwners: map[string][]reqOwner{"req-a": {otherCtrOwner}},
		},
		{
			name:          "rollback unbinds all newly bound requests on shared pool exhaustion",
			requests:      fullPoolRequests,
			withSharedCtr: true,
			envs:          []string{"DRA_CPUSET_claim-uid-1_req-a=0-3", "DRA_CPUSET_claim-uid-1_req-b=4-7"},
			expectedErr:   "no shared CPUs available",
		},
		{
			name:                   "shares already owned request when intra-pod sharing enabled",
			intraPodSharingAllowed: true,
			preBound:               map[string]reqOwner{"req-a": otherCtrOwner},
			envs:                   []string{"DRA_CPUSET_claim-uid-1_req-a=0-1"},
			expectedCPUs:           "0-1",
			expectedOwners:         map[string][]reqOwner{"req-a": {otherCtrOwner, myCtrOwner}},
		},
		{
			name:                   "shares overlapping whole claim when intra-pod sharing enabled",
			intraPodSharingAllowed: true,
			preBound:               map[string]reqOwner{"req-a": otherCtrOwner},
			envs:                   []string{"DRA_CPUSET_claim-uid-1_req-a=0-1", "DRA_CPUSET_claim-uid-1_req-b=2-3"},
			expectedCPUs:           "0-3",
			expectedOwners:         map[string][]reqOwner{"req-a": {otherCtrOwner, myCtrOwner}, "req-b": {myCtrOwner}},
		},
		{
			name:                   "rejects cross-pod sharing even when intra-pod sharing enabled",
			intraPodSharingAllowed: true,
			preBound:               map[string]reqOwner{"req-a": otherCtrOwner},
			pod:                    otherPod,
			envs:                   []string{"DRA_CPUSET_claim-uid-1_req-a=0-1"},
			expectedErr:            fmt.Sprintf("claimUID %q is already bound to pod %q", claimUID, pod.Uid),
			expectedOwners:         map[string][]reqOwner{"req-a": {otherCtrOwner}},
		},
		{
			name:                   "rollback unbinds failing sharing container and preserves existing holder",
			intraPodSharingAllowed: true,
			requests:               fullPoolRequests,
			preBound:               map[string]reqOwner{"req-a": otherCtrOwner},
			withSharedCtr:          true,
			envs:                   []string{"DRA_CPUSET_claim-uid-1_req-a=0-3"},
			expectedErr:            "no shared CPUs available",
			expectedOwners:         map[string][]reqOwner{"req-a": {otherCtrOwner}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			requests := tc.requests
			if requests == nil {
				requests = defaultRequests
			}
			testPod := tc.pod
			if testPod == nil {
				testPod = pod
			}

			allocState := store.NewAllocationState(topo, store.AllocationStateConfig{
				NodeName:               testNodeName,
				IntraPodSharingAllowed: tc.intraPodSharingAllowed,
			})
			require.NoError(t, allocState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, requests, false))
			for reqName, owner := range tc.preBound {
				_, err := allocState.Bind(logger, noop, owner.podUID, owner.container, map[store.ClaimRequest]cpuset.CPUSet{
					{ClaimUID: claimUID, Request: reqName}: requests[reqName],
				})
				require.NoError(t, err)
			}

			podState := store.NewPodState()
			if tc.withSharedCtr {
				podState.SetContainerState("shared-pod", store.NewContainerState("shared-ctr", "shared-uid"))
			}

			driver := &CPUDriver{
				podState:        podState,
				allocationState: allocState,
				checkpointMgr:   noop,
				metrics:         cpumetrics.Noop(),
			}

			adjust, updates, err := driver.CreateContainer(context.Background(), testPod, &api.Container{
				Id:           "ctr-id-1",
				PodSandboxId: testPod.Id,
				Name:         "my-ctr",
				Env:          tc.envs,
			})
			if tc.expectedErr != "" {
				require.ErrorContains(t, err, tc.expectedErr)
				require.Nil(t, adjust)
				require.Nil(t, updates)
				require.Nil(t, podState.GetContainerState(types.UID(testPod.Uid), "my-ctr"))
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.expectedCPUs, adjust.Linux.Resources.Cpu.Cpus)
				require.Equal(t, []*api.KeyValue{{Key: dracpuapi.EnvVarExclusiveAssignedCPUSet, Value: tc.expectedCPUs}}, adjust.Env)
				require.Empty(t, updates)
				claimUIDs, removed := podState.RemoveContainerState(types.UID(testPod.Uid), "my-ctr", "ctr-id-1")
				require.True(t, removed)
				require.Equal(t, []types.UID{claimUID}, claimUIDs)
			}

			candidates := []reqOwner{
				{podUID: types.UID(testPod.Uid), container: "my-ctr"},
				otherCtrOwner,
			}
			for reqName := range requests {
				claimReq := store.ClaimRequest{ClaimUID: claimUID, Request: reqName}
				wantSet := tc.expectedOwners[reqName]
				for _, candidate := range candidates {
					require.Equal(t, slices.Contains(wantSet, candidate), allocState.IsOwner(candidate.podUID, candidate.container, claimReq))
				}
			}
		})
	}
}

func TestStopContainer(t *testing.T) {
	logger := testr.New(t)
	allCPUs := cpuset.New(0, 1, 2, 3, 4, 5, 6, 7)
	pod1 := &api.PodSandbox{Id: "pod-id-1", Name: "my-pod-1", Namespace: "my-ns", Uid: "pod-uid-1"}
	ctr1 := &api.Container{Id: "ctr-id-1", PodSandboxId: pod1.Id, Name: "my-ctr-1"}
	pod2 := &api.PodSandbox{Id: "pod-id-2", Name: "my-pod-2", Namespace: "my-ns", Uid: "pod-uid-2"}
	ctr2 := &api.Container{Id: "ctr-id-2", PodSandboxId: pod2.Id, Name: "my-ctr-2"}

	var infos []cpuinfo.CPUInfo
	for _, cpuID := range allCPUs.UnsortedList() {
		infos = append(infos, cpuinfo.CPUInfo{CpuID: cpuID, CoreID: cpuID, SocketID: 0, NUMANodeID: 0})
	}
	mockProvider := &cpuinfo.MockCPUInfoProvider{CPUInfos: infos}
	topo, _ := mockProvider.GetCPUTopology(logger)

	testCases := []struct {
		name   string
		driver *CPUDriver
	}{
		{
			name: "Stop guaranteed container does not update shared containers",
			driver: func() *CPUDriver {
				driver := &CPUDriver{
					podState:        store.NewPodState(),
					allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
					checkpointMgr:   noop,
					topology:        deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
					metrics:         cpumetrics.Noop(),
				}
				claimUID := types.UID("claim-uid-1")
				require.NoError(t, driver.allocationState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(cpuset.New(0, 1)), false))
				driver.podState.SetContainerState(types.UID(pod1.Uid), store.NewContainerState(ctr1.Name, types.UID(ctr1.Id), claimUID))
				driver.podState.SetContainerState(types.UID(pod2.Uid), store.NewContainerState(ctr2.Name, types.UID(ctr2.Id)))
				return driver
			}(),
		},
		{
			name: "Stop non-guaranteed container does not set update required",
			driver: func() *CPUDriver {
				driver := &CPUDriver{
					podState:        store.NewPodState(),
					allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
					checkpointMgr:   noop,
					topology:        deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
					metrics:         cpumetrics.Noop(),
				}
				driver.podState.SetContainerState(types.UID(pod1.Uid), store.NewContainerState(ctr1.Name, types.UID(ctr1.Id)))
				driver.podState.SetContainerState(types.UID(pod2.Uid), store.NewContainerState(ctr2.Name, types.UID(ctr2.Id)))
				return driver
			}(),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			upd, err := tc.driver.StopContainer(context.Background(), pod1, ctr1)
			require.NoError(t, err)
			require.Empty(t, upd)
		})
	}
}

func TestGuaranteedContainerRestartWithoutReprepare(t *testing.T) {
	logger := testr.New(t)
	allCPUs := cpuset.New(0, 1, 2, 3)
	var infos []cpuinfo.CPUInfo
	for _, cpuID := range allCPUs.UnsortedList() {
		infos = append(infos, cpuinfo.CPUInfo{CpuID: cpuID, CoreID: cpuID, SocketID: 0, NUMANodeID: 0})
	}
	topo, err := (&cpuinfo.MockCPUInfoProvider{CPUInfos: infos}).GetCPUTopology(logger)
	require.NoError(t, err)

	claimUID := types.UID("claim-restart")
	claimCPUs := cpuset.New(0, 1)
	allocState := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName})
	require.NoError(t, allocState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(claimCPUs), false))
	driver := &CPUDriver{
		podState:        store.NewPodState(),
		allocationState: allocState,
		checkpointMgr:   noop,
		topology:        deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
		metrics:         cpumetrics.Noop(),
	}
	driver.podState.SetContainerState("shared-pod", store.NewContainerState("shared", "shared-container"))

	pod := &api.PodSandbox{Id: "sandbox", Uid: "pod", Name: "pod", Namespace: "ns"}
	container := func(id string) *api.Container {
		return &api.Container{
			Id:           id,
			PodSandboxId: pod.Id,
			Name:         "app",
			Env:          []string{fmt.Sprintf("%s_%s=%s", cdiEnvVarPrefix, claimUID, claimCPUs.String())},
		}
	}

	first := container("container-1")
	adjustment, updates, err := driver.CreateContainer(context.Background(), pod, first)
	require.NoError(t, err)
	require.Equal(t, claimCPUs.String(), adjustment.Linux.Resources.Cpu.Cpus)
	require.Len(t, updates, 1)
	require.True(t, allocState.GetSharedCPUs().Equals(cpuset.New(2, 3)))

	updates, err = driver.StopContainer(context.Background(), pod, first)
	require.NoError(t, err)
	require.Empty(t, updates)
	preparedCPUs, ok := allocState.GetResourceClaimAllocation(claimUID)
	require.True(t, ok)
	require.True(t, preparedCPUs.Equals(claimCPUs))
	require.True(t, allocState.GetSharedCPUs().Equals(cpuset.New(2, 3)))
	require.True(t, driver.allocationState.IsOwner(types.UID(pod.Uid), "app", store.ClaimRequest{ClaimUID: claimUID}))

	restarted := container("container-2")
	adjustment, updates, err = driver.CreateContainer(context.Background(), pod, restarted)
	require.NoError(t, err)
	require.Equal(t, claimCPUs.String(), adjustment.Linux.Resources.Cpu.Cpus)
	require.Empty(t, updates)
	require.True(t, allocState.GetSharedCPUs().Equals(cpuset.New(2, 3)))
	require.True(t, driver.allocationState.IsOwner(types.UID(pod.Uid), "app", store.ClaimRequest{ClaimUID: claimUID}))

	// Delayed events for the old runtime ID must not remove or release the replacement.
	require.NoError(t, driver.RemoveContainer(context.Background(), pod, first))
	require.NotNil(t, driver.podState.GetContainerState(types.UID(pod.Uid), restarted.Name))
	require.True(t, allocState.GetSharedCPUs().Equals(cpuset.New(2, 3)))

	updates, err = driver.StopContainer(context.Background(), pod, first)
	require.NoError(t, err)
	require.Empty(t, updates)
	require.NotNil(t, driver.podState.GetContainerState(types.UID(pod.Uid), restarted.Name))
	require.True(t, allocState.GetSharedCPUs().Equals(cpuset.New(2, 3)))

	updates, err = driver.StopContainer(context.Background(), pod, restarted)
	require.NoError(t, err)
	require.Empty(t, updates)
	require.Nil(t, driver.podState.GetContainerState(types.UID(pod.Uid), restarted.Name))
	require.True(t, allocState.GetSharedCPUs().Equals(cpuset.New(2, 3)))
}

func TestGuaranteedContainerRestartNotBlockedByEmptySharedPool(t *testing.T) {
	logger := testr.New(t)
	allCPUs := cpuset.New(0, 1, 2, 3)
	infos := make([]cpuinfo.CPUInfo, 0, allCPUs.Size())
	for _, cpuID := range allCPUs.UnsortedList() {
		infos = append(infos, cpuinfo.CPUInfo{CpuID: cpuID, CoreID: cpuID, SocketID: 0, NUMANodeID: 0})
	}
	topo, err := (&cpuinfo.MockCPUInfoProvider{CPUInfos: infos}).GetCPUTopology(logger)
	require.NoError(t, err)

	claimUID := types.UID("claim-full")
	allocState := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName})
	require.NoError(t, allocState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(allCPUs), false))
	pod := &api.PodSandbox{Id: "sandbox", Uid: "pod", Name: "pod", Namespace: "ns"}
	_, err = allocState.Bind(logger, noop, types.UID(pod.Uid), "app", map[store.ClaimRequest]cpuset.CPUSet{{ClaimUID: claimUID}: allCPUs})
	require.NoError(t, err)

	driver := &CPUDriver{
		podState:        store.NewPodState(),
		allocationState: allocState,
		checkpointMgr:   noop,
		topology:        deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
		metrics:         cpumetrics.Noop(),
	}
	driver.podState.SetContainerState("shared-pod", store.NewContainerState("shared", "shared-container"))
	container := &api.Container{
		Id:           "replacement",
		PodSandboxId: pod.Id,
		Name:         "app",
		Env:          []string{fmt.Sprintf("%s_%s=%s", cdiEnvVarPrefix, claimUID, allCPUs.String())},
	}

	// An existing exclusive container may restart even if the shared pool is
	// empty: restart does not emit shared-container updates, and exhausting the
	// shared pool is rejected earlier during DRA claim preparation.
	adjustment, updates, err := driver.CreateContainer(context.Background(), pod, container)
	require.NoError(t, err)
	require.NotNil(t, adjustment)
	require.Empty(t, updates)
	require.True(t, allocState.IsOwner(types.UID(pod.Uid), "app", store.ClaimRequest{ClaimUID: claimUID}), "an existing owner must not be removed on restart rejection")
}

func TestNRISynchronize(t *testing.T) {
	logger := testr.New(t)
	allCPUs := cpuset.New(0, 1, 2, 3, 4, 5, 6, 7)
	var infos []cpuinfo.CPUInfo
	for _, cpuID := range allCPUs.UnsortedList() {
		infos = append(infos, cpuinfo.CPUInfo{CpuID: cpuID})
	}
	mockProvider := &cpuinfo.MockCPUInfoProvider{CPUInfos: infos}
	topo, _ := mockProvider.GetCPUTopology(logger)

	pod1 := &api.PodSandbox{Id: "pod-id-1", Name: "my-pod-1", Namespace: "my-ns", Uid: "pod-uid-1"}
	pod2 := &api.PodSandbox{Id: "pod-id-2", Name: "my-pod-2", Namespace: "my-ns", Uid: "pod-uid-2"}

	testCases := []struct {
		name                 string
		driver               *CPUDriver
		runtimePods          []*api.PodSandbox
		runtimeCtrs          []*api.Container
		expectedUpdates      []*api.ContainerUpdate
		expectedError        string
		expectedRefreshCalls int
		verify               func(t *testing.T, driver *CPUDriver)
	}{
		{
			name: "empty runtime state clears the store",
			driver: func() *CPUDriver {
				driver := &CPUDriver{
					podState:        store.NewPodState(),
					allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
					checkpointMgr:   noop,
					cdiMgr:          newMockCdiMgr(),
					topology:        deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
					metrics:         cpumetrics.Noop(),
				}
				driver.podState.SetContainerState(types.UID(pod1.Uid), store.NewContainerState("stale-ctr", "stale-id", types.UID("stale-claim")))
				return driver
			}(),
			runtimePods:     []*api.PodSandbox{},
			runtimeCtrs:     []*api.Container{},
			expectedUpdates: []*api.ContainerUpdate{},
		},
		{
			name: "mixed containers across multiple pods",
			driver: &CPUDriver{
				podState:        store.NewPodState(),
				allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
				checkpointMgr:   noop,
				cdiMgr: newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{
					"claim-A": cpuset.New(0, 1),
				}),
				topology: deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
				metrics:  cpumetrics.Noop(),
			},
			runtimePods: []*api.PodSandbox{pod1, pod2},
			runtimeCtrs: []*api.Container{
				{Id: "p1-guaranteed", PodSandboxId: pod1.Id, Name: "guaranteed-ctr", Env: []string{fmt.Sprintf("%s_claim-A=%s", cdiEnvVarPrefix, "0,1")}},
				{Id: "p1-shared", PodSandboxId: pod1.Id, Name: "shared-ctr"},
				{Id: "p2-shared", PodSandboxId: pod2.Id, Name: "shared-ctr"},
			},
			expectedUpdates: []*api.ContainerUpdate{
				{
					ContainerId: "p1-guaranteed",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-1"}}},
				},
				{
					ContainerId: "p1-shared",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "2-7"}}},
				},
				{
					ContainerId: "p2-shared",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "2-7"}}},
				},
			},
			expectedRefreshCalls: 1,
		},
		{
			name: "only shared containers",
			driver: &CPUDriver{
				podState:        store.NewPodState(),
				allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
				checkpointMgr:   noop,
				cdiMgr:          newMockCdiMgr(),
				topology:        deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
				metrics:         cpumetrics.Noop(),
			},
			runtimePods: []*api.PodSandbox{pod1, pod2},
			runtimeCtrs: []*api.Container{
				{Id: "p1-shared", PodSandboxId: pod1.Id, Name: "shared-ctr"},
				{Id: "p2-shared", PodSandboxId: pod2.Id, Name: "shared-ctr"},
			},
			expectedUpdates: []*api.ContainerUpdate{
				{
					ContainerId: "p1-shared",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-7"}}},
				},
				{
					ContainerId: "p2-shared",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-7"}}},
				},
			},
		},
		{
			name: "synchronize rejects an empty shared pool with existing shared containers",
			driver: &CPUDriver{
				podState:        store.NewPodState(),
				allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
				checkpointMgr:   noop,
				cdiMgr: newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{
					"claim-full": allCPUs,
				}),
				topology: deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
				metrics:  cpumetrics.Noop(),
			},
			runtimePods: []*api.PodSandbox{pod1},
			runtimeCtrs: []*api.Container{
				{Id: "p1-guaranteed", PodSandboxId: pod1.Id, Name: "guaranteed-ctr", Env: []string{fmt.Sprintf("%s_claim-full=%s", cdiEnvVarPrefix, allCPUs.String())}},
				{Id: "p1-shared", PodSandboxId: pod1.Id, Name: "shared-ctr"},
			},
			expectedError:        "no shared CPUs available",
			expectedRefreshCalls: 1,
		},
		{
			name: "only guaranteed containers",
			driver: &CPUDriver{
				podState:        store.NewPodState(),
				allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
				checkpointMgr:   noop,
				cdiMgr: newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{
					"claim-A": cpuset.New(0, 1),
					"claim-B": cpuset.New(2, 3),
				}),
				topology: deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
				metrics:  cpumetrics.Noop(),
			},
			runtimePods: []*api.PodSandbox{pod1, pod2},
			runtimeCtrs: []*api.Container{
				{Id: "p1-guaranteed", PodSandboxId: pod1.Id, Name: "guaranteed-ctr", Env: []string{fmt.Sprintf("%s_claim-A=%s", cdiEnvVarPrefix, "0,1")}},
				{Id: "p2-guaranteed", PodSandboxId: pod2.Id, Name: "guaranteed-ctr", Env: []string{fmt.Sprintf("%s_claim-B=%s", cdiEnvVarPrefix, "2,3")}},
			},
			expectedUpdates: []*api.ContainerUpdate{
				{
					ContainerId: "p1-guaranteed",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-1"}}},
				},
				{
					ContainerId: "p2-guaranteed",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "2-3"}}},
				},
			},
			expectedRefreshCalls: 1,
		},
		{
			name: "container with multiple claims",
			driver: &CPUDriver{
				podState:        store.NewPodState(),
				allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
				checkpointMgr:   noop,
				cdiMgr: newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{
					"claim-A": cpuset.New(0, 1),
					"claim-B": cpuset.New(2, 3),
				}),
				topology: deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
				metrics:  cpumetrics.Noop(),
			},
			runtimePods: []*api.PodSandbox{pod1},
			runtimeCtrs: []*api.Container{
				{Id: "p1-multi-claim", PodSandboxId: pod1.Id, Name: "multi-claim-ctr", Env: []string{fmt.Sprintf("%s_claim-A=%s", cdiEnvVarPrefix, "0,1"), fmt.Sprintf("%s_claim-B=%s", cdiEnvVarPrefix, "2,3")}},
			},
			expectedUpdates: []*api.ContainerUpdate{
				{
					ContainerId: "p1-multi-claim",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-3"}}},
				},
			},
			expectedRefreshCalls: 1,
		},
		{
			name: "malformed DRA env does not prevent other containers from synchronizing",
			driver: &CPUDriver{
				podState:        store.NewPodState(),
				allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
				checkpointMgr:   noop,
				cdiMgr: newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{
					"claim-A": cpuset.New(0, 1),
				}),
				topology: deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
				metrics:  cpumetrics.Noop(),
			},
			runtimePods: []*api.PodSandbox{pod1},
			runtimeCtrs: []*api.Container{
				{Id: "p1-malformed", PodSandboxId: pod1.Id, Name: "malformed-ctr", Env: []string{fmt.Sprintf("%s_claim-A=%s", cdiEnvVarPrefix, "a-b")}},
				{Id: "p1-guaranteed", PodSandboxId: pod1.Id, Name: "guaranteed-ctr", Env: []string{fmt.Sprintf("%s_claim-A=%s", cdiEnvVarPrefix, "0,1")}},
			},
			expectedUpdates: []*api.ContainerUpdate{
				{
					ContainerId: "p1-guaranteed",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-1"}}},
				},
			},
			expectedRefreshCalls: 1,
		},
		{
			name: "CDI cache refresh error does not prevent valid claims from synchronizing",
			driver: func() *CPUDriver {
				cdiMgr := newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{
					"claim-A": cpuset.New(0, 1),
					"claim-B": cpuset.New(2, 3),
				})
				cdiMgr.refreshError = fmt.Errorf("unrelated invalid CDI spec")
				return &CPUDriver{
					podState:        store.NewPodState(),
					allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
					checkpointMgr:   noop,
					cdiMgr:          cdiMgr,
					topology:        deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
					metrics:         cpumetrics.Noop(),
				}
			}(),
			runtimePods: []*api.PodSandbox{pod1},
			runtimeCtrs: []*api.Container{
				{Id: "p1-guaranteed", PodSandboxId: pod1.Id, Name: "guaranteed-ctr", Env: []string{fmt.Sprintf("%s_claim-A=%s", cdiEnvVarPrefix, "0,1"), fmt.Sprintf("%s_claim-B=%s", cdiEnvVarPrefix, "2,3")}},
			},
			expectedUpdates: []*api.ContainerUpdate{
				{
					ContainerId: "p1-guaranteed",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-3"}}},
				},
			},
			expectedRefreshCalls: 1,
		},
		{
			name: "invalid claim does not prevent other containers from synchronizing",
			driver: &CPUDriver{
				podState:        store.NewPodState(),
				allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
				checkpointMgr:   noop,
				cdiMgr: newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{
					"claim-B": cpuset.New(2, 3),
				}),
				topology: deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
				metrics:  cpumetrics.Noop(),
			},
			runtimePods: []*api.PodSandbox{pod1, pod2},
			runtimeCtrs: []*api.Container{
				{Id: "p1-invalid", PodSandboxId: pod1.Id, Name: "invalid-ctr", Env: []string{fmt.Sprintf("%s_claim-A=%s", cdiEnvVarPrefix, "0,1")}},
				{Id: "p2-guaranteed", PodSandboxId: pod2.Id, Name: "guaranteed-ctr", Env: []string{fmt.Sprintf("%s_claim-B=%s", cdiEnvVarPrefix, "2,3")}},
			},
			expectedUpdates: []*api.ContainerUpdate{
				{
					ContainerId: "p2-guaranteed",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "2-3"}}},
				},
				{
					ContainerId: "p1-invalid",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-1,4-7"}}},
				},
			},
			expectedRefreshCalls: 1,
		},
		{
			name: "runtime DRA env that mismatches driver-owned CDI spec is ignored",
			driver: &CPUDriver{
				podState:        store.NewPodState(),
				allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
				checkpointMgr:   noop,
				cdiMgr: newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{
					"claim-A": cpuset.New(2, 3),
				}),
				topology: deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
				metrics:  cpumetrics.Noop(),
			},
			runtimePods: []*api.PodSandbox{pod1},
			runtimeCtrs: []*api.Container{
				{Id: "p1-invalid", PodSandboxId: pod1.Id, Name: "invalid-ctr", Env: []string{fmt.Sprintf("%s_claim-A=%s", cdiEnvVarPrefix, "0,1")}},
			},
			expectedUpdates: []*api.ContainerUpdate{
				{
					ContainerId: "p1-invalid",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-7"}}},
				},
			},
			expectedRefreshCalls: 1,
		},
		{
			name: "two containers using different requests of a multi-request claim",
			driver: &CPUDriver{
				podState:        store.NewPodState(),
				allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
				checkpointMgr:   noop,
				cdiMgr: newMockCdiMgrWithRequestAllocations(map[types.UID]map[string]cpuset.CPUSet{
					"claim-A": {
						"req-a": cpuset.New(0, 1),
						"req-b": cpuset.New(2, 3),
					},
				}),
				topology: deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
				metrics:  cpumetrics.Noop(),
			},
			runtimePods: []*api.PodSandbox{pod1, pod2},
			runtimeCtrs: []*api.Container{
				{Id: "p1-req-a", PodSandboxId: pod1.Id, Name: "ctr-a", Env: []string{"DRA_CPUSET_claim-A_req-a=0-1"}},
				{Id: "p1-req-b", PodSandboxId: pod1.Id, Name: "ctr-b", Env: []string{"DRA_CPUSET_claim-A_req-b=2-3"}},
				{Id: "p2-shared", PodSandboxId: pod2.Id, Name: "shared-ctr"},
			},
			expectedUpdates: []*api.ContainerUpdate{
				{
					ContainerId: "p1-req-a",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-1"}}},
				},
				{
					ContainerId: "p1-req-b",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "2-3"}}},
				},
				{
					ContainerId: "p2-shared",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "4-7"}}},
				},
			},
			expectedRefreshCalls: 1,
		},
		{
			name: "single running container on multi-request claim keeps sibling request out of shared pool",
			driver: &CPUDriver{
				podState:        store.NewPodState(),
				allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
				checkpointMgr:   noop,
				cdiMgr: newMockCdiMgrWithRequestAllocations(map[types.UID]map[string]cpuset.CPUSet{
					"claim-A": {
						"req-a": cpuset.New(0, 1),
						"req-b": cpuset.New(2, 3),
					},
				}),
				topology: deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
				metrics:  cpumetrics.Noop(),
			},
			runtimePods: []*api.PodSandbox{pod1, pod2},
			runtimeCtrs: []*api.Container{
				{Id: "p1-req-a", PodSandboxId: pod1.Id, Name: "ctr-a", Env: []string{"DRA_CPUSET_claim-A_req-a=0-1"}},
				{Id: "p2-shared", PodSandboxId: pod2.Id, Name: "shared-ctr"},
			},
			expectedUpdates: []*api.ContainerUpdate{
				{
					ContainerId: "p1-req-a",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-1"}}},
				},
				{
					ContainerId: "p2-shared",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "4-7"}}},
				},
			},
			expectedRefreshCalls: 1,
			verify: func(t *testing.T, driver *CPUDriver) {
				require.True(t, driver.allocationState.IsOwner(types.UID(pod1.Uid), "ctr-a", store.ClaimRequest{ClaimUID: "claim-A", Request: "req-a"}))
				require.False(t, driver.allocationState.IsOwner(types.UID(pod1.Uid), "ctr-b", store.ClaimRequest{ClaimUID: "claim-A", Request: "req-b"}))

				adj, upd, err := driver.CreateContainer(context.Background(), pod1, &api.Container{
					Id:           "p1-req-b",
					PodSandboxId: pod1.Id,
					Name:         "ctr-b",
					Env:          []string{"DRA_CPUSET_claim-A_req-b=2-3"},
				})
				require.NoError(t, err)
				require.Equal(t, "2-3", adj.Linux.Resources.Cpu.Cpus)
				require.Equal(t, []*api.ContainerUpdate{
					{
						ContainerId: "p2-shared",
						Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "4-7"}}},
					},
				}, upd)
				require.True(t, driver.allocationState.IsOwner(types.UID(pod1.Uid), "ctr-b", store.ClaimRequest{ClaimUID: "claim-A", Request: "req-b"}))
			},
		},
		{
			name: "CDI spec containing a foreign claim UID is ignored",
			driver: func() *CPUDriver {
				cdiMgr := newMockCdiMgr()
				cdiMgr.specs[getCDISpecKey("claim-A")] = map[string]string{
					getCDIDeviceName(store.ClaimRequest{ClaimUID: "claim-A", Request: "req-a"}): "DRA_CPUSET_claim-A_req-a=0-1",
					getCDIDeviceName(store.ClaimRequest{ClaimUID: "claim-B", Request: "req-b"}): "DRA_CPUSET_claim-B_req-b=2-3",
				}
				return &CPUDriver{
					podState:        store.NewPodState(),
					allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
					checkpointMgr:   noop,
					cdiMgr:          cdiMgr,
					topology:        deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
					metrics:         cpumetrics.Noop(),
				}
			}(),
			runtimePods: []*api.PodSandbox{pod1},
			runtimeCtrs: []*api.Container{
				{Id: "p1-ctr", PodSandboxId: pod1.Id, Name: "ctr-a", Env: []string{"DRA_CPUSET_claim-A_req-a=0-1"}},
			},
			expectedUpdates: []*api.ContainerUpdate{
				{
					ContainerId: "p1-ctr",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-7"}}},
				},
			},
			expectedRefreshCalls: 1,
		},
		{
			name: "CDI spec missing container request is ignored",
			driver: &CPUDriver{
				podState:        store.NewPodState(),
				allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
				checkpointMgr:   noop,
				cdiMgr: newMockCdiMgrWithRequestAllocations(map[types.UID]map[string]cpuset.CPUSet{
					"claim-A": {"req-b": cpuset.New(2, 3)},
				}),
				topology: deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
				metrics:  cpumetrics.Noop(),
			},
			runtimePods: []*api.PodSandbox{pod1},
			runtimeCtrs: []*api.Container{
				{Id: "p1-ctr", PodSandboxId: pod1.Id, Name: "ctr-a", Env: []string{"DRA_CPUSET_claim-A_req-a=0-1"}},
			},
			expectedUpdates: []*api.ContainerUpdate{
				{
					ContainerId: "p1-ctr",
					Linux:       &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-7"}}},
				},
			},
			expectedRefreshCalls: 1,
		},
		{
			name: "cold synchronize rejects cross-pod containers claiming sibling requests",
			driver: &CPUDriver{
				podState:        store.NewPodState(),
				allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
				checkpointMgr:   noop,
				cdiMgr: newMockCdiMgrWithRequestAllocations(map[types.UID]map[string]cpuset.CPUSet{
					"claim-A": {
						"req-a": cpuset.New(0, 1),
						"req-b": cpuset.New(2, 3),
					},
				}),
				topology: deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
				metrics:  cpumetrics.Noop(),
			},
			runtimePods: []*api.PodSandbox{pod1, pod2},
			runtimeCtrs: []*api.Container{
				{Id: "p1-req-a", PodSandboxId: pod1.Id, Name: "ctr-a", Env: []string{"DRA_CPUSET_claim-A_req-a=0-1"}},
				{Id: "p2-req-b", PodSandboxId: pod2.Id, Name: "ctr-b", Env: []string{"DRA_CPUSET_claim-A_req-b=2-3"}},
			},
			expectedError:        "is already bound to pod",
			expectedRefreshCalls: 1,
		},
		{
			name: "two containers of a pod sharing a request",
			driver: &CPUDriver{
				podState: store.NewPodState(),
				allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{
					NodeName:               testNodeName,
					IntraPodSharingAllowed: true,
				}),
				checkpointMgr: noop,
				cdiMgr: newMockCdiMgrWithRequestAllocations(map[types.UID]map[string]cpuset.CPUSet{
					"claim-A": {
						"req-a": cpuset.New(0, 1),
					},
				}),
				topology: deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
				metrics:  cpumetrics.Noop(),
			},
			runtimePods: []*api.PodSandbox{pod1},
			runtimeCtrs: []*api.Container{
				{Id: "p1-ctr-a", PodSandboxId: pod1.Id, Name: "ctr-a", Env: []string{"DRA_CPUSET_claim-A_req-a=0-1"}},
				{Id: "p1-ctr-b", PodSandboxId: pod1.Id, Name: "ctr-b", Env: []string{"DRA_CPUSET_claim-A_req-a=0-1"}},
				{Id: "p1-shared", PodSandboxId: pod1.Id, Name: "shared"},
			},
			expectedUpdates: []*api.ContainerUpdate{
				{ContainerId: "p1-ctr-a", Linux: &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-1"}}}},
				{ContainerId: "p1-ctr-b", Linux: &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0-1"}}}},
				{ContainerId: "p1-shared", Linux: &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "2-7"}}}},
			},
			expectedRefreshCalls: 1,
			verify: func(t *testing.T, driver *CPUDriver) {
				req := store.ClaimRequest{ClaimUID: "claim-A", Request: "req-a"}
				require.True(t, driver.allocationState.IsOwner(types.UID(pod1.Uid), "ctr-a", req))
				require.True(t, driver.allocationState.IsOwner(types.UID(pod1.Uid), "ctr-b", req))
				require.True(t, driver.allocationState.GetSharedCPUs().Equals(cpuset.New(2, 3, 4, 5, 6, 7)))
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			updates, err := tc.driver.Synchronize(context.Background(), tc.runtimePods, tc.runtimeCtrs)
			require.Equal(t, tc.expectedRefreshCalls, tc.driver.cdiMgr.(*mockCdiMgr).refreshCalls)

			if tc.expectedError != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.expectedError)
				return
			}
			require.NoError(t, err)

			require.ElementsMatch(t, tc.expectedUpdates, updates)
			if tc.verify != nil {
				tc.verify(t, tc.driver)
			}
		})
	}
}

func TestStopContainerKeepsClaimOutOfSharedPoolUntilUnprepare(t *testing.T) {
	logger := testr.New(t)
	allCPUs := cpuset.New(0, 1, 2, 3, 4, 5, 6, 7)
	var infos []cpuinfo.CPUInfo
	for _, cpuID := range allCPUs.UnsortedList() {
		infos = append(infos, cpuinfo.CPUInfo{CpuID: cpuID, CoreID: cpuID, SocketID: 0, NUMANodeID: 0})
	}
	mockProvider := &cpuinfo.MockCPUInfoProvider{CPUInfos: infos}
	topo, _ := mockProvider.GetCPUTopology(logger)

	guaranteedPod := &api.PodSandbox{Id: "pod-id-g", Name: "guaranteed-pod", Namespace: "ns", Uid: "pod-uid-g"}
	guaranteedCtr := &api.Container{Id: "ctr-id-g", PodSandboxId: guaranteedPod.Id, Name: "guaranteed-ctr"}
	sharedPod := &api.PodSandbox{Id: "pod-id-s", Name: "shared-pod", Namespace: "ns", Uid: "pod-uid-s"}
	sharedCtr := &api.Container{Id: "ctr-id-s", PodSandboxId: sharedPod.Id, Name: "shared-ctr"}
	claimUID := types.UID("claim-uid-1")
	claimedCPUs := cpuset.New(0, 1)

	allocationState := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName})
	require.NoError(t, allocationState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(claimedCPUs), false))

	driver := &CPUDriver{
		cdiMgr:          newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{claimUID: claimedCPUs}),
		podState:        store.NewPodState(),
		allocationState: allocationState,
		checkpointMgr:   noop,
		topology:        deviceTopology{Inventory: device.Inventory{CPUTopology: topo}},
		metrics:         cpumetrics.Noop(),
	}
	_, err := driver.allocationState.Bind(logger, noop, types.UID(guaranteedPod.Uid), guaranteedCtr.Name, map[store.ClaimRequest]cpuset.CPUSet{{ClaimUID: claimUID}: claimedCPUs})
	require.NoError(t, err)
	driver.podState.SetContainerState(types.UID(guaranteedPod.Uid),
		store.NewContainerState(guaranteedCtr.Name, types.UID(guaranteedCtr.Id), claimUID))
	driver.podState.SetContainerState(types.UID(sharedPod.Uid),
		store.NewContainerState(sharedCtr.Name, types.UID(sharedCtr.Id)))

	// Precondition: the claimed CPUs are held out of the shared pool.
	require.True(t, driver.allocationState.GetSharedCPUs().Equals(allCPUs.Difference(claimedCPUs)),
		"precondition: shared pool should exclude the claimed CPUs")

	updates, err := driver.StopContainer(context.Background(), guaranteedPod, guaranteedCtr)
	require.NoError(t, err)

	// StopContainer does not change DRA-owned allocation state or shared container cpusets.
	require.True(t, driver.allocationState.GetSharedCPUs().Equals(allCPUs.Difference(claimedCPUs)),
		"StopContainer must keep the claim's CPUs out of the shared pool")
	preparedCPUs, ok := driver.allocationState.GetResourceClaimAllocation(claimUID)
	require.True(t, ok, "StopContainer must retain the prepared claim")
	require.True(t, preparedCPUs.Equals(claimedCPUs))
	require.Empty(t, updates)

	// UnprepareResourceClaims is the authoritative release point.
	unprepared, err := driver.UnprepareResourceClaims(context.Background(), []kubeletplugin.NamespacedObject{{UID: claimUID}})
	require.NoError(t, err)
	require.NoError(t, unprepared[claimUID])
	require.True(t, driver.allocationState.GetSharedCPUs().Equals(allCPUs))
}
