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
	"errors"
	"fmt"
	"path/filepath"
)

// Validate performs the final validation of a Config object.
func (cfg Config) Validate() error {
	if err := validatePath(cfg.KubeletRootDir); err != nil {
		return fmt.Errorf("invalid kubelet root directory: %w", err)
	}
	if err := validatePath(cfg.CheckpointDir); err != nil {
		return fmt.Errorf("invalid checkpoint directory: %w", err)
	}
	if cfg.CPUDeviceMode == CPUDeviceModeGrouped && cfg.CPUGroupMode == CPUGroupModeMachine && cfg.Allocator != AllocatorExternal {
		return fmt.Errorf("invalid allocator %q with groupBy %q: must be %q", cfg.Allocator, cfg.CPUGroupMode, AllocatorExternal)
	}
	return nil
}

func validatePath(path string) error {
	if path == "" {
		return errors.New("path must not be empty")
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("path %q must be an absolute path", path)
	}
	return nil
}
