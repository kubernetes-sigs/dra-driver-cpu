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
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/driverconfig"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/cpuallocator"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/cpuinfo"
	devattr "github.com/kubernetes-sigs/dra-driver-cpu/pkg/device"
	cpumetrics "github.com/kubernetes-sigs/dra-driver-cpu/pkg/metrics"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceclaim"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	registerapi "k8s.io/kubelet/pkg/apis/pluginregistration/v1"
	"k8s.io/utils/cpuset"
	cdiparser "tags.cncf.io/container-device-interface/pkg/parser"
)

const (
	testNodeName   = "test-node"
	testDriverName = "dra-driver-cpu.k8s.io"
)

func fullClaimRequest(cpus cpuset.CPUSet) map[string]cpuset.CPUSet {
	return map[string]cpuset.CPUSet{
		"": cpus,
	}
}

// testSysFS enables full isolation and full mocking from the host filesystem.
// It is not strictly speaking needed by the current tests, but it is added for better hygiene.
func testSysFS(infos []cpuinfo.CPUInfo) fstest.MapFS {
	cpuIDs := make([]int, 0, len(infos))
	for _, info := range infos {
		cpuIDs = append(cpuIDs, info.CpuID)
	}
	onlineRange := cpuset.New(cpuIDs...).String()
	// this is coupled with what New() reads - online online CPUs for now
	return fstest.MapFS{
		filepath.Join("devices", "system", "cpu", "online"): &fstest.MapFile{
			Data: []byte(onlineRange),
		},
	}
}

type mockKubeletPlugin struct {
	publishedResources *resourceslice.DriverResources
	publishError       error
	// statusFunc answers one registration poll, and is given the number of the
	// call so a test can change kubelet's answer over time. Left nil by the
	// tests that do not exercise registration.
	statusFunc  func(call int32) *registerapi.RegistrationStatus
	statusCalls atomic.Int32
}

func (m *mockKubeletPlugin) PublishResources(ctx context.Context, resources resourceslice.DriverResources) error {
	m.publishedResources = &resources
	if m.publishError != nil {
		return m.publishError
	}
	return nil
}

func (m *mockKubeletPlugin) RegistrationStatus() *registerapi.RegistrationStatus {
	if m.statusFunc == nil {
		return nil
	}
	return m.statusFunc(m.statusCalls.Add(1))
}

func (m *mockKubeletPlugin) Stop() {}

type mockCdiMgr struct {
	specs        map[string]map[string]string
	addError     error
	refreshError error
	getError     error
	removeError  error
	refreshCalls int
}

func newMockCdiMgr() *mockCdiMgr {
	return &mockCdiMgr{
		specs: make(map[string]map[string]string),
	}
}

func newMockCdiMgrWithAllocations(allocations map[types.UID]cpuset.CPUSet) *mockCdiMgr {
	mgr := newMockCdiMgr()
	for uid, cpus := range allocations {
		specKey := getCDISpecKey(uid)
		mgr.specs[specKey] = map[string]string{
			getCDIDeviceName(store.ClaimRequest{ClaimUID: uid}): fmt.Sprintf("%s_%s=%s", cdiEnvVarPrefix, uid, cpus.String()),
		}
	}
	return mgr
}

func newMockCdiMgrWithRequestAllocations(allocations map[types.UID]map[string]cpuset.CPUSet) *mockCdiMgr {
	mgr := newMockCdiMgr()
	for uid, requests := range allocations {
		deviceEnvs := make(map[string]string, len(requests))
		for req, cpus := range requests {
			claimReq := store.ClaimRequest{ClaimUID: uid, Request: req}
			deviceEnvs[getCDIDeviceName(claimReq)] = getDRAEnvVar(claimReq, cpus)
		}
		mgr.specs[getCDISpecKey(uid)] = deviceEnvs
	}
	return mgr
}

func (m *mockCdiMgr) AddDevice(_ logr.Logger, specKey string, deviceEnvs map[string]string) error {
	if m.addError != nil {
		return m.addError
	}
	m.specs[specKey] = maps.Clone(deviceEnvs)
	return nil
}

func (m *mockCdiMgr) Refresh() error {
	m.refreshCalls++
	return m.refreshError
}

func (m *mockCdiMgr) GetDeviceEnv(specKey string) ([]string, error) {
	if m.getError != nil {
		return nil, m.getError
	}
	deviceEnvs, ok := m.specs[specKey]
	if !ok {
		return nil, fmt.Errorf("spec %q not found", specKey)
	}
	envs := make([]string, 0, len(deviceEnvs))
	for _, devName := range slices.Sorted(maps.Keys(deviceEnvs)) {
		envs = append(envs, deviceEnvs[devName])
	}
	return envs, nil
}

func (m *mockCdiMgr) RemoveDevice(_ logr.Logger, specKey string) error {
	if m.removeError != nil {
		return m.removeError
	}
	delete(m.specs, specKey)
	return nil
}

var (
	// Sibling CPUs are non-consecutive: (0,2), (1,3)
	mockCPUInfos_SingleSocket_4CPUS_HT = []cpuinfo.CPUInfo{
		{CpuID: 0, CoreID: 0, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: 2},
		{CpuID: 1, CoreID: 1, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: 3},
		{CpuID: 2, CoreID: 0, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: 0},
		{CpuID: 3, CoreID: 1, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: 1},
	}
	mockCPUInfos_SingleSocket_4CPUs_HT_Off = []cpuinfo.CPUInfo{
		{CpuID: 0, CoreID: 0, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: -1},
		{CpuID: 1, CoreID: 1, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: -1},
		{CpuID: 2, CoreID: 2, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: -1},
		{CpuID: 3, CoreID: 3, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: -1},
	}
	// P-core sibling is non-consecutive: (0,2)
	mockCPUInfos_SingleSocket_Hybrid_HT = []cpuinfo.CPUInfo{
		{CpuID: 0, CoreID: 0, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: 2},
		{CpuID: 1, CoreID: 1, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypeEfficiency, SiblingCPUID: 3},
		{CpuID: 2, CoreID: 0, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: 0},
		{CpuID: 3, CoreID: 1, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypeEfficiency, SiblingCPUID: 1},
	}
	// 2 sockets, 2 cores/socket, HT on. Total 8 logical CPUs.
	mockCPUInfos_DualSocket_4CPUsPerSocket_HT = []cpuinfo.CPUInfo{
		{CpuID: 0, CoreID: 0, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: 4},
		{CpuID: 1, CoreID: 1, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: 5},
		{CpuID: 2, CoreID: 2, SocketID: 1, NUMANodeID: 1, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: 6},
		{CpuID: 3, CoreID: 3, SocketID: 1, NUMANodeID: 1, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: 7},
		{CpuID: 4, CoreID: 0, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: 0},
		{CpuID: 5, CoreID: 1, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: 1},
		{CpuID: 6, CoreID: 2, SocketID: 1, NUMANodeID: 1, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: 2},
		{CpuID: 7, CoreID: 3, SocketID: 1, NUMANodeID: 1, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: 3},
	}
	mockCPUInfos_DualSocket_EqualsResourceSliceLimit = func() []cpuinfo.CPUInfo {
		var infos []cpuinfo.CPUInfo
		cpusPerNumaNode := resourceapi.ResourceSliceMaxDevices / 2
		for i := range resourceapi.ResourceSliceMaxDevices {
			numaNodeID := i / cpusPerNumaNode
			infos = append(infos, cpuinfo.CPUInfo{CpuID: i, CoreID: i, SocketID: numaNodeID, NUMANodeID: numaNodeID, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: -1})
		}
		return infos
	}()
	mockCPUInfos_DualSocket_ExceedsResourceSliceLimit = func() []cpuinfo.CPUInfo {
		var infos []cpuinfo.CPUInfo
		numCPUS := resourceapi.ResourceSliceMaxDevices + 10
		cpusPerNumaNode := numCPUS / 2
		for i := range numCPUS {
			numaNodeID := i / cpusPerNumaNode
			infos = append(infos, cpuinfo.CPUInfo{CpuID: i, CoreID: i, SocketID: numaNodeID, NUMANodeID: numaNodeID, CoreType: cpuinfo.CoreTypePerformance, SiblingCPUID: -1})
		}
		return infos
	}()
	mockCPUInfos_DualSocket_120CPUsPerSocket_HT = func() []cpuinfo.CPUInfo {
		var infos []cpuinfo.CPUInfo
		numCores := 120
		for socketID := range 2 {
			for coreID := range numCores / 2 {
				baseCpuID := socketID * numCores
				infos = append(infos, cpuinfo.CPUInfo{
					CpuID:        baseCpuID + coreID*2,
					CoreID:       coreID,
					SocketID:     socketID,
					NUMANodeID:   socketID,
					CoreType:     cpuinfo.CoreTypePerformance,
					SiblingCPUID: baseCpuID + coreID*2 + 1,
				})

				// Create the second logical CPU (thread 1) on the same core
				infos = append(infos, cpuinfo.CPUInfo{
					CpuID:        baseCpuID + coreID*2 + 1,
					CoreID:       coreID,
					SocketID:     socketID,
					NUMANodeID:   socketID,
					CoreType:     cpuinfo.CoreTypePerformance,
					SiblingCPUID: baseCpuID + coreID*2,
				})
			}
		}

		return infos

	}()
)

func TestPublishResources(t *testing.T) {
	testCases := []struct {
		name                       string
		config                     Config
		cpuInfos                   []cpuinfo.CPUInfo
		cpuInfoErr                 error
		publishError               error
		reservedCPUs               cpuset.CPUSet
		expectPublish              bool
		expectedNumSlices          int
		expectedDevices            int
		expectedDevicesPerNUMANode map[int]int
	}{
		{
			name:                       "single socket, HT on",
			cpuInfos:                   mockCPUInfos_SingleSocket_4CPUS_HT,
			reservedCPUs:               cpuset.New(),
			expectPublish:              true,
			expectedNumSlices:          1,
			expectedDevices:            len(mockCPUInfos_SingleSocket_4CPUS_HT),
			expectedDevicesPerNUMANode: map[int]int{0: 4},
		},
		{
			name:                       "dual socket, HT on, 1 CPU reserved",
			cpuInfos:                   mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			reservedCPUs:               cpuset.New(0),
			expectPublish:              true,
			expectedNumSlices:          1, // 1 slice with CPUs from all the NUMA nodes
			expectedDevices:            len(mockCPUInfos_DualSocket_4CPUsPerSocket_HT) - 1,
			expectedDevicesPerNUMANode: map[int]int{0: 3, 1: 4},
		},
		{
			name:                       "single socket, HT off",
			cpuInfos:                   mockCPUInfos_SingleSocket_4CPUs_HT_Off,
			reservedCPUs:               cpuset.New(),
			expectPublish:              true,
			expectedNumSlices:          1,
			expectedDevices:            len(mockCPUInfos_SingleSocket_4CPUs_HT_Off),
			expectedDevicesPerNUMANode: map[int]int{0: 4},
		},
		{
			name:                       "single socket, hybrid",
			cpuInfos:                   mockCPUInfos_SingleSocket_Hybrid_HT,
			reservedCPUs:               cpuset.New(),
			expectPublish:              true,
			expectedNumSlices:          1,
			expectedDevices:            len(mockCPUInfos_SingleSocket_Hybrid_HT),
			expectedDevicesPerNUMANode: map[int]int{0: 4},
		},
		{
			name:                       "dual socket, 4 CPUs per socker, HT on",
			cpuInfos:                   mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			reservedCPUs:               cpuset.New(),
			expectPublish:              true,
			expectedNumSlices:          1, // We should create just one slice with all cpus from both the NUMA nodes.
			expectedDevices:            len(mockCPUInfos_DualSocket_4CPUsPerSocket_HT),
			expectedDevicesPerNUMANode: map[int]int{0: 4, 1: 4},
		},
		{
			name:                       "dual socket, 120 CPUs per socker, HT on",
			cpuInfos:                   mockCPUInfos_DualSocket_120CPUsPerSocket_HT,
			reservedCPUs:               cpuset.New(),
			expectPublish:              true,
			expectedNumSlices:          2, // 240 CPUs / 128 per slice = 2 slices
			expectedDevices:            len(mockCPUInfos_DualSocket_120CPUsPerSocket_HT),
			expectedDevicesPerNUMANode: map[int]int{0: 120, 1: 120},
		},
		{
			name:                       "dual socket, 120 CPUs per socker, HT on, PCIe roots exposed",
			config:                     Config{ExposePCIeRoots: true},
			cpuInfos:                   mockCPUInfos_DualSocket_120CPUsPerSocket_HT,
			reservedCPUs:               cpuset.New(),
			expectPublish:              true,
			expectedNumSlices:          4, // 240 CPUs / 64 per slice = 4 slices
			expectedDevices:            len(mockCPUInfos_DualSocket_120CPUsPerSocket_HT),
			expectedDevicesPerNUMANode: map[int]int{0: 120, 1: 120},
		},
		{
			name:          "no devices to publish",
			cpuInfos:      []cpuinfo.CPUInfo{},
			reservedCPUs:  cpuset.New(),
			expectPublish: false,
		},
		{
			name:          "error getting cpu info",
			cpuInfoErr:    fmt.Errorf("cpuinfo error"),
			reservedCPUs:  cpuset.New(),
			expectPublish: false,
		},
		{
			name:              "error publishing",
			cpuInfos:          mockCPUInfos_SingleSocket_4CPUS_HT,
			publishError:      fmt.Errorf("publish error"),
			reservedCPUs:      cpuset.New(),
			expectPublish:     true,
			expectedNumSlices: 1,
			expectedDevices:   len(mockCPUInfos_SingleSocket_4CPUS_HT),
		},
		{
			name:                       "number of devices exceeds ResourceSliceMaxDevices",
			cpuInfos:                   mockCPUInfos_DualSocket_ExceedsResourceSliceLimit,
			reservedCPUs:               cpuset.New(),
			expectPublish:              true,
			expectedNumSlices:          2,
			expectedDevices:            len(mockCPUInfos_DualSocket_ExceedsResourceSliceLimit),
			expectedDevicesPerNUMANode: map[int]int{0: (resourceapi.ResourceSliceMaxDevices + 10) / 2, 1: (resourceapi.ResourceSliceMaxDevices + 10) / 2},
		},
		{
			name:                       "number of devices equal to ResourceSliceMaxDevices",
			cpuInfos:                   mockCPUInfos_DualSocket_EqualsResourceSliceLimit,
			reservedCPUs:               cpuset.New(),
			expectPublish:              true,
			expectedNumSlices:          1,
			expectedDevices:            len(mockCPUInfos_DualSocket_EqualsResourceSliceLimit),
			expectedDevicesPerNUMANode: map[int]int{0: resourceapi.ResourceSliceMaxDevices / 2, 1: resourceapi.ResourceSliceMaxDevices / 2},
		},
		{
			name:                       "publish with reserved cpus",
			cpuInfos:                   mockCPUInfos_SingleSocket_4CPUS_HT,
			reservedCPUs:               cpuset.New(0, 1),
			expectPublish:              true,
			expectedNumSlices:          1,
			expectedDevices:            len(mockCPUInfos_SingleSocket_4CPUS_HT) - 2,
			expectedDevicesPerNUMANode: map[int]int{0: 2},
		},
		{
			name:                       "all cpus reserved",
			cpuInfos:                   mockCPUInfos_SingleSocket_4CPUS_HT,
			reservedCPUs:               cpuset.New(0, 1, 2, 3),
			expectPublish:              false,
			expectedNumSlices:          0, // No cpus to publish in ResourceSlice
			expectedDevices:            0,
			expectedDevicesPerNUMANode: map[int]int{},
		},
		{
			name:                       "shared-only cpus are not published",
			config:                     Config{SharedOnlyCPUs: cpuset.New(1)},
			cpuInfos:                   mockCPUInfos_SingleSocket_4CPUS_HT,
			reservedCPUs:               cpuset.New(0),
			expectPublish:              true,
			expectedNumSlices:          1,
			expectedDevices:            len(mockCPUInfos_SingleSocket_4CPUS_HT) - 2,
			expectedDevicesPerNUMANode: map[int]int{0: 2},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockPlugin := &mockKubeletPlugin{publishError: tc.publishError}
			prov := Providers{
				CPUInfo: &cpuinfo.MockCPUInfoProvider{
					CPUInfos: tc.cpuInfos,
					Err:      tc.cpuInfoErr,
				},
				SysFS: testSysFS(tc.cpuInfos),
			}
			conf := Config{
				CheckpointDir:   t.TempDir(),
				DriverName:      testDriverName,
				NodeName:        testNodeName,
				ReservedCPUs:    tc.reservedCPUs,
				SharedOnlyCPUs:  tc.config.SharedOnlyCPUs,
				ExposePCIeRoots: tc.config.ExposePCIeRoots,
			}
			cp, err := New(testr.New(t), prov, &conf)
			if tc.cpuInfoErr != nil {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			cp.draPlugin = mockPlugin

			cp.PublishResources(context.Background())

			if !tc.expectPublish {
				require.Nil(t, mockPlugin.publishedResources)
				return
			}

			// The driver should attempt to publish resources even if the plugin will error.
			require.NotNil(t, mockPlugin.publishedResources)

			if tc.publishError != nil {
				return // Further validation is not needed if publishing failed.
			}

			if tc.expectedNumSlices == 0 {
				if tc.cpuInfoErr == nil {
					require.Len(t, mockPlugin.publishedResources.Pools, 0)
				}
				return
			}

			require.Len(t, mockPlugin.publishedResources.Pools, 1)
			pool, ok := mockPlugin.publishedResources.Pools[testNodeName]
			require.True(t, ok)
			require.Len(t, pool.Slices, tc.expectedNumSlices)

			totalDevices := 0
			for _, s := range pool.Slices {
				totalDevices += len(s.Devices)
			}
			require.Equal(t, tc.expectedDevices, totalDevices)
			require.Len(t, cp.topology.NameToCPUID, tc.expectedDevices)

			// Verify device attributes
			cpuInfosMap := make(map[int]cpuinfo.CPUInfo)
			for _, info := range tc.cpuInfos {
				cpuInfosMap[info.CpuID] = info
			}
			devicesPerNumaInSlices := make(map[int]int)
			seenCPUIDs := make(map[int]bool)
			for _, slice := range pool.Slices {
				for _, device := range slice.Devices {
					cpuID := int(*device.Attributes[devattr.AttributeCPUID].IntValue)
					require.False(t, seenCPUIDs[cpuID], "duplicate cpuID found in slices: %d", cpuID)
					seenCPUIDs[cpuID] = true

					cpuInfo, ok := cpuInfosMap[cpuID]
					require.True(t, ok, "could not find matching cpuInfo for device %s", device.Name)

					numaNode := int64(cpuInfo.NUMANodeID)
					CacheL3ID := int64(cpuInfo.UncoreCacheID)
					coreType := cpuInfo.CoreType.String()
					socketID := int64(cpuInfo.SocketID)

					require.Equal(t, numaNode, *device.Attributes[deviceattribute.StandardDeviceAttributeNUMANode].IntValue)
					require.Equal(t, CacheL3ID, *device.Attributes[devattr.AttributeCacheL3ID].IntValue)
					require.Equal(t, coreType, *device.Attributes[devattr.AttributeCoreType].StringValue)
					require.Equal(t, socketID, *device.Attributes[devattr.AttributeSocketID].IntValue)
					devicesPerNumaInSlices[cpuInfo.NUMANodeID]++
				}
			}
			require.Equal(t, len(tc.expectedDevicesPerNUMANode), len(devicesPerNumaInSlices))
			for numaNode, numDevices := range tc.expectedDevicesPerNUMANode {
				require.Equal(t, numDevices, devicesPerNumaInSlices[numaNode], "mismatch in device count for numa node %d", numaNode)
			}

			// Test if hyperthreads are given successive device names
			cpuIDToDeviceName := make(map[int]string)
			for _, slice := range pool.Slices {
				for _, device := range slice.Devices {
					cpuID := int(*device.Attributes[devattr.AttributeCPUID].IntValue)
					cpuIDToDeviceName[cpuID] = device.Name
				}
			}
			unpublishedCPUs := tc.reservedCPUs.Union(tc.config.SharedOnlyCPUs)
			for _, info := range tc.cpuInfos {
				if info.SiblingCPUID == -1 || info.CpuID > info.SiblingCPUID {
					continue
				}

				if unpublishedCPUs.Contains(info.CpuID) || unpublishedCPUs.Contains(info.SiblingCPUID) {
					continue
				}

				deviceName1, ok := cpuIDToDeviceName[info.CpuID]
				require.True(t, ok, "device for cpuID %d not found in slices", info.CpuID)
				deviceName2, ok := cpuIDToDeviceName[info.SiblingCPUID]
				require.True(t, ok, "device for sibling cpuID %d not found in slices", info.SiblingCPUID)

				var devNum1, devNum2 int
				_, err := fmt.Sscanf(deviceName1, "cpudev%d", &devNum1)
				require.NoError(t, err)
				_, err = fmt.Sscanf(deviceName2, "cpudev%d", &devNum2)
				require.NoError(t, err)

				require.Equal(t, devNum1+1, devNum2, "hyperthread device names are not successive for core %d (cpus %d, %d)", info.CoreID, info.CpuID, info.SiblingCPUID)
			}
		})
	}
}

func TestPublishResourcesGroupedModeInitializesLookupMaps(t *testing.T) {
	testCases := []struct {
		name             string
		cpuDeviceGroupBy driverconfig.CPUGroupMode
	}{
		{
			name:             "socket grouped",
			cpuDeviceGroupBy: driverconfig.CPUGroupModeSocket,
		},
		{
			name:             "numa grouped",
			cpuDeviceGroupBy: driverconfig.CPUGroupModeNUMANode,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockPlugin := &mockKubeletPlugin{}
			prov := Providers{
				CPUInfo: &cpuinfo.MockCPUInfoProvider{
					CPUInfos: mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
				},
				SysFS: testSysFS(mockCPUInfos_DualSocket_4CPUsPerSocket_HT),
			}
			conf := Config{
				CheckpointDir:    t.TempDir(),
				DriverName:       testDriverName,
				NodeName:         testNodeName,
				CPUDeviceMode:    driverconfig.CPUDeviceModeGrouped,
				CPUDeviceGroupBy: tc.cpuDeviceGroupBy,
			}
			cp, err := New(testr.New(t), prov, &conf)
			require.NoError(t, err)
			cp.draPlugin = mockPlugin

			cp.PublishResources(context.Background())

			require.NotNil(t, mockPlugin.publishedResources)
			switch tc.cpuDeviceGroupBy {
			case driverconfig.CPUGroupModeSocket:
				require.NotEmpty(t, cp.topology.NameToSocketID)
			case driverconfig.CPUGroupModeNUMANode:
				require.NotEmpty(t, cp.topology.NameToNUMANodeID)
			}
		})
	}
}

func TestPrepareResourceClaimsSucceedsBeforePublishResources(t *testing.T) {
	claimUID := types.UID("claim-prepare-before-publish")

	testCases := []struct {
		name             string
		cpuDeviceMode    driverconfig.CPUDeviceMode
		cpuDeviceGroupBy driverconfig.CPUGroupMode
		claim            *resourceapi.ResourceClaim
	}{
		{
			name:          "individual mode",
			cpuDeviceMode: driverconfig.CPUDeviceModeIndividual,
			claim: testClaimWithResults(claimUID, []resourceapi.DeviceRequestAllocationResult{
				{Driver: testDriverName, Pool: testNodeName, Device: "cpudev000"},
				{Driver: testDriverName, Pool: testNodeName, Device: "cpudev001"},
			}),
		},
		{
			name:             "socket grouped",
			cpuDeviceMode:    driverconfig.CPUDeviceModeGrouped,
			cpuDeviceGroupBy: driverconfig.CPUGroupModeSocket,
			claim:            testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket000": 2}),
		},
		{
			name:             "numa grouped",
			cpuDeviceMode:    driverconfig.CPUDeviceModeGrouped,
			cpuDeviceGroupBy: driverconfig.CPUGroupModeNUMANode,
			claim:            testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevnuma000": 2}),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			prov := Providers{
				CPUInfo: &cpuinfo.MockCPUInfoProvider{
					CPUInfos: mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
				},
				SysFS: testSysFS(mockCPUInfos_DualSocket_4CPUsPerSocket_HT),
			}
			conf := Config{
				CheckpointDir:    t.TempDir(),
				DriverName:       testDriverName,
				NodeName:         testNodeName,
				CPUDeviceMode:    tc.cpuDeviceMode,
				CPUDeviceGroupBy: tc.cpuDeviceGroupBy,
			}
			driver, err := New(testr.New(t), prov, &conf)
			require.NoError(t, err)

			mockCdiMgr := newMockCdiMgr()
			driver.cdiMgr = mockCdiMgr

			// This fixture exercises preparation after initial runtime recovery.
			driver.hasSynchronized = true
			preparedClaims, err := driver.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{tc.claim})
			require.NoError(t, err)
			require.NoError(t, preparedClaims[claimUID].Err)
			require.NotEmpty(t, preparedClaims[claimUID].Devices)
			require.Len(t, mockCdiMgr.specs, 1)

			_, ok := driver.allocationState.GetResourceClaimAllocation(claimUID)
			require.True(t, ok)
		})
	}
}

func TestPrepareResourceClaims(t *testing.T) {
	baseCPUDriver := func(t *testing.T) *CPUDriver {
		t.Helper()
		prov := Providers{
			CPUInfo: &cpuinfo.MockCPUInfoProvider{
				CPUInfos: mockCPUInfos_SingleSocket_4CPUS_HT,
			},
			SysFS: testSysFS(mockCPUInfos_DualSocket_4CPUsPerSocket_HT),
		}
		conf := Config{
			CheckpointDir: t.TempDir(),
			DriverName:    testDriverName,
			NodeName:      testNodeName,
		}
		cp, err := New(testr.New(t), prov, &conf)
		require.NoError(t, err)
		return cp
	}

	claimUID := types.UID("claim-1")
	cdiDeviceName := "claim-claim-1"
	cdiQualifiedName := "dra.k8s.io/cpu=claim-claim-1"
	reqAQualifiedName := "dra.k8s.io/cpu=claim-claim-1_req-a"
	reqBQualifiedName := "dra.k8s.io/cpu=claim-claim-1_req-b"

	testCases := []struct {
		name                    string
		setupDriver             func(t *testing.T) *CPUDriver
		claims                  []*resourceapi.ResourceClaim
		mockCdiAddError         error
		expectedResultsCount    int
		expectedError           bool
		expectedCdiDevices      map[string]string
		expectedRequestCPUs     map[string]cpuset.CPUSet
		expectedPreparedDevices []kubeletplugin.Device
	}{
		{
			name:        "success",
			setupDriver: baseCPUDriver,
			claims: []*resourceapi.ResourceClaim{
				{
					ObjectMeta: metav1.ObjectMeta{UID: claimUID, Name: "my-claim"},
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: testDriverName, Pool: testNodeName, Device: "cpudev000"},
									{Driver: testDriverName, Pool: testNodeName, Device: "cpudev002"},
								},
							},
						},
					},
				},
			},
			expectedResultsCount: 1,
			expectedCdiDevices: map[string]string{
				cdiDeviceName: "DRA_CPUSET_claim-1=0-1",
			},
			expectedPreparedDevices: []kubeletplugin.Device{
				{PoolName: testNodeName, DeviceName: "cpudev000", CDIDeviceIDs: []string{cdiQualifiedName},
					Metadata: metadataFromCPUInfo(cpuinfo.CPUInfo{CpuID: 0, CoreID: 0, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance}, true)},
				{PoolName: testNodeName, DeviceName: "cpudev002", CDIDeviceIDs: []string{cdiQualifiedName},
					Metadata: metadataFromCPUInfo(cpuinfo.CPUInfo{CpuID: 1, CoreID: 1, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance}, true)},
			},
		},
		{
			name:        "multi-request claim with FirstAvailable subrequest",
			setupDriver: baseCPUDriver,
			claims: []*resourceapi.ResourceClaim{
				{
					ObjectMeta: metav1.ObjectMeta{UID: claimUID, Name: "my-claim"},
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: testDriverName, Pool: testNodeName, Device: "cpudev000", Request: "req-a"},
									{Driver: testDriverName, Pool: testNodeName, Device: "cpudev002", Request: "req-a"},
									{Driver: testDriverName, Pool: testNodeName, Device: "cpudev001", Request: "req-b/sub-1"},
								},
							},
						},
					},
				},
			},
			expectedResultsCount: 1,
			expectedCdiDevices: map[string]string{
				"claim-claim-1_req-a": "DRA_CPUSET_claim-1_req-a=0-1",
				"claim-claim-1_req-b": "DRA_CPUSET_claim-1_req-b=2",
			},
			expectedRequestCPUs: map[string]cpuset.CPUSet{
				"req-a": cpuset.New(0, 1),
				"req-b": cpuset.New(2),
			},
			expectedPreparedDevices: []kubeletplugin.Device{
				{PoolName: testNodeName, DeviceName: "cpudev000", Requests: []string{"req-a"}, CDIDeviceIDs: []string{reqAQualifiedName},
					Metadata: metadataFromCPUInfo(cpuinfo.CPUInfo{CpuID: 0, CoreID: 0, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance}, true)},
				{PoolName: testNodeName, DeviceName: "cpudev002", Requests: []string{"req-a"}, CDIDeviceIDs: []string{reqAQualifiedName},
					Metadata: metadataFromCPUInfo(cpuinfo.CPUInfo{CpuID: 1, CoreID: 1, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance}, true)},
				{PoolName: testNodeName, DeviceName: "cpudev001", Requests: []string{"req-b/sub-1"}, CDIDeviceIDs: []string{reqBQualifiedName},
					Metadata: metadataFromCPUInfo(cpuinfo.CPUInfo{CpuID: 2, CoreID: 0, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance}, true)},
			},
		},
		{
			name:                 "no claims",
			setupDriver:          baseCPUDriver,
			claims:               []*resourceapi.ResourceClaim{},
			expectedResultsCount: 0,
		},
		{
			name:        "claim with no allocation",
			setupDriver: baseCPUDriver,
			claims: []*resourceapi.ResourceClaim{
				{ObjectMeta: metav1.ObjectMeta{UID: "claim-no-alloc"}},
			},
			expectedResultsCount: 1,
			expectedError:        true,
		},
		{
			name:        "claim with device from other driver",
			setupDriver: baseCPUDriver,
			claims: []*resourceapi.ResourceClaim{
				{
					ObjectMeta: metav1.ObjectMeta{UID: "claim-other-driver"},
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: "other-driver", Device: "other-device"},
								},
							},
						},
					},
				},
			},
			expectedResultsCount:    1,
			expectedPreparedDevices: nil,
		},
		{
			name:        "error - device not found",
			setupDriver: baseCPUDriver,
			claims: []*resourceapi.ResourceClaim{
				{
					ObjectMeta: metav1.ObjectMeta{UID: "claim-dev-not-found"},
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: testDriverName, Device: "non-existent-device"},
								},
							},
						},
					},
				},
			},
			expectedResultsCount: 1,
			expectedError:        true,
		},
		{
			name:            "error - cdi add fails",
			setupDriver:     baseCPUDriver,
			mockCdiAddError: fmt.Errorf("cdi add error"),
			claims: []*resourceapi.ResourceClaim{
				{
					ObjectMeta: metav1.ObjectMeta{UID: "claim-cdi-fails"},
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: testDriverName, Device: "cpudev000"},
								},
							},
						},
					},
				},
			},
			expectedResultsCount: 1,
			expectedError:        true,
		},
		{
			name:        "multi-driver claim - only our devices in preparedDevices",
			setupDriver: baseCPUDriver,
			claims: []*resourceapi.ResourceClaim{
				{
					ObjectMeta: metav1.ObjectMeta{UID: claimUID, Name: "my-claim"},
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: testDriverName, Pool: testNodeName, Device: "cpudev000"},
									{Driver: "other-driver", Pool: testNodeName, Device: "other-device"},
								},
							},
						},
					},
				},
			},
			expectedResultsCount: 1,
			expectedCdiDevices: map[string]string{
				cdiDeviceName: "DRA_CPUSET_claim-1=0",
			},
			expectedPreparedDevices: []kubeletplugin.Device{
				{PoolName: testNodeName, DeviceName: "cpudev000", CDIDeviceIDs: []string{cdiQualifiedName},
					Metadata: metadataFromCPUInfo(cpuinfo.CPUInfo{CpuID: 0, CoreID: 0, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance}, true)},
			},
		},
		{
			name: "error - overlapping device assignment",
			setupDriver: func(t *testing.T) *CPUDriver {
				t.Helper()
				d := baseCPUDriver(t)
				require.NoError(t, d.allocationState.Reserve(testr.New(t), noop, store.ClaimIdentifier{UID: "claim0"}, fullClaimRequest(cpuset.New(0)), false))
				return d
			},
			claims: []*resourceapi.ResourceClaim{
				{
					ObjectMeta: metav1.ObjectMeta{UID: "claim1", Name: "claim1", Namespace: "default"},
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: testDriverName, Pool: testNodeName, Device: "cpudev000"},
								},
							},
						},
					},
				},
			},
			expectedResultsCount: 1,
			expectedError:        true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			driver := tc.setupDriver(t)
			mockCdiMgr := newMockCdiMgr()
			mockCdiMgr.addError = tc.mockCdiAddError
			// cdiMgr is created in Start(), which does filesystem I/O.
			// Inject a mock here because we test New()-only paths.
			driver.cdiMgr = mockCdiMgr

			// This fixture exercises preparation after initial runtime recovery.
			driver.hasSynchronized = true
			preparedClaims, err := driver.PrepareResourceClaims(context.Background(), tc.claims)
			require.NoError(t, err)
			require.Len(t, preparedClaims, tc.expectedResultsCount)

			if len(tc.claims) > 0 {
				claimUID := tc.claims[0].UID
				result := preparedClaims[claimUID]
				if tc.expectedError {
					require.Error(t, result.Err)
					require.Empty(t, result.Devices)
				} else {
					require.NoError(t, result.Err)
					require.ElementsMatch(t, tc.expectedPreparedDevices, result.Devices)
				}
			}

			if len(tc.expectedCdiDevices) == 0 {
				require.Empty(t, mockCdiMgr.specs)
			} else {
				require.Len(t, mockCdiMgr.specs, 1)
				require.Equal(t, tc.expectedCdiDevices, mockCdiMgr.specs[getCDISpecKey(tc.claims[0].UID)])
			}
			if tc.expectedRequestCPUs != nil {
				gotRequests, ok := driver.allocationState.GetResourceClaimRequests(tc.claims[0].UID)
				require.True(t, ok)
				require.Equal(t, tc.expectedRequestCPUs, gotRequests)
			}
		})
	}
}

func TestPrepareResourceClaimsRejectsExhaustingSharedPool(t *testing.T) {
	logger := testr.New(t)

	newDriver := func(grouped bool) *CPUDriver {
		t.Helper()
		prov := Providers{
			CPUInfo: &cpuinfo.MockCPUInfoProvider{CPUInfos: mockCPUInfos_SingleSocket_4CPUS_HT},
			SysFS:   testSysFS(mockCPUInfos_SingleSocket_4CPUS_HT),
		}
		conf := Config{
			CheckpointDir: t.TempDir(),
			DriverName:    testDriverName,
			NodeName:      testNodeName,
		}
		if grouped {
			conf.CPUDeviceMode = driverconfig.CPUDeviceModeGrouped
			conf.CPUDeviceGroupBy = driverconfig.CPUGroupModeSocket
		}
		driver, err := New(logger, prov, &conf)
		require.NoError(t, err)
		driver.cdiMgr = newMockCdiMgr()
		return driver
	}

	claimForAllCPUs := func(uid types.UID, grouped bool) *resourceapi.ResourceClaim {
		if grouped {
			return testClaim(uid, testDriverName, testNodeName, map[string]int64{"cpudevsocket000": 4})
		}
		return testClaimWithResults(uid, []resourceapi.DeviceRequestAllocationResult{
			{Driver: testDriverName, Pool: testNodeName, Device: "cpudev000"},
			{Driver: testDriverName, Pool: testNodeName, Device: "cpudev001"},
			{Driver: testDriverName, Pool: testNodeName, Device: "cpudev002"},
			{Driver: testDriverName, Pool: testNodeName, Device: "cpudev003"},
		})
	}

	for _, grouped := range []bool{false, true} {
		mode := "individual"
		if grouped {
			mode = "grouped"
		}

		t.Run(mode+": rejects a claim that would exhaust the shared pool while shared containers exist", func(t *testing.T) {
			driver := newDriver(grouped)
			driver.podState.SetContainerState("shared-pod", store.NewContainerState("shared-ctr", "shared-uid"))

			// This fixture exercises preparation after initial runtime recovery.
			driver.hasSynchronized = true
			prepared, err := driver.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{claimForAllCPUs("claim-full", grouped)})
			require.NoError(t, err)
			result := prepared[types.UID("claim-full")]
			require.ErrorContains(t, result.Err, "would exhaust the shared CPU pool")
			_, ok := driver.allocationState.GetResourceClaimAllocation("claim-full")
			require.False(t, ok, "rejected claim must not be recorded")
			require.False(t, driver.allocationState.GetSharedCPUs().IsEmpty(), "rejected claim must not shrink the shared pool")
		})

		t.Run(mode+": allows a claim that would exhaust the shared pool when no shared containers exist", func(t *testing.T) {
			driver := newDriver(grouped)

			// This fixture exercises preparation after initial runtime recovery.
			driver.hasSynchronized = true
			prepared, err := driver.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{claimForAllCPUs("claim-full", grouped)})
			require.NoError(t, err)
			result := prepared[types.UID("claim-full")]
			require.NoError(t, result.Err)
			_, ok := driver.allocationState.GetResourceClaimAllocation("claim-full")
			require.True(t, ok)
			require.True(t, driver.allocationState.GetSharedCPUs().IsEmpty())
		})
	}
}

func TestSharedOnlyCPUs(t *testing.T) {
	logger := testr.New(t)
	allCPUs := cpuset.New(0, 1, 2, 3)
	reserved := cpuset.New(0)
	claimUID := types.UID("claim-full")
	socketClaim := func(count int) *resourceapi.ResourceClaim {
		return testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket000": int64(count)})
	}
	opaqueClaim := func(device string, cpus cpuset.CPUSet) *resourceapi.ResourceClaim {
		return testClaimWithOpaqueConfig(claimUID, testDriverName, testNodeName, map[string]int64{device: int64(cpus.Size())}, cpus.String())
	}
	machineClaim := func(cpus cpuset.CPUSet) *resourceapi.ResourceClaim {
		return opaqueClaim(devattr.CPUDeviceMachineGrouped, cpus)
	}

	tests := []struct {
		name       string
		reserved   cpuset.CPUSet
		sharedOnly cpuset.CPUSet
		groupBy    driverconfig.CPUGroupMode
		external   bool                       // machine grouping always uses the external allocator
		claim      *resourceapi.ResourceClaim // nil: only New is checked
		wantNewErr string
		wantErr    string
		wantShared cpuset.CPUSet
	}{
		{
			name:       "unset: rejects a claim for every allocatable CPU while shared containers exist",
			reserved:   reserved,
			groupBy:    driverconfig.CPUGroupModeSocket,
			claim:      socketClaim(3),
			wantErr:    "would exhaust the shared CPU pool",
			wantShared: cpuset.New(1, 2, 3),
		},
		{
			name:       "overlapping reservedCPUs: allows a claim for every allocatable CPU",
			reserved:   reserved,
			sharedOnly: cpuset.New(0),
			groupBy:    driverconfig.CPUGroupModeSocket,
			claim:      socketClaim(3),
			wantShared: cpuset.New(0),
		},
		{
			name:       "disjoint from reservedCPUs: allows a claim for every allocatable CPU",
			reserved:   reserved,
			sharedOnly: cpuset.New(1),
			groupBy:    driverconfig.CPUGroupModeSocket,
			claim:      socketClaim(2),
			wantShared: cpuset.New(1),
		},
		// Machine grouping prepares from the inventory rather than from the store.
		{
			name:       "unset, machine: rejects a claim for every allocatable CPU while shared containers exist",
			reserved:   reserved,
			groupBy:    driverconfig.CPUGroupModeMachine,
			claim:      machineClaim(cpuset.New(1, 2, 3)),
			wantErr:    "would exhaust the shared CPU pool",
			wantShared: cpuset.New(1, 2, 3),
		},
		{
			name:       "disjoint from reservedCPUs, machine: allows a claim for every allocatable CPU",
			reserved:   reserved,
			sharedOnly: cpuset.New(1),
			groupBy:    driverconfig.CPUGroupModeMachine,
			claim:      machineClaim(cpuset.New(2, 3)),
			wantShared: cpuset.New(1),
		},
		{
			name:       "machine: rejects an opaque cpuset that includes a shared-only CPU",
			reserved:   reserved,
			sharedOnly: cpuset.New(1),
			groupBy:    driverconfig.CPUGroupModeMachine,
			claim:      machineClaim(cpuset.New(1, 2)),
			wantErr:    "contain shared-only cores",
			wantShared: cpuset.New(1, 2, 3),
		},
		{
			name:       "socket, external: rejects an opaque cpuset that includes a shared-only CPU",
			reserved:   reserved,
			sharedOnly: cpuset.New(1),
			groupBy:    driverconfig.CPUGroupModeSocket,
			external:   true,
			claim:      opaqueClaim("cpudevsocket000", cpuset.New(1, 2)),
			wantErr:    "contain shared-only cores",
			wantShared: cpuset.New(1, 2, 3),
		},
		{
			name:       "numa, external: rejects an opaque cpuset that includes a shared-only CPU",
			reserved:   reserved,
			sharedOnly: cpuset.New(1),
			groupBy:    driverconfig.CPUGroupModeNUMANode,
			external:   true,
			claim:      opaqueClaim("cpudevnuma000", cpuset.New(1, 2)),
			wantErr:    "contain shared-only cores",
			wantShared: cpuset.New(1, 2, 3),
		},
		{
			name:       "New rejects shared-only CPUs that are not online",
			reserved:   reserved,
			sharedOnly: cpuset.New(1, 9),
			groupBy:    driverconfig.CPUGroupModeSocket,
			wantNewErr: "not all online",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prov := Providers{
				CPUInfo: &cpuinfo.MockCPUInfoProvider{CPUInfos: mockCPUInfos_SingleSocket_4CPUS_HT},
				SysFS:   testSysFS(mockCPUInfos_SingleSocket_4CPUS_HT),
			}
			allocator := driverconfig.AllocatorCPUManager
			if tc.external || tc.groupBy == driverconfig.CPUGroupModeMachine {
				allocator = driverconfig.AllocatorExternal
			}
			conf := Config{
				CheckpointDir:    t.TempDir(),
				DriverName:       testDriverName,
				NodeName:         testNodeName,
				ReservedCPUs:     tc.reserved,
				SharedOnlyCPUs:   tc.sharedOnly,
				CPUDeviceMode:    driverconfig.CPUDeviceModeGrouped,
				CPUDeviceGroupBy: tc.groupBy,
				Allocator:        allocator,
			}
			driver, err := New(logger, prov, &conf)
			if tc.wantNewErr != "" {
				require.ErrorContains(t, err, tc.wantNewErr)
				return
			}
			require.NoError(t, err)
			driver.cdiMgr = newMockCdiMgr()
			driver.podState.SetContainerState("shared-pod", store.NewContainerState("shared-ctr", "shared-uid"))
			driver.hasSynchronized = true

			prepared, err := driver.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{tc.claim})
			require.NoError(t, err)
			allocated, ok := driver.allocationState.GetResourceClaimAllocation(claimUID)
			if tc.wantErr != "" {
				require.ErrorContains(t, prepared[claimUID].Err, tc.wantErr)
				require.False(t, ok)
			} else {
				allocatable := allCPUs.Difference(tc.reserved).Difference(tc.sharedOnly)
				require.NoError(t, prepared[claimUID].Err)
				require.True(t, ok)
				require.True(t, allocated.Equals(allocatable), "claim must receive only allocatable CPUs: got %s", allocated)
				require.True(t, driver.allocationState.GetAvailableCPUs().IsEmpty())
			}
			require.True(t, driver.allocationState.GetSharedCPUs().Equals(tc.wantShared), "shared cpus: got %s", driver.allocationState.GetSharedCPUs())
		})
	}
}

func TestPrepareResourceClaimsRejectAdminAccess(t *testing.T) {
	baseCPUDriver := func(t *testing.T) *CPUDriver {
		t.Helper()
		prov := Providers{
			CPUInfo: &cpuinfo.MockCPUInfoProvider{
				CPUInfos: mockCPUInfos_SingleSocket_4CPUS_HT,
			},
			SysFS: testSysFS(mockCPUInfos_DualSocket_4CPUsPerSocket_HT),
		}
		conf := Config{
			CheckpointDir: t.TempDir(),
			DriverName:    testDriverName,
			NodeName:      testNodeName,
		}
		cp, err := New(testr.New(t), prov, &conf)
		require.NoError(t, err)
		return cp
	}

	claimUID := types.UID("claim-1")
	cdiDeviceName := getCDIDeviceName(store.ClaimRequest{ClaimUID: claimUID})
	cdiQualifiedName := cdiparser.QualifiedName(cdiVendor, cdiClass, cdiDeviceName)

	testCases := []struct {
		name                    string
		setupDriver             func(t *testing.T) *CPUDriver
		claims                  []*resourceapi.ResourceClaim
		expectedError           string
		expectedPreparedDevices []kubeletplugin.Device
	}{
		{
			name:        "sanity - claim NOT requiring admin access is accepted",
			setupDriver: baseCPUDriver,
			claims: []*resourceapi.ResourceClaim{
				{
					ObjectMeta: metav1.ObjectMeta{UID: claimUID, Name: "my-claim"},
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: testDriverName, Pool: testNodeName, Device: "cpudev000", AdminAccess: new(false)},
								},
							},
						},
					},
				},
			},
			expectedPreparedDevices: []kubeletplugin.Device{
				{PoolName: testNodeName, DeviceName: "cpudev000", CDIDeviceIDs: []string{cdiQualifiedName},
					Metadata: metadataFromCPUInfo(cpuinfo.CPUInfo{CpuID: 0, CoreID: 0, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance}, true)},
			},
		},

		{
			name:        "multi-driver claim - only our devices reject admin access",
			setupDriver: baseCPUDriver,
			claims: []*resourceapi.ResourceClaim{
				{
					ObjectMeta: metav1.ObjectMeta{UID: claimUID, Name: "my-claim"},
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: testDriverName, Pool: testNodeName, Device: "cpudev000"},
									{Driver: "other-driver", Pool: testNodeName, Device: "other-device", AdminAccess: new(true)},
								},
							},
						},
					},
				},
			},
			expectedPreparedDevices: []kubeletplugin.Device{
				{PoolName: testNodeName, DeviceName: "cpudev000", CDIDeviceIDs: []string{cdiQualifiedName},
					Metadata: metadataFromCPUInfo(cpuinfo.CPUInfo{CpuID: 0, CoreID: 0, SocketID: 0, NUMANodeID: 0, CoreType: cpuinfo.CoreTypePerformance}, true)},
			},
		},
		{
			name:        "multi-driver claim - just one device asking admin access makes claim preparation fail",
			setupDriver: baseCPUDriver,
			claims: []*resourceapi.ResourceClaim{
				{
					ObjectMeta: metav1.ObjectMeta{UID: claimUID, Name: "my-claim"},
					Status: resourceapi.ResourceClaimStatus{
						Allocation: &resourceapi.AllocationResult{
							Devices: resourceapi.DeviceAllocationResult{
								Results: []resourceapi.DeviceRequestAllocationResult{
									{Driver: testDriverName, Pool: testNodeName, Device: "cpudev000", AdminAccess: new(true)},
									{Driver: testDriverName, Pool: testNodeName, Device: "cpudev001"},
									{Driver: "other-driver", Pool: testNodeName, Device: "other-device", AdminAccess: new(true)},
								},
							},
						},
					},
				},
			},
			expectedError: "admin access is not supported for device \"cpudev000\"",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			driver := tc.setupDriver(t)
			mockCdiMgr := newMockCdiMgr()
			driver.cdiMgr = mockCdiMgr

			// This fixture exercises preparation after initial runtime recovery.
			driver.hasSynchronized = true
			preparedClaims, err := driver.PrepareResourceClaims(context.Background(), tc.claims)
			require.NoError(t, err)
			require.Len(t, preparedClaims, 1)
			prep, found := preparedClaims[claimUID]
			require.True(t, found)

			if tc.expectedError != "" {
				require.ErrorContains(t, prep.Err, tc.expectedError)
				require.Empty(t, prep.Devices)
				require.Empty(t, mockCdiMgr.specs)
				_, allocated := driver.allocationState.GetResourceClaimAllocation(claimUID)
				require.False(t, allocated, "rejected claim must not be recorded")
			} else {
				require.NoError(t, prep.Err)
				require.ElementsMatch(t, tc.expectedPreparedDevices, prep.Devices)
			}
		})
	}
}

func TestPrepareResourceClaimsDoesNotCommitAllocationWhenCDIFails(t *testing.T) {
	logger := testr.New(t)
	claimUID := types.UID("claim-cdi-fails")
	existingCPUs := cpuset.New(0, 1)

	individualDriver := func(withExistingAllocation bool) *CPUDriver {
		mockProvider := &cpuinfo.MockCPUInfoProvider{CPUInfos: mockCPUInfos_SingleSocket_4CPUS_HT}
		topo, err := mockProvider.GetCPUTopology(logger)
		require.NoError(t, err)
		driver := &CPUDriver{
			driverName: testDriverName,
			topology: deviceTopology{
				Mapping: devattr.Mapping{
					NameToCPUID: map[string]int{
						"cpudev0": 0,
						"cpudev1": 1,
						"cpudev2": 2,
						"cpudev3": 3,
					},
				},
			},
			allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
			checkpointMgr:   noop,
			podState:        store.NewPodState(),
			metrics:         cpumetrics.Noop(),
		}
		if withExistingAllocation {
			require.NoError(t, driver.allocationState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(existingCPUs), false))
		}
		return driver
	}

	groupedDriver := func(withExistingAllocation bool) *CPUDriver {
		mockProvider := &cpuinfo.MockCPUInfoProvider{CPUInfos: mockCPUInfos_SingleSocket_4CPUS_HT}
		topo, err := mockProvider.GetCPUTopology(logger)
		require.NoError(t, err)
		driver := &CPUDriver{
			driverName:       testDriverName,
			cpuDeviceMode:    driverconfig.CPUDeviceModeGrouped,
			cpuDeviceGroupBy: driverconfig.CPUGroupModeSocket,
			topology: deviceTopology{
				Inventory: devattr.Inventory{
					CPUTopology: topo,
				},
				Mapping: devattr.Mapping{
					NameToSocketID:   map[string]int{"cpudevsocket0": 0},
					NameToNUMANodeID: map[string]int{},
				},
			},
			allocationState: store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName}),
			checkpointMgr:   noop,
			podState:        store.NewPodState(),
			metrics:         cpumetrics.Noop(),
			cpuAllocator:    cpuallocator.NewCPUManager(testDriverName, cpuinfo.DisambiguateTopology(logger, topo)),
		}
		if withExistingAllocation {
			require.NoError(t, driver.allocationState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(existingCPUs), false))
		}
		return driver
	}

	individualClaim := func(devices ...string) *resourceapi.ResourceClaim {
		results := []resourceapi.DeviceRequestAllocationResult{}
		for _, device := range devices {
			results = append(results, resourceapi.DeviceRequestAllocationResult{
				Driver: testDriverName,
				Pool:   testNodeName,
				Device: device,
			})
		}
		return testClaimWithResults(claimUID, results)
	}
	groupedClaim := func() *resourceapi.ResourceClaim {
		return testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket0": 2})
	}

	testCases := []struct {
		name                       string
		driver                     *CPUDriver
		claim                      *resourceapi.ResourceClaim
		expectExistingAllocation   bool
		expectedExistingAllocation cpuset.CPUSet
		expectedSharedCPUs         cpuset.CPUSet
	}{
		{
			// New claim: the reservation is removed again on failure so the
			// CPUs go back to the shared pool immediately instead of being
			// left stuck for a future Unprepare to find.
			name:               "individual mode new claim",
			driver:             individualDriver(false),
			claim:              individualClaim("cpudev2", "cpudev3"),
			expectedSharedCPUs: cpuset.New(0, 1, 2, 3),
		},
		{
			// Existing claim: prepare reuses the already-committed allocation
			// and never reserves/removes it, so it must remain untouched.
			name:                       "individual mode existing claim",
			driver:                     individualDriver(true),
			claim:                      individualClaim("cpudev0", "cpudev1"),
			expectExistingAllocation:   true,
			expectedExistingAllocation: existingCPUs,
			expectedSharedCPUs:         cpuset.New(2, 3),
		},
		{
			name:               "grouped mode new claim",
			driver:             groupedDriver(false),
			claim:              groupedClaim(),
			expectedSharedCPUs: cpuset.New(0, 1, 2, 3),
		},
		{
			name:                       "grouped mode existing claim",
			driver:                     groupedDriver(true),
			claim:                      groupedClaim(),
			expectExistingAllocation:   true,
			expectedExistingAllocation: existingCPUs,
			expectedSharedCPUs:         cpuset.New(2, 3),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCdiMgr := newMockCdiMgr()
			mockCdiMgr.addError = fmt.Errorf("cdi add error")
			tc.driver.cdiMgr = mockCdiMgr

			// This fixture exercises preparation after initial runtime recovery.
			tc.driver.hasSynchronized = true
			preparedClaims, err := tc.driver.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{tc.claim})
			require.NoError(t, err)
			require.Error(t, preparedClaims[claimUID].Err)
			require.Empty(t, preparedClaims[claimUID].Devices)
			require.Empty(t, mockCdiMgr.specs)

			gotCPUs, ok := tc.driver.allocationState.GetResourceClaimAllocation(claimUID)
			require.Equal(t, tc.expectExistingAllocation, ok)
			if tc.expectExistingAllocation {
				require.True(t, tc.expectedExistingAllocation.Equals(gotCPUs), "claim cpus: got %s, want %s", gotCPUs, tc.expectedExistingAllocation)
			}
			require.True(t, tc.expectedSharedCPUs.Equals(tc.driver.allocationState.GetSharedCPUs()), "shared cpus: got %s, want %s", tc.driver.allocationState.GetSharedCPUs(), tc.expectedSharedCPUs)
		})
	}
}

func TestPrepareResourceClaimsGroupedMode(t *testing.T) {
	baseCPUDriver := func(t *testing.T, groupBy driverconfig.CPUGroupMode, cpuInfos []cpuinfo.CPUInfo, initialAllocations map[types.UID]cpuset.CPUSet, reservedCPUs cpuset.CPUSet) *CPUDriver {
		t.Helper()
		prov := Providers{
			CPUInfo: &cpuinfo.MockCPUInfoProvider{
				CPUInfos: cpuInfos,
			},
			SysFS: testSysFS(cpuInfos),
		}
		allocator := driverconfig.AllocatorCPUManager
		if groupBy == driverconfig.CPUGroupModeMachine {
			allocator = driverconfig.AllocatorExternal
		}
		conf := Config{
			CheckpointDir:    t.TempDir(),
			DriverName:       testDriverName,
			NodeName:         testNodeName,
			CPUDeviceMode:    driverconfig.CPUDeviceModeGrouped,
			CPUDeviceGroupBy: groupBy,
			ReservedCPUs:     reservedCPUs,
			Allocator:        allocator,
		}
		driver, err := New(testr.New(t), prov, &conf)
		require.NoError(t, err)
		for claimUID, cpus := range initialAllocations {
			require.NoError(t, driver.allocationState.Reserve(testr.New(t), noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(cpus), false))
		}
		return driver
	}

	claimUID := types.UID("claim-1")

	testCases := []struct {
		name                    string
		cpuInfos                []cpuinfo.CPUInfo
		groupBy                 driverconfig.CPUGroupMode
		reservedCPUs            cpuset.CPUSet
		initialAllocations      map[types.UID]cpuset.CPUSet
		claims                  []*resourceapi.ResourceClaim
		mockCdiAddError         error
		exposeExtAttrs          bool
		expectedError           bool
		expectedPreparedDevices []kubeletplugin.Device
		expectedCPUSet          cpuset.CPUSet
	}{
		{
			name:     "SocketGrouped_TopoSingleSocketHT_Alloc2CPU",
			cpuInfos: mockCPUInfos_SingleSocket_4CPUS_HT,
			groupBy:  driverconfig.CPUGroupModeSocket,
			claims:   []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket000": 2})},
			// 2 hyperthreads from the same core is allocated
			expectedCPUSet: cpuset.New(0, 2),
		},
		{
			name:     "NUMAGrouped_TopoSingleSocketHT_Alloc2CPU",
			cpuInfos: mockCPUInfos_SingleSocket_4CPUS_HT,
			groupBy:  driverconfig.CPUGroupModeNUMANode,
			claims:   []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevnuma000": 2})},
			// 2 hyperthreads from the same core is allocated
			expectedCPUSet: cpuset.New(0, 2),
		},
		{
			name:     "SocketGrouped_DualSocketHT_Alloc4CPU",
			cpuInfos: mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			groupBy:  driverconfig.CPUGroupModeSocket,
			claims:   []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket000": 4})},
			// hyperthreads from the same core is allocated
			expectedCPUSet: cpuset.New(0, 4, 1, 5),
		},
		{
			name:           "NUMAGrouped_DualSocketHT_Alloc4CPUFromNUMANode1",
			cpuInfos:       mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			groupBy:        driverconfig.CPUGroupModeNUMANode,
			claims:         []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevnuma001": 4})},
			expectedCPUSet: cpuset.New(2, 6, 3, 7),
		},
		{
			name:         "SocketGrouped_DualSocketHT_Alloc2CPU_Socket0_WithReserved",
			cpuInfos:     mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			groupBy:      driverconfig.CPUGroupModeSocket,
			reservedCPUs: cpuset.New(0, 4),
			claims:       []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket000": 2})},
			// prefer hyperthreads on same core over lower numbered CPUs
			expectedCPUSet: cpuset.New(1, 5),
		},
		{
			name:         "NUMAGrouped_DualSocketHT_Alloc2CPU_NUMA1_WithReserved",
			cpuInfos:     mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			groupBy:      driverconfig.CPUGroupModeNUMANode,
			reservedCPUs: cpuset.New(2, 6),
			claims:       []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevnuma001": 2})},
			// prefer hyperthreads on same core over lower numbered CPUs
			expectedCPUSet: cpuset.New(3, 7),
			expectedError:  false,
		},
		{
			name:          "SocketGrouped_DualSocketHT_DeviceNotFound_Socket",
			cpuInfos:      mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			groupBy:       driverconfig.CPUGroupModeSocket,
			claims:        []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket099": 2})},
			expectedError: true,
		},
		{
			name:          "NUMAGrouped_DualSocketHT_DeviceNotFound_NUMA",
			cpuInfos:      mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			groupBy:       driverconfig.CPUGroupModeNUMANode,
			claims:        []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevnuma099": 2})},
			expectedError: true,
		},
		{
			name:           "SocketGrouped_DualSocketHT_MultiSocketRequest",
			cpuInfos:       mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			groupBy:        driverconfig.CPUGroupModeSocket,
			claims:         []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket000": 2, "cpudevsocket001": 2})},
			expectedCPUSet: cpuset.New(0, 2, 4, 6),
		},
		{
			name:           "NUMAGrouped_DualSocketHT_MultiNumaRequest",
			cpuInfos:       mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			groupBy:        driverconfig.CPUGroupModeNUMANode,
			claims:         []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevnuma000": 2, "cpudevnuma001": 2})},
			expectedCPUSet: cpuset.New(0, 2, 4, 6),
		},
		{
			name:     "SocketGrouped_SingleSocketHT_SameSocketTwice_NoCPUOverlap",
			cpuInfos: mockCPUInfos_SingleSocket_4CPUS_HT,
			groupBy:  driverconfig.CPUGroupModeSocket,
			claims: []*resourceapi.ResourceClaim{
				testClaimWithResults(claimUID, []resourceapi.DeviceRequestAllocationResult{
					{
						Driver:           testDriverName,
						Pool:             testNodeName,
						Device:           "cpudevsocket000",
						Request:          "req-0",
						ShareID:          new(types.UID("share-socket-0")),
						ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{devattr.CPUResourceQualifiedName: *resource.NewQuantity(1, resource.DecimalSI)},
					},
					{
						Driver:           testDriverName,
						Pool:             testNodeName,
						Device:           "cpudevsocket000",
						Request:          "req-1",
						ShareID:          new(types.UID("share-socket-1")),
						ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{devattr.CPUResourceQualifiedName: *resource.NewQuantity(1, resource.DecimalSI)},
					},
				}),
			},
			// Two distinct CPUs must be allocated, no overlap
			expectedCPUSet: cpuset.New(0, 2),
		},
		{
			name:     "NUMAGrouped_SingleSocketHT_SameNUMATwice_NoCPUOverlap",
			cpuInfos: mockCPUInfos_SingleSocket_4CPUS_HT,
			groupBy:  driverconfig.CPUGroupModeNUMANode,
			claims: []*resourceapi.ResourceClaim{
				testClaimWithResults(claimUID, []resourceapi.DeviceRequestAllocationResult{
					{
						Driver:           testDriverName,
						Pool:             testNodeName,
						Device:           "cpudevnuma000",
						Request:          "req-0",
						ShareID:          new(types.UID("share-numa-0")),
						ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{devattr.CPUResourceQualifiedName: *resource.NewQuantity(1, resource.DecimalSI)},
					},
					{
						Driver:           testDriverName,
						Pool:             testNodeName,
						Device:           "cpudevnuma000",
						Request:          "req-1",
						ShareID:          new(types.UID("share-numa-1")),
						ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{devattr.CPUResourceQualifiedName: *resource.NewQuantity(1, resource.DecimalSI)},
					},
				}),
			},
			// Two distinct CPUs must be allocated, no overlap
			expectedCPUSet: cpuset.New(0, 2),
		},
		{
			name:     "SocketGrouped_SingleSocketHT_UnqualifiedCPUCapacity",
			cpuInfos: mockCPUInfos_SingleSocket_4CPUS_HT,
			groupBy:  driverconfig.CPUGroupModeSocket,
			claims: []*resourceapi.ResourceClaim{
				testClaimWithResults(claimUID, []resourceapi.DeviceRequestAllocationResult{
					{
						Driver:           testDriverName,
						Pool:             testNodeName,
						Device:           "cpudevsocket000",
						Request:          "req-0",
						ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{devattr.CPUResourceName: *resource.NewQuantity(2, resource.DecimalSI)},
					},
				}),
			},
			expectedCPUSet: cpuset.New(0, 2),
		},
		{
			name:               "SocketGrouped_SingleSocketHT_FullAlloc_Socket",
			cpuInfos:           mockCPUInfos_SingleSocket_4CPUS_HT,
			groupBy:            driverconfig.CPUGroupModeSocket,
			initialAllocations: map[types.UID]cpuset.CPUSet{"other-claim": cpuset.New(0, 2)},
			claims:             []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket000": 2})},
			expectedCPUSet:     cpuset.New(1, 3),
		},
		{
			name:           "SocketGrouped_SingleSocketHT_AllocAllCPU",
			cpuInfos:       mockCPUInfos_SingleSocket_4CPUS_HT,
			groupBy:        driverconfig.CPUGroupModeSocket,
			claims:         []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket000": 4})},
			expectedCPUSet: cpuset.New(0, 1, 2, 3),
		},
		{
			name:           "NUMAGrouped_DualSocketHT_AllocAllCPU_NUMA0",
			cpuInfos:       mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			groupBy:        driverconfig.CPUGroupModeNUMANode,
			claims:         []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevnuma000": 4})},
			expectedCPUSet: cpuset.New(0, 1, 4, 5),
		},
		{
			name:          "SocketGrouped_DualSocketHT_MoreThanAvailable",
			cpuInfos:      mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			groupBy:       driverconfig.CPUGroupModeSocket,
			claims:        []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket000": 5})},
			expectedError: true,
		},
		{
			name:            "SocketGrouped_DualSocketHT_CDIError",
			cpuInfos:        mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			groupBy:         driverconfig.CPUGroupModeSocket,
			claims:          []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket000": 2})},
			mockCdiAddError: fmt.Errorf("cdi error"),
			expectedError:   true,
		},
		{
			name:           "SocketGrouped_TopoSingleSocketHT_Off_Alloc2CPU",
			cpuInfos:       mockCPUInfos_SingleSocket_4CPUs_HT_Off,
			groupBy:        driverconfig.CPUGroupModeSocket,
			claims:         []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket000": 2})},
			expectedCPUSet: cpuset.New(0, 1),
		},
		{
			name:           "NUMAGrouped_TopoSingleSocketHT_Off_Alloc2CPU",
			cpuInfos:       mockCPUInfos_SingleSocket_4CPUs_HT_Off,
			groupBy:        driverconfig.CPUGroupModeNUMANode,
			claims:         []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevnuma000": 2})},
			expectedCPUSet: cpuset.New(0, 1),
		},
		{
			name:           "SocketGrouped_TopoSingleSocketHT_Off_AllocAllCPU",
			cpuInfos:       mockCPUInfos_SingleSocket_4CPUs_HT_Off,
			groupBy:        driverconfig.CPUGroupModeSocket,
			claims:         []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket000": 4})},
			expectedCPUSet: cpuset.New(0, 1, 2, 3),
		},
		{
			name:          "SocketGrouped_TopoSingleSocketHT_Off_MoreThanAvailable",
			cpuInfos:      mockCPUInfos_SingleSocket_4CPUs_HT_Off,
			groupBy:       driverconfig.CPUGroupModeSocket,
			claims:        []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket000": 5})},
			expectedError: true,
		},
		{
			name:           "MachineGrouped_MissingOpaqueError",
			cpuInfos:       mockCPUInfos_SingleSocket_4CPUS_HT,
			groupBy:        driverconfig.CPUGroupModeMachine,
			claims:         []*resourceapi.ResourceClaim{testClaim(claimUID, testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2})},
			exposeExtAttrs: true,
			expectedError:  true,
		},
		{
			name:           "MachineGrouped_DualSocketHT_OpaqueOverrideSuccess",
			cpuInfos:       mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			groupBy:        driverconfig.CPUGroupModeMachine,
			claims:         []*resourceapi.ResourceClaim{testClaimWithOpaqueConfig(claimUID, testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2}, "2-3")},
			exposeExtAttrs: true,
			expectedCPUSet: cpuset.New(2, 3),
		},
		{
			name:           "MachineGrouped_DualSocketHT_OpaqueOverrideUnavailableError",
			cpuInfos:       mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			groupBy:        driverconfig.CPUGroupModeMachine,
			reservedCPUs:   cpuset.New(0, 4),
			claims:         []*resourceapi.ResourceClaim{testClaimWithOpaqueConfig(claimUID, testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2}, "0-1")},
			exposeExtAttrs: true,
			expectedError:  true,
		},
		{
			name:           "MachineGrouped_DualSocketHT_OpaqueOverrideSizeMismatchError",
			cpuInfos:       mockCPUInfos_DualSocket_4CPUsPerSocket_HT,
			groupBy:        driverconfig.CPUGroupModeMachine,
			claims:         []*resourceapi.ResourceClaim{testClaimWithOpaqueConfig(claimUID, testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2}, "0-2")},
			exposeExtAttrs: true,
			expectedError:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			driver := baseCPUDriver(t, tc.groupBy, tc.cpuInfos, tc.initialAllocations, tc.reservedCPUs)
			mockCdiMgr := newMockCdiMgr()
			mockCdiMgr.addError = tc.mockCdiAddError
			// cdiMgr is created in Start(), which does filesystem I/O.
			// Inject a mock here because we test New()-only paths.
			driver.cdiMgr = mockCdiMgr

			// This fixture exercises preparation after initial runtime recovery.
			driver.hasSynchronized = true
			preparedClaims, err := driver.PrepareResourceClaims(context.Background(), tc.claims)
			require.NoError(t, err)

			if len(tc.claims) > 0 {
				claimUID := tc.claims[0].UID
				result := preparedClaims[claimUID]
				if tc.expectedError {
					require.Error(t, result.Err, "Expected error for test case: %s", tc.name)
					require.Empty(t, result.Devices)
				} else {
					require.NoError(t, result.Err, "Unexpected error for test case: %s", tc.name)

					// Build expected devices based on the claim request
					expectedPreparedDevices := []kubeletplugin.Device{}
					expectedRequests := sets.New[string]()
					if tc.expectedCPUSet.Size() != 0 || tc.expectedError {
						smtEnabled := driver.topology.CPUTopology.SMTEnabled
						for _, res := range tc.claims[0].Status.Allocation.Devices.Results {
							var allocatedCPUs int64
							if q, ok := devattr.LookupConsumedCapacity(res.ConsumedCapacity, testDriverName); ok {
								allocatedCPUs = q.Value()
							}
							reqName := resourceclaim.BaseRequestRef(res.Request)
							expectedRequests.Insert(reqName)
							cdiQualifiedName := cdiparser.QualifiedName(cdiVendor, cdiClass, getCDIDeviceName(store.ClaimRequest{ClaimUID: claimUID, Request: reqName}))
							expectedPreparedDevices = append(expectedPreparedDevices, kubeletplugin.Device{
								PoolName:     res.Pool,
								DeviceName:   res.Device,
								ShareID:      res.ShareID,
								CDIDeviceIDs: []string{cdiQualifiedName},
								Requests:     []string{res.Request},
								Metadata:     expectedGroupMetadata(tc.groupBy, tc.cpuInfos, tc.reservedCPUs, res.Device, smtEnabled, allocatedCPUs, tc.exposeExtAttrs),
							})
						}
					}
					if diff := cmp.Diff(expectedPreparedDevices, result.Devices,
						cmpopts.SortSlices(lessPreparedDevice)); diff != "" {
						t.Fatalf("prepared devices differ (-want +got):\n%s", diff)
					}

					if tc.expectedCPUSet.Size() > 0 {
						require.Len(t, mockCdiMgr.specs, 1, "Expected 1 CDI spec to be created")
						specDevices := mockCdiMgr.specs[getCDISpecKey(claimUID)]
						require.Len(t, specDevices, expectedRequests.Len(), "Expected one CDI device per request")

						storedRequests, ok := driver.allocationState.GetResourceClaimRequests(claimUID)
						require.True(t, ok)
						require.Len(t, storedRequests, expectedRequests.Len())

						actualCPUSet := cpuset.New()
						for req := range expectedRequests {
							envVar, ok := specDevices[getCDIDeviceName(store.ClaimRequest{ClaimUID: claimUID, Request: req})]
							require.True(t, ok, "missing CDI device for request %q", req)
							parts := strings.SplitN(envVar, "=", 2)
							require.Len(t, parts, 2, "CDI env var format error")
							reqCPUs, err := cpuset.Parse(parts[1])
							require.NoError(t, err, "Failed to parse actual CPUSet from env var")
							require.Equal(t, fmt.Sprintf("%s_%s_%s=%s", cdiEnvVarPrefix, claimUID, req, reqCPUs), envVar)
							require.True(t, storedRequests[req].Equals(reqCPUs), "stored CPUs for request %q: got %s, want %s", req, storedRequests[req], reqCPUs)
							require.True(t, actualCPUSet.Intersection(reqCPUs).IsEmpty(), "overlapping CPUs across requests")
							actualCPUSet = actualCPUSet.Union(reqCPUs)
						}
						require.True(t, actualCPUSet.Equals(tc.expectedCPUSet), "Expected CPUSet %s, but got %s for test case %s", tc.expectedCPUSet.String(), actualCPUSet.String(), tc.name)
					} else {
						require.Empty(t, mockCdiMgr.specs, "Expected 0 CDI specs to be created")
					}
				}
			} else {
				require.Len(t, preparedClaims, 0)
				require.Len(t, mockCdiMgr.specs, 0)
			}
		})
	}
}

// lessPreparedDevice provides a stable ordering for better output comparison.
// The kubelet does not require a particular order.
func lessPreparedDevice(a, b kubeletplugin.Device) bool {
	if a.PoolName != b.PoolName {
		return a.PoolName < b.PoolName
	}
	if a.DeviceName != b.DeviceName {
		return a.DeviceName < b.DeviceName
	}
	aReqs := strings.Join(a.Requests, "\x00")
	bReqs := strings.Join(b.Requests, "\x00")
	if aReqs != bReqs {
		return aReqs < bReqs
	}
	var aShare, bShare types.UID
	if a.ShareID != nil {
		aShare = *a.ShareID
	}
	if b.ShareID != nil {
		bShare = *b.ShareID
	}
	return aShare < bShare
}

func TestPrepareResourceClaimsGroupedModeRejectsInvalidCPUCapacity(t *testing.T) {
	testCases := []struct {
		name            string
		groupBy         driverconfig.CPUGroupMode
		device          string
		capacity        string
		includeCapacity bool
		expectedError   string
	}{
		{name: "fractional below one", groupBy: driverconfig.CPUGroupModeSocket, device: "cpudevsocket000", capacity: "500m", includeCapacity: true, expectedError: "must be a whole number"},
		{name: "fractional above one", groupBy: driverconfig.CPUGroupModeSocket, device: "cpudevsocket000", capacity: "1500m", includeCapacity: true, expectedError: "must be a whole number"},
		{name: "zero", groupBy: driverconfig.CPUGroupModeSocket, device: "cpudevsocket000", capacity: "0", includeCapacity: true, expectedError: "must be positive"},
		{name: "negative", groupBy: driverconfig.CPUGroupModeSocket, device: "cpudevsocket000", capacity: "-1", includeCapacity: true, expectedError: "must be positive"},
		{name: "missing in socket grouping", groupBy: driverconfig.CPUGroupModeSocket, device: "cpudevsocket000", expectedError: fmt.Sprintf("CPU capacity %q for device %q is missing", devattr.CPUResourceQualifiedName, "cpudevsocket000")},
		{name: "missing in NUMA node grouping", groupBy: driverconfig.CPUGroupModeNUMANode, device: "cpudevnuma000", expectedError: fmt.Sprintf("CPU capacity %q for device %q is missing", devattr.CPUResourceQualifiedName, "cpudevnuma000")},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			prov := Providers{
				CPUInfo: &cpuinfo.MockCPUInfoProvider{CPUInfos: mockCPUInfos_SingleSocket_4CPUS_HT},
				SysFS:   testSysFS(mockCPUInfos_SingleSocket_4CPUS_HT),
			}
			conf := Config{
				CheckpointDir:    t.TempDir(),
				DriverName:       testDriverName,
				NodeName:         testNodeName,
				CPUDeviceMode:    driverconfig.CPUDeviceModeGrouped,
				CPUDeviceGroupBy: tc.groupBy,
			}
			driver, err := New(testr.New(t), prov, &conf)
			require.NoError(t, err)
			mockCdiMgr := newMockCdiMgr()
			driver.cdiMgr = mockCdiMgr

			claimUID := types.UID("claim-invalid-capacity")
			allocationResult := resourceapi.DeviceRequestAllocationResult{
				Driver:  testDriverName,
				Pool:    testNodeName,
				Device:  tc.device,
				Request: string(claimUID),
			}
			if tc.includeCapacity {
				allocationResult.ConsumedCapacity = map[resourceapi.QualifiedName]resource.Quantity{
					devattr.CPUResourceQualifiedName: resource.MustParse(tc.capacity),
				}
			}
			claim := testClaimWithResults(claimUID, []resourceapi.DeviceRequestAllocationResult{allocationResult})

			// This fixture exercises preparation after initial runtime recovery.
			driver.hasSynchronized = true
			preparedClaims, err := driver.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{claim})
			require.NoError(t, err)
			result := preparedClaims[claimUID]
			require.ErrorContains(t, result.Err, tc.expectedError)
			require.Empty(t, result.Devices)
			require.Empty(t, mockCdiMgr.specs)

			_, allocated := driver.allocationState.GetResourceClaimAllocation(claimUID)
			require.False(t, allocated)
			require.True(t, cpuset.New(0, 1, 2, 3).Equals(driver.allocationState.GetSharedCPUs()))
		})
	}
}

func TestPrepareResourceClaimsGroupedModeIgnoresAllocationsFromOtherDrivers(t *testing.T) {
	prov := Providers{
		CPUInfo: &cpuinfo.MockCPUInfoProvider{CPUInfos: mockCPUInfos_SingleSocket_4CPUS_HT},
		SysFS:   testSysFS(mockCPUInfos_SingleSocket_4CPUS_HT),
	}
	conf := Config{
		CheckpointDir:    t.TempDir(),
		DriverName:       testDriverName,
		NodeName:         testNodeName,
		CPUDeviceMode:    driverconfig.CPUDeviceModeGrouped,
		CPUDeviceGroupBy: driverconfig.CPUGroupModeSocket,
	}
	driver, err := New(testr.New(t), prov, &conf)
	require.NoError(t, err)
	mockCdiMgr := newMockCdiMgr()
	driver.cdiMgr = mockCdiMgr

	claimUID := types.UID("claim-other-driver")
	claim := testClaimWithResults(claimUID, []resourceapi.DeviceRequestAllocationResult{
		{
			Driver:  "other-driver",
			Pool:    testNodeName,
			Device:  "other-device",
			Request: string(claimUID),
		},
	})

	// This fixture exercises preparation after initial runtime recovery.
	driver.hasSynchronized = true
	preparedClaims, err := driver.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{claim})
	require.NoError(t, err)
	result := preparedClaims[claimUID]
	require.NoError(t, result.Err)
	require.Empty(t, result.Devices)
	require.Empty(t, mockCdiMgr.specs)

	_, allocated := driver.allocationState.GetResourceClaimAllocation(claimUID)
	require.False(t, allocated)
	require.True(t, cpuset.New(0, 1, 2, 3).Equals(driver.allocationState.GetSharedCPUs()))
}

func TestPrepareResourceClaimsRepeatedCalls(t *testing.T) {
	claimUID := types.UID("claim-1")

	deviceResults := func(devices ...string) []resourceapi.DeviceRequestAllocationResult {
		results := make([]resourceapi.DeviceRequestAllocationResult, len(devices))
		for i, d := range devices {
			results[i] = resourceapi.DeviceRequestAllocationResult{Driver: testDriverName, Pool: testNodeName, Device: d}
		}
		return results
	}

	testCases := []struct {
		name            string
		preReserved     map[string]cpuset.CPUSet
		firstResults    []resourceapi.DeviceRequestAllocationResult
		secondResults   []resourceapi.DeviceRequestAllocationResult
		expectedCPUSet  cpuset.CPUSet
		expectedShared  cpuset.CPUSet
		expectedCDISpec map[string]string
		expectError     bool
	}{
		{
			name:           "individual mode - same devices repeated",
			firstResults:   deviceResults("cpudev000", "cpudev002"),
			secondResults:  deviceResults("cpudev000", "cpudev002"),
			expectedCPUSet: cpuset.New(0, 1),
			expectedShared: cpuset.New(2, 3),
			expectedCDISpec: map[string]string{
				"claim-claim-1": "DRA_CPUSET_claim-1=0-1",
			},
			expectError: false,
		},
		{
			name:           "individual mode - different devices repeated",
			firstResults:   deviceResults("cpudev000", "cpudev002"),
			secondResults:  deviceResults("cpudev001", "cpudev003"),
			expectedCPUSet: cpuset.New(0, 1),
			expectedShared: cpuset.New(2, 3),
			expectError:    true,
		},
		{
			name: "individual mode - multi-request same split repeated",
			firstResults: []resourceapi.DeviceRequestAllocationResult{
				{Driver: testDriverName, Pool: testNodeName, Device: "cpudev000", Request: "req-a"},
				{Driver: testDriverName, Pool: testNodeName, Device: "cpudev002", Request: "req-b"},
			},
			secondResults: []resourceapi.DeviceRequestAllocationResult{
				{Driver: testDriverName, Pool: testNodeName, Device: "cpudev000", Request: "req-a"},
				{Driver: testDriverName, Pool: testNodeName, Device: "cpudev002", Request: "req-b"},
			},
			expectedCPUSet: cpuset.New(0, 1),
			expectedShared: cpuset.New(2, 3),
			expectedCDISpec: map[string]string{
				"claim-claim-1_req-a": "DRA_CPUSET_claim-1_req-a=0",
				"claim-claim-1_req-b": "DRA_CPUSET_claim-1_req-b=1",
			},
		},
		{
			name:        "individual mode - legacy whole-claim reused on re-prepare",
			preReserved: fullClaimRequest(cpuset.New(0, 1)),
			secondResults: []resourceapi.DeviceRequestAllocationResult{
				{Driver: testDriverName, Pool: testNodeName, Device: "cpudev000", Request: "req-a"},
				{Driver: testDriverName, Pool: testNodeName, Device: "cpudev002", Request: "req-b"},
			},
			expectedCPUSet: cpuset.New(0, 1),
			expectedShared: cpuset.New(2, 3),
			expectedCDISpec: map[string]string{
				"claim-claim-1": "DRA_CPUSET_claim-1=0-1",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCdiMgr := newMockCdiMgr()
			prov := Providers{
				CPUInfo: &cpuinfo.MockCPUInfoProvider{
					CPUInfos: mockCPUInfos_SingleSocket_4CPUS_HT,
				},
				SysFS: testSysFS(mockCPUInfos_DualSocket_4CPUsPerSocket_HT),
			}
			conf := Config{
				CheckpointDir: t.TempDir(),
				DriverName:    testDriverName,
				NodeName:      testNodeName,
			}
			driver, err := New(testr.New(t), prov, &conf)
			require.NoError(t, err)
			driver.cdiMgr = mockCdiMgr

			makeClaim := func(results []resourceapi.DeviceRequestAllocationResult) []*resourceapi.ResourceClaim {
				return []*resourceapi.ResourceClaim{
					{
						ObjectMeta: metav1.ObjectMeta{UID: claimUID},
						Status: resourceapi.ResourceClaimStatus{
							Allocation: &resourceapi.AllocationResult{
								Devices: resourceapi.DeviceAllocationResult{Results: results},
							},
						},
					},
				}
			}

			// This fixture exercises preparation after initial runtime recovery.
			driver.hasSynchronized = true
			if tc.preReserved != nil {
				require.NoError(t, driver.allocationState.Reserve(testr.New(t), noop, store.ClaimIdentifier{UID: claimUID}, tc.preReserved, false))
			} else {
				firstResults, err := driver.PrepareResourceClaims(context.Background(), makeClaim(tc.firstResults))
				require.NoError(t, err)
				firstClaimResult, ok := firstResults[claimUID]
				require.True(t, ok)
				require.NoError(t, firstClaimResult.Err)
			}

			prepareResults, err := driver.PrepareResourceClaims(context.Background(), makeClaim(tc.secondResults))
			require.NoError(t, err)

			claimResult, ok := prepareResults[claimUID]
			require.True(t, ok)

			if tc.expectError {
				require.Error(t, claimResult.Err)
			} else {
				require.NoError(t, claimResult.Err)

				gotCPUs, ok := driver.allocationState.GetResourceClaimAllocation(claimUID)
				require.True(t, ok)
				require.True(t, tc.expectedCPUSet.Equals(gotCPUs), "claim cpus: got %s, want %s", gotCPUs, tc.expectedCPUSet)
				require.True(t, tc.expectedShared.Equals(driver.allocationState.GetSharedCPUs()), "shared cpus: got %s, want %s", driver.allocationState.GetSharedCPUs(), tc.expectedShared)
				require.Equal(t, tc.expectedCDISpec, mockCdiMgr.specs[getCDISpecKey(claimUID)])
			}
		})
	}
}

func TestPrepareGroupedResourceClaimsRepeatedCalls(t *testing.T) {
	logger := testr.New(t)
	claimUID := types.UID("claim-1")

	// tests should not access private data. Using fake/mocks, passing them to the driver
	// and asserting on the fake/mock state accessed directly from test code (not through
	// the driver private data) is bending the rules and a practical choice.

	makeSocketDriver := func(logger logr.Logger) (*CPUDriver, *store.AllocationState, *mockCdiMgr) {
		cdiMgr := newMockCdiMgr()
		mockProvider := &cpuinfo.MockCPUInfoProvider{CPUInfos: mockCPUInfos_DualSocket_4CPUsPerSocket_HT}
		topo, _ := mockProvider.GetCPUTopology(logger)
		cpuStore := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName})
		return &CPUDriver{
			driverName:       testDriverName,
			cpuDeviceMode:    driverconfig.CPUDeviceModeGrouped,
			cpuDeviceGroupBy: driverconfig.CPUGroupModeSocket,
			topology: deviceTopology{
				Inventory: devattr.Inventory{
					CPUTopology: topo,
				},
				Mapping: devattr.Mapping{
					NameToSocketID:   map[string]int{"cpudevsocket0": 0, "cpudevsocket1": 1},
					NameToNUMANodeID: map[string]int{},
				},
			},
			allocationState: cpuStore,
			checkpointMgr:   noop,
			cpuAllocator:    cpuallocator.NewCPUManager(testDriverName, cpuinfo.DisambiguateTopology(logger, topo)),
			cdiMgr:          cdiMgr,
			podState:        store.NewPodState(),
			metrics:         cpumetrics.Noop(),
		}, cpuStore, cdiMgr
	}
	makeNUMADriver := func(logger logr.Logger) (*CPUDriver, *store.AllocationState, *mockCdiMgr) {
		cdiMgr := newMockCdiMgr()
		mockProvider := &cpuinfo.MockCPUInfoProvider{CPUInfos: mockCPUInfos_DualSocket_4CPUsPerSocket_HT}
		topo, _ := mockProvider.GetCPUTopology(logger)
		cpuStore := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName})
		return &CPUDriver{
			driverName:       testDriverName,
			cpuDeviceMode:    driverconfig.CPUDeviceModeGrouped,
			cpuDeviceGroupBy: driverconfig.CPUGroupModeNUMANode,
			topology: deviceTopology{
				Inventory: devattr.Inventory{
					CPUTopology: topo,
				},
				Mapping: devattr.Mapping{
					NameToSocketID:   map[string]int{},
					NameToNUMANodeID: map[string]int{"cpudevnuma0": 0, "cpudevnuma1": 1},
				},
			},
			allocationState: cpuStore,
			checkpointMgr:   noop,
			cpuAllocator:    cpuallocator.NewCPUManager(testDriverName, cpuinfo.DisambiguateTopology(logger, topo)),
			cdiMgr:          cdiMgr,
			podState:        store.NewPodState(),
			metrics:         cpumetrics.Noop(),
		}, cpuStore, cdiMgr
	}

	testCases := []struct {
		name           string
		makeDriver     func(logr.Logger) (*CPUDriver, *store.AllocationState, *mockCdiMgr)
		firstClaim     *resourceapi.ResourceClaim
		secondClaim    *resourceapi.ResourceClaim
		expectedCPUSet cpuset.CPUSet
		expectedShared cpuset.CPUSet
	}{
		{
			name:           "same socket repeated",
			makeDriver:     makeSocketDriver,
			firstClaim:     testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket0": 2}),
			secondClaim:    testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket0": 2}),
			expectedCPUSet: cpuset.New(0, 4),
			expectedShared: cpuset.New(1, 2, 3, 5, 6, 7),
		},
		{
			name:           "different socket repeated",
			makeDriver:     makeSocketDriver,
			firstClaim:     testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket0": 2}),
			secondClaim:    testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevsocket1": 2}),
			expectedCPUSet: cpuset.New(0, 4),
			expectedShared: cpuset.New(1, 2, 3, 5, 6, 7),
		},
		{
			name:           "same NUMA node repeated",
			makeDriver:     makeNUMADriver,
			firstClaim:     testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevnuma0": 2}),
			secondClaim:    testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevnuma0": 2}),
			expectedCPUSet: cpuset.New(0, 4),
			expectedShared: cpuset.New(1, 2, 3, 5, 6, 7),
		},
		{
			name:           "different NUMA node repeated",
			makeDriver:     makeNUMADriver,
			firstClaim:     testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevnuma0": 2}),
			secondClaim:    testClaim(claimUID, testDriverName, testNodeName, map[string]int64{"cpudevnuma1": 2}),
			expectedCPUSet: cpuset.New(0, 4),
			expectedShared: cpuset.New(1, 2, 3, 5, 6, 7),
		},
		{
			name:       "multi-request claim repeated",
			makeDriver: makeSocketDriver,
			firstClaim: testClaimWithResults(claimUID, []resourceapi.DeviceRequestAllocationResult{
				{Driver: testDriverName, Pool: testNodeName, Device: "cpudevsocket0", Request: "req-0", ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{devattr.CPUResourceQualifiedName: *resource.NewQuantity(1, resource.DecimalSI)}},
				{Driver: testDriverName, Pool: testNodeName, Device: "cpudevsocket0", Request: "req-1", ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{devattr.CPUResourceQualifiedName: *resource.NewQuantity(1, resource.DecimalSI)}},
			}),
			secondClaim: testClaimWithResults(claimUID, []resourceapi.DeviceRequestAllocationResult{
				{Driver: testDriverName, Pool: testNodeName, Device: "cpudevsocket0", Request: "req-0", ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{devattr.CPUResourceQualifiedName: *resource.NewQuantity(1, resource.DecimalSI)}},
				{Driver: testDriverName, Pool: testNodeName, Device: "cpudevsocket0", Request: "req-1", ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{devattr.CPUResourceQualifiedName: *resource.NewQuantity(1, resource.DecimalSI)}},
			}),
			expectedCPUSet: cpuset.New(0, 4),
			expectedShared: cpuset.New(1, 2, 3, 5, 6, 7),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			driver, cpuStore, cdiMgr := tc.makeDriver(logger)

			// This fixture exercises preparation after initial runtime recovery.
			driver.hasSynchronized = true
			_, err := driver.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{tc.firstClaim})
			require.NoError(t, err)

			gotCPUsAfterFirst, ok := cpuStore.GetResourceClaimAllocation(claimUID)
			require.True(t, ok)
			require.True(t, tc.expectedCPUSet.Equals(gotCPUsAfterFirst), "claim cpus after first prepare: got %s, want %s", gotCPUsAfterFirst, tc.expectedCPUSet)
			require.True(t, tc.expectedShared.Equals(cpuStore.GetSharedCPUs()), "shared cpus after first prepare: got %s, want %s", cpuStore.GetSharedCPUs(), tc.expectedShared)
			gotRequestsAfterFirst, ok := cpuStore.GetResourceClaimRequests(claimUID)
			require.True(t, ok)

			prepareResults, err := driver.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{tc.secondClaim})
			require.NoError(t, err)
			require.NoError(t, prepareResults[claimUID].Err)

			gotCPUs, ok := cpuStore.GetResourceClaimAllocation(claimUID)
			require.True(t, ok)
			require.True(t, gotCPUsAfterFirst.Equals(gotCPUs), "claim cpus must be unchanged after second prepare: got %s, want %s", gotCPUs, gotCPUsAfterFirst)
			require.True(t, tc.expectedShared.Equals(cpuStore.GetSharedCPUs()), "shared cpus must be unchanged after second prepare: got %s, want %s", cpuStore.GetSharedCPUs(), tc.expectedShared)

			gotRequests, ok := cpuStore.GetResourceClaimRequests(claimUID)
			require.True(t, ok)
			require.Equal(t, gotRequestsAfterFirst, gotRequests)

			specDevices := cdiMgr.specs[getCDISpecKey(claimUID)]
			require.Len(t, specDevices, len(gotRequests))
			for req, reqCPUs := range gotRequests {
				require.Equal(t, fmt.Sprintf("%s_%s_%s=%s", cdiEnvVarPrefix, claimUID, req, reqCPUs), specDevices[getCDIDeviceName(store.ClaimRequest{ClaimUID: claimUID, Request: req})])
			}
		})
	}
}

func TestUnprepareResourceClaims(t *testing.T) {
	claimUID := types.UID("test-claim-uid")

	testCases := []struct {
		name               string
		claims             []kubeletplugin.NamespacedObject
		cdiRemoveError     error
		expectUnprepareErr bool
		expectedResults    int
	}{
		{
			name:            "success",
			claims:          []kubeletplugin.NamespacedObject{{UID: claimUID}},
			expectedResults: 1,
		},
		{
			name:            "no claims",
			claims:          []kubeletplugin.NamespacedObject{},
			expectedResults: 0,
		},
		{
			name:               "unprepare error - cdi remove fails",
			claims:             []kubeletplugin.NamespacedObject{{UID: claimUID}},
			cdiRemoveError:     fmt.Errorf("cdi remove error"),
			expectUnprepareErr: true,
			expectedResults:    1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			prov := Providers{
				CPUInfo: &cpuinfo.MockCPUInfoProvider{
					CPUInfos: mockCPUInfos_SingleSocket_4CPUS_HT,
				},
				SysFS: testSysFS(mockCPUInfos_SingleSocket_4CPUS_HT),
			}
			conf := Config{
				CheckpointDir: t.TempDir(),
				DriverName:    testDriverName,
				NodeName:      testNodeName,
			}
			cp, err := New(testr.New(t), prov, &conf)
			require.NoError(t, err)
			mockCdiMgr := newMockCdiMgr()
			mockCdiMgr.removeError = tc.cdiRemoveError
			// cdiMgr is created in Start(), which does filesystem I/O.
			// Inject a mock here because we test New()-only paths.
			cp.cdiMgr = mockCdiMgr

			unpreparedClaims, err := cp.UnprepareResourceClaims(context.Background(), tc.claims)
			require.NoError(t, err)
			require.Len(t, unpreparedClaims, tc.expectedResults)

			if tc.expectedResults > 0 {
				if tc.expectUnprepareErr {
					require.Error(t, unpreparedClaims[claimUID])
				} else {
					require.NoError(t, unpreparedClaims[claimUID])
				}
			}
		})
	}
}

func TestUnprepareResourceClaimsKeepsAllocationWhenCDIRemoveFails(t *testing.T) {
	logger := testr.New(t)
	claimUID := types.UID("claim-cdi-remove-fails")
	allocatedCPUs := cpuset.New(0, 2)

	cp, mockCdiMgr := newDriverWithAllocatedClaim(t, logger, claimUID, allocatedCPUs)
	mockCdiMgr.removeError = fmt.Errorf("cdi remove error")

	unpreparedClaims, err := cp.UnprepareResourceClaims(context.Background(), []kubeletplugin.NamespacedObject{{UID: claimUID}})
	require.NoError(t, err)
	require.Error(t, unpreparedClaims[claimUID])

	gotCPUs, ok := cp.allocationState.GetResourceClaimAllocation(claimUID)
	require.True(t, ok)
	require.True(t, allocatedCPUs.Equals(gotCPUs), "claim cpus: got %s, want %s", gotCPUs, allocatedCPUs)
	require.True(t, cpuset.New(1, 3).Equals(cp.allocationState.GetSharedCPUs()), "shared cpus: got %s", cp.allocationState.GetSharedCPUs())
	require.True(t, cp.allocationState.IsOwner("pod", "container", store.ClaimRequest{ClaimUID: claimUID}))
	require.Contains(t, mockCdiMgr.specs, getCDISpecKey(claimUID))
}

func TestUnprepareResourceClaimsRemovesAllocationAfterCDIRemoveSucceeds(t *testing.T) {
	logger := testr.New(t)
	claimUID := types.UID("claim-cdi-remove-succeeds")
	allocatedCPUs := cpuset.New(0, 2)

	cp, mockCdiMgr := newDriverWithAllocatedClaim(t, logger, claimUID, allocatedCPUs)

	unpreparedClaims, err := cp.UnprepareResourceClaims(context.Background(), []kubeletplugin.NamespacedObject{{UID: claimUID}})
	require.NoError(t, err)
	require.NoError(t, unpreparedClaims[claimUID])

	_, ok := cp.allocationState.GetResourceClaimAllocation(claimUID)
	require.False(t, ok)
	require.True(t, cpuset.New(0, 1, 2, 3).Equals(cp.allocationState.GetSharedCPUs()), "shared cpus: got %s", cp.allocationState.GetSharedCPUs())
	require.False(t, cp.allocationState.IsOwner("pod", "container", store.ClaimRequest{ClaimUID: claimUID}))
	require.NotContains(t, mockCdiMgr.specs, getCDISpecKey(claimUID))
}

func newDriverWithAllocatedClaim(t *testing.T, logger logr.Logger, claimUID types.UID, allocatedCPUs cpuset.CPUSet) (*CPUDriver, *mockCdiMgr) {
	t.Helper()

	mockCdiMgr := newMockCdiMgrWithAllocations(map[types.UID]cpuset.CPUSet{claimUID: allocatedCPUs})
	mockProvider := &cpuinfo.MockCPUInfoProvider{CPUInfos: mockCPUInfos_SingleSocket_4CPUS_HT}
	topo, err := mockProvider.GetCPUTopology(logger)
	require.NoError(t, err)
	allocationState := store.NewAllocationState(topo, store.AllocationStateConfig{NodeName: testNodeName})
	require.NoError(t, allocationState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(allocatedCPUs), false))
	_, err = allocationState.Bind(logger, noop, "pod", "container", map[store.ClaimRequest]cpuset.CPUSet{{ClaimUID: claimUID}: allocatedCPUs})
	require.NoError(t, err)

	return &CPUDriver{
		cdiMgr:          mockCdiMgr,
		allocationState: allocationState,
		checkpointMgr:   noop,
		podState:        store.NewPodState(),
		metrics:         cpumetrics.Noop(),
	}, mockCdiMgr
}

func testClaimWithResults(claimUID types.UID, results []resourceapi.DeviceRequestAllocationResult) *resourceapi.ResourceClaim {
	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: claimUID, Name: string(claimUID)},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: results,
				},
			},
		},
	}
}

func TestPrepareGroupedResourceClaimMachineModeRejectsMultiDeviceRequests(t *testing.T) {
	testCases := []struct {
		name          string
		request       resourceapi.DeviceRequest
		result        resourceapi.DeviceRequestAllocationResult
		expectedError string
	}{
		{
			name:          "exact request handled by this driver",
			expectedError: "supports exact device request up to 1",
			request: resourceapi.DeviceRequest{
				Name:    "cpu-request",
				Exactly: &resourceapi.ExactDeviceRequest{Count: 2},
			},
			result: resourceapi.DeviceRequestAllocationResult{Driver: testDriverName, Request: "cpu-request"},
		},
		{
			name:          "first available subrequest handled by this driver",
			expectedError: "supports first available device request up to 1",
			request: resourceapi.DeviceRequest{
				Name:           "cpu-request",
				FirstAvailable: []resourceapi.DeviceSubRequest{{Name: "cpu", Count: 2}},
			},
			result: resourceapi.DeviceRequestAllocationResult{Driver: testDriverName, Request: "cpu-request/cpu"},
		},
		{
			name: "exact request handled by another driver",
			request: resourceapi.DeviceRequest{
				Name:    "other-request",
				Exactly: &resourceapi.ExactDeviceRequest{Count: 2},
			},
			result: resourceapi.DeviceRequestAllocationResult{Driver: "other-driver", Request: "other-request"},
		},
		{
			name: "first available subrequest handled by another driver",
			request: resourceapi.DeviceRequest{
				Name:           "other-request",
				FirstAvailable: []resourceapi.DeviceSubRequest{{Name: "other", Count: 2}},
			},
			result: resourceapi.DeviceRequestAllocationResult{Driver: "other-driver", Request: "other-request/other"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			claimUID := types.UID("claim-1")
			driver := createCPUDriverExternalAllocForTest(
				t,
				driverconfig.CPUGroupModeMachine,
				mockCPUInfos_SingleSocket_4CPUS_HT,
				nil,
				cpuset.New(),
				newMockCdiMgr(),
			)
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{UID: claimUID, Name: string(claimUID)},
				Spec: resourceapi.ResourceClaimSpec{
					Devices: resourceapi.DeviceClaim{Requests: []resourceapi.DeviceRequest{tc.request}},
				},
				Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{
					Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{tc.result}},
				}},
			}

			// This fixture exercises preparation after initial runtime recovery.
			driver.hasSynchronized = true
			preparedClaims, err := driver.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{claim})
			require.NoError(t, err)
			result, ok := preparedClaims[claimUID]
			require.True(t, ok)
			if tc.expectedError != "" {
				require.ErrorContains(t, result.Err, tc.expectedError)
			} else {
				require.NoError(t, result.Err)
			}
			require.Empty(t, result.Devices)
		})
	}
}

func testClaim(claimUID types.UID, driverName, poolName string, consumedCapacity map[string]int64) *resourceapi.ResourceClaim {
	results := []resourceapi.DeviceRequestAllocationResult{}
	for device, quantity := range consumedCapacity {
		results = append(results, resourceapi.DeviceRequestAllocationResult{
			Driver:           driverName,
			Pool:             poolName,
			Device:           device,
			Request:          string(claimUID),
			ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{devattr.CPUResourceQualifiedName: *resource.NewQuantity(quantity, resource.DecimalSI)},
		})
	}
	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: claimUID, Name: string(claimUID)},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: results,
				},
			},
		},
	}
}

func testClaimWithOpaqueConfig(claimUID types.UID, driverName, poolName string, consumedCapacity map[string]int64, cpusetVal string) *resourceapi.ResourceClaim {
	claim := testClaim(claimUID, driverName, poolName, consumedCapacity)
	claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{
		{
			Source:   resourceapi.AllocationConfigSourceClaim,
			Requests: []string{string(claimUID)},
			DeviceConfiguration: resourceapi.DeviceConfiguration{
				Opaque: &resourceapi.OpaqueDeviceConfiguration{
					Driver: driverName,
					Parameters: runtime.RawExtension{
						Raw: []byte(fmt.Sprintf(`{"apiVersion": "v1alpha1", "cpuConfig": {"cpuset": "%s"}}`, cpusetVal)),
					},
				},
			},
		},
	}
	return claim
}

func TestOpaqueConfigAllocation(t *testing.T) {
	// A mock CPU topology: 2 sockets, 2 cores per socket, 2 threads per core = 8 CPUs
	cpuInfos := mockCPUInfos_DualSocket_4CPUsPerSocket_HT
	reservedCPUs := cpuset.New()

	testCases := []struct {
		name                string
		claims              []*resourceapi.ResourceClaim
		expectedErrors      map[string]string
		expectedAllocations map[string]cpuset.CPUSet
		reservedCPUs        cpuset.CPUSet
		initialAllocations  map[types.UID]cpuset.CPUSet
	}{
		{
			name: "Multiple CPU DRA claims - no conflicts",
			claims: []*resourceapi.ResourceClaim{
				testClaimWithOpaqueConfig("claim-1", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2}, "0,4"),
				testClaimWithOpaqueConfig("claim-2", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2}, "1,5"),
			},
			expectedAllocations: map[string]cpuset.CPUSet{
				"claim-1": cpuset.New(0, 4),
				"claim-2": cpuset.New(1, 5),
			},
		},
		{
			name: "Multiple CPU DRA claims with overlapping cores conflict",
			claims: []*resourceapi.ResourceClaim{
				testClaimWithOpaqueConfig("claim-1", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2}, "0,4"),
				testClaimWithOpaqueConfig("claim-2", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2}, "4,5"),
			},
			expectedErrors: map[string]string{
				"claim-2": "conflict with already allocated claims",
			},
			expectedAllocations: map[string]cpuset.CPUSet{
				"claim-1": cpuset.New(0, 4),
			},
		},
		{
			name: "CPU allocation with other device claim configurations inside the same slice",
			claims: []*resourceapi.ResourceClaim{
				func() *resourceapi.ResourceClaim {
					claim := testClaim("claim-1", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2})
					claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{
						{
							Source: resourceapi.AllocationConfigSourceClaim,
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver: "dra.gpu",
									Parameters: runtime.RawExtension{
										Raw: []byte(`"gpuId": "gpu-0"}`),
									},
								},
							},
						},
						{
							Source:   resourceapi.AllocationConfigSourceClaim,
							Requests: []string{"claim-1"},
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver: testDriverName,
									Parameters: runtime.RawExtension{
										Raw: []byte(`{"apiVersion": "v1alpha1", "cpuConfig": {"cpuset": "2,6"}}`),
									},
								},
							},
						},
					}
					return claim
				}(),
			},
			expectedAllocations: map[string]cpuset.CPUSet{
				"claim-1": cpuset.New(2, 6),
			},
		},
		{
			name: "CPU allocation with incorrect fields in raw data",
			claims: []*resourceapi.ResourceClaim{
				func() *resourceapi.ResourceClaim {
					claim := testClaim("claim-1", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2})
					claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{
						{
							Source:   resourceapi.AllocationConfigSourceClaim,
							Requests: []string{"claim-1"},
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver: testDriverName,
									Parameters: runtime.RawExtension{
										Raw: []byte(`{"apiVersion": "v1beta1", "cpuConfig": {"cpuset": "0,4"}}`),
									},
								},
							},
						},
					}
					return claim
				}(),
			},
			expectedErrors: map[string]string{
				"claim-1": "unsupported opaque config apiVersion",
			},
		},
		{
			name: "Incorrect source",
			claims: []*resourceapi.ResourceClaim{
				func() *resourceapi.ResourceClaim {
					claim := testClaim("claim-1", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2})
					claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{
						{
							Source:   resourceapi.AllocationConfigSourceClass,
							Requests: []string{"claim-1"},
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver: testDriverName,
									Parameters: runtime.RawExtension{
										Raw: []byte(`{"apiVersion": "v1alpha1", "cpuConfig": {"cpuset": "2,6"}}`),
									},
								},
							},
						},
					}
					return claim
				}(),
			},
			expectedErrors: map[string]string{
				"claim-1": "opaque config: configuration from DeviceClass is not supported by this driver, custom cpusets must be defined per ResourceClaim request",
			},
		},
		{
			name: "CPU config block with non-matching request name is ignored",
			claims: []*resourceapi.ResourceClaim{
				func() *resourceapi.ResourceClaim {
					claim := testClaim("claim-1", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2})
					claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{
						{
							Source:   resourceapi.AllocationConfigSourceClaim,
							Requests: []string{"different-request-name"},
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver: testDriverName,
									Parameters: runtime.RawExtension{
										Raw: []byte(`{"apiVersion": "v1alpha1", "cpuConfig": {"cpuset": "2,6"}}`),
									},
								},
							},
						},
					}
					return claim
				}(),
			},
			expectedErrors: map[string]string{
				"claim-1": "is targeted by 0 configurations, must be targeted by exactly 1",
			},
		},
		{
			name: "CPU config block with empty requests list applies to all requests",
			claims: []*resourceapi.ResourceClaim{
				func() *resourceapi.ResourceClaim {
					claim := testClaim("claim-1", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2})
					claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{
						{
							Source:   resourceapi.AllocationConfigSourceClaim,
							Requests: []string{},
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver: testDriverName,
									Parameters: runtime.RawExtension{
										Raw: []byte(`{"apiVersion": "v1alpha1", "cpuConfig": {"cpuset": "2,6"}}`),
									},
								},
							},
						},
					}
					return claim
				}(),
			},
			expectedAllocations: map[string]cpuset.CPUSet{
				"claim-1": cpuset.New(2, 6),
			},
		},
		{
			name: "CPU config block listing multiple requests applies to the targeted request",
			claims: []*resourceapi.ResourceClaim{
				func() *resourceapi.ResourceClaim {
					claim := testClaim("claim-1", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2})
					claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{
						{
							Source:   resourceapi.AllocationConfigSourceClaim,
							Requests: []string{"claim-1", "req-2"},
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver: testDriverName,
									Parameters: runtime.RawExtension{
										Raw: []byte(`{"apiVersion": "v1alpha1", "cpuConfig": {"cpuset": "2,6"}}`),
									},
								},
							},
						},
					}
					return claim
				}(),
			},
			expectedAllocations: map[string]cpuset.CPUSet{
				"claim-1": cpuset.New(2, 6),
			},
		},
		{
			name: "CPU config block targeting parent request applies to selected subrequest",
			claims: []*resourceapi.ResourceClaim{
				func() *resourceapi.ResourceClaim {
					claim := testClaim("claim-1", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2})
					claim.Status.Allocation.Devices.Results[0].Request = "claim-1/selected"
					claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{
						{
							Source:   resourceapi.AllocationConfigSourceClaim,
							Requests: []string{"claim-1"},
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver: testDriverName,
									Parameters: runtime.RawExtension{
										Raw: []byte(`{"apiVersion": "v1alpha1", "cpuConfig": {"cpuset": "2,6"}}`),
									},
								},
							},
						},
					}
					return claim
				}(),
			},
			expectedAllocations: map[string]cpuset.CPUSet{
				"claim-1": cpuset.New(2, 6),
			},
		},
		{
			name: "CPU allocation with unmanaged cores",
			claims: []*resourceapi.ResourceClaim{
				testClaimWithOpaqueConfig("claim-1", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2}, "99,100"),
			},
			expectedErrors: map[string]string{
				"claim-1": "not managed by this driver: 99-100",
			},
		},
		{
			name: "CPU allocation with reserved cores",
			claims: []*resourceapi.ResourceClaim{
				testClaimWithOpaqueConfig("claim-1", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2}, "0,4"),
			},
			reservedCPUs: cpuset.New(0, 1),
			expectedErrors: map[string]string{
				"claim-1": "contain reserved cores: 0",
			},
		},
		{
			name: "CPU allocation with already allocated claims conflict",
			claims: []*resourceapi.ResourceClaim{
				testClaimWithOpaqueConfig("claim-1", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2}, "0,4"),
			},
			initialAllocations: map[types.UID]cpuset.CPUSet{
				"other-claim": cpuset.New(4, 5),
			},
			expectedErrors: map[string]string{
				"claim-1": "conflict with already allocated claims",
			},
		},
		{
			name: "CPU allocation with overlapping cores inside the same claim",
			claims: []*resourceapi.ResourceClaim{
				func() *resourceapi.ResourceClaim {
					claim := testClaim("claim-1", testDriverName, testNodeName, map[string]int64{devattr.CPUDeviceMachineGrouped: 2, devattr.CPUDeviceMachineGrouped + "-1": 2})
					claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{
						{
							Source:   resourceapi.AllocationConfigSourceClaim,
							Requests: []string{"claim-1"},
							DeviceConfiguration: resourceapi.DeviceConfiguration{
								Opaque: &resourceapi.OpaqueDeviceConfiguration{
									Driver: testDriverName,
									Parameters: runtime.RawExtension{
										Raw: []byte(`{"apiVersion": "v1alpha1", "cpuConfig": {"cpuset": "0,4"}}`),
									},
								},
							},
						},
					}
					return claim
				}(),
			},
			expectedErrors: map[string]string{
				"claim-1": "opaque cpuset size 2 does not match the request total of 4 CPUs",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			testReserved := reservedCPUs
			if tc.reservedCPUs.Size() > 0 {
				testReserved = tc.reservedCPUs
			}
			mockCdi := newMockCdiMgr()
			driver := createCPUDriverExternalAllocForTest(t, driverconfig.CPUGroupModeMachine, cpuInfos, tc.initialAllocations, testReserved, mockCdi)

			// This fixture exercises preparation after initial runtime recovery.
			driver.hasSynchronized = true
			prepared, err := driver.PrepareResourceClaims(context.Background(), tc.claims)
			require.NoError(t, err)

			for _, claim := range tc.claims {
				result, exists := prepared[claim.UID]
				require.True(t, exists, "Claim result missing for UID: %s", claim.UID)

				if expectedErr, ok := tc.expectedErrors[string(claim.UID)]; ok && expectedErr != "" {
					assert.ErrorContains(t, result.Err, expectedErr)
					continue
				}

				assert.NoError(t, result.Err, "Unexpected error for claim %s", claim.UID)
				if expectedSet, ok := tc.expectedAllocations[string(claim.UID)]; ok {
					alloc, found := driver.allocationState.GetResourceClaimAllocation(claim.UID)
					assert.True(t, found, "Allocation not stored for claim %s", claim.UID)
					assert.Equal(t, expectedSet, alloc)

					req := resourceclaim.BaseRequestRef(claim.Status.Allocation.Devices.Results[0].Request)
					spec := mockCdi.specs[getCDISpecKey(claim.UID)]
					assert.Equal(t, fmt.Sprintf("%s_%s_%s=%s", cdiEnvVarPrefix, claim.UID, req, expectedSet), spec[getCDIDeviceName(store.ClaimRequest{ClaimUID: claim.UID, Request: req})])
				}
			}
		})
	}
}

func createCPUDriverExternalAllocForTest(t *testing.T, groupBy driverconfig.CPUGroupMode, cpuInfos []cpuinfo.CPUInfo, initialAllocations map[types.UID]cpuset.CPUSet, reservedCPUs cpuset.CPUSet, cdiMgr cdiManager) *CPUDriver {
	t.Helper()
	logger := testr.New(t)
	driver := &CPUDriver{}
	driver.metrics = cpumetrics.Noop()
	driver.cdiMgr = cdiMgr
	driver.checkpointMgr = noop
	driver.driverName = testDriverName
	driver.cpuDeviceMode = driverconfig.CPUDeviceModeGrouped
	driver.cpuDeviceGroupBy = groupBy
	driver.topology.NameToSocketID = make(map[string]int)
	driver.topology.NameToNUMANodeID = make(map[string]int)
	mockProvider := &cpuinfo.MockCPUInfoProvider{CPUInfos: cpuInfos}
	driver.topology.CPUTopology, _ = mockProvider.GetCPUTopology(logger)
	driver.topology.ReservedCPUs = reservedCPUs
	driver.allocationState = store.NewAllocationState(driver.topology.CPUTopology, store.AllocationStateConfig{
		NodeName:     testNodeName,
		ReservedCPUs: reservedCPUs,
	})
	driver.podState = store.NewPodState()
	driver.cpuAllocator = cpuallocator.NewExternal(testDriverName, driver.topology.ManagedCPUs(), reservedCPUs, cpuset.New())
	for claimUID, cpus := range initialAllocations {
		require.NoError(t, driver.allocationState.Reserve(logger, noop, store.ClaimIdentifier{UID: claimUID}, fullClaimRequest(cpus), false))
	}

	topo, err := mockProvider.GetCPUTopology(logger)
	require.NoError(t, err)

	switch driver.cpuDeviceGroupBy {
	case driverconfig.CPUGroupModeSocket:
		for i := 0; i < topo.NumSockets; i++ {
			driver.topology.NameToSocketID[fmt.Sprintf("%s%d", devattr.CPUDeviceSocketGroupedPrefix, i)] = i
		}
	case driverconfig.CPUGroupModeNUMANode:
		for i := 0; i < topo.NumNUMANodes; i++ {
			driver.topology.NameToNUMANodeID[fmt.Sprintf("%s%d", devattr.CPUDeviceNUMAGroupedPrefix, i)] = i
		}
	}
	return driver
}

// metadataFromCPUInfo builds a DeviceMetadata from static test data,
// independent of production code paths.
func metadataFromCPUInfo(cpu cpuinfo.CPUInfo, smtEnabled bool) *kubeletplugin.DeviceMetadata {
	attrs := map[string]resourceapi.DeviceAttribute{
		// DRA standard attributes first
		string(deviceattribute.StandardDeviceAttributeNUMANode): {IntValue: new(int64(cpu.NUMANodeID))},
		// Driver specific attributes next
		string(devattr.AttributeCPUID):      {IntValue: new(int64(cpu.CpuID))},
		string(devattr.AttributeCoreID):     {IntValue: new(int64(cpu.CoreID))},
		string(devattr.AttributeSocketID):   {IntValue: new(int64(cpu.SocketID))},
		string(devattr.AttributeCacheL3ID):  {IntValue: new(int64(cpu.UncoreCacheID))},
		string(devattr.AttributeCoreType):   {StringValue: new(cpu.CoreType.String())},
		string(devattr.AttributeSMTEnabled): {BoolValue: new(smtEnabled)},
		"dra.net/numaNode":                  {IntValue: new(int64(cpu.NUMANodeID))},
		"dra.cpu/numaNodeID":                {IntValue: new(int64(cpu.NUMANodeID))},
	}
	return &kubeletplugin.DeviceMetadata{Attributes: attrs}
}

// expectedGroupMetadata builds the expected DeviceMetadata for a grouped
// device from static test data, independent of production code paths.
func expectedGroupMetadata(groupBy driverconfig.CPUGroupMode, cpuInfos []cpuinfo.CPUInfo, reservedCPUs cpuset.CPUSet, deviceName string, smtEnabled bool, allocatedCPUs int64, exposeExtAttrs bool) *kubeletplugin.DeviceMetadata {
	attrs := map[string]resourceapi.DeviceAttribute{}
	topo := &cpuinfo.CPUTopology{
		CPUDetails: make(map[int]cpuinfo.CPUInfo),
	}
	for _, cpuInfo := range cpuInfos {
		topo.CPUDetails[cpuInfo.CpuID] = cpuInfo
	}
	cpuIDs := []int{}

	switch groupBy {
	case driverconfig.CPUGroupModeSocket:
		var socketID int
		_, _ = fmt.Sscanf(deviceName, devattr.CPUDeviceSocketGroupedPrefix+"%d", &socketID)
		var numCPUs int64
		for _, ci := range cpuInfos {
			if ci.SocketID == socketID && !reservedCPUs.Contains(ci.CpuID) {
				numCPUs++
				cpuIDs = append(cpuIDs, ci.CpuID)
			}
		}
		attrs[string(devattr.AttributeSocketID)] = resourceapi.DeviceAttribute{IntValue: new(int64(socketID))}
		attrs[string(devattr.AttributeNumCPUs)] = resourceapi.DeviceAttribute{IntValue: new(numCPUs)}
		attrs[string(devattr.AttributeSMTEnabled)] = resourceapi.DeviceAttribute{BoolValue: new(smtEnabled)}

	case driverconfig.CPUGroupModeNUMANode:
		var numaID int
		_, _ = fmt.Sscanf(deviceName, devattr.CPUDeviceNUMAGroupedPrefix+"%d", &numaID)
		var numCPUs int64
		var socketID int
		for _, ci := range cpuInfos {
			if ci.NUMANodeID == numaID && !reservedCPUs.Contains(ci.CpuID) {
				numCPUs++
				socketID = ci.SocketID
				cpuIDs = append(cpuIDs, ci.CpuID)
			}
		}
		// DRA standard attributes first
		attrs[string(deviceattribute.StandardDeviceAttributeNUMANode)] = resourceapi.DeviceAttribute{IntValue: new(int64(numaID))}
		// Driver specific attributes next
		attrs[string(devattr.AttributeSocketID)] = resourceapi.DeviceAttribute{IntValue: new(int64(socketID))}
		attrs[string(devattr.AttributeNumCPUs)] = resourceapi.DeviceAttribute{IntValue: new(numCPUs)}
		attrs[string(devattr.AttributeSMTEnabled)] = resourceapi.DeviceAttribute{BoolValue: new(smtEnabled)}
		attrs["dra.net/numaNode"] = resourceapi.DeviceAttribute{IntValue: new(int64(numaID))}
		attrs["dra.cpu/numaNodeID"] = resourceapi.DeviceAttribute{IntValue: new(int64(numaID))}

	case driverconfig.CPUGroupModeMachine:
		var numCPUs int64
		for _, ci := range cpuInfos {
			if !reservedCPUs.Contains(ci.CpuID) {
				numCPUs++
				cpuIDs = append(cpuIDs, ci.CpuID)
			}
		}
		attrs[string(devattr.AttributeNumCPUs)] = resourceapi.DeviceAttribute{IntValue: new(numCPUs)}
		attrs[string(devattr.AttributeSMTEnabled)] = resourceapi.DeviceAttribute{BoolValue: new(smtEnabled)}
	}

	if allocatedCPUs > 0 {
		attrs[string(devattr.AttributeAllocatedNumCPUs)] = resourceapi.DeviceAttribute{IntValue: new(allocatedCPUs)}
	}
	if exposeExtAttrs {
		if smtLayout := devattr.FormatSMTLayout(topo); smtLayout != "" {
			attrs[string(devattr.AttributeSMTLayout)] = resourceapi.DeviceAttribute{StringValue: new(smtLayout)}
		}
		if len(cpuIDs) > 0 {
			attrs[string(devattr.AttributeCPUIDs)] = resourceapi.DeviceAttribute{StringValue: new(cpuset.New(cpuIDs...).String())}
		}
	}

	return &kubeletplugin.DeviceMetadata{Attributes: attrs}
}
