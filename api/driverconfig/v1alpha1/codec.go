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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	strictjson "sigs.k8s.io/json"
	"sigs.k8s.io/yaml"
)

// TODO: add `func Encode(cfg *Config) ([]byte, error)` when we have consumers

func Decode(data []byte) (*Config, error) {
	jsonData, err := yaml.YAMLToJSONStrict(data)
	if err != nil {
		return nil, fmt.Errorf("convert configuration YAML to JSON: %w", err)
	}
	var wire struct {
		Config
		APIVersion json.RawMessage `json:"apiVersion"`
		// Shadow Config.FeatureGates with *bool values so YAML/JSON null entries
		// are caught instead of silently decoding to false.
		FeatureGates map[string]*bool `json:"featureGates"`
	}
	strictErrors, err := strictjson.UnmarshalStrict(jsonData, &wire)
	if err != nil {
		return nil, fmt.Errorf("decode %s configuration: %w", APIVersion, err)
	}
	if err := handleStrictErrors(strictErrors); err != nil {
		return nil, err
	}

	if wire.APIVersion != nil {
		var version string
		if err := json.Unmarshal(wire.APIVersion, &version); err != nil {
			return nil, fmt.Errorf("apiVersion must be a string such as %q: %w", APIVersion, err)
		}
		if version != APIVersion {
			return nil, fmt.Errorf("unsupported apiVersion %s: use %q with this decoder", wire.APIVersion, APIVersion)
		}
	}
	// Reject null gate values instead of decoding them as false, matching the
	// JSON schema while keeping top-level null omitted and Config.FeatureGates plain.
	if wire.FeatureGates != nil {
		var errs []error
		gates := make(map[string]bool, len(wire.FeatureGates))
		for _, feature := range slices.Sorted(maps.Keys(wire.FeatureGates)) {
			val := wire.FeatureGates[feature]
			if val == nil {
				errs = append(errs, fmt.Errorf("featureGates.%s must be a boolean (true or false), not null", feature))
				continue
			}
			gates[feature] = *val
		}
		if len(errs) > 0 {
			return nil, errors.Join(errs...)
		}
		wire.Config.FeatureGates = gates
	}
	return &wire.Config, nil
}

func handleStrictErrors(strictErrors []error) error {
	var errs []error
	for _, err := range strictErrors {
		if fieldErr, ok := errors.AsType[strictjson.FieldError](err); ok {
			for name, guidance := range excludedFields {
				if strings.EqualFold(fieldErr.FieldPath(), name) {
					err = fmt.Errorf(
						"field %q is not configurable via the config file; %s: %w",
						fieldErr.FieldPath(), guidance, err,
					)
					break
				}
			}
		}
		errs = append(errs, err) // don't lose errors we don't need to augment
	}
	if len(strictErrors) != 0 {
		return fmt.Errorf("check %s configuration field names: %w", APIVersion, errors.Join(errs...))
	}
	return nil
}

var excludedFields = map[string]string{
	"bindAddress":                           "use helm chart's healthzPort instead",
	"exposePCIeRoots":                       "use featureGates.DRAListTypeAttributes instead",
	"kubeletRootDir":                        "use the chart's top-level kubeletRootDir value, or --kubelet-root-dir when running the binary directly",
	"publishNodeAllocatableResourceMapping": "use featureGates.DRANodeAllocatableResources instead",
}
