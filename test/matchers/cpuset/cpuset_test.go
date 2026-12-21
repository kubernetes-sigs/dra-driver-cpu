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

package cpuset

import (
	"testing"

	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/discovery"
	"github.com/onsi/gomega/types"
	"k8s.io/utils/cpuset"
)

func TestMatchers(t *testing.T) {
	tests := []struct {
		name    string
		matcher types.GomegaMatcher
		actual  cpuset.CPUSet
		want    bool
	}{
		{
			name:    "Equal matches the same set",
			matcher: Equal(cpuset.New(0, 2)),
			actual:  cpuset.New(0, 2),
			want:    true,
		},
		{
			name:    "Equal rejects a different set",
			matcher: Equal(cpuset.New(0, 2)),
			actual:  cpuset.New(0, 3),
			want:    false,
		},
		{
			name:    "BeSubsetOf accepts a subset",
			matcher: BeSubsetOf(cpuset.New(0, 1, 2)),
			actual:  cpuset.New(0, 2),
			want:    true,
		},
		{
			name:    "BeSubsetOf rejects a set with an extra CPU",
			matcher: BeSubsetOf(cpuset.New(0, 1, 2)),
			actual:  cpuset.New(0, 3),
			want:    false,
		},
		{
			name:    "HaveNoOverlapWith accepts disjoint sets",
			matcher: HaveNoOverlapWith(cpuset.New(2, 3)),
			actual:  cpuset.New(0, 1),
			want:    true,
		},
		{
			name:    "HaveNoOverlapWith rejects overlapping sets",
			matcher: HaveNoOverlapWith(cpuset.New(2, 3)),
			actual:  cpuset.New(1, 2),
			want:    false,
		},
		{
			name:    "HaveSize accepts the expected size",
			matcher: HaveSize(2),
			actual:  cpuset.New(0, 5),
			want:    true,
		},
		{
			name:    "HaveSize rejects a different size",
			matcher: HaveSize(2),
			actual:  cpuset.New(0),
			want:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.matcher.Match(tc.actual)
			if err != nil {
				t.Fatalf("Matcher.Match() error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Matcher.Match() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBeDistributedAcrossNUMANodes(t *testing.T) {
	numaInfo := map[int]discovery.DRACPUNUMAInfo{
		0: {CPUs: cpuset.New(0, 1, 2)},
		1: {CPUs: cpuset.New(3, 4, 5)},
	}

	tests := []struct {
		name           string
		actual         cpuset.CPUSet
		expectedSpread int
		want           bool
	}{
		{
			name:           "even distribution across two nodes",
			actual:         cpuset.New(0, 3),
			expectedSpread: 2,
			want:           true,
		},
		{
			name:           "counts differing by one are accepted",
			actual:         cpuset.New(0, 1, 3),
			expectedSpread: 2,
			want:           true,
		},
		{
			name:           "skewed distribution is rejected",
			actual:         cpuset.New(0, 1, 2, 3),
			expectedSpread: 2,
			want:           false,
		},
		{
			name:           "wrong number of active nodes is rejected",
			actual:         cpuset.New(0, 1),
			expectedSpread: 2,
			want:           false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BeDistributedAcrossNUMANodes(numaInfo, tc.expectedSpread).Match(tc.actual)
			if got != tc.want {
				t.Fatalf("Matcher.Match() = %v, want %v (error: %v)", got, tc.want, err)
			}
			if !got && err == nil {
				t.Fatal("Matcher.Match() rejected the set without explaining why")
			}
		})
	}
}
