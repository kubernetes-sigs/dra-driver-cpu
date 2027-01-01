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
	driverconfigv1alpha1 "github.com/kubernetes-sigs/dra-driver-cpu/api/driverconfig/v1alpha1"
	gatherinfoapi "github.com/kubernetes-sigs/dra-driver-cpu/api/gatherinfo/v1"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/gatherinfo"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestRunWritesReportFile(t *testing.T) {
	setupFakeHostWithConfig(t, "reservedCPUs: \"4-7\"\nsharedOnlyCPUs: \"6-7\"\ncpuDeviceMode: individual\ngroupBy: socket\nhostnameOverride: node-a\n", "--v=4", "--logging-format=json")

	outputDir := filepath.Join(t.TempDir(), "reports")
	err := gatherinfo.Run([]string{"--output-dir=" + outputDir}, gatherinfo.Options{}, testr.New(t))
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
	if report.DriverConfig.SharedOnlyCPUs != "6-7" {
		t.Fatalf("sharedOnlyCPUs = %q, want 6-7", report.DriverConfig.SharedOnlyCPUs)
	}
	if report.DriverConfig.CPUDeviceMode != string(driverconfigv1alpha1.CPUDeviceModeIndividual) {
		t.Fatalf("cpuDeviceMode = %q, want %q", report.DriverConfig.CPUDeviceMode, string(driverconfigv1alpha1.CPUDeviceModeIndividual))
	}
	// FIXME: gatherinfo does not preserve correctly raw values. Wrong values (e.g. "unused") would make the test fail, while it still should pass
	if report.DriverConfig.GroupBy != "socket" {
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
	if report.DriverConfig.GroupBy != string(driverconfigv1alpha1.CPUGroupModeSocket) {
		t.Fatalf("groupBy = %q, want %q", report.DriverConfig.GroupBy, string(driverconfigv1alpha1.CPUGroupModeSocket))
	}
	if got := report.DriverConfig.CheckpointDir; got != "/run/dra-driver-cpu" {
		t.Fatalf("checkpointDir = %q, want /run/dra-driver-cpu", got)
	}
}

func TestRunMatchesV1ReportFixture(t *testing.T) {
	driverRoot := t.TempDir()
	writeTestFile(t, filepath.Join(driverRoot, "config.yaml"), []byte(`
apiVersion: v1alpha1
kubeconfig: /file/kubeconfig
hostnameOverride: node-a
reservedCPUs: 4-7
sharedOnlyCPUs: 6-7
cpuDeviceMode: grouped
groupBy: socket
sysfsOverlay: /overlay.yaml
checkpointDir: /custom/checkpoints
publishNodeAllocatableResourceMapping: true
allocator: external
forceImmediateSharedCPUReclaim: enabled
`))
	writeTestFile(t, filepath.Join(driverRoot, "overlay.yaml"), []byte("{}\n"))
	hostRoot := setupFakeHost(t, []byte("/dracpu\x00--config=/config.yaml\x00--kubeconfig=/flag/kubeconfig\x00--bind-address=:9090\x00--kubelet-root-dir=/custom/kubelet\x00--expose-pcie-roots\x00"))
	require.NoError(t, os.Symlink(driverRoot, filepath.Join(hostRoot, "proc", "42", "root")))

	for _, args := range [][]string{{"--stdout"}, {"--stdout", "--best-effort"}} {
		stdout, err := captureStdout(t, func() error {
			return gatherinfo.Run(args, gatherinfo.Options{}, testr.New(t))
		})
		require.NoError(t, err)
		assertCommonReport(t, readReport(t, []byte(stdout)))

		var got map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(stdout), &got))
		require.Contains(t, got, "toolVersion")
		// Build metadata varies with the toolchain and checkout.
		delete(got, "toolVersion")

		data, err := os.ReadFile(filepath.Join("testdata", "report-v1.yaml"))
		require.NoError(t, err)
		var want map[string]any
		require.NoError(t, yaml.Unmarshal(data, &want))
		require.Equal(t, want, got)
	}
}

func TestRunReportsSharedCPUReclaimPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
		want   string
	}{
		{name: "default", want: "auto"},
		{name: "explicit auto", config: "forceImmediateSharedCPUReclaim: auto\n", want: "auto"},
		{name: "enabled", config: "forceImmediateSharedCPUReclaim: enabled\n", want: "enabled"},
		{name: "disabled", config: "forceImmediateSharedCPUReclaim: disabled\n", want: "disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupFakeHostWithConfig(t, tc.config)
			stdout, err := captureStdout(t, func() error {
				return gatherinfo.Run([]string{"--stdout"}, gatherinfo.Options{}, testr.New(t))
			})
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}
			assertCommonReport(t, readReport(t, []byte(stdout)))

			var report struct {
				DriverConfig map[string]any `json:"driverConfig"`
			}
			if err := yaml.Unmarshal([]byte(stdout), &report); err != nil {
				t.Fatalf("unmarshal report YAML: %v", err)
			}
			if got := report.DriverConfig["forceImmediateSharedCPUReclaim"]; got != tc.want {
				t.Fatalf("forceImmediateSharedCPUReclaim = %v, want %q", got, tc.want)
			}
		})
	}
}

func TestRunAppliesDriverSysFSOverlay(t *testing.T) {
	driverRoot := t.TempDir()
	overlayPath := "/etc/dra-driver-cpu/sysfs-overlay.yaml"
	writeTestFile(t, filepath.Join(driverRoot, strings.TrimPrefix(overlayPath, "/")), []byte(`
/sys/devices/system/cpu/smt/control: "on\n"
/sys/devices/system/cpu/cpu0/topology/physical_package_id: "7\n"
`))
	configPath := "/etc/dra-driver-cpu/driver-config.yaml"
	writeTestFile(t, filepath.Join(driverRoot, strings.TrimPrefix(configPath, "/")), []byte("sysfsOverlay: "+overlayPath+"\n"))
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
func setupFakeHostWithConfig(t *testing.T, config string, extraArgs ...string) string {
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
	return hostRoot
}

func TestRunCollectsHostWhenDriverProcessIsMissing(t *testing.T) {
	setupFakeHost(t, nil)
	for _, args := range [][]string{{"--stdout"}, {"--stdout", "--best-effort=false"}} {
		stdout, err := captureStdout(t, func() error {
			return gatherinfo.Run(args, gatherinfo.Options{}, testr.New(t))
		})
		require.ErrorContains(t, err, `failed to find running "dracpu" process`)
		require.Empty(t, stdout)
	}
	stdout, err := captureStdout(t, func() error {
		return gatherinfo.Run([]string{"--stdout", "--best-effort"}, gatherinfo.Options{}, testr.New(t))
	})
	require.NoError(t, err)
	assertHostOnlyReport(t, []byte(stdout), `failed to find running "dracpu" process`)
}

func TestRunOmitsUnreliableDriverConfig(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cmdline *string
		config  *string
		want    string
	}{
		{name: "missing command line", want: "read driver command line"},
		{name: "empty command line", cmdline: new(""), want: "command line is empty"},
		{name: "unexpected executable", cmdline: new("/other\x00"), want: "not \"dracpu\""},
		{name: "invalid flag value", cmdline: new("/dracpu\x00--expose-pcie-roots=invalid\x00"), want: "parse driver command line"},
		{name: "missing flag value", cmdline: new("/dracpu\x00--config\x00"), want: "parse driver command line"},
		{name: "missing config file", cmdline: new("/dracpu\x00--config=/missing.yaml\x00"), want: "load driver configuration"},
		{name: "unsupported version", config: new("apiVersion: v99\nreservedCPUs: 2-3\n"), want: "unsupported apiVersion"},
		{name: "unknown field", config: new("reservedCPUs: 2-3\nunknownSetting: true\n"), want: "unknownSetting"},
		{name: "malformed YAML", config: new("reservedCPUs: [\n"), want: "parsing"},
		{name: "invalid policy", config: new("forceImmediateSharedCPUReclaim: invalid\n"), want: "invalid forceImmediateSharedCPUReclaim"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts gatherinfo.Options
			if tc.config != nil {
				setupFakeHostWithConfig(t, *tc.config)
			} else {
				var cmdline []byte
				if tc.cmdline != nil {
					cmdline = []byte(*tc.cmdline)
				}
				hostRoot := setupFakeHost(t, cmdline)
				opts.DriverCmdlinePath = filepath.Join(hostRoot, "proc", "42", "cmdline")
			}

			for _, bestEffort := range []bool{false, true} {
				outputDir := t.TempDir()
				for _, args := range [][]string{{"--stdout"}, {"--output-dir=" + outputDir}} {
					if bestEffort {
						args = append(args, "--best-effort")
					}
					stdout, err := captureStdout(t, func() error {
						return gatherinfo.Run(args, opts, testr.New(t))
					})
					if !bestEffort {
						require.ErrorContains(t, err, tc.want)
						require.Empty(t, stdout)
						entries, err := os.ReadDir(outputDir)
						require.NoError(t, err)
						require.Empty(t, entries)
						continue
					}
					require.NoError(t, err)
					data := []byte(stdout)
					if args[0] != "--stdout" {
						require.Empty(t, stdout)
						entries, err := os.ReadDir(outputDir)
						require.NoError(t, err)
						require.Len(t, entries, 1)
						data, err = os.ReadFile(filepath.Join(outputDir, entries[0].Name()))
						require.NoError(t, err)
					}
					assertHostOnlyReport(t, data, tc.want)
				}
			}
		})
	}
}

func TestRunSkipsNonDriverProcesses(t *testing.T) {
	for _, tc := range []struct {
		name       string
		self       bool
		cmdline    string
		withDriver bool
	}{
		{name: "self only", self: true, cmdline: "/dracpu\x00"},
		{name: "self before driver", self: true, cmdline: "/dracpu\x00", withDriver: true},
		{name: "concurrent gatherinfo", cmdline: "/dracpu\x00gatherinfo\x00", withDriver: true},
		{name: "concurrent introspect", cmdline: "/dracpu\x00introspect\x00metrics\x00", withDriver: true},
		{name: "subcommand after separator", cmdline: "/dracpu\x00--\x00gatherinfo\x00", withDriver: true},
		{name: "subcommand only", cmdline: "/dracpu\x00gatherinfo\x00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var driverCmdline []byte
			if tc.withDriver {
				driverCmdline = []byte("/dracpu\x00--bind-address=:9191\x00")
			}
			hostRoot := setupFakeHost(t, driverCmdline)
			writeTestFile(t, filepath.Join(hostRoot, "proc", "10", "comm"), []byte("dracpu\n"))
			writeTestFile(t, filepath.Join(hostRoot, "proc", "10", "cmdline"), []byte(tc.cmdline))
			if tc.self {
				require.NoError(t, os.Symlink("10", filepath.Join(hostRoot, "proc", "self")))
			}
			args := []string{"--stdout"}
			if !tc.withDriver {
				args = append(args, "--best-effort")
			}
			stdout, err := captureStdout(t, func() error {
				return gatherinfo.Run(args, gatherinfo.Options{}, testr.New(t))
			})
			require.NoError(t, err)
			if tc.withDriver {
				report := readReport(t, []byte(stdout))
				require.Equal(t, ":9191", report.DriverConfig.BindAddress)
				require.Empty(t, report.Warnings)
			} else {
				assertHostOnlyReport(t, []byte(stdout), "not found")
			}
		})
	}
}

func TestRunFallsBackWhenOverlayCannotBeLoaded(t *testing.T) {
	for _, tc := range []struct {
		name    string
		overlay *string
	}{
		{name: "missing overlay"},
		{name: "malformed overlay", overlay: new("[\n")},
		{name: "invalid overlay value", overlay: new("/sys/devices/system/cpu/online: 1\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupFakeHostWithConfig(t, "sysfsOverlay: /overlay.yaml\n")
			if tc.overlay != nil {
				writeTestFile(t, filepath.Join(os.Getenv("HOST_ROOT"), "proc", "42", "root", "overlay.yaml"), []byte(*tc.overlay))
			}
			stdout, err := captureStdout(t, func() error {
				return gatherinfo.Run([]string{"--stdout"}, gatherinfo.Options{}, testr.New(t))
			})
			require.ErrorContains(t, err, "load configured sysfs overlay")
			require.Empty(t, stdout)
			stdout, err = captureStdout(t, func() error {
				return gatherinfo.Run([]string{"--stdout", "--best-effort"}, gatherinfo.Options{}, testr.New(t))
			})
			require.NoError(t, err)
			report := readReport(t, []byte(stdout))
			assertCommonReport(t, report)
			require.Equal(t, "/overlay.yaml", report.DriverConfig.SysFSOverlay)
			require.Len(t, report.Warnings, 1)
			require.Contains(t, report.Warnings[0], "host sysfs")
			require.Contains(t, report.Warnings[0], "/overlay.yaml")
		})
	}
}

func TestRunFailsWhenHostCollectionFails(t *testing.T) {
	hostRoot := setupFakeHost(t, []byte("/dracpu\x00"))
	writeTestFile(t, filepath.Join(hostRoot, "sys", "devices", "system", "cpu", "online"), []byte("invalid\n"))
	outputDir := t.TempDir()
	for _, args := range [][]string{{"--stdout"}, {"--stdout", "--best-effort"}, {"--output-dir=" + outputDir}, {"--output-dir=" + outputDir, "--best-effort"}} {
		stdout, err := captureStdout(t, func() error {
			return gatherinfo.Run(args, gatherinfo.Options{}, testr.New(t))
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "CPU topology")
		require.Empty(t, stdout)
	}
	entries, err := os.ReadDir(outputDir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestRunFailsWhenOutputCannotBeWritten(t *testing.T) {
	setupFakeHost(t, []byte("/dracpu\x00"))
	outputFile := filepath.Join(t.TempDir(), "not-a-directory")
	writeTestFile(t, outputFile, nil)
	for _, args := range [][]string{{"--output-dir=" + outputFile}, {"--output-dir=" + outputFile, "--best-effort"}} {
		err := gatherinfo.Run(args, gatherinfo.Options{}, testr.New(t))
		require.ErrorContains(t, err, "create output dir")
	}
}

// addSelfProcess adds the gatherinfo process itself to the fake procfs. It
// runs the driver binary, so its comm is "dracpu" too.
func addSelfProcess(t *testing.T, hostRoot, pid string) {
	t.Helper()

	procRoot := filepath.Join(hostRoot, "proc")
	writeTestFile(t, filepath.Join(procRoot, pid, "comm"), []byte("dracpu\n"))
	writeTestFile(t, filepath.Join(procRoot, pid, "cmdline"), []byte("/dracpu\x00gatherinfo\x00--stdout\x00"))
	if err := os.Symlink(pid, filepath.Join(procRoot, "self")); err != nil {
		t.Fatalf("create self link: %v", err)
	}
}

func TestRunFailsWhenOnlyItselfIsRunning(t *testing.T) {
	hostRoot := setupFakeHost(t, nil)
	addSelfProcess(t, hostRoot, "7")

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

func TestRunSkipsItselfWhenListedBeforeDriver(t *testing.T) {
	hostRoot := setupFakeHostWithConfig(t, "groupBy: socket\n")
	// /proc entries are read in name order, so "1234567" comes before "42".
	addSelfProcess(t, hostRoot, "1234567")

	stdout, err := captureStdout(t, func() error {
		return gatherinfo.Run([]string{"--stdout"}, gatherinfo.Options{}, logr.Discard())
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	report := readReport(t, []byte(stdout))
	if report.DriverConfig.GroupBy != string(driverconfigv1alpha1.CPUGroupModeSocket) {
		t.Fatalf("groupBy = %q, want %q from the driver config", report.DriverConfig.GroupBy, string(driverconfigv1alpha1.CPUGroupModeSocket))
	}
}

// addOtherSubcommandProcess adds another dracpu subcommand run (not this
// process) to the fake procfs. It shares the driver's comm.
func addOtherSubcommandProcess(t *testing.T, hostRoot, pid string, args ...string) {
	t.Helper()

	procRoot := filepath.Join(hostRoot, "proc")
	writeTestFile(t, filepath.Join(procRoot, pid, "comm"), []byte("dracpu\n"))
	cmdline := "/dracpu\x00" + strings.Join(args, "\x00") + "\x00"
	writeTestFile(t, filepath.Join(procRoot, pid, "cmdline"), []byte(cmdline))
}

func TestRunSkipsOtherSubcommandProcessesListedBeforeDriver(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "gatherinfo", args: []string{"gatherinfo", "--stdout"}},
		{name: "introspect", args: []string{"introspect", "metrics"}},
		{name: "subcommand after --", args: []string{"--", "gatherinfo"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hostRoot := setupFakeHostWithConfig(t, "groupBy: socket\n")
			addSelfProcess(t, hostRoot, "7")
			// Read in name order, "1234567" comes before the driver's "42".
			addOtherSubcommandProcess(t, hostRoot, "1234567", tc.args...)

			stdout, err := captureStdout(t, func() error {
				return gatherinfo.Run([]string{"--stdout"}, gatherinfo.Options{}, logr.Discard())
			})
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}

			report := readReport(t, []byte(stdout))
			if report.DriverConfig.GroupBy != string(driverconfigv1alpha1.CPUGroupModeSocket) {
				t.Fatalf("groupBy = %q, want %q from the driver config", report.DriverConfig.GroupBy, string(driverconfigv1alpha1.CPUGroupModeSocket))
			}
		})
	}
}

func TestRunFailsWhenOnlySubcommandProcessesAreRunning(t *testing.T) {
	hostRoot := setupFakeHost(t, nil)
	addSelfProcess(t, hostRoot, "7")
	addOtherSubcommandProcess(t, hostRoot, "8", "introspect", "metrics")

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

func assertHostOnlyReport(t *testing.T, data []byte, warning string) {
	t.Helper()
	report := readReport(t, data)
	assertCommonReport(t, report)
	require.Equal(t, gatherinfoapi.DriverConfig{}, report.DriverConfig)
	require.Len(t, report.Warnings, 1)
	require.Contains(t, report.Warnings[0], warning)
	require.Contains(t, report.Warnings[0], "host sysfs")
	var wire map[string]any
	require.NoError(t, yaml.Unmarshal(data, &wire))
	require.NotContains(t, wire, "driverConfig")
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
