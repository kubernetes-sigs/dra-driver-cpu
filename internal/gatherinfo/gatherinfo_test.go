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

package gatherinfo_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	"github.com/kubernetes-sigs/dra-driver-cpu/api/driverconfig"
	gatherinfoapi "github.com/kubernetes-sigs/dra-driver-cpu/api/gatherinfo/v1"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/gatherinfo"
	"sigs.k8s.io/yaml"
)

func TestRunWritesReportFile(t *testing.T) {
	setupFakeHostWithConfig(t, "reservedCPUs: \"4-7\"\ncpuDeviceMode: individual\ngroupBy: unused\nhostnameOverride: node-a\n", "--v=4", "--logging-format=json")

	outputDir := filepath.Join(t.TempDir(), "reports")
	err := gatherinfo.Run([]string{"--output-dir=" + outputDir}, gatherinfo.Options{}, logr.Discard())
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	entries, err := os.ReadDir(outputDir)
	if err != nil {
		t.Fatalf("failed to read output dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d output files, want 1", len(entries))
	}
	outputName := entries[0].Name()
	if entries[0].IsDir() || !strings.HasPrefix(outputName, "dracpu-gatherinfo-") || !strings.HasSuffix(outputName, ".yaml") {
		t.Fatalf("unexpected output file name %q", outputName)
	}

	data, err := os.ReadFile(filepath.Join(outputDir, outputName))
	if err != nil {
		t.Fatalf("failed to read output file: %v", err)
	}
	report := readReport(t, data)
	assertCommonReport(t, report)

	if report.DriverConfig.ReservedCPUs != "4-7" {
		t.Fatalf("reservedCPUs = %q, want 4-7", report.DriverConfig.ReservedCPUs)
	}
	if report.DriverConfig.CPUDeviceMode != driverconfig.CPUDeviceModeIndividual {
		t.Fatalf("cpuDeviceMode = %q, want %q", report.DriverConfig.CPUDeviceMode, driverconfig.CPUDeviceModeIndividual)
	}
	if report.DriverConfig.GroupBy != "unused" {
		t.Fatalf("groupBy = %q, want unused", report.DriverConfig.GroupBy)
	}
	if report.DriverConfig.HostnameOverride != "node-a" {
		t.Fatalf("hostnameOverride = %q, want node-a", report.DriverConfig.HostnameOverride)
	}
}

func TestRunWritesReportToStdout(t *testing.T) {
	setupFakeHostWithConfig(t, "groupBy: socket\n")

	stdout, err := captureStdout(t, func() error {
		return gatherinfo.Run([]string{"--stdout"}, gatherinfo.Options{}, logr.Discard())
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	report := readReport(t, []byte(stdout))
	assertCommonReport(t, report)
	if report.DriverConfig.GroupBy != driverconfig.GroupBySocket {
		t.Fatalf("groupBy = %q, want %q", report.DriverConfig.GroupBy, driverconfig.GroupBySocket)
	}
	if got := report.DriverConfig.CheckpointDir; got != "/run/dra-driver-cpu" {
		t.Fatalf("checkpointDir = %q, want /run/dra-driver-cpu", got)
	}
}

func TestRunAppliesDriverSysFSOverlayWithUnknownConfigField(t *testing.T) {
	driverRoot := t.TempDir()
	overlayPath := "/etc/dra-driver-cpu/sysfs-overlay.yaml"
	writeTestFile(t, filepath.Join(driverRoot, strings.TrimPrefix(overlayPath, "/")), []byte(`
/sys/devices/system/cpu/smt/control: "on\n"
/sys/devices/system/cpu/cpu0/topology/physical_package_id: "7\n"
`))
	configPath := "/etc/dra-driver-cpu/driver-config.yaml"
	writeTestFile(t, filepath.Join(driverRoot, strings.TrimPrefix(configPath, "/")), []byte("sysfsOverlay: "+overlayPath+"\nunknownField: true\n"))
	hostRoot := setupFakeHost(t, []byte("/dracpu\x00--config="+configPath+"\x00"))
	if err := os.Symlink(driverRoot, filepath.Join(hostRoot, "proc", "42", "root")); err != nil {
		t.Fatalf("create driver root link: %v", err)
	}

	stdout, err := captureStdout(t, func() error {
		return gatherinfo.Run([]string{"--stdout"}, gatherinfo.Options{}, logr.Discard())
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	report := readReport(t, []byte(stdout))
	if got := report.DriverConfig.SysFSOverlay; got != overlayPath {
		t.Fatalf("sysfsOverlay = %q, want %q", got, overlayPath)
	}
	if !report.CPUDetails.Topology.SMTEnabled {
		t.Error("smtEnabled = false, want true from overlay")
	}
	if got := report.CPUDetails.CPUs[0].SocketID; got != 7 {
		t.Errorf("socketID = %d, want 7 from overlay", got)
	}
}

func TestRunAppliesDriverSysFSOverlayFromParentRelativePath(t *testing.T) {
	driverRoot := t.TempDir()
	driverCWD := filepath.Join(driverRoot, "work")
	if err := os.MkdirAll(driverCWD, 0755); err != nil {
		t.Fatalf("create driver working directory: %v", err)
	}

	overlayPath := "../config/sysfs-overlay.yaml"
	writeTestFile(t, filepath.Join(driverRoot, "config", "sysfs-overlay.yaml"), []byte(`
/sys/devices/system/cpu/cpu0/topology/physical_package_id: "7\n"
`))
	writeTestFile(t, filepath.Join(driverCWD, "driver-config.yaml"), []byte("sysfsOverlay: "+overlayPath+"\n"))
	hostRoot := setupFakeHost(t, []byte("/dracpu\x00--config=driver-config.yaml\x00"))
	if err := os.Symlink(driverCWD, filepath.Join(hostRoot, "proc", "42", "cwd")); err != nil {
		t.Fatalf("create driver cwd link: %v", err)
	}

	stdout, err := captureStdout(t, func() error {
		return gatherinfo.Run([]string{"--stdout"}, gatherinfo.Options{}, logr.Discard())
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	report := readReport(t, []byte(stdout))
	if got := report.DriverConfig.SysFSOverlay; got != overlayPath {
		t.Fatalf("sysfsOverlay = %q, want %q", got, overlayPath)
	}
	if got := report.CPUDetails.CPUs[0].SocketID; got != 7 {
		t.Errorf("socketID = %d, want 7 from overlay", got)
	}
}

// setupFakeHostWithConfig fakes a driver whose config file holds config and
// whose command line carries extraArgs.
func setupFakeHostWithConfig(t *testing.T, config string, extraArgs ...string) {
	t.Helper()

	driverRoot := t.TempDir()
	configPath := "/etc/dracpu/config.yaml"
	writeTestFile(t, filepath.Join(driverRoot, strings.TrimPrefix(configPath, "/")), []byte(config))

	cmdline := "/dracpu\x00--config=" + configPath + "\x00"
	for _, arg := range extraArgs {
		cmdline += arg + "\x00"
	}
	hostRoot := setupFakeHost(t, []byte(cmdline))
	if err := os.Symlink(driverRoot, filepath.Join(hostRoot, "proc", "42", "root")); err != nil {
		t.Fatalf("create driver root link: %v", err)
	}
}

func TestRunFailsWhenDriverProcessIsMissing(t *testing.T) {
	setupFakeHost(t, nil)

	_, err := captureStdout(t, func() error {
		return gatherinfo.Run([]string{"--stdout"}, gatherinfo.Options{}, logr.Discard())
	})
	if err == nil {
		t.Fatal("Run succeeded, want error")
	}
	if !strings.Contains(err.Error(), `failed to find running "dracpu" process`) {
		t.Fatalf("error = %v, want missing dracpu process error", err)
	}
}

// TestRunReadsConfigFile: config-file values and CLI flags appear in the report when --config is used.
func TestRunReadsConfigFile(t *testing.T) {
	driverRoot := t.TempDir()
	configPath := "/etc/dra-driver-cpu/driver-config.yaml"
	writeTestFile(t, filepath.Join(driverRoot, strings.TrimPrefix(configPath, "/")), []byte("reservedCPUs: \"2-3\"\ncheckpointDir: /custom/checkpoints\n"))

	cases := []struct {
		name                string
		args                []string
		wantExposePCIeRoots bool
		wantKubeletRootDir  string
	}{
		{
			name: "equals config flag",
			args: []string{"--config=" + configPath},
		},
		{
			name:                "valueless bool flag before config flag",
			args:                []string{"--expose-pcie-roots", "--config", configPath},
			wantExposePCIeRoots: true,
		},
		{
			name:                "valueless bool flag with unknown and spaced flags",
			args:                []string{"--expose-pcie-roots", "--v", "4", "--kubelet-root-dir", "/var/lib/custom-kubelet", "--config", configPath},
			wantExposePCIeRoots: true,
			wantKubeletRootDir:  "/var/lib/custom-kubelet",
		},
		{
			name: "explicit bool false overrides valueless flag",
			args: []string{"--expose-pcie-roots", "--expose-pcie-roots=false", "--config", configPath},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmdline := "/dracpu\x00" + strings.Join(tc.args, "\x00") + "\x00"
			hostRoot := setupFakeHost(t, []byte(cmdline))
			if err := os.Symlink(driverRoot, filepath.Join(hostRoot, "proc", "42", "root")); err != nil {
				t.Fatalf("create driver root link: %v", err)
			}

			stdout, err := captureStdout(t, func() error {
				return gatherinfo.Run([]string{"--stdout"}, gatherinfo.Options{}, logr.Discard())
			})
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}

			report := readReport(t, []byte(stdout))
			if report.DriverConfig.ReservedCPUs != "2-3" {
				t.Fatalf("reservedCPUs = %q, want 2-3 (from config file)", report.DriverConfig.ReservedCPUs)
			}
			if got := report.DriverConfig.CheckpointDir; got != "/custom/checkpoints" {
				t.Fatalf("checkpointDir = %q, want /custom/checkpoints (from config file)", got)
			}
			if report.DriverConfig.ExposePCIeRoots != tc.wantExposePCIeRoots {
				t.Errorf("exposePCIeRoots = %v, want %v", report.DriverConfig.ExposePCIeRoots, tc.wantExposePCIeRoots)
			}
			if tc.wantKubeletRootDir != "" && report.DriverConfig.KubeletRootDir != tc.wantKubeletRootDir {
				t.Errorf("kubeletRootDir = %q, want %q", report.DriverConfig.KubeletRootDir, tc.wantKubeletRootDir)
			}
		})
	}
}

func TestRunReportsSharedCPUReclaimPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
		want   string
	}{
		{
			name: "omitted",
			want: "auto",
		},
		{
			name:   "null",
			config: "forceImmediateSharedCPUReclaim: null\n",
			want:   "auto",
		},
		{
			name:   "auto",
			config: "forceImmediateSharedCPUReclaim: auto\n",
			want:   "auto",
		},
		{
			name:   "enabled",
			config: "forceImmediateSharedCPUReclaim: enabled\n",
			want:   "enabled",
		},
		{
			name:   "disabled",
			config: "forceImmediateSharedCPUReclaim: disabled\n",
			want:   "disabled",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupFakeHostWithConfig(t, "reservedCPUs: \"2-3\"\n"+tc.config)
			stdout, err := captureStdout(t, func() error {
				return gatherinfo.Run([]string{"--stdout"}, gatherinfo.Options{}, testr.New(t))
			})
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}
			report := readReport(t, []byte(stdout))
			assertCommonReport(t, report)
			if report.DriverConfig.ForceImmediateSharedCPUReclaim != tc.want {
				t.Errorf("forceImmediateSharedCPUReclaim = %q, want %q", report.DriverConfig.ForceImmediateSharedCPUReclaim, tc.want)
			}
			if !strings.Contains(stdout, "forceImmediateSharedCPUReclaim: "+tc.want+"\n") {
				t.Errorf("report does not serialize forceImmediateSharedCPUReclaim as %q: %s", tc.want, stdout)
			}
			if report.DriverConfig.ReservedCPUs != "2-3" {
				t.Errorf("reservedCPUs = %q, want 2-3 (from config file)", report.DriverConfig.ReservedCPUs)
			}
		})
	}
}

func TestRunConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		config  string
		wantErr string
	}{
		{
			name:    "invalid mode",
			config:  "cpuDeviceMode: invalid\n",
			wantErr: `invalid cpuDeviceMode "invalid"`,
		},
		{
			name:    "empty mode",
			config:  "cpuDeviceMode: \"\"\n",
			wantErr: `invalid cpuDeviceMode ""`,
		},
		{
			name:    "invalid grouping",
			config:  "groupBy: invalid\n",
			wantErr: `invalid groupBy "invalid"`,
		},
		{
			name:    "empty grouping",
			config:  "groupBy: \"\"\n",
			wantErr: `invalid groupBy ""`,
		},
		{
			name:    "invalid allocator",
			config:  "allocator: invalid\n",
			wantErr: `invalid allocator "invalid"`,
		},
		{
			name:    "empty allocator",
			config:  "allocator: \"\"\n",
			wantErr: `invalid allocator ""`,
		},
		{
			name:    "invalid reclaim policy",
			config:  "forceImmediateSharedCPUReclaim: invalid\n",
			wantErr: `invalid forceImmediateSharedCPUReclaim "invalid"`,
		},
		{
			name:    "empty reclaim policy",
			config:  "forceImmediateSharedCPUReclaim: \"\"\n",
			wantErr: `invalid forceImmediateSharedCPUReclaim ""`,
		},
		{
			name:    "invalid effective combination",
			config:  "groupBy: machine\n",
			wantErr: `invalid allocator "cpumanager" with groupBy "machine"`,
		},
		{
			name:   "undecodable YAML still tolerated",
			config: "allocator: [\n",
		},
		{
			name:   "unknown field still tolerated",
			config: "unknownField: true\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupFakeHostWithConfig(t, tc.config)
			stdout, err := captureStdout(t, func() error {
				return gatherinfo.Run([]string{"--stdout"}, gatherinfo.Options{}, testr.New(t))
			})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Run failed: %v", err)
				}
				assertCommonReport(t, readReport(t, []byte(stdout)))
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Run error = %v, want %q", err, tc.wantErr)
			}
			if stdout != "" {
				t.Errorf("Run emitted a report for invalid settings: %s", stdout)
			}
		})
	}
}

func TestRunRejectsStdoutWithOutputDir(t *testing.T) {
	err := gatherinfo.Run([]string{"--stdout", "--output-dir=/tmp"}, gatherinfo.Options{}, logr.Discard())
	if err == nil {
		t.Fatal("Run succeeded, want error")
	}
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()

	original := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("failed to create stdout pipe: %v", err)
	}

	os.Stdout = writer
	runErr := fn()
	os.Stdout = original

	closeErr := writer.Close()
	data, readErr := io.ReadAll(reader)
	readerCloseErr := reader.Close()

	return string(data), errors.Join(runErr, closeErr, readErr, readerCloseErr)
}

func readReport(t *testing.T, data []byte) gatherinfoapi.Report {
	t.Helper()

	if !strings.HasPrefix(string(data), "---\n") {
		t.Fatalf("yaml output does not start with document marker: %q", string(data))
	}

	var report gatherinfoapi.Report
	if err := yaml.Unmarshal(data, &report); err != nil {
		t.Fatalf("failed to unmarshal report YAML: %v", err)
	}
	return report
}

func assertCommonReport(t *testing.T, report gatherinfoapi.Report) {
	t.Helper()

	if report.LayoutVersion != gatherinfoapi.LayoutVersion {
		t.Fatalf("layoutVersion = %q, want %q", report.LayoutVersion, gatherinfoapi.LayoutVersion)
	}
	if report.CPUDetails.Topology.NumCPUs != 1 {
		t.Fatalf("numCPUs = %d, want 1", report.CPUDetails.Topology.NumCPUs)
	}
	if report.CPUDetails.Topology.NumCores != 1 {
		t.Fatalf("numCores = %d, want 1", report.CPUDetails.Topology.NumCores)
	}
	if report.CPUDetails.Topology.NumUncoreCache != 1 {
		t.Fatalf("numUncoreCache = %d, want 1", report.CPUDetails.Topology.NumUncoreCache)
	}
	if report.CPUDetails.Topology.NumSockets != 1 {
		t.Fatalf("numSockets = %d, want 1", report.CPUDetails.Topology.NumSockets)
	}
	if report.CPUDetails.Topology.NumNUMANodes != 1 {
		t.Fatalf("numNUMANodes = %d, want 1", report.CPUDetails.Topology.NumNUMANodes)
	}
	if report.CPUDetails.Topology.SMTEnabled {
		t.Fatal("smtEnabled = true, want false")
	}
	if len(report.CPUDetails.CPUs) != 1 {
		t.Fatalf("got %d CPUs, want 1", len(report.CPUDetails.CPUs))
	}

	cpu := report.CPUDetails.CPUs[0]
	if cpu.CPUID != 0 {
		t.Fatalf("cpuID = %d, want 0", cpu.CPUID)
	}
	if cpu.CoreID != 0 {
		t.Fatalf("coreID = %d, want 0", cpu.CoreID)
	}
	if cpu.SocketID != 0 {
		t.Fatalf("socketID = %d, want 0", cpu.SocketID)
	}
	if cpu.ClusterID != 0 {
		t.Fatalf("clusterID = %d, want 0", cpu.ClusterID)
	}
	if cpu.NUMANodeID != 0 {
		t.Fatalf("numaNodeID = %d, want 0", cpu.NUMANodeID)
	}
	if cpu.NUMANodeCPUSet != "0" {
		t.Fatalf("numaNodeCPUSet = %q, want 0", cpu.NUMANodeCPUSet)
	}
	if cpu.Sibling != -1 {
		t.Fatalf("sibling = %d, want -1", cpu.Sibling)
	}
	if cpu.CoreType != "standard" {
		t.Fatalf("coreType = %q, want standard", cpu.CoreType)
	}
	if cpu.UncoreCacheID != 0 {
		t.Fatalf("uncoreCacheID = %d, want 0", cpu.UncoreCacheID)
	}
}

func setupFakeHost(t *testing.T, driverCmdline []byte) string {
	t.Helper()

	hostRoot := t.TempDir()
	t.Setenv("HOST_ROOT", hostRoot)

	writeTestFile(t, filepath.Join(hostRoot, "proc", "1", "comm"), []byte("pause\n"))
	writeTestFile(t, filepath.Join(hostRoot, "proc", "1", "cmdline"), []byte("/pause\x00"))
	if driverCmdline != nil {
		writeTestFile(t, filepath.Join(hostRoot, "proc", "42", "comm"), []byte("dracpu\n"))
		writeTestFile(t, filepath.Join(hostRoot, "proc", "42", "cmdline"), driverCmdline)
	}

	writeTestFile(t, filepath.Join(hostRoot, "sys", "devices", "system", "cpu", "online"), []byte("0\n"))
	writeTestFile(t, filepath.Join(hostRoot, "sys", "devices", "system", "cpu", "smt", "control"), []byte("off\n"))
	writeTestFile(t, filepath.Join(hostRoot, "sys", "devices", "system", "node", "node0", "cpulist"), []byte("0\n"))
	writeTestFile(t, filepath.Join(hostRoot, "sys", "devices", "system", "cpu", "cpu0", "topology", "physical_package_id"), []byte("0\n"))
	writeTestFile(t, filepath.Join(hostRoot, "sys", "devices", "system", "cpu", "cpu0", "topology", "cluster_id"), []byte("0\n"))
	writeTestFile(t, filepath.Join(hostRoot, "sys", "devices", "system", "cpu", "cpu0", "topology", "core_id"), []byte("0\n"))
	writeTestFile(t, filepath.Join(hostRoot, "sys", "devices", "system", "cpu", "cpu0", "topology", "thread_siblings_list"), []byte("0\n"))
	writeTestFile(t, filepath.Join(hostRoot, "sys", "devices", "system", "cpu", "cpu0", "cache", "index3", "level"), []byte("3\n"))
	writeTestFile(t, filepath.Join(hostRoot, "sys", "devices", "system", "cpu", "cpu0", "cache", "index3", "shared_cpu_list"), []byte("0\n"))
	writeTestFile(t, filepath.Join(hostRoot, "sys", "devices", "system", "cpu", "cpu0", "cache", "index3", "id"), []byte("0\n"))

	if err := os.MkdirAll(filepath.Join(hostRoot, "sys", "devices", "system", "cpu", "cpu0", "node0"), 0755); err != nil {
		t.Fatalf("failed to create CPU NUMA node dir: %v", err)
	}

	return hostRoot
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("failed to create parent dir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatalf("failed to write %s: %v", path, err)
	}
}
