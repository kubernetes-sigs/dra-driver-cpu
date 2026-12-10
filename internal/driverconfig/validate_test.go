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
	"testing"

	"github.com/kubernetes-sigs/dra-driver-cpu/internal/driverconfig"
	"github.com/stretchr/testify/require"
)

func TestConfigValidate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		modify  func(*driverconfig.Config)
		wantErr []string
	}{
		{
			name: "defaults",
		},
		{
			name: "custom absolute directories",
			modify: func(cfg *driverconfig.Config) {
				cfg.KubeletRootDir = "/custom/kubelet"
				cfg.CheckpointDir = "/custom/checkpoints"
			},
		},
		{
			name: "noncanonical absolute directories",
			modify: func(cfg *driverconfig.Config) {
				cfg.KubeletRootDir = "/custom/../kubelet//"
				cfg.CheckpointDir = "/custom/../checkpoints//"
			},
		},
		{
			name:    "empty kubelet root",
			modify:  func(cfg *driverconfig.Config) { cfg.KubeletRootDir = "" },
			wantErr: []string{"kubelet root directory", "must not be empty"},
		},
		{
			name:    "relative kubelet root",
			modify:  func(cfg *driverconfig.Config) { cfg.KubeletRootDir = "relative/kubelet" },
			wantErr: []string{"kubelet root directory", `"relative/kubelet"`, "must be an absolute path"},
		},
		{
			name:    "empty checkpoint directory",
			modify:  func(cfg *driverconfig.Config) { cfg.CheckpointDir = "" },
			wantErr: []string{"checkpoint directory", "must not be empty"},
		},
		{
			name:    "relative checkpoint directory",
			modify:  func(cfg *driverconfig.Config) { cfg.CheckpointDir = "relative/checkpoints" },
			wantErr: []string{"checkpoint directory", `"relative/checkpoints"`, "must be an absolute path"},
		},
		{
			name:   "socket grouping with CPU manager",
			modify: func(cfg *driverconfig.Config) { cfg.CPUGroupMode = driverconfig.CPUGroupModeSocket },
		},
		{
			name:   "NUMA grouping with external allocator",
			modify: func(cfg *driverconfig.Config) { cfg.Allocator = driverconfig.AllocatorExternal },
		},
		{
			name: "machine grouping with external allocator",
			modify: func(cfg *driverconfig.Config) {
				cfg.CPUGroupMode = driverconfig.CPUGroupModeMachine
				cfg.Allocator = driverconfig.AllocatorExternal
			},
		},
		{
			name:    "machine grouping with CPU manager",
			modify:  func(cfg *driverconfig.Config) { cfg.CPUGroupMode = driverconfig.CPUGroupModeMachine },
			wantErr: []string{`invalid allocator "cpumanager" with groupBy "machine": must be "external"`},
		},
		{
			name: "individual mode ignores machine grouping with CPU manager",
			modify: func(cfg *driverconfig.Config) {
				cfg.CPUDeviceMode = driverconfig.CPUDeviceModeIndividual
				cfg.CPUGroupMode = driverconfig.CPUGroupModeMachine
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := driverconfig.Default()
			if tc.modify != nil {
				tc.modify(&cfg)
			}
			before := cfg
			err := cfg.Validate()
			require.Equal(t, before, cfg, "validation must not change configuration values")
			if len(tc.wantErr) == 0 {
				require.NoError(t, err)
				return
			}
			for _, want := range tc.wantErr {
				require.ErrorContains(t, err, want)
			}
		})
	}
}
