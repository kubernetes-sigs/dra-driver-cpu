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

package cpuallocator

import (
	"fmt"

	"github.com/go-logr/logr"
	allocationapi "github.com/kubernetes-sigs/dra-driver-cpu/api/allocation"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/device"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/resourceclaim"
	"k8s.io/utils/cpuset"
)

type External struct {
	driverName     string
	managedCPUs    cpuset.CPUSet
	reservedCPUs   cpuset.CPUSet
	sharedOnlyCPUs cpuset.CPUSet
}

func NewExternal(driverName string, managedCPUs, reservedCPUs, sharedOnlyCPUs cpuset.CPUSet) *External {
	return &External{
		driverName:     driverName,
		managedCPUs:    managedCPUs,
		reservedCPUs:   reservedCPUs,
		sharedOnlyCPUs: sharedOnlyCPUs,
	}
}

func (alc *External) Allocate(logger logr.Logger, availableCPUs, preferredCPUs cpuset.CPUSet, count int) (cpuset.CPUSet, error) {
	candidates := preferredCPUs.Intersection(availableCPUs)
	if candidates.Size() < count {
		return cpuset.New(), fmt.Errorf(
			"cannot satisfy request: need %d CPUs from preferred <%s> restricted to available <%s>, only %d candidate(s)",
			count, preferredCPUs.String(), availableCPUs.String(), candidates.Size(),
		)
	}
	// The opaque cpuset is the preferred hint for the full request, which may
	// expand into several results (count>1).
	// Out of the preferred set, we need to select `count` CPUs for this result
	// out of the hint, restricted to what is still available for it.
	// The selection process doesn't matter as long as it is idempotent,
	// and therefore stable.
	// The simplest approach implemented here, reminiscing of kubelet herd of
	// managers, is to pick the lowest-numbered CPUs first.
	// It's paramount to note this is the simplest solution: we don't need to
	// do like kubelet does, nor the lowest numbers are specially important.
	// The only requirement is to have an idempotent selection.
	// Finally, the specific CPUs picked per result don't matter because
	// the driver applies the union across the claim.
	return cpuset.New(candidates.List()[:count]...), nil
}

func (alc *External) GetPreferredCPUs(logger logr.Logger, allocation *resourceapi.AllocationResult, alloc resourceapi.DeviceRequestAllocationResult) (cpuset.CPUSet, error) {
	preferred, ok, err := getOpaqueCPUSet(logger, alc.driverName, allocation, alloc)
	if err != nil {
		return cpuset.New(), err
	}
	if !ok {
		return cpuset.New(), fmt.Errorf("no opaque cpuset configuration found for allocation request %q", alloc.Request)
	}
	// A count>1 request expands into several results; the opaque cpuset must match
	// the sum of their capacities, since the driver applies the union of all results.
	total, err := requestTotalCPUs(allocation, alc.driverName, alloc.Request)
	if err != nil {
		return cpuset.New(), err
	}
	if err := validateOpaqueCPUSet(preferred, alc.managedCPUs, alc.reservedCPUs, alc.sharedOnlyCPUs, total); err != nil {
		return cpuset.New(), err
	}
	return preferred, nil
}

func (alc *External) Validate(cpus, assignedCPUs, preparedCPUs cpuset.CPUSet) error {
	// Verify cores do not overlap with other devices assigned in this same claim/batch
	if cpus.Intersection(assignedCPUs).Size() > 0 {
		return fmt.Errorf("requested CPUs %s from preferred CPUs are already assigned to another device in this claim", cpus.String())
	}
	// Verify cores do not overlap with other active claims already prepared on this node
	if cpus.Intersection(preparedCPUs).Size() > 0 {
		return fmt.Errorf("requested CPUs %s from preferred CPUs conflict with already allocated claims", cpus.String())
	}
	return nil
}

func getOpaqueCPUSet(logger logr.Logger, driverName string, allocation *resourceapi.AllocationResult, alloc resourceapi.DeviceRequestAllocationResult) (cpuset.CPUSet, bool, error) {
	if allocation == nil {
		return cpuset.New(), false, nil
	}
	// ConfigForResult applies the DRA spec matching rules: an empty 'requests' field
	// targets all requests, and a parent request name also targets its subrequests.
	configs := resourceclaim.ConfigForResult(allocation.Devices.Config, alloc)
	var matchedConfig *resourceapi.DeviceAllocationConfiguration
	matchCount := 0

	for i := range configs {
		config := &configs[i]
		if config.Opaque.Driver != driverName {
			continue
		}
		if config.Source != resourceapi.AllocationConfigSourceClaim {
			return cpuset.New(), false, fmt.Errorf("opaque config: configuration from DeviceClass is not supported by this driver, custom cpusets must be defined per ResourceClaim request")
		}
		matchedConfig = config
		matchCount++
	}

	if matchCount != 1 {
		return cpuset.New(), false, fmt.Errorf("opaque config: request %q is targeted by %d configurations, must be targeted by exactly 1", alloc.Request, matchCount)
	}

	// Return the matched config if found
	if matchedConfig != nil && len(matchedConfig.Opaque.Parameters.Raw) > 0 {
		parsedCPUSet, err := allocationapi.ParseOpaqueConfig(matchedConfig.Opaque.Parameters.Raw)
		if err != nil {
			return cpuset.New(), false, err
		}
		logger.V(4).Info("found cpuset override in opaque CPU set", "request", alloc.Request, "cpuset", parsedCPUSet.String())
		return parsedCPUSet, true, nil
	}

	return cpuset.New(), false, nil
}

func validateOpaqueCPUSet(opaqueCPUs, managedCPUs, reservedCPUs, sharedOnlyCPUs cpuset.CPUSet, total int) error {
	// Verify the opaque cpuset covers exactly the request's total CPU capacity.
	if opaqueCPUs.Size() != total {
		return fmt.Errorf("opaque cpuset size %d does not match the request total of %d CPUs", opaqueCPUs.Size(), total)
	}
	// Verify CPUs are represented in the validated topology and therefore can
	// be allocated by this driver.
	if !opaqueCPUs.IsSubsetOf(managedCPUs) {
		unmanagedCPUs := opaqueCPUs.Difference(managedCPUs)
		return fmt.Errorf("requested CPUs %s from preferred CPUs are not managed by this driver: %s", opaqueCPUs.String(), unmanagedCPUs.String())
	}
	// Verify CPUs are not part of the reservedCPUs config passed to the driver
	reservedOverlap := opaqueCPUs.Intersection(reservedCPUs)
	if reservedOverlap.Size() > 0 {
		return fmt.Errorf("requested CPUs %s from preferred CPUs contain reserved cores: %s", opaqueCPUs.String(), reservedOverlap.String())
	}
	// Verify CPUs are not part of the sharedOnlyCPUs config passed to the driver
	sharedOnlyOverlap := opaqueCPUs.Intersection(sharedOnlyCPUs)
	if sharedOnlyOverlap.Size() > 0 {
		return fmt.Errorf("requested CPUs %s from preferred CPUs contain shared-only cores: %s", opaqueCPUs.String(), sharedOnlyOverlap.String())
	}
	return nil
}

// requestTotalCPUs sums the CPU capacity consumed across every result belonging to the same request.
func requestTotalCPUs(allocation *resourceapi.AllocationResult, driverName, request string) (int, error) {
	if allocation == nil {
		return 0, fmt.Errorf("cannot compute request total: nil allocation")
	}
	total := 0
	for _, r := range allocation.Devices.Results {
		if r.Driver != driverName || r.Request != request {
			continue
		}
		count, err := device.ConsumedCPUCount(r, driverName)
		if err != nil {
			return 0, err
		}
		total += count
	}
	return total, nil
}
