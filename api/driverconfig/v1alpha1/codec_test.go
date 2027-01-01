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

package v1alpha1_test

import (
	"fmt"
	"testing"

	"github.com/kubernetes-sigs/dra-driver-cpu/api/driverconfig/v1alpha1"
	"github.com/stretchr/testify/require"
)

func TestDecodeExcludedFields(t *testing.T) {
	for _, tc := range []struct {
		field    string
		guidance []string
	}{
		{
			field:    "bindAddress",
			guidance: []string{"healthzPort"},
		},
		{
			field:    "bindaddress",
			guidance: []string{"healthzPort"},
		},
		{
			field:    "BINDADDRESS",
			guidance: []string{"healthzPort"},
		},
		{
			field:    "exposePCIeRoots",
			guidance: []string{"featureGates.DRAListTypeAttributes"},
		},
		{
			field:    "exposepcieroots",
			guidance: []string{"featureGates.DRAListTypeAttributes"},
		},
		{
			field:    "EXPOSEPCIEROOTS",
			guidance: []string{"featureGates.DRAListTypeAttributes"},
		},
		{
			field:    "kubeletRootDir",
			guidance: []string{"top-level kubeletRootDir", "--kubelet-root-dir"},
		},
		{
			field:    "kubeletrootdir",
			guidance: []string{"top-level kubeletRootDir", "--kubelet-root-dir"},
		},
		{
			field:    "KUBELETROOTDIR",
			guidance: []string{"top-level kubeletRootDir", "--kubelet-root-dir"},
		},
		{
			field:    "publishNodeAllocatableResourceMapping",
			guidance: []string{"featureGates.DRANodeAllocatableResources"},
		},
		{
			field:    "publishnodeallocatableresourcemapping",
			guidance: []string{"featureGates.DRANodeAllocatableResources"},
		},
		{
			field:    "PUBLISHNODEALLOCATABLERESOURCEMAPPING",
			guidance: []string{"featureGates.DRANodeAllocatableResources"},
		},
	} {
		t.Run(tc.field, func(t *testing.T) {
			cfg, err := v1alpha1.Decode([]byte(fmt.Sprintf(`{%q:null}`, tc.field)))
			require.Error(t, err)
			require.Nil(t, cfg)
			require.ErrorContains(t, err, fmt.Sprintf("field %q is not configurable via the config file", tc.field))
			for _, want := range tc.guidance {
				require.ErrorContains(t, err, want)
			}
		})
	}
}

func TestDecodeStrictErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want []string
	}{
		{
			name: "unrelated unknown field",
			data: `{"kubeconfig":"/valid/config","unknownSetting":1}`,
			want: []string{`unknown field "unknownSetting"`},
		},
		{
			name: "incorrect casing of a supported field",
			data: `{"ReservedCPUs":"0-3"}`,
			want: []string{`unknown field "ReservedCPUs"`},
		},
		{
			name: "excluded and unrelated fields retain both diagnostics",
			data: `{"bindAddress":":9090","unknownSetting":1}`,
			want: []string{`field "bindAddress" is not configurable via the config file`, "healthzPort", `unknown field "bindAddress"`, `unknown field "unknownSetting"`},
		},
		{
			name: "multiple excluded fields retain all guidance",
			data: `{"bindAddress":":9090","exposePCIeRoots":true,"kubeletRootDir":"/custom/kubelet"}`,
			want: []string{"healthzPort", "featureGates.DRAListTypeAttributes", "top-level kubeletRootDir", "--kubelet-root-dir"},
		},
		{
			name: "nested excluded name does not get top-level guidance",
			data: `{"unknownSetting":{"bindAddress":":9090"}}`,
			want: []string{`unknown field "unknownSetting"`},
		},
		{
			name: "duplicate field remains rejected",
			data: "reservedCPUs: \"0-3\"\nreservedCPUs: \"4-7\"\n",
			want: []string{"reservedCPUs"},
		},
		{
			name: "incorrect casing of featureGates",
			data: `{"FeatureGates":{"DRAListTypeAttributes":true}}`,
			want: []string{`unknown field "FeatureGates"`},
		},
		{
			name: "duplicate feature gate key is rejected",
			data: "featureGates:\n  DRAListTypeAttributes: true\n  DRAListTypeAttributes: false\n",
			want: []string{"DRAListTypeAttributes"},
		},
		{
			name: "string feature gate value is rejected",
			data: "featureGates:\n  DRAListTypeAttributes: \"true\"\n",
			want: []string{"decode v1alpha1 configuration", "featureGates"},
		},
		{
			name: "non-object featureGates is rejected",
			data: "featureGates: true\n",
			want: []string{"decode v1alpha1 configuration", "featureGates"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := v1alpha1.Decode([]byte(tc.data))
			require.Error(t, err)
			require.Nil(t, cfg)
			for _, want := range tc.want {
				require.ErrorContains(t, err, want)
			}
		})
	}
}

func TestDecodeFeatureGates(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want map[string]bool
	}{
		{
			name: "explicit true and false",
			data: "featureGates:\n  DRAListTypeAttributes: true\n  DRANodeAllocatableResources: false\n",
			want: map[string]bool{
				v1alpha1.DRAListTypeAttributes:       true,
				v1alpha1.DRANodeAllocatableResources: false,
			},
		},
		{
			name: "null value reads as false",
			data: "featureGates:\n  DRAListTypeAttributes:\n",
			want: map[string]bool{v1alpha1.DRAListTypeAttributes: false},
		},
		{
			name: "top-level null is omitted",
			data: "featureGates: null\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := v1alpha1.Decode([]byte(tc.data))
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.FeatureGates)
		})
	}
}
