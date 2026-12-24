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

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/stretchr/testify/require"
)

func TestGenerateDriverConfigSchema_CoversAllFields(t *testing.T) {
	out, err := GenerateDriverConfigSchema()
	if err != nil {
		t.Fatalf("GenerateDriverConfigSchema() error: %v", err)
	}

	var doc struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("unmarshaling generated schema: %v", err)
	}

	typ := reflect.TypeFor[Config]()
	for field := range typ.Fields() {
		jsonName, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if jsonName == "" || jsonName == "-" {
			continue
		}
		_, present := doc.Properties[jsonName]
		if !present {
			t.Errorf("Config field %q (json key %q) is missing from the generated schema", field.Name, jsonName)
		}
	}
}

// TestConfigDeclaresExplicitJSONNames pins the shape canonicalConfigKeys reads.
//
// That helper takes direct fields and explicit tag names, which is all Config
// has. encoding/json resolves more than that -- it promotes an embedded
// struct's fields, matches an untagged field by its Go name, and reads
// `json:"-,"` as a field literally named "-" rather than an ignored one -- so a
// field of any of those shapes would be settable through a config file while
// the helper had never heard of it, which is the gap it exists to close.
//
// Enforced here rather than reimplemented there: a partial copy of that
// resolution would have to be kept in step with the standard library by hand,
// and this fails at build time the moment Config grows a shape it does not
// cover.
func TestConfigDeclaresExplicitJSONNames(t *testing.T) {
	// Seeded rather than empty: apiVersion is not a Config field, so nothing in
	// the loop would collide with it, but buildConfMap reads and strips it before
	// the decoder runs. A field claiming that name would pass every check here
	// and then never be settable from a file at all.
	byName := map[string]string{"apiVersion": "the schema property buildConfMap strips"}
	for field := range reflect.TypeFor[Config]().Fields() {
		if field.Anonymous {
			t.Errorf("field %q is embedded; canonicalConfigKeys reads direct fields only, "+
				"so the fields promoted out of it would not be in the canonical set", field.Name)
			continue
		}
		if field.PkgPath != "" {
			continue // unexported, so the decoder cannot reach it either
		}
		tag, tagged := field.Tag.Lookup("json")
		if !tagged {
			t.Errorf("field %q has no json tag; the decoder would match it by its Go name, "+
				"which is not what canonicalConfigKeys collects", field.Name)
			continue
		}
		name, _, hasOptions := strings.Cut(tag, ",")
		if name == "-" {
			if hasOptions {
				t.Errorf(`field %q is tagged json:"-,", which names it "-" rather than `+
					`ignoring it; canonicalConfigKeys reads it as ignored`, field.Name)
			}
			continue
		}
		if name == "" {
			t.Errorf("field %q has an empty json name; the decoder would match it by its "+
				"Go name, which is not what canonicalConfigKeys collects", field.Name)
			continue
		}
		for other, otherField := range byName {
			if strings.EqualFold(name, other) {
				t.Errorf("json names %q (%s) and %q (%s) fold onto each other, so one of them "+
					"could never be spelled canonically", name, field.Name, other, otherField)
			}
		}
		byName[name] = field.Name
	}
}

// The chart owns the kubelet root, since its hostPath mounts render from the
// same value, so it stays out of the schema like bindAddress and exposePCIeRoots.
func TestGenerateDriverConfigSchema_ExcludesKubeletRootDir(t *testing.T) {
	out, err := GenerateDriverConfigSchema()
	if err != nil {
		t.Fatalf("GenerateDriverConfigSchema: %v", err)
	}

	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(out, &schema); err != nil {
		t.Fatalf("unmarshal generated schema: %v\n%s", err, out)
	}

	if _, ok := schema.Properties["kubeletRootDir"]; ok {
		t.Errorf("kubeletRootDir must not appear in the generated schema; got:\n%s", out)
	}
}

func TestGenerateDriverConfigSchema_Validation(t *testing.T) {
	raw, err := GenerateDriverConfigSchema()
	require.NoError(t, err)

	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal(raw, &schema))
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://example.com/"})
	require.NoError(t, err)

	for _, tc := range []struct {
		name    string
		data    string
		wantErr bool
	}{
		{name: "valid featureGates", data: `{"apiVersion":"v1alpha1","featureGates":{"DRAListTypeAttributes":true,"DRANodeAllocatableResources":false}}`},
		{name: "empty featureGates", data: `{"featureGates":{}}`},
		{name: "null featureGates", data: `{"featureGates":null}`, wantErr: true},
		{name: "null feature gate value", data: `{"featureGates":{"DRAListTypeAttributes":null}}`, wantErr: true},
		{name: "non-object featureGates", data: `{"featureGates":true}`, wantErr: true},
		{name: "unknown feature gate", data: `{"featureGates":{"UnknownGate":true}}`, wantErr: true},
		{name: "miscased feature gate", data: `{"featureGates":{"dralisttypeattributes":true}}`, wantErr: true},
		{name: "non-boolean feature gate value", data: `{"featureGates":{"DRAListTypeAttributes":"true"}}`, wantErr: true},
		{name: "removed publishNodeAllocatableResourceMapping", data: `{"publishNodeAllocatableResourceMapping":true}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var instance any
			require.NoError(t, json.Unmarshal([]byte(tc.data), &instance))
			err := resolved.Validate(instance)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}
