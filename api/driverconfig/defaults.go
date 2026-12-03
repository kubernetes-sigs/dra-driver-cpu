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

const (
	// DefaultKubeletRootDir is the standard kubelet root directory, so behaviour is
	// unchanged unless the kubelet --root-dir is relocated.
	DefaultKubeletRootDir = "/var/lib/kubelet"

	DefaultCheckpointDir = "/run/dra-driver-cpu"

	DefaultBindAddress = ":8080"
)

// Default is authoritative for internal runtime defaults.
// Versioned APIs are expected to partially overlap there, and the
// configuration merge logic will take care of reconciliation.
func Default() Config {
	return Config{
		CPUDeviceMode:  CPU_DEVICE_MODE_GROUPED,
		GroupBy:        GROUP_BY_NUMA_NODE,
		Allocator:      ModeCPUManager,
		KubeletRootDir: DefaultKubeletRootDir,
		BindAddress:    DefaultBindAddress,
		CheckpointDir:  DefaultCheckpointDir,
	}
}
