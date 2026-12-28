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

package gatherinfo

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	gatherinfoapi "github.com/kubernetes-sigs/dra-driver-cpu/api/gatherinfo/v1"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/buildinfo"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/driverconfig"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/cpuinfo"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/sysfs"
	"sigs.k8s.io/yaml"
)

const driverProcessName = "dracpu"

type Options struct {
	OutputParentDir   string
	DriverCmdlinePath string
}

func Run(args []string, opts Options, logger logr.Logger) error {
	fs := flag.NewFlagSet("dracpu gatherinfo", flag.ContinueOnError)
	outputDir := fs.String("output-dir", opts.OutputParentDir, "Parent directory for debug artifacts (default: temporary directory)")
	emitStdout := fs.Bool("stdout", false, "Write the YAML report to stdout instead of a file")
	bestEffort := fs.Bool("best-effort", false, "Allow partial reports and plain host sysfs fallback when driver configuration or its overlay is unavailable")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *emitStdout && *outputDir != "" {
		return fmt.Errorf("--stdout and --output-dir cannot be used together")
	}

	report, err := collectReport(logger, opts, *bestEffort)
	if err != nil {
		return err
	}

	for _, warning := range report.Warnings {
		logger.Info("debug info collection warning", "warning", warning)
	}

	if *emitStdout {
		return writeYAML(os.Stdout, report)
	}

	outputFile, outputPath, err := createOutputFile(*outputDir, time.Now(), os.Getpid())
	if err != nil {
		return err
	}
	if err := writeReportFile(outputFile, outputPath, report); err != nil {
		return err
	}

	logger.Info("debug info collected", "path", outputPath)
	return nil
}

func (o Options) driverCmdlinePath() (string, error) {
	if o.DriverCmdlinePath != "" {
		return o.DriverCmdlinePath, nil
	}
	return defaultDriverCmdlinePath()
}

func defaultDriverCmdlinePath() (string, error) {
	cmdlinePath, err := findDriverCmdlinePath(cpuinfo.ProcfsRoot(), driverProcessName)
	if err != nil {
		return "", fmt.Errorf("failed to find running %q process: %w", driverProcessName, err)
	}
	return cmdlinePath, nil
}

func findDriverCmdlinePath(procRoot, processName string) (string, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return "", err
	}

	// "dracpu gatherinfo" runs the driver binary, so this process has the
	// driver's comm too. Read our PID through procRoot/self: procRoot can be
	// the host procfs, where os.Getpid() does not apply.
	self, err := os.Readlink(filepath.Join(procRoot, "self"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read the PID of this process from %s/self: %w", procRoot, err)
	}

	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == self {
			continue
		}
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}

		processRoot := filepath.Join(procRoot, entry.Name())
		comm, err := os.ReadFile(filepath.Join(processRoot, "comm"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(comm)) != processName {
			continue
		}
		cmdlinePath := filepath.Join(processRoot, "cmdline")
		// Another "dracpu gatherinfo" or "dracpu introspect" run shares the
		// driver's comm as well. The driver rejects root flags combined with a
		// subcommand, so a process whose command line names a subcommand is
		// not the driver.
		if cmdline, err := readCmdlineFile(cmdlinePath); err == nil && runsSubcommand(cmdline) {
			continue
		}
		return cmdlinePath, nil
	}

	return "", fmt.Errorf("process %q not found under %s", processName, procRoot)
}

// runsSubcommand reports whether cmdline starts a dracpu subcommand rather
// than the driver: like flag.Parse, the first argument that is not a flag (or
// any argument after "--") is a subcommand.
func runsSubcommand(cmdline []string) bool {
	if len(cmdline) < 2 {
		return false
	}
	switch arg := cmdline[1]; {
	case arg == "--":
		return len(cmdline) > 2
	case arg == "-" || !strings.HasPrefix(arg, "-"):
		return true
	default:
		return false
	}
}

func createOutputFile(parentDir string, now time.Time, pid int) (*os.File, string, error) {
	fileName := fmt.Sprintf("dracpu-gatherinfo-%s-%d.yaml", now.Format("20060102-150405"), pid)
	if parentDir == "" {
		f, err := os.CreateTemp("", "dracpu-gatherinfo-*.yaml")
		if err != nil {
			return nil, "", fmt.Errorf("failed to create temp file: %w", err)
		}
		return f, f.Name(), nil
	}

	parentDir = filepath.Clean(parentDir)
	if err := os.MkdirAll(parentDir, 0755); err != nil {
		return nil, "", fmt.Errorf("failed to create output dir: %w", err)
	}

	outputPath := filepath.Join(parentDir, fileName)
	f, err := os.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, "", fmt.Errorf("output file already exists: %s", outputPath)
		}
		return nil, "", fmt.Errorf("failed to open %s: %w", outputPath, err)
	}
	return f, outputPath, nil
}

func collectReport(logger logr.Logger, opts Options, bestEffort bool) (gatherinfoapi.Report, error) {
	report := gatherinfoapi.Report{
		ToolVersion:   readToolVersion(),
		LayoutVersion: gatherinfoapi.LayoutVersion,
	}
	driverCmdlinePath, err := opts.driverCmdlinePath()
	var driverConfig driverconfig.Config
	if err == nil {
		driverConfig, err = driverconfig.Resolve(logger, []driverconfig.Source{
			ConfigSource{DriverCmdlinePath: driverCmdlinePath},
		})
	}

	sfs := sysfs.Host()
	if err != nil {
		if !bestEffort {
			return gatherinfoapi.Report{}, fmt.Errorf("collect driver configuration (use --best-effort for host-only diagnostics): %w", err)
		}
		report.Warnings = append(report.Warnings, fmt.Sprintf("driverConfig unavailable; cpuDetails uses host sysfs without a driver overlay: %v", err))
	} else {
		report.DriverConfig = makeDriverConfigSnapshot(driverConfig)
		overlayPath := driverConfig.SysFSOverlay
		if overlayPath != "" {
			overlayPath = driverFilesystemPath(driverCmdlinePath, overlayPath)
		}
		overlayFS, overlayErr := sysfs.NewOverlayFromFile(sfs, overlayPath)
		if overlayErr != nil {
			if !bestEffort {
				return gatherinfoapi.Report{}, fmt.Errorf("load configured sysfs overlay %q (use --best-effort for plain host CPU details): %w", driverConfig.SysFSOverlay, overlayErr)
			}
			report.Warnings = append(report.Warnings, fmt.Sprintf("cpuDetails uses host sysfs because configured overlay %q could not be loaded; check the overlay file in the driver's filesystem: %v", driverConfig.SysFSOverlay, overlayErr))
		} else {
			sfs = overlayFS
		}
	}
	sys := cpuinfo.NewSystemCPUInfo(sfs)

	topology, err := sys.GetCPUTopology(logger)
	if err != nil {
		return gatherinfoapi.Report{}, fmt.Errorf("failed to get CPU topology: %w", err)
	}

	cpus, err := sys.GetCPUInfos(logger)
	if err != nil {
		return gatherinfoapi.Report{}, fmt.Errorf("failed to get CPU infos: %w", err)
	}

	report.CPUDetails = gatherinfoapi.CPUDetails{
		Topology: makeTopologySummary(topology),
		CPUs:     makeCPUList(cpus),
	}
	return report, nil
}

// makeDriverConfigSnapshot keeps the report independent of internal configuration changes.
func makeDriverConfigSnapshot(cfg driverconfig.Config) gatherinfoapi.DriverConfig {
	return gatherinfoapi.DriverConfig{
		Kubeconfig:                            cfg.Kubeconfig,
		HostnameOverride:                      cfg.HostnameOverride,
		BindAddress:                           cfg.BindAddress,
		ReservedCPUs:                          cfg.ReservedCPUs,
		SharedOnlyCPUs:                        cfg.SharedOnlyCPUs,
		CPUDeviceMode:                         string(cfg.CPUDeviceMode),
		GroupBy:                               string(cfg.CPUGroupMode),
		ExposePCIeRoots:                       cfg.ExposePCIeRoots,
		SysFSOverlay:                          cfg.SysFSOverlay,
		KubeletRootDir:                        cfg.KubeletRootDir,
		CheckpointDir:                         cfg.CheckpointDir,
		PublishNodeAllocatableResourceMapping: cfg.PublishNodeAllocatableResourceMapping,
		Allocator:                             string(cfg.Allocator),
		ForceImmediateSharedCPUReclaim:        cfg.ForceImmediateSharedCPUReclaim.String(),
	}
}

// driverFilesystemPath resolves a path in the running driver's mount namespace.
// The cmdline file and the root/cwd links are siblings under /proc/<pid>.
func driverFilesystemPath(driverCmdlinePath, name string) string {
	processDir := filepath.Dir(driverCmdlinePath)
	if filepath.IsAbs(name) {
		return filepath.Join(processDir, "root", strings.TrimPrefix(filepath.Clean(name), string(filepath.Separator)))
	}

	// /proc/<pid>/cwd is a symlink, so path traversal must happen after that symlink has been resolved.
	// e.g cwd/../overlay.yaml must refer to the parent of the driver's working directory, not /proc/<pid>/overlay.yaml.
	return filepath.Join(processDir, "cwd") + string(filepath.Separator) + name
}

func makeTopologySummary(topology *cpuinfo.CPUTopology) gatherinfoapi.TopologySummary {
	if topology == nil {
		return gatherinfoapi.TopologySummary{}
	}

	return gatherinfoapi.TopologySummary{
		NumCPUs:        topology.NumCPUs,
		NumCores:       topology.NumCores,
		NumUncoreCache: topology.NumUncoreCache,
		NumSockets:     topology.NumSockets,
		NumNUMANodes:   topology.NumNUMANodes,
		SMTEnabled:     topology.SMTEnabled,
	}
}

func makeCPUList(cpus []cpuinfo.CPUInfo) []gatherinfoapi.CPU {
	out := make([]gatherinfoapi.CPU, 0, len(cpus))
	for _, info := range cpus {
		cpu := gatherinfoapi.CPU{
			CPUID:          info.CpuID,
			CoreID:         info.CoreID,
			SocketID:       info.SocketID,
			ClusterID:      info.ClusterID,
			NUMANodeID:     info.NUMANodeID,
			NUMANodeCPUSet: info.NumaNodeCPUSet.String(),
			Sibling:        info.SiblingCPUID,
			UncoreCacheID:  info.UncoreCacheID,
		}
		if coreType := info.CoreType.String(); coreType != "" {
			cpu.CoreType = coreType
		}
		out = append(out, cpu)
	}
	return out
}

// ConfigSource resolves files in the driver's mount namespace because the
// collector may run outside the driver container.
type ConfigSource struct {
	DriverCmdlinePath string
}

func (ConfigSource) Name() string {
	return "gatherinfo"
}

func (cs ConfigSource) Apply(logger logr.Logger, cfg *driverconfig.Config) error {
	cmdline, err := readCmdlineFile(cs.DriverCmdlinePath)
	if err != nil {
		return fmt.Errorf("read driver command line %q; verify the driver is running and procfs is readable: %w", cs.DriverCmdlinePath, err)
	}
	if len(cmdline) == 0 {
		return fmt.Errorf("driver command line is empty in %q; verify the driver is running and retry", cs.DriverCmdlinePath)
	}

	if filepath.Base(cmdline[0]) != driverProcessName {
		return fmt.Errorf("driver executable %q in %q is not %q; verify the driver process and retry", cmdline[0], cs.DriverCmdlinePath, driverProcessName)
	}

	fs := flag.NewFlagSet("detect-driver-config", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	confSrc, err := driverconfig.FromFlags(fs)
	if err != nil {
		return fmt.Errorf("initialize driver configuration flags: %w", err)
	}
	var configFile string
	fs.StringVar(&configFile, "config", "", "")
	if err := fs.Parse(knownConfigArgs(fs, cmdline[1:])); err != nil {
		return fmt.Errorf("parse driver command line %q; use a gatherinfo binary matching the running driver version: %w", cs.DriverCmdlinePath, err)
	}

	if configFile != "" {
		configPath := driverFilesystemPath(cs.DriverCmdlinePath, configFile)
		if err := driverconfig.FromFile(configPath).Apply(logger, cfg); err != nil {
			return fmt.Errorf("load driver configuration %q; check the file is readable and valid in the driver's filesystem: %w", configFile, err)
		}
	}

	// flags applied last so they win over file values
	if err := confSrc.Apply(logger, cfg); err != nil {
		return fmt.Errorf("apply detected driver flags: %w", err)
	}
	return nil
}

func readCmdlineFile(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}

	parts := strings.Split(string(data), "\x00")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts, nil
}

// knownConfigArgs filters /proc/1/cmdline down to flags registered in fs.
func knownConfigArgs(fs *flag.FlagSet, args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		name, hasValue, isFlag := splitFlag(arg)
		if !isFlag {
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			// Skip an unknown flag's separate value (e.g. "--v 4") unless
			// the next token starts a new flag.
			if !hasValue && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
			continue
		}
		out = append(out, arg)
		if !hasValue && !isBoolFlag(f) && i+1 < len(args) {
			out = append(out, args[i+1])
			i++
		}
	}
	return out
}

// boolFlag mirrors the unexported interface checked by Go's flag package to
// identify boolean flags that do not take a separate command-line argument.
type boolFlag interface {
	IsBoolFlag() bool
}

func isBoolFlag(f *flag.Flag) bool {
	if bf, ok := f.Value.(boolFlag); ok {
		return bf.IsBoolFlag()
	}
	return false
}

func splitFlag(arg string) (name string, hasValue bool, ok bool) {
	if !strings.HasPrefix(arg, "-") || arg == "-" {
		return "", false, false
	}
	name = strings.TrimLeft(arg, "-")
	if name == "" {
		return "", false, false
	}
	if key, _, found := strings.Cut(name, "="); found {
		return key, true, true
	}
	return name, false, true
}

func readToolVersion() gatherinfoapi.ToolVersion {
	info := buildinfo.Read()
	return gatherinfoapi.ToolVersion{
		GoVersion:   info.GoVersion,
		VCSRevision: info.VCSRevision,
		VCSTime:     info.VCSTime,
	}
}

func writeReportFile(f *os.File, path string, v any) error {
	err := writeYAML(f, v)
	if closeErr := f.Close(); err == nil && closeErr != nil {
		err = fmt.Errorf("failed to close %s: %w", path, closeErr)
	}
	if err != nil {
		if removeErr := os.Remove(path); removeErr != nil && !os.IsNotExist(removeErr) {
			return errors.Join(err, fmt.Errorf("failed to clean up %s: %w", path, removeErr))
		}
		return err
	}
	return nil
}

func writeYAML(w io.Writer, v any) error {
	data, err := marshalYAML(v)
	if err != nil {
		return fmt.Errorf("failed to marshal YAML: %w", err)
	}
	if _, err := w.Write(data); err != nil {
		return fmt.Errorf("failed to write YAML: %w", err)
	}
	return nil
}

func marshalYAML(v any) ([]byte, error) {
	data, err := yaml.Marshal(v)
	if err != nil {
		return nil, err
	}

	// Keep each node report self-delimited so callers can append multiple outputs.
	doc := append([]byte("---\n"), data...)
	if len(doc) == 0 || doc[len(doc)-1] != '\n' {
		doc = append(doc, '\n')
	}
	return doc, nil
}
