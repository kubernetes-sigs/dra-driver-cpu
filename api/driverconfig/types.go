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
	"fmt"

	"sigs.k8s.io/yaml"
)

// Like scheduler-plugins' config API, we use of enums for tristates/multistates.

// SharedCPUReclaimPolicy retains automatic detection until the runtime connects.
type SharedCPUReclaimPolicy int

const (
	SharedCPUReclaimAuto SharedCPUReclaimPolicy = iota
	SharedCPUReclaimEnabled
	SharedCPUReclaimDisabled
)

func (p SharedCPUReclaimPolicy) String() string {
	switch p {
	case SharedCPUReclaimAuto:
		return "auto"
	case SharedCPUReclaimEnabled:
		return "true"
	case SharedCPUReclaimDisabled:
		return "false"
	default:
		return fmt.Sprintf("SharedCPUReclaimPolicy(%d)", p)
	}
}

// Bool returns nil for automatic detection, as required by the driver interface.
func (p SharedCPUReclaimPolicy) Bool() (*bool, error) {
	switch p {
	case SharedCPUReclaimAuto:
		return nil, nil //nolint:nilnil // nil selects automatic runtime detection.
	case SharedCPUReclaimEnabled:
		return new(true), nil
	case SharedCPUReclaimDisabled:
		return new(false), nil
	default:
		return nil, fmt.Errorf("invalid shared CPU reclaim policy %d: use auto, enabled, or disabled", p)
	}
}

// Config holds the internal driver runtime configuration.
// Use versioned APIs for any external-facing interaction.
type Config struct {
	Kubeconfig                            string
	HostnameOverride                      string
	BindAddress                           string
	ReservedCPUs                          string
	CPUDeviceMode                         string
	GroupBy                               string
	ExposePCIeRoots                       bool
	SysFSOverlay                          string
	KubeletRootDir                        string
	PublishNodeAllocatableResourceMapping bool
	Allocator                             string
	CheckpointDir                         string
	ForceImmediateSharedCPUReclaim        SharedCPUReclaimPolicy
}

// LogValues returns key-value pairs for structured logging of the config.
func (c Config) LogValues() []any {
	return []any{
		"kubeconfig", c.Kubeconfig,
		"bindAddress", c.BindAddress,
		"cpuDeviceMode", c.CPUDeviceMode,
		"groupBy", c.GroupBy,
		"reservedCPUs", c.ReservedCPUs,
		"hostnameOverride", c.HostnameOverride,
		"exposePCIeRoots", c.ExposePCIeRoots,
		"sysfsOverlay", c.SysFSOverlay,
		"kubeletRootDir", c.KubeletRootDir,
		"publishNodeAllocatableResourceMapping", c.PublishNodeAllocatableResourceMapping,
		"allocator", c.Allocator,
		"checkpointDir", c.CheckpointDir,
		"forceImmediateSharedCPUReclaim", c.ForceImmediateSharedCPUReclaim.String(),
	}
}

// dumpConfig keeps log field names stable and renders the reclaim policy as text.
type dumpConfig struct {
	Kubeconfig                            string `json:"kubeconfig"`
	HostnameOverride                      string `json:"hostnameOverride"`
	BindAddress                           string `json:"bindAddress"`
	ReservedCPUs                          string `json:"reservedCPUs"`
	CPUDeviceMode                         string `json:"cpuDeviceMode"`
	GroupBy                               string `json:"groupBy"`
	ExposePCIeRoots                       bool   `json:"exposePCIeRoots"`
	SysFSOverlay                          string `json:"sysfsOverlay"`
	KubeletRootDir                        string `json:"kubeletRootDir"`
	CheckpointDir                         string `json:"checkpointDir"`
	PublishNodeAllocatableResourceMapping bool   `json:"publishNodeAllocatableResourceMapping"`
	Allocator                             string `json:"allocator"`
	ForceImmediateSharedCPUReclaim        string `json:"forceImmediateSharedCPUReclaim"`
}

// Dump includes zero values because they are part of the effective runtime
// configuration, even when no option was explicitly set.
func (c Config) Dump() string {
	dc := dumpConfig{
		Kubeconfig:                            c.Kubeconfig,
		HostnameOverride:                      c.HostnameOverride,
		BindAddress:                           c.BindAddress,
		ReservedCPUs:                          c.ReservedCPUs,
		CPUDeviceMode:                         c.CPUDeviceMode,
		GroupBy:                               c.GroupBy,
		ExposePCIeRoots:                       c.ExposePCIeRoots,
		SysFSOverlay:                          c.SysFSOverlay,
		KubeletRootDir:                        c.KubeletRootDir,
		CheckpointDir:                         c.CheckpointDir,
		PublishNodeAllocatableResourceMapping: c.PublishNodeAllocatableResourceMapping,
		Allocator:                             c.Allocator,
		ForceImmediateSharedCPUReclaim:        c.ForceImmediateSharedCPUReclaim.String(),
	}
	out, err := yaml.Marshal(dc)
	if err != nil {
		return fmt.Sprintf("<!!! FAILED TO MARSHAL Config: %v !!!>", err)
	}
	return string(out)
}
