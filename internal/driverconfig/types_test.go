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

package driverconfig

import (
	"maps"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestConfigLogValuesAndDump(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cfg       Config
		want      map[string]any
		wantGates map[string]bool
	}{
		{
			name: "zero values remain visible",
			want: map[string]any{
				"kubeconfig": "", "hostnameOverride": "", "bindAddress": "",
				"reservedCPUs": "", "sharedOnlyCPUs": "", "cpuDeviceMode": "", "cpuGroupMode": "",
				"exposePCIeRoots": false, "sysfsOverlay": "", "kubeletRootDir": "",
				"publishNodeAllocatableResourceMapping": false, "allocator": "", "checkpointDir": "", "forceImmediateSharedCPUReclaim": "auto",
			},
		},
		{
			name: "effective settings include CLI-only fields",
			cfg: Config{
				Kubeconfig: "/client/config", HostnameOverride: "worker-1", BindAddress: ":9090",
				ReservedCPUs: "0-3", SharedOnlyCPUs: "2-3", CPUDeviceMode: "grouped", CPUGroupMode: "socket",
				ExposePCIeRoots: true, SysFSOverlay: "/topology.yaml", KubeletRootDir: "/custom/kubelet",
				PublishNodeAllocatableResourceMapping: true, Allocator: "external", CheckpointDir: "/custom/checkpoints",
				FeatureGates: map[string]bool{
					DRAListTypeAttributes: true,
				},
			},
			want: map[string]any{
				"kubeconfig": "/client/config", "hostnameOverride": "worker-1", "bindAddress": ":9090",
				"reservedCPUs": "0-3", "sharedOnlyCPUs": "2-3", "cpuDeviceMode": "grouped", "cpuGroupMode": "socket",
				"exposePCIeRoots": true, "sysfsOverlay": "/topology.yaml", "kubeletRootDir": "/custom/kubelet",
				"publishNodeAllocatableResourceMapping": true, "allocator": "external", "checkpointDir": "/custom/checkpoints", "forceImmediateSharedCPUReclaim": "auto",
			},
			wantGates: map[string]bool{
				DRAListTypeAttributes: true,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantLog := maps.Clone(tc.want)
			wantLog["featureGates"] = tc.wantGates

			wantDump := maps.Clone(tc.want)
			if tc.wantGates != nil {
				wantDumpGates := make(map[string]any, len(tc.wantGates))
				for feature, enabled := range tc.wantGates {
					wantDumpGates[feature] = enabled
				}
				wantDump["featureGates"] = wantDumpGates
			} else {
				wantDump["featureGates"] = nil
			}

			values := tc.cfg.LogValues()
			require.Len(t, values, 2*reflect.TypeFor[Config]().NumField())
			got := make(map[string]any)
			for i := 0; i < len(values); i += 2 {
				key, ok := values[i].(string)
				require.True(t, ok, "log key at index %d is not a string", i)
				require.NotContains(t, got, key, "duplicate log key")
				got[key] = values[i+1]
			}
			require.Equal(t, wantLog, got)

			var dump map[string]any
			require.NoError(t, yaml.UnmarshalStrict([]byte(tc.cfg.Dump()), &dump))
			require.Equal(t, wantDump, dump)
		})
	}
}

func TestSharedCPUReclaimPolicyLogValuesAndDump(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy SharedCPUReclaimPolicy
		want   string
	}{
		{name: "auto", policy: SharedCPUReclaimAuto, want: "auto"},
		{name: "enabled", policy: SharedCPUReclaimEnabled, want: "enabled"},
		{name: "disabled", policy: SharedCPUReclaimDisabled, want: "disabled"},
		{name: "unknown", policy: SharedCPUReclaimPolicy(255), want: "SharedCPUReclaimPolicy(255)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{ForceImmediateSharedCPUReclaim: tc.policy}
			values := cfg.LogValues()
			got := make(map[string]any)
			for i := 0; i < len(values); i += 2 {
				got[values[i].(string)] = values[i+1]
			}
			require.Equal(t, tc.want, got["forceImmediateSharedCPUReclaim"])

			var dump map[string]any
			require.NoError(t, yaml.UnmarshalStrict([]byte(cfg.Dump()), &dump))
			require.Equal(t, tc.want, dump["forceImmediateSharedCPUReclaim"])
		})
	}
}

func TestSharedCPUReclaimPolicyBool(t *testing.T) {
	for _, tc := range []struct {
		name    string
		policy  SharedCPUReclaimPolicy
		want    *bool
		wantErr string
	}{
		{name: "auto", policy: SharedCPUReclaimAuto},
		{name: "enabled", policy: SharedCPUReclaimEnabled, want: new(true)},
		{name: "disabled", policy: SharedCPUReclaimDisabled, want: new(false)},
		{name: "unknown", policy: SharedCPUReclaimPolicy(255), wantErr: "invalid shared CPU reclaim policy 255: use auto, enabled, or disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.policy.Bool()
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
