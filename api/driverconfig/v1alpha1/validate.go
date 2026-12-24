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

package v1alpha1

import (
	"errors"
	"fmt"
	"maps"
	"slices"
)

// ErrUnknownFeatureGate is returned when a feature gate name is not recognized.
var ErrUnknownFeatureGate = errors.New("unknown feature gate")

// Validate checks supplied fields without requiring omitted overlay values.
func (c Config) Validate() error {
	if c.CPUDeviceMode != nil && *c.CPUDeviceMode != CPUDeviceModeGrouped && *c.CPUDeviceMode != CPUDeviceModeIndividual {
		return fmt.Errorf("invalid cpuDeviceMode %q: must be %q or %q",
			*c.CPUDeviceMode, CPUDeviceModeGrouped, CPUDeviceModeIndividual)
	}
	if (c.CPUDeviceMode == nil || *c.CPUDeviceMode != CPUDeviceModeIndividual) && c.GroupBy != nil && *c.GroupBy != CPUGroupModeNUMANode && *c.GroupBy != CPUGroupModeSocket && *c.GroupBy != CPUGroupModeMachine {
		return fmt.Errorf("invalid groupBy %q: must be %q, %q, or %q",
			*c.GroupBy, CPUGroupModeNUMANode, CPUGroupModeSocket, CPUGroupModeMachine)
	}
	if c.Allocator != nil && *c.Allocator != AllocatorCPUManager && *c.Allocator != AllocatorExternal {
		return fmt.Errorf("invalid allocator %q: must be %q or %q",
			*c.Allocator, AllocatorCPUManager, AllocatorExternal)
	}
	if c.ForceImmediateSharedCPUReclaim != nil {
		switch *c.ForceImmediateSharedCPUReclaim {
		case SharedCPUReclaimAuto, SharedCPUReclaimEnabled, SharedCPUReclaimDisabled:
		default:
			return fmt.Errorf("invalid forceImmediateSharedCPUReclaim %q: use %q, %q, or %q",
				*c.ForceImmediateSharedCPUReclaim, SharedCPUReclaimAuto, SharedCPUReclaimEnabled, SharedCPUReclaimDisabled)
		}
	}
	var errs []error
	for _, feature := range slices.Sorted(maps.Keys(c.FeatureGates)) {
		if !slices.Contains(knownFeatureGates, feature) {
			errs = append(errs, fmt.Errorf("feature gate %q: %w", feature, ErrUnknownFeatureGate))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid featureGates: %w", errors.Join(errs...))
	}
	return nil
}
