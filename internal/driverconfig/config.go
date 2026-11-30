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
	"strconv"

	"sigs.k8s.io/yaml"
)

// ConfigAPIVersion is the version validated in config files.
const ConfigAPIVersion = "v1alpha1"

// Config holds the driver runtime configuration.
type Config struct {
	Kubeconfig       string `json:"kubeconfig,omitempty"`
	HostnameOverride string `json:"hostnameOverride,omitempty"`
	BindAddress      string `json:"bindAddress,omitempty"`
	ReservedCPUs     string `json:"reservedCPUs,omitempty"`
	SharedOnlyCPUs   string `json:"sharedOnlyCPUs,omitempty"`
	CPUDeviceMode    string `json:"cpuDeviceMode,omitempty"`
	GroupBy          string `json:"groupBy,omitempty"`
	ExposePCIeRoots  bool   `json:"exposePCIeRoots,omitempty"`
	SysFSOverlay     string `json:"sysfsOverlay,omitempty"`
	// KubeletRootDir is the kubelet root directory. The plugin registration and
	// plugins directories are derived from it as <root>/plugins_registry and
	// <root>/plugins. Set it when the kubelet --root-dir is not the default
	// /var/lib/kubelet.
	KubeletRootDir string `json:"kubeletRootDir,omitempty"`
	// CheckpointDir is the directory used by the driver's checkpoint manager.
	CheckpointDir string `json:"checkpointDir,omitempty"`
	// PublishNodeAllocatableResourceMapping publishes KEP-5517 nodeAllocatableResources
	// mappings in ResourceSlice devices. Requires the DRANodeAllocatableResources
	// feature gate in the cluster. Defaults to false.
	PublishNodeAllocatableResourceMapping bool   `json:"publishNodeAllocatableResourceMapping,omitempty"`
	Allocator                             string `json:"allocator,omitempty"`
	// ForceImmediateSharedCPUReclaim pushes released CPUs to running shared containers
	// right after Unprepare, with an unsolicited NRI UpdateContainers call.
	// Unset (default): enabled on runtimes known to include containerd/nri#301
	// (containerd 2.4.0+, cri-o 1.37.0+); true: force on; false: force off.
	ForceImmediateSharedCPUReclaim *bool `json:"forceImmediateSharedCPUReclaim,omitempty"`
}

// LogValues returns key-value pairs for structured logging of the config.
func (c Config) LogValues() []any {
	return []any{
		"kubeconfig", c.Kubeconfig,
		"bindAddress", c.BindAddress,
		"cpuDeviceMode", c.CPUDeviceMode,
		"groupBy", c.GroupBy,
		"reservedCPUs", c.ReservedCPUs,
		"sharedOnlyCPUs", c.SharedOnlyCPUs,
		"hostnameOverride", c.HostnameOverride,
		"exposePCIeRoots", c.ExposePCIeRoots,
		"sysfsOverlay", c.SysFSOverlay,
		"kubeletRootDir", c.KubeletRootDir,
		"checkpointDir", c.CheckpointDir,
		"publishNodeAllocatableResourceMapping", c.PublishNodeAllocatableResourceMapping,
		"allocator", c.Allocator,
		"forceImmediateSharedCPUReclaim", autoOrBool(c.ForceImmediateSharedCPUReclaim),
	}
}

// dumpConfig mirrors Config field-for-field but drops the omitempty json
// tags, so Dump also prints zero values (e.g. exposePCIeRoots=false).
type dumpConfig struct {
	Kubeconfig                            string `json:"kubeconfig"`
	HostnameOverride                      string `json:"hostnameOverride"`
	BindAddress                           string `json:"bindAddress"`
	ReservedCPUs                          string `json:"reservedCPUs"`
	SharedOnlyCPUs                        string `json:"sharedOnlyCPUs"`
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

// Dump renders the Config as YAML, for logging a human-readable snapshot of
// the fully loaded configuration. Zero values are included, unlike
// marshalling Config directly, since they reflect real runtime state.
func (c Config) Dump() string {
	dc := dumpConfig{
		Kubeconfig:                            c.Kubeconfig,
		HostnameOverride:                      c.HostnameOverride,
		BindAddress:                           c.BindAddress,
		ReservedCPUs:                          c.ReservedCPUs,
		SharedOnlyCPUs:                        c.SharedOnlyCPUs,
		CPUDeviceMode:                         c.CPUDeviceMode,
		GroupBy:                               c.GroupBy,
		ExposePCIeRoots:                       c.ExposePCIeRoots,
		SysFSOverlay:                          c.SysFSOverlay,
		KubeletRootDir:                        c.KubeletRootDir,
		PublishNodeAllocatableResourceMapping: c.PublishNodeAllocatableResourceMapping,
		Allocator:                             c.Allocator,
		ForceImmediateSharedCPUReclaim:        autoOrBool(c.ForceImmediateSharedCPUReclaim),
	}
	out, err := yaml.Marshal(dc)
	if err != nil {
		return fmt.Sprintf("<!!! FAILED TO MARSHAL Config: %v !!!>", err)
	}
	return string(out)
}

// autoOrBool renders an unset tri-state option as "auto".
func autoOrBool(b *bool) string {
	if b == nil {
		return "auto"
	}
	return strconv.FormatBool(*b)
}
