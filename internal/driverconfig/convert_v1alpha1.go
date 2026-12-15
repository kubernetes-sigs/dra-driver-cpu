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
	"maps"

	"github.com/kubernetes-sigs/dra-driver-cpu/api/driverconfig/v1alpha1"
)

func Convert_v1alpha1_Config_To_driverconfig_Config(in *v1alpha1.Config, out *Config) error {
	if in == nil {
		return nil
	}
	if err := in.Validate(); err != nil {
		return fmt.Errorf("validate %s configuration: %w", v1alpha1.APIVersion, err)
	}
	if in.Kubeconfig != nil {
		out.Kubeconfig = *in.Kubeconfig
	}
	if in.HostnameOverride != nil {
		out.HostnameOverride = *in.HostnameOverride
	}
	if in.ReservedCPUs != nil {
		out.ReservedCPUs = *in.ReservedCPUs
	}
	if in.SharedOnlyCPUs != nil {
		out.SharedOnlyCPUs = *in.SharedOnlyCPUs
	}
	if in.CPUDeviceMode != nil {
		switch *in.CPUDeviceMode {
		case v1alpha1.CPUDeviceModeGrouped:
			out.CPUDeviceMode = CPUDeviceModeGrouped
		case v1alpha1.CPUDeviceModeIndividual:
			out.CPUDeviceMode = CPUDeviceModeIndividual
		}
	}
	if in.GroupBy != nil {
		switch *in.GroupBy {
		case v1alpha1.CPUGroupModeNUMANode:
			out.CPUGroupMode = CPUGroupModeNUMANode
		case v1alpha1.CPUGroupModeSocket:
			out.CPUGroupMode = CPUGroupModeSocket
		case v1alpha1.CPUGroupModeMachine:
			out.CPUGroupMode = CPUGroupModeMachine
		}
	}
	if in.SysFSOverlay != nil {
		out.SysFSOverlay = *in.SysFSOverlay
	}
	if in.PublishNodeAllocatableResourceMapping != nil {
		out.PublishNodeAllocatableResourceMapping = *in.PublishNodeAllocatableResourceMapping
	}
	if len(in.FeatureGates) > 0 && out.FeatureGates == nil {
		out.FeatureGates = make(map[string]bool, len(in.FeatureGates))
	}
	maps.Copy(out.FeatureGates, in.FeatureGates)
	if in.Allocator != nil {
		switch *in.Allocator {
		case v1alpha1.AllocatorCPUManager:
			out.Allocator = AllocatorCPUManager
		case v1alpha1.AllocatorExternal:
			out.Allocator = AllocatorExternal
		}
	}
	if in.CheckpointDir != nil {
		out.CheckpointDir = *in.CheckpointDir
	}
	if in.ForceImmediateSharedCPUReclaim != nil {
		switch *in.ForceImmediateSharedCPUReclaim {
		case v1alpha1.SharedCPUReclaimAuto:
			out.ForceImmediateSharedCPUReclaim = SharedCPUReclaimAuto
		case v1alpha1.SharedCPUReclaimEnabled:
			out.ForceImmediateSharedCPUReclaim = SharedCPUReclaimEnabled
		case v1alpha1.SharedCPUReclaimDisabled:
			out.ForceImmediateSharedCPUReclaim = SharedCPUReclaimDisabled
		}
	}
	return nil
}
