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

package driverconfig_test

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/kubernetes-sigs/dra-driver-cpu/api/driverconfig/v1alpha1"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/driverconfig"
	"github.com/stretchr/testify/require"
)

func TestConvertPartialConfig(t *testing.T) {
	baseline := driverconfig.Config{
		Kubeconfig: "/earlier/kubeconfig", HostnameOverride: "earlier-node",
		ReservedCPUs: "0-3", SharedOnlyCPUs: "2-3", CPUDeviceMode: driverconfig.CPUDeviceModeGrouped, CPUGroupMode: driverconfig.CPUGroupModeSocket,
		SysFSOverlay: "/earlier/sysfs", PublishNodeAllocatableResourceMapping: true,
		Allocator: driverconfig.AllocatorExternal, BindAddress: ":9090", KubeletRootDir: "/custom/kubelet",
		ExposePCIeRoots: true, CheckpointDir: "/earlier/checkpoints",
		ForceImmediateSharedCPUReclaim: driverconfig.SharedCPUReclaimEnabled,
		FeatureGates: map[string]bool{
			driverconfig.DRAListTypeAttributes:       true,
			driverconfig.DRANodeAllocatableResources: false,
		},
	}
	cleared := driverconfig.Config{
		BindAddress: ":9090", KubeletRootDir: "/custom/kubelet", ExposePCIeRoots: true,
		CPUDeviceMode: driverconfig.CPUDeviceModeGrouped, CPUGroupMode: driverconfig.CPUGroupModeSocket, Allocator: driverconfig.AllocatorExternal,
		ForceImmediateSharedCPUReclaim: driverconfig.SharedCPUReclaimEnabled,
		FeatureGates: map[string]bool{
			driverconfig.DRAListTypeAttributes:       false,
			driverconfig.DRANodeAllocatableResources: false,
		},
	}
	bothGatesDisabled := baseline
	bothGatesDisabled.FeatureGates = map[string]bool{
		driverconfig.DRAListTypeAttributes:       false,
		driverconfig.DRANodeAllocatableResources: false,
	}
	bothGatesEnabled := baseline
	bothGatesEnabled.FeatureGates = map[string]bool{
		driverconfig.DRAListTypeAttributes:       true,
		driverconfig.DRANodeAllocatableResources: true,
	}
	partial := baseline
	partial.ReservedCPUs = "4-7"
	sharedOnlyPartial := baseline
	sharedOnlyPartial.SharedOnlyCPUs = "6-7"
	reclaim := baseline
	reclaim.CheckpointDir = "/custom/checkpoints"
	reclaim.ForceImmediateSharedCPUReclaim = driverconfig.SharedCPUReclaimDisabled
	for _, tc := range []struct {
		name string
		data string
		want driverconfig.Config
	}{
		{
			name: "nil input preserves earlier settings",
			data: `null`,
			want: baseline,
		},
		{
			name: "omitted fields preserve earlier settings",
			data: `{}`,
			want: baseline,
		},
		{
			name: "upstream checkpoint and explicit disabled reclaim",
			data: `{"checkpointDir":"/custom/checkpoints","forceImmediateSharedCPUReclaim":"disabled"}`,
			want: reclaim,
		},
		{
			name: "legacy null preserves earlier settings",
			data: `{"kubeconfig":null,"hostnameOverride":null,"reservedCPUs":null,"sharedOnlyCPUs":null,
				"cpuDeviceMode":null,"groupBy":null,"sysfsOverlay":null,
				"publishNodeAllocatableResourceMapping":null,"allocator":null,
				"checkpointDir":null,"forceImmediateSharedCPUReclaim":null,"featureGates":null}`,
			want: baseline,
		},
		{
			name: "explicit empty and false override earlier settings",
			data: `{"kubeconfig":"","hostnameOverride":"","reservedCPUs":"","sharedOnlyCPUs":"",
				"sysfsOverlay":"","checkpointDir":"",
				"publishNodeAllocatableResourceMapping":false,
				"featureGates":{"DRAListTypeAttributes":false,"DRANodeAllocatableResources":false}}`,
			want: cleared,
		},
		{
			name: "reserved-only config preserves unrelated settings",
			data: `{"reservedCPUs":"4-7"}`,
			want: partial,
		},
		{
			name: "shared-only config preserves unrelated settings",
			data: `{"sharedOnlyCPUs":"6-7"}`,
			want: sharedOnlyPartial,
		},
		{
			name: "all supplied fields are converted",
			data: `{"kubeconfig":"/new/kubeconfig","hostnameOverride":"new-node","reservedCPUs":"8-11","sharedOnlyCPUs":"12-13",
				"cpuDeviceMode":"individual","groupBy":"numanode","sysfsOverlay":"/new/sysfs",
				"publishNodeAllocatableResourceMapping":false,"allocator":"cpumanager","checkpointDir":"/new/checkpoints","forceImmediateSharedCPUReclaim":"disabled",
				"featureGates":{"DRAListTypeAttributes":false,"DRANodeAllocatableResources":true}}`,
			want: driverconfig.Config{
				Kubeconfig: "/new/kubeconfig", HostnameOverride: "new-node", ReservedCPUs: "8-11", SharedOnlyCPUs: "12-13",
				CPUDeviceMode: driverconfig.CPUDeviceModeIndividual, CPUGroupMode: driverconfig.CPUGroupModeNUMANode, SysFSOverlay: "/new/sysfs",
				Allocator: driverconfig.AllocatorCPUManager, BindAddress: ":9090", KubeletRootDir: "/custom/kubelet",
				ExposePCIeRoots: true, CheckpointDir: "/new/checkpoints",
				ForceImmediateSharedCPUReclaim: driverconfig.SharedCPUReclaimDisabled,
				FeatureGates: map[string]bool{
					driverconfig.DRAListTypeAttributes:       false,
					driverconfig.DRANodeAllocatableResources: true,
				},
			},
		},
		{
			name: "empty featureGates preserves earlier gates",
			data: `{"featureGates":{}}`,
			want: baseline,
		},
		{
			name: "explicit false overrides true without clobbering sibling",
			data: `{"featureGates":{"DRAListTypeAttributes":false}}`,
			want: bothGatesDisabled,
		},
		{
			name: "explicit true overrides false without clobbering sibling",
			data: `{"featureGates":{"DRANodeAllocatableResources":true}}`,
			want: bothGatesEnabled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var in *v1alpha1.Config
			require.NoError(t, json.Unmarshal([]byte(tc.data), &in))
			got := baseline
			got.FeatureGates = maps.Clone(baseline.FeatureGates)
			require.NoError(t, driverconfig.Convert_v1alpha1_Config_To_driverconfig_Config(in, &got))
			require.Equal(t, tc.want, got)
		})
	}
}

func TestConvertDefaultConfig(t *testing.T) {
	defaults := v1alpha1.Default()
	var got driverconfig.Config
	require.NoError(t, driverconfig.Convert_v1alpha1_Config_To_driverconfig_Config(&defaults, &got))
	require.Equal(t, driverconfig.Config{
		CPUDeviceMode:                  driverconfig.CPUDeviceModeGrouped,
		CPUGroupMode:                   driverconfig.CPUGroupModeNUMANode,
		Allocator:                      driverconfig.AllocatorCPUManager,
		CheckpointDir:                  "/run/dra-driver-cpu",
		ForceImmediateSharedCPUReclaim: driverconfig.SharedCPUReclaimAuto,
	}, got)
}

func TestConfigJSONPresence(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
	}{
		{name: "omitted", data: `{}`},
		{name: "explicit zero", data: `{"reservedCPUs":"","featureGates":{"DRANodeAllocatableResources":false}}`},
		{name: "explicit values", data: `{"reservedCPUs":"4-7","featureGates":{"DRANodeAllocatableResources":true}}`},
		{name: "enum values", data: `{"cpuDeviceMode":"grouped","groupBy":"machine","allocator":"external"}`},
		{name: "unknown enum values survive unmarshaling for conversion validation", data: `{"cpuDeviceMode":"unknown","groupBy":"unknown","allocator":"unknown"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg v1alpha1.Config
			require.NoError(t, json.Unmarshal([]byte(tc.data), &cfg))
			out, err := json.Marshal(cfg)
			require.NoError(t, err)
			require.JSONEq(t, tc.data, string(out))
		})
	}
}

func TestSchemaWireTypes(t *testing.T) {
	out, err := v1alpha1.GenerateDriverConfigSchema()
	require.NoError(t, err)
	var schema struct {
		Properties map[string]struct {
			Type any      `json:"type"`
			Enum []string `json:"enum"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	require.NoError(t, json.Unmarshal(out, &schema))
	for _, key := range []string{
		"kubeconfig", "hostnameOverride", "reservedCPUs", "cpuDeviceMode",
		"groupBy", "sysfsOverlay", "allocator", "apiVersion", "checkpointDir",
	} {
		require.Equal(t, "string", schema.Properties[key].Type, key)
	}
	require.Equal(t, "boolean", schema.Properties["publishNodeAllocatableResourceMapping"].Type)
	require.Equal(t, "string", schema.Properties["forceImmediateSharedCPUReclaim"].Type)
	require.Equal(t, "object", schema.Properties["featureGates"].Type)
	require.Empty(t, schema.Required)
	for key, want := range map[string][]string{
		"cpuDeviceMode":                  {"grouped", "individual"},
		"groupBy":                        {"numanode", "socket", "machine"},
		"allocator":                      {"cpumanager", "external"},
		"forceImmediateSharedCPUReclaim": {"auto", "enabled", "disabled"},
	} {
		require.Equal(t, want, schema.Properties[key].Enum, key)
	}
}

func TestConvertEnums(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      v1alpha1.CPUDeviceMode
		group     v1alpha1.CPUGroupMode
		allocator v1alpha1.Allocator
		want      driverconfig.Config
	}{
		{
			name: "grouped NUMA node with CPU manager",
			mode: v1alpha1.CPUDeviceModeGrouped, group: v1alpha1.CPUGroupModeNUMANode,
			allocator: v1alpha1.AllocatorCPUManager,
			want:      driverconfig.Config{CPUDeviceMode: driverconfig.CPUDeviceModeGrouped, CPUGroupMode: driverconfig.CPUGroupModeNUMANode, Allocator: driverconfig.AllocatorCPUManager},
		},
		{
			name: "individual socket with external allocator",
			mode: v1alpha1.CPUDeviceModeIndividual, group: v1alpha1.CPUGroupModeSocket,
			allocator: v1alpha1.AllocatorExternal,
			want:      driverconfig.Config{CPUDeviceMode: driverconfig.CPUDeviceModeIndividual, CPUGroupMode: driverconfig.CPUGroupModeSocket, Allocator: driverconfig.AllocatorExternal},
		},
		{
			name: "grouped machine with external allocator",
			mode: v1alpha1.CPUDeviceModeGrouped, group: v1alpha1.CPUGroupModeMachine,
			allocator: v1alpha1.AllocatorExternal,
			want:      driverconfig.Config{CPUDeviceMode: driverconfig.CPUDeviceModeGrouped, CPUGroupMode: driverconfig.CPUGroupModeMachine, Allocator: driverconfig.AllocatorExternal},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := v1alpha1.Config{CPUDeviceMode: &tc.mode, GroupBy: &tc.group, Allocator: &tc.allocator}
			var got driverconfig.Config
			require.NoError(t, driverconfig.Convert_v1alpha1_Config_To_driverconfig_Config(&in, &got))
			require.Equal(t, tc.want, got)
		})
	}
}

func TestConvertSharedCPUReclaimPolicy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		data  string
		prior driverconfig.SharedCPUReclaimPolicy
		want  driverconfig.SharedCPUReclaimPolicy
	}{
		{name: "omitted preserves auto", data: `{}`, want: driverconfig.SharedCPUReclaimAuto},
		{name: "null preserves auto", data: `{"forceImmediateSharedCPUReclaim":null}`, want: driverconfig.SharedCPUReclaimAuto},
		{name: "omitted preserves enabled", data: `{}`, prior: driverconfig.SharedCPUReclaimEnabled, want: driverconfig.SharedCPUReclaimEnabled},
		{name: "omitted preserves disabled", data: `{}`, prior: driverconfig.SharedCPUReclaimDisabled, want: driverconfig.SharedCPUReclaimDisabled},
		{name: "auto resets enabled", data: `{"forceImmediateSharedCPUReclaim":"auto"}`, prior: driverconfig.SharedCPUReclaimEnabled, want: driverconfig.SharedCPUReclaimAuto},
		{name: "auto resets disabled", data: `{"forceImmediateSharedCPUReclaim":"auto"}`, prior: driverconfig.SharedCPUReclaimDisabled, want: driverconfig.SharedCPUReclaimAuto},
		{name: "null preserves disabled", data: `{"forceImmediateSharedCPUReclaim":null}`, prior: driverconfig.SharedCPUReclaimDisabled, want: driverconfig.SharedCPUReclaimDisabled},
		{name: "null preserves enabled", data: `{"forceImmediateSharedCPUReclaim":null}`, prior: driverconfig.SharedCPUReclaimEnabled, want: driverconfig.SharedCPUReclaimEnabled},
		{name: "enabled overrides disabled", data: `{"forceImmediateSharedCPUReclaim":"enabled"}`, prior: driverconfig.SharedCPUReclaimDisabled, want: driverconfig.SharedCPUReclaimEnabled},
		{name: "disabled overrides enabled", data: `{"forceImmediateSharedCPUReclaim":"disabled"}`, prior: driverconfig.SharedCPUReclaimEnabled, want: driverconfig.SharedCPUReclaimDisabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, err := v1alpha1.Decode([]byte(tc.data))
			require.NoError(t, err)
			out := driverconfig.Config{ForceImmediateSharedCPUReclaim: tc.prior}
			require.NoError(t, driverconfig.Convert_v1alpha1_Config_To_driverconfig_Config(in, &out))
			require.Equal(t, tc.want, out.ForceImmediateSharedCPUReclaim)
		})
	}
}

func TestConvertInvalidConfig(t *testing.T) {
	baseline := driverconfig.Config{
		Kubeconfig:                     "/earlier/kubeconfig",
		CPUDeviceMode:                  driverconfig.CPUDeviceModeGrouped,
		CPUGroupMode:                   driverconfig.CPUGroupModeSocket,
		Allocator:                      driverconfig.AllocatorExternal,
		ForceImmediateSharedCPUReclaim: driverconfig.SharedCPUReclaimEnabled,
		FeatureGates: map[string]bool{
			driverconfig.DRAListTypeAttributes:       true,
			driverconfig.DRANodeAllocatableResources: false,
		},
	}
	for _, tc := range []struct {
		name      string
		data      string
		field     string
		wantErrIs error
	}{
		{name: "unknown device mode", data: `{"cpuDeviceMode":"unknown"}`, field: "cpuDeviceMode"},
		{name: "empty device mode", data: `{"cpuDeviceMode":""}`, field: "cpuDeviceMode"},
		{name: "unknown group with omitted mode", data: `{"groupBy":"unknown"}`, field: "groupBy"},
		{name: "unknown group with grouped mode", data: `{"cpuDeviceMode":"grouped","groupBy":"unknown"}`, field: "groupBy"},
		{name: "empty group", data: `{"groupBy":""}`, field: "groupBy"},
		{name: "unknown allocator", data: `{"allocator":"unknown"}`, field: "allocator"},
		{name: "empty allocator", data: `{"allocator":""}`, field: "allocator"},
		{name: "unknown reclaim policy", data: `{"forceImmediateSharedCPUReclaim":"unknown"}`, field: "forceImmediateSharedCPUReclaim"},
		{name: "empty reclaim policy", data: `{"forceImmediateSharedCPUReclaim":""}`, field: "forceImmediateSharedCPUReclaim"},
		{name: "valid and unknown feature gates", data: `{"featureGates":{"DRANodeAllocatableResources":true,"UnknownGate":true}}`, field: `feature gate "UnknownGate"`, wantErrIs: v1alpha1.ErrUnknownFeatureGate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var in v1alpha1.Config
			require.NoError(t, json.Unmarshal([]byte(tc.data), &in))
			in.Kubeconfig = new("/new/kubeconfig")
			got := baseline
			got.FeatureGates = maps.Clone(baseline.FeatureGates)
			err := driverconfig.Convert_v1alpha1_Config_To_driverconfig_Config(&in, &got)
			require.ErrorContains(t, err, "validate v1alpha1 configuration")
			require.ErrorContains(t, err, tc.field)
			if tc.wantErrIs != nil {
				require.ErrorIs(t, err, tc.wantErrIs)
			}
			require.Equal(t, baseline, got, "invalid input must not partially modify the output")
		})
	}
}
