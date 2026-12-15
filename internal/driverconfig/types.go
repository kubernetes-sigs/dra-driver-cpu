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

// Like kubernetes APIs, we use of enums for tristates/multistates.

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
		return "enabled"
	case SharedCPUReclaimDisabled:
		return "disabled"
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

// CPUDeviceMode selects how CPUs are exposed as DRA devices.
type CPUDeviceMode string

const (
	CPUDeviceModeGrouped    CPUDeviceMode = "grouped"
	CPUDeviceModeIndividual CPUDeviceMode = "individual"
)

// CPUGroupMode selects the topology boundary for grouped devices.
type CPUGroupMode string

const (
	CPUGroupModeNUMANode CPUGroupMode = "numanode"
	CPUGroupModeSocket   CPUGroupMode = "socket"
	CPUGroupModeMachine  CPUGroupMode = "machine"
)

// Allocator selects how physical CPUs are assigned to claims.
type Allocator string

const (
	AllocatorCPUManager Allocator = "cpumanager"
	AllocatorExternal   Allocator = "external"
)

const (
	// DRAListTypeAttributes enables list-valued device attributes (such as PCIe
	// roots) and the lower ResourceSlice device limit (KEP-5491).
	DRAListTypeAttributes = "DRAListTypeAttributes"

	// DRANodeAllocatableResources enables nodeAllocatableResources mappings on
	// ResourceSlice devices and intra-pod claim sharing (KEP-5517).
	DRANodeAllocatableResources = "DRANodeAllocatableResources"
)

// Config holds the internal driver runtime configuration.
// Use versioned APIs for any external-facing interaction.
type Config struct {
	Kubeconfig                            string
	HostnameOverride                      string
	BindAddress                           string
	ReservedCPUs                          string
	SharedOnlyCPUs                        string
	CPUDeviceMode                         CPUDeviceMode
	CPUGroupMode                          CPUGroupMode
	ExposePCIeRoots                       bool
	SysFSOverlay                          string
	KubeletRootDir                        string
	PublishNodeAllocatableResourceMapping bool
	Allocator                             Allocator
	CheckpointDir                         string
	ForceImmediateSharedCPUReclaim        SharedCPUReclaimPolicy
	FeatureGates                          map[string]bool
}

// LogValues returns key-value pairs for structured logging of the config.
func (c Config) LogValues() []any {
	return []any{
		"kubeconfig", c.Kubeconfig,
		"bindAddress", c.BindAddress,
		"cpuDeviceMode", string(c.CPUDeviceMode),
		"cpuGroupMode", string(c.CPUGroupMode),
		"reservedCPUs", c.ReservedCPUs,
		"sharedOnlyCPUs", c.SharedOnlyCPUs,
		"hostnameOverride", c.HostnameOverride,
		"exposePCIeRoots", c.ExposePCIeRoots,
		"sysfsOverlay", c.SysFSOverlay,
		"kubeletRootDir", c.KubeletRootDir,
		"publishNodeAllocatableResourceMapping", c.PublishNodeAllocatableResourceMapping,
		"allocator", string(c.Allocator),
		"checkpointDir", c.CheckpointDir,
		"forceImmediateSharedCPUReclaim", c.ForceImmediateSharedCPUReclaim.String(),
		"featureGates", c.FeatureGates,
	}
}

// dumpConfig keeps log field names stable and renders the reclaim policy as text.
type dumpConfig struct {
	Kubeconfig                            string          `json:"kubeconfig"`
	HostnameOverride                      string          `json:"hostnameOverride"`
	BindAddress                           string          `json:"bindAddress"`
	ReservedCPUs                          string          `json:"reservedCPUs"`
	SharedOnlyCPUs                        string          `json:"sharedOnlyCPUs"`
	CPUDeviceMode                         string          `json:"cpuDeviceMode"`
	CPUGroupMode                          string          `json:"cpuGroupMode"`
	ExposePCIeRoots                       bool            `json:"exposePCIeRoots"`
	SysFSOverlay                          string          `json:"sysfsOverlay"`
	KubeletRootDir                        string          `json:"kubeletRootDir"`
	CheckpointDir                         string          `json:"checkpointDir"`
	PublishNodeAllocatableResourceMapping bool            `json:"publishNodeAllocatableResourceMapping"`
	Allocator                             string          `json:"allocator"`
	ForceImmediateSharedCPUReclaim        string          `json:"forceImmediateSharedCPUReclaim"`
	FeatureGates                          map[string]bool `json:"featureGates"`
}

// Dump includes zero values because they are part of the effective runtime
// configuration, even when no option was explicitly set.
func (c Config) Dump() string {
	dc := dumpConfig{
		Kubeconfig:                            c.Kubeconfig,
		HostnameOverride:                      c.HostnameOverride,
		BindAddress:                           c.BindAddress,
		ReservedCPUs:                          c.ReservedCPUs,
		SharedOnlyCPUs:                        c.SharedOnlyCPUs,
		CPUDeviceMode:                         string(c.CPUDeviceMode),
		CPUGroupMode:                          string(c.CPUGroupMode),
		ExposePCIeRoots:                       c.ExposePCIeRoots,
		SysFSOverlay:                          c.SysFSOverlay,
		KubeletRootDir:                        c.KubeletRootDir,
		CheckpointDir:                         c.CheckpointDir,
		PublishNodeAllocatableResourceMapping: c.PublishNodeAllocatableResourceMapping,
		Allocator:                             string(c.Allocator),
		ForceImmediateSharedCPUReclaim:        c.ForceImmediateSharedCPUReclaim.String(),
		FeatureGates:                          c.FeatureGates,
	}
	out, err := yaml.Marshal(dc)
	if err != nil {
		return fmt.Sprintf("<!!! FAILED TO MARSHAL Config: %v !!!>", err)
	}
	return string(out)
}
