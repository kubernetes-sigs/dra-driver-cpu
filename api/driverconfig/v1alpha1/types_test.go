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
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// TestConfigDump_IncludesZeroValues: every Config json field appears in Dump,
// even at its zero value.
func TestConfigDump_IncludesZeroValues(t *testing.T) {
	out := Config{}.Dump()

	typ := reflect.TypeFor[Config]()
	for field := range typ.Fields() {
		jsonName, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if jsonName == "" || jsonName == "-" {
			continue
		}
		if !strings.Contains(out, jsonName+":") {
			t.Errorf("Config field %q (json key %q) is missing from Dump output:\n%s", field.Name, jsonName, out)
		}
	}
}

func TestSharedCPUReclaimPolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		data    string
		want    string
		dump    string
		wantErr bool
	}{
		{name: "omitted", data: `{}`, want: `{}`, dump: "auto"},
		{name: "null", data: `{"forceImmediateSharedCPUReclaim":null}`, want: `{}`, dump: "auto"},
		{name: "auto", data: `{"forceImmediateSharedCPUReclaim":"auto"}`, want: `{"forceImmediateSharedCPUReclaim":"auto"}`, dump: "auto"},
		{name: "enabled", data: `{"forceImmediateSharedCPUReclaim":"enabled"}`, want: `{"forceImmediateSharedCPUReclaim":"enabled"}`, dump: "enabled"},
		{name: "disabled", data: `{"forceImmediateSharedCPUReclaim":"disabled"}`, want: `{"forceImmediateSharedCPUReclaim":"disabled"}`, dump: "disabled"},
		{name: "boolean true", data: `{"forceImmediateSharedCPUReclaim":true}`, wantErr: true},
		{name: "boolean false", data: `{"forceImmediateSharedCPUReclaim":false}`, wantErr: true},
		{name: "number", data: `{"forceImmediateSharedCPUReclaim":1}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Decode([]byte(tc.data))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NoError(t, cfg.Validate())
			encoded, err := json.Marshal(cfg)
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(encoded))
			var dump map[string]any
			require.NoError(t, yaml.UnmarshalStrict([]byte(cfg.Dump()), &dump))
			require.Equal(t, tc.dump, dump["forceImmediateSharedCPUReclaim"])
		})
	}
}

func TestConfigDump_FeatureGates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		gates map[string]bool
		want  any
	}{
		{name: "nil"},
		{name: "DRAListTypeAttributes enabled", gates: map[string]bool{DRAListTypeAttributes: true}, want: map[string]any{DRAListTypeAttributes: true}},
		{name: "DRANodeAllocatableResources enabled", gates: map[string]bool{DRANodeAllocatableResources: true}, want: map[string]any{DRANodeAllocatableResources: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dump map[string]any
			require.NoError(t, yaml.UnmarshalStrict([]byte(Config{FeatureGates: tc.gates}.Dump()), &dump))
			require.Equal(t, tc.want, dump["featureGates"])
		})
	}
}
