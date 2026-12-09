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

package device

import (
	resourceapi "k8s.io/api/resource/v1"
)

const (
	AttributeSocketID   resourceapi.QualifiedName = "socketID"
	AttributeSMTEnabled resourceapi.QualifiedName = "smtEnabled"
	AttributeCacheL3ID  resourceapi.QualifiedName = "cacheL3ID"
	AttributeCoreType   resourceapi.QualifiedName = "coreType"
	// Physical core ID. SMT Siblings have the same coreID.
	AttributeCoreID resourceapi.QualifiedName = "coreID"
	// Logical CPU ID aka hardware thread. SMT Siblings have different cpuID.
	AttributeCPUID   resourceapi.QualifiedName = "cpuID"
	AttributeNumCPUs resourceapi.QualifiedName = "numCPUs"
	// AttributeAllocatedNumCPUs is a metadata-only attribute (not published in
	// ResourceSlice) that indicates how many CPUs were allocated to a specific
	// claim from a grouped device's capacity.
	AttributeAllocatedNumCPUs resourceapi.QualifiedName = "allocatedNumCPUs"
	// Set in linux cpuset(7) notation of all the cpuIDs in a grouped device.
	AttributeCPUIDs    resourceapi.QualifiedName = "cpuIDs"
	AttributeSMTLayout resourceapi.QualifiedName = "smtLayout"
)

// addCompatibilityAttributes add attributes to enable compatibility (e.g. alignment) with other
// DRA resource drivers leveraging attributes which are not kubernetes standard.
// This is the "staging area" which enables attribute sharing until (or before) they become standard.
func addCompatibilityAttributes(attrs map[resourceapi.QualifiedName]resourceapi.DeviceAttribute, numaID int64) {
	attrs["dra.net/numaNode"] = resourceapi.DeviceAttribute{IntValue: new(numaID)}
	attrs["numaNodeID"] = resourceapi.DeviceAttribute{IntValue: new(numaID)}
}
