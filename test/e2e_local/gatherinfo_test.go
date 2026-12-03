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

package e2e_local

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	gatherinfoapi "github.com/kubernetes-sigs/dra-driver-cpu/api/gatherinfo/v1"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"sigs.k8s.io/yaml"
)

type gatherinfoConfigTestCase struct {
	config        string
	expectedError string
}

var _ = ginkgo.DescribeTable("[Local] dracpu gatherinfo configuration validation",
	func(ctx ginkgo.SpecContext, tc gatherinfoConfigTestCase) {
		hostRoot := ginkgo.GinkgoT().TempDir()
		writeGatherinfoHostFixture(hostRoot, "hostnameOverride: gatherinfo-fixture\n"+tc.config)

		cmdCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		// #nosec G204 -- the executable is the pre-built project binary; arguments are fixed.
		cmd := exec.CommandContext(cmdCtx, binPath, "gatherinfo", "--stdout")
		cmd.Env = append(os.Environ(), "HOST_ROOT="+hostRoot)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()

		if tc.expectedError != "" {
			gomega.Expect(err).To(gomega.BeAssignableToTypeOf(&exec.ExitError{}),
				"expected a CLI failure; stdout: %s; stderr: %s", out, stderr.String())
			gomega.Expect(cmd.ProcessState.ExitCode()).To(gomega.Equal(1))
			gomega.Expect(out).To(gomega.BeEmpty(), "invalid settings must not produce a report")
			gomega.Expect(stderr.String()).To(gomega.ContainSubstring("read driver configuration"))
			gomega.Expect(stderr.String()).To(gomega.ContainSubstring(tc.expectedError))
			return
		}

		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "stderr: %s", stderr.String())
		var report gatherinfoapi.Report
		gomega.Expect(yaml.Unmarshal(out, &report)).To(gomega.Succeed())
		gomega.Expect(report.LayoutVersion).To(gomega.Equal("v1"))
		gomega.Expect(report.DriverConfig.HostnameOverride).To(gomega.Equal("gatherinfo-fixture"))
		gomega.Expect(report.CPUDetails.Topology.NumCPUs).To(gomega.Equal(1))
		gomega.Expect(report.CPUDetails.CPUs).To(gomega.HaveLen(1))
		gomega.Expect(report.CPUDetails.CPUs[0].CPUID).To(gomega.Equal(0))
	},
	ginkgo.Entry("collects a valid configuration", gatherinfoConfigTestCase{
		config: "cpuDeviceMode: grouped\n",
	}),
	ginkgo.Entry("retains known settings with an unknown field", gatherinfoConfigTestCase{
		config: "unknownField: true\n",
	}),
	ginkgo.Entry("rejects invalid settings even with an unknown field", gatherinfoConfigTestCase{
		config:        "unknownField: true\ncpuDeviceMode: invalid\n",
		expectedError: `invalid cpuDeviceMode "invalid"`,
	}),
	ginkgo.Entry("rejects an invalid device mode", gatherinfoConfigTestCase{
		config:        "cpuDeviceMode: invalid\n",
		expectedError: `invalid cpuDeviceMode "invalid"`,
	}),
	ginkgo.Entry("rejects an invalid grouping", gatherinfoConfigTestCase{
		config:        "groupBy: invalid\n",
		expectedError: `invalid groupBy "invalid"`,
	}),
	ginkgo.Entry("rejects an invalid allocator", gatherinfoConfigTestCase{
		config:        "allocator: invalid\n",
		expectedError: `invalid allocator "invalid"`,
	}),
	ginkgo.Entry("rejects an invalid reclaim policy", gatherinfoConfigTestCase{
		config:        "forceImmediateSharedCPUReclaim: invalid\n",
		expectedError: `invalid forceImmediateSharedCPUReclaim "invalid"`,
	}),
)

func writeGatherinfoHostFixture(hostRoot, config string) {
	ginkgo.GinkgoHelper()

	for name, data := range map[string]string{
		"proc/42/comm":                                              "dracpu\n",
		"proc/42/cmdline":                                           "/dracpu\x00--config=/etc/dracpu/config.yaml\x00",
		"driver-root/etc/dracpu/config.yaml":                        config,
		"sys/devices/system/cpu/online":                             "0\n",
		"sys/devices/system/cpu/smt/control":                        "off\n",
		"sys/devices/system/node/node0/cpulist":                     "0\n",
		"sys/devices/system/cpu/cpu0/topology/physical_package_id":  "0\n",
		"sys/devices/system/cpu/cpu0/topology/cluster_id":           "0\n",
		"sys/devices/system/cpu/cpu0/topology/core_id":              "0\n",
		"sys/devices/system/cpu/cpu0/topology/thread_siblings_list": "0\n",
		"sys/devices/system/cpu/cpu0/cache/index3/level":            "3\n",
		"sys/devices/system/cpu/cpu0/cache/index3/shared_cpu_list":  "0\n",
		"sys/devices/system/cpu/cpu0/cache/index3/id":               "0\n",
	} {
		name = filepath.Join(hostRoot, name)
		gomega.Expect(os.MkdirAll(filepath.Dir(name), 0755)).To(gomega.Succeed())
		gomega.Expect(os.WriteFile(name, []byte(data), 0600)).To(gomega.Succeed())
	}
	gomega.Expect(os.MkdirAll(filepath.Join(hostRoot, "sys/devices/system/cpu/cpu0/node0"), 0755)).To(gomega.Succeed())
	gomega.Expect(os.Symlink(filepath.Join(hostRoot, "driver-root"), filepath.Join(hostRoot, "proc/42/root"))).To(gomega.Succeed())
}
