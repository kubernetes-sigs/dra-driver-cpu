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

package driver

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/containerd/nri/pkg/api"
	"github.com/go-logr/logr/testr"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/driverconfig"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/cpuinfo"
	cpumetrics "github.com/kubernetes-sigs/dra-driver-cpu/pkg/metrics"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/store"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/utils/cpuset"
)

type allocationRecorder struct {
	Recorder
	state cpumetrics.AllocationState
}

func (r *allocationRecorder) SetAllocationState(state cpumetrics.AllocationState) { r.state = state }

func TestSynchronizeFailurePreservesState(t *testing.T) {
	d, _ := newMetricsTestDriverWithCPUInfos(t, mockCPUInfos_SingleSocket_4CPUS_HT)
	recorder := &allocationRecorder{Recorder: cpumetrics.Noop()}
	d.metrics = recorder
	d.refreshAllocationMetrics()
	oldMetrics := recorder.state
	oldCPU, oldPods := d.allocationState, d.podState
	d.cdiMgr = newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{"full": cpuset.New(0, 1, 2, 3)})
	pod := &api.PodSandbox{Id: "sandbox", Uid: "pod"}
	updates, err := d.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{
		{Id: "exclusive", Name: "app", PodSandboxId: pod.Id, Env: []string{"DRA_CPUSET_full=0-3"}},
		{Id: "shared", Name: "sidecar", PodSandboxId: pod.Id},
	})
	require.ErrorContains(t, err, "no shared CPUs available")
	require.Nil(t, updates)
	require.Same(t, oldCPU, d.allocationState)
	require.Same(t, oldPods, d.podState)
	require.Equal(t, oldMetrics, recorder.state)
	require.True(t, d.allocationState.GetPreparedCPUs().IsEmpty())
	require.False(t, d.allocationState.IsOwner(types.UID(pod.Uid), "app", store.ClaimRequest{ClaimUID: "full"}))
	require.False(t, d.hasSynchronized)
}

// Counterpart without shared-only CPUs: TestSynchronizeFailurePreservesState.
func TestSynchronizeSharedOnlyCPUsRecoversExhaustedPool(t *testing.T) {
	infos := mockCPUInfos_SingleSocket_4CPUS_HT
	d, err := New(testr.New(t), Providers{CPUInfo: &cpuinfo.MockCPUInfoProvider{CPUInfos: infos}, SysFS: testSysFS(infos)}, &Config{
		CheckpointDir: t.TempDir(),
		DriverName:    testDriverName, NodeName: testNodeName,
		SharedOnlyCPUs: cpuset.New(0),
		CPUDeviceMode:  driverconfig.CPUDeviceModeGrouped, CPUDeviceGroupBy: driverconfig.CPUGroupModeSocket,
	})
	require.NoError(t, err)
	allocatable := cpuset.New(1, 2, 3)
	d.cdiMgr = newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{"full": allocatable})
	pod := &api.PodSandbox{Id: "sandbox", Uid: "pod"}
	updates, err := d.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{
		{Id: "exclusive", Name: "app", PodSandboxId: pod.Id, Env: []string{"DRA_CPUSET_full=1-3"}},
		{Id: "shared", Name: "sidecar", PodSandboxId: pod.Id},
	})
	require.NoError(t, err)
	require.True(t, d.hasSynchronized)
	require.True(t, d.allocationState.GetSharedCPUs().Equals(cpuset.New(0)))
	require.True(t, d.allocationState.IsOwner(types.UID(pod.Uid), "app", store.ClaimRequest{ClaimUID: "full"}))
	require.ElementsMatch(t, []*api.ContainerUpdate{
		{ContainerId: "exclusive", Linux: &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "1-3"}}}},
		{ContainerId: "shared", Linux: &api.LinuxContainerUpdate{Resources: &api.LinuxResources{Cpu: &api.LinuxCPU{Cpus: "0"}}}},
	}, updates)
}

func TestSynchronizeRetainsPreparedClaimAndOwner(t *testing.T) {
	d, _ := newMetricsTestDriverWithCPUInfos(t, mockCPUInfos_SingleSocket_4CPUS_HT)
	_, err := d.Synchronize(t.Context(), nil, nil)
	require.NoError(t, err)
	claim := individualMetricsClaim("pending", "cpudev0")
	prepared, err := d.PrepareResourceClaims(t.Context(), []*resourceapi.ResourceClaim{claim})
	require.NoError(t, err)
	require.NoError(t, prepared[claim.UID].Err)
	pod := &api.PodSandbox{Id: "sandbox", Uid: "pod"}
	app := &api.Container{Id: "old", Name: "app", PodSandboxId: pod.Id, Env: []string{"DRA_CPUSET_pending=0"}}
	_, _, err = d.CreateContainer(t.Context(), pod, app)
	require.NoError(t, err)
	_, err = d.StopContainer(t.Context(), pod, app)
	require.NoError(t, err)
	// The old shared-container ID must also be discarded by recovery.
	d.podState.SetContainerState("old-pod", store.NewContainerState("old-shared", "stale"))
	updates, err := d.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{
		{Id: "shared", Name: "sidecar", PodSandboxId: pod.Id},
	})
	require.NoError(t, err)
	require.Len(t, updates, 1)
	require.Equal(t, "shared", updates[0].ContainerId)
	require.Equal(t, "1-3", updates[0].Linux.Resources.Cpu.Cpus)
	cpus, found := d.allocationState.GetResourceClaimAllocation(claim.UID)
	require.True(t, found)
	require.Equal(t, "0", cpus.String())
	require.True(t, d.allocationState.IsOwner(types.UID(pod.Uid), "app", store.ClaimRequest{ClaimUID: claim.UID}))
	require.Nil(t, d.podState.GetContainerState("old-pod", "old-shared"))
	// Ownership survives an empty snapshot as well.
	_, err = d.Synchronize(t.Context(), nil, nil)
	require.NoError(t, err)
	_, _, err = d.CreateContainer(t.Context(), &api.PodSandbox{Uid: "other"}, app)
	require.Error(t, err)
	app.Id = "replacement"
	_, _, err = d.CreateContainer(t.Context(), pod, app)
	require.NoError(t, err)
}

// A container whose runtime state disagrees with a prepared claim is skipped:
// the prepared allocation and owner win, and the rest of the node still recovers.
func TestWarmSynchronizeSkipsConflictingClaims(t *testing.T) {
	testCases := []struct {
		name   string
		mutate func(*mockCdiMgr, *api.Container)
	}{
		{
			name: "missing CDI",
			mutate: func(cdi *mockCdiMgr, _ *api.Container) {
				delete(cdi.specs, getCDISpecKey("a"))
			},
		},
		{
			name: "changed CPU",
			mutate: func(_ *mockCdiMgr, app *api.Container) {
				app.Env = []string{"DRA_CPUSET_a=1"}
			},
		},
		{
			name: "different owner",
			mutate: func(_ *mockCdiMgr, app *api.Container) {
				app.Name = "other"
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			d, _ := newMetricsTestDriverWithCPUInfos(t, mockCPUInfos_SingleSocket_4CPUS_HT)
			_, err := d.Synchronize(t.Context(), nil, nil)
			require.NoError(t, err)
			cdi := newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{"a": cpuset.New(0)})
			d.cdiMgr = cdi
			logger := testr.New(t)
			require.NoError(t, d.allocationState.Reserve(logger, noop, store.ClaimIdentifier{UID: "a"}, fullClaimRequest(cpuset.New(0)), false))
			_, err = d.allocationState.Bind(logger, noop, "pod", "app", map[store.ClaimRequest]cpuset.CPUSet{{ClaimUID: "a"}: cpuset.New(0)})
			require.NoError(t, err)
			pod := &api.PodSandbox{Id: "sandbox", Uid: "pod"}
			app := &api.Container{Id: "app", Name: "app", PodSandboxId: pod.Id, Env: []string{"DRA_CPUSET_a=0"}}
			testCase.mutate(cdi, app)

			sidecar := &api.Container{Id: "sidecar", Name: "sidecar", PodSandboxId: pod.Id}
			_, err = d.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{app, sidecar})
			require.NoError(t, err)
			require.Equal(t, "0", d.allocationState.GetPreparedCPUs().String())
			require.True(t, d.allocationState.IsOwner("pod", "app", store.ClaimRequest{ClaimUID: "a"}))
			for _, name := range []string{app.Name, sidecar.Name} {
				state := d.podState.GetContainerState("pod", name)
				require.NotNil(t, state, "container %q was not recovered", name)
				require.False(t, state.HasExclusiveCPUAllocation(), "container %q must not be exclusive", name)
			}
		})
	}
}

// A claim the runtime and CDI both report, but this process never prepared, is
// skipped instead of failing Synchronize: it gains no reservation, and the
// prepared claim it displaced keeps its allocation.
func TestWarmSynchronizeSkipsUnknownAuthenticatedClaim(t *testing.T) {
	d, _ := newMetricsTestDriverWithCPUInfos(t, mockCPUInfos_SingleSocket_4CPUS_HT)
	_, err := d.Synchronize(t.Context(), nil, nil)
	require.NoError(t, err)
	cdi := newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{"a": cpuset.New(0)})
	cdi.specs[getCDISpecKey("b")] = map[string]string{getCDISpecKey("b"): "DRA_CPUSET_b=1"}
	d.cdiMgr = cdi
	logger := testr.New(t)
	require.NoError(t, d.allocationState.Reserve(logger, noop, store.ClaimIdentifier{UID: "a"}, fullClaimRequest(cpuset.New(0)), false))
	_, err = d.allocationState.Bind(logger, noop, "pod", "app", map[store.ClaimRequest]cpuset.CPUSet{{ClaimUID: "a"}: cpuset.New(0)})
	require.NoError(t, err)
	pod := &api.PodSandbox{Id: "sandbox", Uid: "pod"}
	app := &api.Container{Id: "app", Name: "app", PodSandboxId: pod.Id, Env: []string{"DRA_CPUSET_b=1"}}

	_, err = d.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{app})
	require.NoError(t, err)
	require.Equal(t, "0", d.allocationState.GetPreparedCPUs().String())
	_, prepared := d.allocationState.GetResourceClaimAllocation("b")
	require.False(t, prepared)
	state := d.podState.GetContainerState("pod", "app")
	require.NotNil(t, state)
	require.False(t, state.HasExclusiveCPUAllocation())
}

func TestWarmSynchronizeDoesNotResurrectUnpreparedClaim(t *testing.T) {
	d, _ := newMetricsTestDriverWithCPUInfos(t, mockCPUInfos_SingleSocket_4CPUS_HT)
	_, err := d.Synchronize(t.Context(), nil, nil)
	require.NoError(t, err)
	claim := individualMetricsClaim("a", "cpudev0")
	results, err := d.PrepareResourceClaims(t.Context(), []*resourceapi.ResourceClaim{claim})
	require.NoError(t, err)
	require.NoError(t, results[claim.UID].Err)
	pod := &api.PodSandbox{Id: "sandbox", Uid: "pod"}
	ctr := &api.Container{Id: "app", Name: "app", PodSandboxId: pod.Id, Env: []string{"DRA_CPUSET_a=0"}}
	_, _, err = d.CreateContainer(t.Context(), pod, ctr)
	require.NoError(t, err)
	_, err = d.StopContainer(t.Context(), pod, ctr)
	require.NoError(t, err)
	unprepared, err := d.UnprepareResourceClaims(t.Context(), []kubeletplugin.NamespacedObject{{UID: claim.UID}})
	require.NoError(t, err)
	require.NoError(t, unprepared[claim.UID])
	_, err = d.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{ctr})
	require.NoError(t, err)
	require.True(t, d.allocationState.GetPreparedCPUs().IsEmpty())
	require.False(t, d.allocationState.IsOwner(types.UID(pod.Uid), ctr.Name, store.ClaimRequest{ClaimUID: claim.UID}))
	// Even stale CDI cannot override an authoritative in-process release, and the
	// stale claim must not block recovery of the other containers on the node.
	d.cdiMgr.(*mockCdiMgr).specs[getCDISpecKey("a")] = map[string]string{getCDISpecKey("a"): "DRA_CPUSET_a=0"}
	other := &api.Container{Id: "other", Name: "other", PodSandboxId: pod.Id}
	_, err = d.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{ctr, other})
	require.NoError(t, err)
	require.True(t, d.allocationState.GetPreparedCPUs().IsEmpty())
	require.False(t, d.allocationState.IsOwner(types.UID(pod.Uid), ctr.Name, store.ClaimRequest{ClaimUID: claim.UID}))
	for _, name := range []string{"app", "other"} {
		state := d.podState.GetContainerState("pod", name)
		require.NotNil(t, state, "container %q was not recovered", name)
		require.False(t, state.HasExclusiveCPUAllocation(), "container %q must not be exclusive", name)
	}
}

type pausedRefreshCDI struct {
	*mockCdiMgr
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (m *pausedRefreshCDI) Refresh() error {
	m.once.Do(func() { close(m.entered); <-m.release })
	return m.mockCdiMgr.Refresh()
}

func requireStateLockHeld(t *testing.T, d *CPUDriver) {
	t.Helper()
	if d.stateMu.TryLock() {
		d.stateMu.Unlock()
		t.Fatal("state lock is not held during CDI refresh")
	}
}

func TestSynchronizeSerializesPrepare(t *testing.T) {
	d, _ := newMetricsTestDriverWithCPUInfos(t, mockCPUInfos_SingleSocket_4CPUS_HT)
	claim := individualMetricsClaim("pending", "cpudev0")
	cdi := &pausedRefreshCDI{
		mockCdiMgr: newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{"running": cpuset.New(1)}),
		entered:    make(chan struct{}),
		release:    make(chan struct{}),
	}
	d.cdiMgr = cdi
	pod := &api.PodSandbox{Id: "sandbox", Uid: "pod"}
	syncDone := make(chan error, 1)
	go func() {
		_, err := d.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{
			{Id: "app", Name: "app", PodSandboxId: pod.Id, Env: []string{"DRA_CPUSET_running=1"}},
		})
		syncDone <- err
	}()
	<-cdi.entered
	requireStateLockHeld(t, d)

	prepareDone := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		results, err := d.PrepareResourceClaims(t.Context(), []*resourceapi.ResourceClaim{claim})
		if err == nil {
			err = results[claim.UID].Err
		}
		prepareDone <- err
	}()
	<-started
	close(cdi.release)
	require.NoError(t, <-syncDone)
	require.NoError(t, <-prepareDone)

	cpus, found := d.allocationState.GetResourceClaimAllocation(claim.UID)
	require.True(t, found)
	require.Equal(t, "0", cpus.String())
	require.Equal(t, map[string]string{getCDISpecKey(claim.UID): "DRA_CPUSET_pending=0"}, cdi.specs[getCDISpecKey(claim.UID)])
}

func TestSynchronizeSerializesUnprepare(t *testing.T) {
	d, _ := newMetricsTestDriverWithCPUInfos(t, mockCPUInfos_SingleSocket_4CPUS_HT)
	_, err := d.Synchronize(t.Context(), nil, nil)
	require.NoError(t, err)
	claim := individualMetricsClaim("pending", "cpudev0")
	cdi := &pausedRefreshCDI{
		mockCdiMgr: newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{"running": cpuset.New(1)}),
		entered:    make(chan struct{}),
		release:    make(chan struct{}),
	}
	d.cdiMgr = cdi
	prepared, err := d.PrepareResourceClaims(t.Context(), []*resourceapi.ResourceClaim{claim})
	require.NoError(t, err)
	require.NoError(t, prepared[claim.UID].Err)

	pod := &api.PodSandbox{Id: "sandbox", Uid: "pod"}
	syncDone := make(chan error, 1)
	go func() {
		_, err := d.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{
			{Id: "app", Name: "app", PodSandboxId: pod.Id, Env: []string{"DRA_CPUSET_running=1"}},
		})
		syncDone <- err
	}()
	<-cdi.entered
	requireStateLockHeld(t, d)

	unprepareDone := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		results, err := d.UnprepareResourceClaims(t.Context(), []kubeletplugin.NamespacedObject{{UID: claim.UID}})
		if err == nil {
			err = results[claim.UID]
		}
		unprepareDone <- err
	}()
	<-started
	close(cdi.release)
	require.NoError(t, <-syncDone)
	require.NoError(t, <-unprepareDone)

	_, found := d.allocationState.GetResourceClaimAllocation(claim.UID)
	require.False(t, found)
	require.NotContains(t, cdi.specs, getCDISpecKey(claim.UID))
}

func TestSynchronizeSerializesCancelledPrepare(t *testing.T) {
	d, _ := newMetricsTestDriverWithCPUInfos(t, mockCPUInfos_SingleSocket_4CPUS_HT)
	claim := individualMetricsClaim("pending", "cpudev0")
	cdi := &pausedRefreshCDI{
		mockCdiMgr: newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{"running": cpuset.New(1)}),
		entered:    make(chan struct{}),
		release:    make(chan struct{}),
	}
	d.cdiMgr = cdi
	pod := &api.PodSandbox{Id: "sandbox", Uid: "pod"}
	syncDone := make(chan error, 1)
	go func() {
		_, err := d.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{
			{Id: "app", Name: "app", PodSandboxId: pod.Id, Env: []string{"DRA_CPUSET_running=1"}},
		})
		syncDone <- err
	}()
	<-cdi.entered
	requireStateLockHeld(t, d)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	prepareDone := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		results, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
		if err == nil {
			err = results[claim.UID].Err
		}
		prepareDone <- err
	}()
	<-started
	cancel()
	close(cdi.release)
	require.NoError(t, <-syncDone)
	require.ErrorIs(t, <-prepareDone, context.Canceled)

	_, found := d.allocationState.GetResourceClaimAllocation(claim.UID)
	require.False(t, found)
}

func TestSynchronizeCancelledBeforeCommit(t *testing.T) {
	d, _ := newMetricsTestDriverWithCPUInfos(t, mockCPUInfos_SingleSocket_4CPUS_HT)
	cdi := &pausedRefreshCDI{mockCdiMgr: newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{"a": cpuset.New(0)}), entered: make(chan struct{}), release: make(chan struct{})}
	d.cdiMgr = cdi
	old := d.allocationState
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := d.Synchronize(ctx, []*api.PodSandbox{{Id: "sandbox", Uid: "pod"}}, []*api.Container{{Id: "app", Name: "app", PodSandboxId: "sandbox", Env: []string{fmt.Sprintf("%s_a=0", cdiEnvVarPrefix)}}})
		done <- err
	}()
	<-cdi.entered
	cancel()
	close(cdi.release)
	require.ErrorIs(t, <-done, context.Canceled)
	require.Same(t, old, d.allocationState)
	require.False(t, d.hasSynchronized)
}

func TestWarmSynchronizeIgnoresInvalidEnvFromNonOwner(t *testing.T) {
	for _, missingCDI := range []bool{false, true} {
		t.Run(fmt.Sprintf("missingCDI=%v", missingCDI), func(t *testing.T) {
			d, _ := newMetricsTestDriverWithCPUInfos(t, mockCPUInfos_SingleSocket_4CPUS_HT)
			_, err := d.Synchronize(t.Context(), nil, nil)
			require.NoError(t, err)
			claim := individualMetricsClaim("a", "cpudev0")
			results, err := d.PrepareResourceClaims(t.Context(), []*resourceapi.ResourceClaim{claim})
			require.NoError(t, err)
			require.NoError(t, results[claim.UID].Err)
			_, err = d.allocationState.Bind(testr.New(t), noop, "real-pod", "app", map[store.ClaimRequest]cpuset.CPUSet{{ClaimUID: claim.UID}: cpuset.New(0)})
			require.NoError(t, err)
			if missingCDI {
				delete(d.cdiMgr.(*mockCdiMgr).specs, getCDISpecKey(claim.UID))
			}
			pod := &api.PodSandbox{Id: "sandbox", Uid: "other-pod"}
			updates, err := d.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{{Id: "other", Name: "app", PodSandboxId: pod.Id, Env: []string{"DRA_CPUSET_a=1"}}})
			require.NoError(t, err, "an untrusted env must not break node-wide recovery")
			require.Equal(t, "0", d.allocationState.GetPreparedCPUs().String())
			require.True(t, d.allocationState.IsOwner("real-pod", "app", store.ClaimRequest{ClaimUID: claim.UID}))
			require.Len(t, updates, 1)
			require.Equal(t, "1-3", updates[0].Linux.Resources.Cpu.Cpus)
		})
	}
}

func TestWarmSynchronizeRetainsKnownSharedContainerWithMalformedEnv(t *testing.T) {
	d, _ := newMetricsTestDriverWithCPUInfos(t, mockCPUInfos_SingleSocket_4CPUS_HT)
	_, err := d.Synchronize(t.Context(), nil, nil)
	require.NoError(t, err)
	pod := &api.PodSandbox{Id: "sandbox", Uid: "pod"}
	shared := &api.Container{Id: "shared", Name: "sidecar", PodSandboxId: pod.Id}
	_, _, err = d.CreateContainer(t.Context(), pod, shared)
	require.NoError(t, err)
	// Another NRI plugin may change the environment after our CreateContainer.
	shared.Env = []string{"DRA_CPUSET_other=bad"}
	_, err = d.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{shared})
	require.NoError(t, err)
	claim := individualMetricsClaim("a", "cpudev0")
	prepared, err := d.PrepareResourceClaims(t.Context(), []*resourceapi.ResourceClaim{claim})
	require.NoError(t, err)
	require.NoError(t, prepared[claim.UID].Err)
	_, updates, err := d.CreateContainer(t.Context(), pod, &api.Container{
		Id: "exclusive", Name: "app", PodSandboxId: pod.Id, Env: []string{"DRA_CPUSET_a=0"},
	})
	require.NoError(t, err)
	require.Len(t, updates, 1)
	require.Equal(t, "shared", updates[0].ContainerId)
	require.Equal(t, "1-3", updates[0].Linux.Resources.Cpu.Cpus)
}

func TestWarmSynchronizeMalformedContainerIdentity(t *testing.T) {
	for _, tc := range []struct {
		name          string
		podUID        string
		containerName string
		containerID   string
		env           []string
		known         bool
		present       bool
		wantRetain    bool
	}{
		{name: "unknown container", podUID: "pod", containerName: "sidecar", containerID: "shared", env: []string{"DRA_CPUSET_other=bad"}, present: true},
		{name: "same name replacement", podUID: "pod", containerName: "sidecar", containerID: "replacement", env: []string{"DRA_CPUSET_other=bad"}, known: true, present: true},
		{name: "different pod", podUID: "other-pod", containerName: "sidecar", containerID: "shared", env: []string{"DRA_CPUSET_other=bad"}, known: true, present: true},
		{name: "different name", podUID: "pod", containerName: "other-name", containerID: "shared", env: []string{"DRA_CPUSET_other=bad"}, known: true, present: true},
		{name: "absent from snapshot", podUID: "pod", known: true},
		{name: "missing equals", podUID: "pod", containerName: "sidecar", containerID: "shared", env: []string{"DRA_CPUSET_other"}, known: true, present: true, wantRetain: true},
		{name: "malformed before valid claim", podUID: "pod", containerName: "sidecar", containerID: "shared", env: []string{"DRA_CPUSET_other=bad", "DRA_CPUSET_a=0"}, known: true, present: true, wantRetain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newMetricsTestDriverWithCPUInfos(t, mockCPUInfos_SingleSocket_4CPUS_HT)
			_, err := d.Synchronize(t.Context(), nil, nil)
			require.NoError(t, err)
			pod := &api.PodSandbox{Id: "sandbox", Uid: "pod"}
			if tc.known {
				_, _, err = d.CreateContainer(t.Context(), pod, &api.Container{Id: "shared", Name: "sidecar", PodSandboxId: pod.Id})
				require.NoError(t, err)
			}
			snapshotPod := &api.PodSandbox{Id: pod.Id, Uid: tc.podUID}
			var containers []*api.Container
			if tc.present {
				containers = append(containers, &api.Container{Id: tc.containerID, Name: tc.containerName, PodSandboxId: pod.Id, Env: tc.env})
			}
			// A healthy container must still be recovered alongside malformed input.
			containers = append(containers, &api.Container{Id: "healthy", Name: "healthy", PodSandboxId: pod.Id})
			_, err = d.Synchronize(t.Context(), []*api.PodSandbox{snapshotPod}, containers)
			require.NoError(t, err)
			claim := individualMetricsClaim("a", "cpudev0")
			prepared, err := d.PrepareResourceClaims(t.Context(), []*resourceapi.ResourceClaim{claim})
			require.NoError(t, err)
			require.NoError(t, prepared[claim.UID].Err)
			_, updates, err := d.CreateContainer(t.Context(), snapshotPod, &api.Container{
				Id: "exclusive", Name: "app", PodSandboxId: pod.Id, Env: []string{"DRA_CPUSET_a=0"},
			})
			require.NoError(t, err)
			got := make(map[string]string)
			for _, update := range updates {
				got[update.ContainerId] = update.Linux.Resources.Cpu.Cpus
			}
			want := map[string]string{"healthy": "1-3"}
			if tc.wantRetain {
				want["shared"] = "1-3"
			}
			require.Equal(t, want, got)
		})
	}
}

func TestWarmSynchronizeMalformedExclusiveContainerKeepsOwnership(t *testing.T) {
	d, _ := newMetricsTestDriverWithCPUInfos(t, mockCPUInfos_SingleSocket_4CPUS_HT)
	_, err := d.Synchronize(t.Context(), nil, nil)
	require.NoError(t, err)
	claim := individualMetricsClaim("a", "cpudev0")
	prepared, err := d.PrepareResourceClaims(t.Context(), []*resourceapi.ResourceClaim{claim})
	require.NoError(t, err)
	require.NoError(t, prepared[claim.UID].Err)
	pod := &api.PodSandbox{Id: "sandbox", Uid: "pod"}
	app := &api.Container{Id: "app", Name: "app", PodSandboxId: pod.Id, Env: []string{"DRA_CPUSET_a=0"}}
	_, _, err = d.CreateContainer(t.Context(), pod, app)
	require.NoError(t, err)
	// A malformed unrelated entry must not turn an exclusive container into
	// a shared one or make us trust a changed allocation later in the env.
	app.Env = []string{"DRA_CPUSET_other=bad", "DRA_CPUSET_a=1"}
	updates, err := d.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{
		app, {Id: "shared", Name: "sidecar", PodSandboxId: pod.Id},
	})
	require.NoError(t, err)
	require.Len(t, updates, 1)
	require.Equal(t, "shared", updates[0].ContainerId)
	require.Equal(t, "1-3", updates[0].Linux.Resources.Cpu.Cpus)
	_, _, err = d.CreateContainer(t.Context(), &api.PodSandbox{Uid: "other"}, &api.Container{
		Id: "other-app", Name: app.Name, Env: []string{"DRA_CPUSET_a=0"},
	})
	require.Error(t, err, "another pod cannot take the retained claim")
	app.Id = "replacement"
	app.Env = []string{"DRA_CPUSET_a=0"}
	adjustment, _, err := d.CreateContainer(t.Context(), pod, app)
	require.NoError(t, err)
	require.Equal(t, "0", adjustment.Linux.Resources.Cpu.Cpus)
}
