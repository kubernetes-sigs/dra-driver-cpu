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
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/go-logr/logr/testr"
	"github.com/kubernetes-sigs/dra-driver-cpu/api/driverconfig/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newFlagSource creates a Flags Source handing the backing FlagSet transparently.
func newFlagSource(t *testing.T, args []string) Source {
	t.Helper()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	src, err := FromFlags(fs)
	require.NoError(t, err)
	require.NoError(t, fs.Parse(args))
	return src
}

// writeFile creates name with content inside dir and returns the full path.
func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	return path
}

// TestResolve_NoSources: no sources applies runtime and versioned defaults.
func TestResolve_NoSources(t *testing.T) {
	result, err := Resolve(testr.New(t), nil)

	require.NoError(t, err)
	assert.Equal(t, Config{
		BindAddress:    ":8080",
		CPUDeviceMode:  "grouped",
		CPUGroupMode:   "numanode",
		Allocator:      "cpumanager",
		KubeletRootDir: "/var/lib/kubelet",
		CheckpointDir:  "/run/dra-driver-cpu",
	}, result)
}

// TestResolve_FileOverridesDefaults: file values are applied when no CLI flags are set.
func TestResolve_FileOverridesDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgFile := writeFile(t, dir, "config.yaml", `
apiVersion: v1alpha1
cpuDeviceMode: individual
groupBy: socket
reservedCPUs: "0-3"
sharedOnlyCPUs: "2-5"
sysfsOverlay: /custom/sysfs
featureGates:
  DRANodeAllocatableResources: true
forceImmediateSharedCPUReclaim: enabled
checkpointDir: /custom/checkpoints/
`)

	result, err := Resolve(testr.New(t), []Source{
		FromFile(cfgFile),
	})

	require.NoError(t, err)
	assert.Equal(t, CPUDeviceModeIndividual, result.CPUDeviceMode)
	assert.Equal(t, CPUGroupModeSocket, result.CPUGroupMode)
	assert.Equal(t, "0-3", result.ReservedCPUs)
	assert.Equal(t, "2-5", result.SharedOnlyCPUs)
	assert.Equal(t, "/custom/sysfs", result.SysFSOverlay)
	assert.Equal(t, map[string]bool{
		DRANodeAllocatableResources: true,
	}, result.FeatureGates)
	assert.Equal(t, SharedCPUReclaimEnabled, result.ForceImmediateSharedCPUReclaim)
	assert.Equal(t, "/custom/checkpoints", result.CheckpointDir)
}

func TestResolve_CheckpointDirIsConfigFileOnly(t *testing.T) {
	fs := flag.NewFlagSet("testCheckpointDir", flag.ContinueOnError)
	_, err := FromFlags(fs)
	require.NoError(t, err)
	require.NoError(t, fs.Parse([]string{}))

	require.Nil(t, fs.Lookup("checkpoint-dir"))

	result, err := Resolve(testr.New(t), nil)
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.DefaultCheckpointDir, result.CheckpointDir)
}

func TestResolve_CleansCheckpointDir(t *testing.T) {
	dir := t.TempDir()
	cfgFile := writeFile(t, dir, "config.yaml", `
apiVersion: v1alpha1
checkpointDir: /custom/checkpoints/../cache
`)

	result, err := Resolve(testr.New(t), []Source{
		FromFile(cfgFile),
	})

	require.NoError(t, err)
	assert.Equal(t, "/custom/cache", result.CheckpointDir)
}

// TestResolve_CLIFlagWinsOverFile: an explicitly-passed CLI flag beats the file value.
func TestResolve_CLIFlagWinsOverFile(t *testing.T) {
	dir := t.TempDir()
	cfgFile := writeFile(t, dir, "config.yaml", `
apiVersion: v1alpha1
reservedCPUs: "0-3"
kubeconfig: /from/file
`)

	src := newFlagSource(t, []string{
		"--kubeconfig=/from/flag",
	})

	result, err := Resolve(testr.New(t), []Source{
		FromFile(cfgFile),
		src,
	})

	require.NoError(t, err)
	assert.Equal(t, "/from/flag", result.Kubeconfig)
	assert.Equal(t, "0-3", result.ReservedCPUs)
}

// TestResolve_RejectsAmbiguousKeys ensures strict decoding rejects keys that
// do not exactly match the versioned schema, even when flags override them.
func TestResolve_RejectsAmbiguousKeys(t *testing.T) {
	for _, tc := range []struct {
		name            string
		file            string
		flags           []string
		wantContains    []string
		wantNotContains []string
	}{{
		name:         "folded spelling",
		file:         "apiVersion: v1alpha1\nreservedcpus: \"0-3\"\n",
		wantContains: []string{`unknown field "reservedcpus"`},
	}, {
		name:         "folded spelling, mixed case",
		file:         "apiVersion: v1alpha1\nReservedCPUs: \"0-3\"\n",
		wantContains: []string{`unknown field "ReservedCPUs"`},
	}, {
		name:         "folded spelling, upper case",
		file:         "apiVersion: v1alpha1\nRESERVEDCPUS: \"0-3\"\n",
		wantContains: []string{`unknown field "RESERVEDCPUS"`},
	}, {
		name:         "folded spelling, one letter",
		file:         "apiVersion: v1alpha1\nreservedCpus: \"0-3\"\n",
		wantContains: []string{`unknown field "reservedCpus"`},
	}, {
		// Without this the file reached the precedence pass, where the delete is
		// by exact name, and overwrote the flag.
		name:         "folded spelling against an explicit flag",
		file:         "apiVersion: v1alpha1\nKubeConfig: /from/file\n",
		flags:        []string{"--kubeconfig=/from/flag"},
		wantContains: []string{`unknown field "KubeConfig"`},
	}, {
		name:         "the same key twice",
		file:         "apiVersion: v1alpha1\nreservedCPUs: \"0-1\"\nreservedCPUs: \"2-3\"\n",
		wantContains: []string{"reservedCPUs"},
	}, {
		name:         "the same key twice, folded",
		file:         "apiVersion: v1alpha1\nreservedCPUs: \"0-1\"\nreservedcpus: \"2-3\"\n",
		wantContains: []string{"reservedcpus"},
	}, {
		name:         "folded apiVersion",
		file:         "ApiVersion: v1alpha1\nreservedCPUs: \"0-1\"\n",
		wantContains: []string{`unknown field "ApiVersion"`},
	}, {
		name:            "folded excluded field",
		file:            "apiVersion: v1alpha1\nbindaddress: \":9999\"\n",
		wantContains:    []string{`unknown field "bindaddress"`, "not configurable via the config file", "healthzPort"},
		wantNotContains: []string{"is spelled differently"},
	}, {
		name:            "folded excluded field, upper case",
		file:            "apiVersion: v1alpha1\nBINDADDRESS: \":9999\"\n",
		wantContains:    []string{`unknown field "BINDADDRESS"`, "not configurable via the config file", "healthzPort"},
		wantNotContains: []string{"is spelled differently"},
	}, {
		name:            "folded excluded field with a flag alternative",
		file:            "apiVersion: v1alpha1\nexposepcieroots: true\n",
		wantContains:    []string{`unknown field "exposepcieroots"`, "not configurable via the config file", "args.exposePCIeRoots"},
		wantNotContains: []string{"is spelled differently"},
	}, {
		name:            "a name that matches nothing",
		file:            "apiVersion: v1alpha1\ntotallyUnknownField: 1\n",
		wantContains:    []string{"totallyUnknownField"},
		wantNotContains: []string{"spelled differently"},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgFile := writeFile(t, dir, "config.yaml", tc.file)

			sources := []Source{FromFile(cfgFile)}
			if len(tc.flags) > 0 {
				src := newFlagSource(t, tc.flags)
				sources = append(sources, src)
			}

			_, err := Resolve(testr.New(t), sources)

			require.Error(t, err)
			for _, want := range tc.wantContains {
				assert.Contains(t, err.Error(), want)
			}
			for _, notWant := range tc.wantNotContains {
				assert.NotContains(t, err.Error(), notWant)
			}
		})
	}
}

// TestResolve_ReportsEveryMiscasedKey checks that strict decoding reports all
// incorrect keys in deterministic order.
func TestResolve_ReportsEveryMiscasedKey(t *testing.T) {
	dir := t.TempDir()
	cfgFile := writeFile(t, dir, "config.yaml", `
apiVersion: v1alpha1
reservedcpus: "0-3"
groupby: socket
cpudevicemode: individual
`)

	_, err := Resolve(testr.New(t), []Source{
		FromFile(cfgFile),
	})

	require.Error(t, err)
	assert.ErrorContains(t, err,
		"check v1alpha1 configuration field names: unknown field \"cpudevicemode\"\n"+
			"unknown field \"groupby\"\n"+
			`unknown field "reservedcpus"`)
}

// TestResolve_PartialFile: fields absent from the file retain their default values.
func TestResolve_PartialFile(t *testing.T) {
	dir := t.TempDir()
	cfgFile := writeFile(t, dir, "config.yaml", `
apiVersion: v1alpha1
reservedCPUs: "4-7"
`)

	result, err := Resolve(testr.New(t), []Source{
		FromFile(cfgFile),
	})

	require.NoError(t, err)
	assert.Equal(t, "4-7", result.ReservedCPUs)
	assert.Equal(t, ":8080", result.BindAddress)
	assert.Equal(t, CPUDeviceModeGrouped, result.CPUDeviceMode)
	assert.Equal(t, CPUGroupModeNUMANode, result.CPUGroupMode)
}

// TestResolve_FileWithoutAPIVersion: omitting apiVersion is accepted.
func TestResolve_FileWithoutAPIVersion(t *testing.T) {
	dir := t.TempDir()
	cfgFile := writeFile(t, dir, "config.yaml", `
reservedCPUs: "5-6"
`)

	result, err := Resolve(testr.New(t), []Source{
		FromFile(cfgFile),
	})

	require.NoError(t, err)
	assert.Equal(t, "5-6", result.ReservedCPUs)
}

// TestResolve_UnknownAPIVersionIsError: an unrecognised apiVersion is rejected.
func TestResolve_UnknownAPIVersionIsError(t *testing.T) {
	dir := t.TempDir()
	cfgFile := writeFile(t, dir, "config.yaml", `
apiVersion: v99
reservedCPUs: "0-3"
`)

	_, err := Resolve(testr.New(t), []Source{
		FromFile(cfgFile),
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported apiVersion")
	assert.Contains(t, err.Error(), "v99")
}

// TestResolve_MissingFileIsError: a non-existent file path returns an error.
func TestResolve_MissingFileIsError(t *testing.T) {
	_, err := Resolve(testr.New(t), []Source{
		FromFile("/does/not/exist/config.yaml"),
	})

	require.Error(t, err)
}

// TestResolve_IgnoresUnrelatedFlags: flags that are not Config fields (such as
// --config and the klog --v flag that share the process FlagSet) must not
// produce any error log, while a mapped flag set on the command line still
// overrides the file. Regression guard for the spurious "flag not found in
// flagToJSONKey" errors that used to fire on every startup with a config file.
func TestResolve_IgnoresUnrelatedFlags(t *testing.T) {
	dir := t.TempDir()
	cfgFile := writeFile(t, dir, "config.yaml", `
apiVersion: v1alpha1
reservedCPUs: "0-3"
hostnameOverride: from-file
kubeconfig: /from/file
`)

	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	// Mirror the real command line: --config and klog's --v live on the same
	// FlagSet but are not Config fields.
	fs.String("config", "", "path to the config file")
	fs.Int("v", 0, "log verbosity")

	src, err := FromFlags(fs)
	require.NoError(t, err)
	require.NoError(t, fs.Parse([]string{
		"--config=" + cfgFile,
		"--v=4",
		"--kubeconfig=/from/flag",
	}))

	var logs strings.Builder
	logger := funcr.New(func(prefix, args string) {
		logs.WriteString(prefix + " " + args + "\n")
	}, funcr.Options{Verbosity: 10})

	got, err := Resolve(logger, []Source{
		FromFile(cfgFile),
		src,
	})

	require.NoError(t, err)
	assert.NotContains(t, logs.String(), "flag not found",
		"unrelated flags must not produce an error log")
	// The mapped flag set on the command line still wins over the file value.
	assert.Equal(t, "/from/flag", got.Kubeconfig)
	// A file-only field is still applied, so the assertions above cannot pass
	// without the file actually being read.
	assert.Equal(t, "from-file", got.HostnameOverride)
}

// TestRemovedFlags_AreRejected: the flags removed in v0.4.0 are no longer registered.
func TestRemovedFlags_AreRejected(t *testing.T) {
	for _, name := range []string{
		"cpu-device-mode",
		"group-by",
		"reserved-cpus",
		"hostname-override",
		"sysfs-overlay",
	} {
		t.Run(name, func(t *testing.T) {
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			_, err := FromFlags(fs)
			require.NoError(t, err)

			assert.Nil(t, fs.Lookup(name))
			assert.Error(t, fs.Parse([]string{"--" + name + "=x"}))
		})
	}
}

// TestResolve_EmptyFilePath: an empty file path is a no-op.
func TestResolve_EmptyFilePath(t *testing.T) {
	result, err := Resolve(testr.New(t), []Source{
		FromFile(""),
	})

	require.NoError(t, err)
	assert.Equal(t, Config{
		BindAddress:    ":8080",
		CPUDeviceMode:  "grouped",
		CPUGroupMode:   "numanode",
		Allocator:      "cpumanager",
		KubeletRootDir: "/var/lib/kubelet",
		CheckpointDir:  "/run/dra-driver-cpu",
	}, result)
}

// TestDefault pins the built-in default values.
func TestDefault(t *testing.T) {
	d := Default()

	assert.Equal(t, ":8080", d.BindAddress)
	assert.Equal(t, CPUDeviceModeGrouped, d.CPUDeviceMode)
	assert.Equal(t, CPUGroupModeNUMANode, d.CPUGroupMode)
	// The kubelet root defaults to the standard location, so behavior is
	// unchanged unless the kubelet --root-dir is relocated.
	assert.Equal(t, v1alpha1.DefaultKubeletRootDir, d.KubeletRootDir)
	assert.Equal(t, v1alpha1.DefaultCheckpointDir, d.CheckpointDir)
	// Fields with no built-in default must be zero/empty.
	assert.Empty(t, d.Kubeconfig)
	assert.Empty(t, d.HostnameOverride)
	assert.Empty(t, d.ReservedCPUs)
	assert.False(t, d.ExposePCIeRoots)
	assert.Empty(t, d.FeatureGates)
	assert.Equal(t, SharedCPUReclaimAuto, d.ForceImmediateSharedCPUReclaim)
}

// TestResolve_InvalidCPUDeviceModeIsError: an invalid cpuDeviceMode in the file is rejected.
func TestResolve_InvalidCPUDeviceModeIsError(t *testing.T) {
	dir := t.TempDir()
	cfgFile := writeFile(t, dir, "config.yaml", `
apiVersion: v1alpha1
cpuDeviceMode: garbage
`)

	_, err := Resolve(testr.New(t), []Source{
		FromFile(cfgFile),
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid cpuDeviceMode")
	assert.Contains(t, err.Error(), "garbage")
}

// TestResolve_InvalidGroupByIsError: an invalid groupBy in the file is rejected.
func TestResolve_InvalidGroupByIsError(t *testing.T) {
	dir := t.TempDir()
	cfgFile := writeFile(t, dir, "config.yaml", `
apiVersion: v1alpha1
groupBy: garbage
`)

	_, err := Resolve(testr.New(t), []Source{
		FromFile(cfgFile),
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid groupBy")
	assert.Contains(t, err.Error(), "garbage")
}

// TestResolve_ExcludedFieldInFileIsError: excluded and removed fields aren't
// configurable via the config file.
func TestResolve_ExcludedFieldInFileIsError(t *testing.T) {
	for _, tc := range []struct {
		field    string
		content  string
		wantErrs []string
	}{
		{field: "bindAddress", content: "bindAddress: \":9090\"", wantErrs: []string{"not configurable via the config file", "healthzPort"}},
		{field: "exposePCIeRoots", content: "exposePCIeRoots: true", wantErrs: []string{"not configurable via the config file", "args.exposePCIeRoots"}},
		{field: "showMetrics", content: "showMetrics: true", wantErrs: []string{"unknown field"}},
		{
			field:    "kubeletRootDir",
			content:  "kubeletRootDir: /mnt/fast/k8s/kubelet",
			wantErrs: []string{"not configurable via the config file", "top-level kubeletRootDir", "--kubelet-root-dir"},
		},
		{field: "publishNodeAllocatableResourceMapping", content: "publishNodeAllocatableResourceMapping: true", wantErrs: []string{"not configurable via the config file", "featureGates.DRANodeAllocatableResources"}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			dir := t.TempDir()
			cfgFile := writeFile(t, dir, "config.yaml", "apiVersion: v1alpha1\n"+tc.content+"\n")

			_, err := Resolve(testr.New(t), []Source{
				FromFile(cfgFile),
			})

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.field)
			for _, want := range tc.wantErrs {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

// The chart passes the kubelet root as a flag and renders its hostPath mounts
// from the same value, so a root that cannot be used has to fail here.
func TestResolve_KubeletRootDirFromFlag(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantRoot string
		wantErr  string
	}{
		{
			name:     "absolute",
			args:     []string{"--kubelet-root-dir=/mnt/fast/k8s/kubelet"},
			wantRoot: "/mnt/fast/k8s/kubelet",
		},
		{
			// Cleaned in the config layer so the logged value matches the paths
			// the driver and the chart derive from it.
			name:     "non-canonical is cleaned",
			args:     []string{"--kubelet-root-dir=/mnt/a/../kubelet//"},
			wantRoot: "/mnt/kubelet",
		},
		{
			name:    "relative",
			args:    []string{"--kubelet-root-dir=relative/kubelet"},
			wantErr: "must be an absolute path",
		},
		{
			name:    "empty",
			args:    []string{"--kubelet-root-dir="},
			wantErr: "must not be empty",
		},
		{
			// flag takes the last value, so a chart appending an empty override
			// would otherwise undo an earlier root.
			name:    "emptied after being set",
			args:    []string{"--kubelet-root-dir=/mnt/fast/k8s/kubelet", "--kubelet-root-dir="},
			wantErr: "must not be empty",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := newFlagSource(t, tc.args)

			result, err := Resolve(testr.New(t), []Source{
				src,
			})

			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantRoot, result.KubeletRootDir)
		})
	}
}

// TestFromFlags_BoolAndStringValues guards against dropping bound values when
// FromFlags returns its source by value before flags are parsed.
func TestFromFlags_BoolAndStringValues(t *testing.T) {
	for _, tc := range []struct {
		name           string
		args           []string
		wantPCIeRoots  bool
		wantKubeconfig string
	}{
		{
			name:           "bool flag set to true",
			args:           []string{"--expose-pcie-roots=true", "--kubeconfig=/a"},
			wantPCIeRoots:  true,
			wantKubeconfig: "/a",
		},
		{
			name:           "bool flag set to false",
			args:           []string{"--expose-pcie-roots=false", "--kubeconfig=/b"},
			wantPCIeRoots:  false,
			wantKubeconfig: "/b",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := newFlagSource(t, tc.args)

			result, err := Resolve(testr.New(t), []Source{src})

			require.NoError(t, err)
			assert.Equal(t, tc.wantPCIeRoots, result.ExposePCIeRoots)
			assert.Equal(t, tc.wantKubeconfig, result.Kubeconfig)
		})
	}
}

func TestResolve_KubeletRootDirWithAConfigFile(t *testing.T) {
	for _, tc := range []struct {
		name             string
		content          string
		args             []string
		wantErrs         []string
		wantRoot         string
		wantReservedCPUs string
	}{
		{
			// encoding/json matches a field without regard to case, so before the
			// canonical-key pass a differently spelled key walked past the
			// exclusion and replaced a root given on the command line, which is
			// issue #231 reached through a config file.
			name:     "a differently spelled key cannot override the flag",
			content:  "kubeletrootdir: /wrong/root",
			args:     []string{"--kubelet-root-dir=/correct/root"},
			wantErrs: []string{`unknown field "kubeletrootdir"`, "not configurable via the config file", "top-level kubeletRootDir", "--kubelet-root-dir"},
		},
		{
			// The control. Refusing every file that mentions anything would close
			// the case above without the pass that closes it.
			name:             "an unrelated file leaves the flag alone",
			content:          `reservedCPUs: "0-3"`,
			args:             []string{"--kubelet-root-dir=/correct/root"},
			wantRoot:         "/correct/root",
			wantReservedCPUs: "0-3",
		},
		{
			// The file is an input, not the source: it is valid and is not allowed
			// to carry this field, so blaming its contents would send the reader
			// looking for a key that cannot be there.
			name:     "a bad flag names the file as an input",
			content:  `reservedCPUs: "0-1"`,
			args:     []string{"--kubelet-root-dir=relative/kubelet"},
			wantErrs: []string{"must be an absolute path"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgFile := writeFile(t, dir, "config.yaml", "apiVersion: v1alpha1\n"+tc.content+"\n")

			src := newFlagSource(t, tc.args)

			result, err := Resolve(testr.New(t), []Source{
				FromFile(cfgFile),
				src,
			})

			if len(tc.wantErrs) > 0 {
				require.Error(t, err)
				for _, want := range tc.wantErrs {
					assert.Contains(t, err.Error(), want)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantRoot, result.KubeletRootDir)
			assert.Equal(t, tc.wantReservedCPUs, result.ReservedCPUs)
		})
	}
}

// TestResolve_BoolFlagWinsOverFile: a bool CLI flag correctly overrides via the JSON round-trip.
func TestResolve_BoolFlagWinsOverFile(t *testing.T) {
	dir := t.TempDir()
	cfgFile := writeFile(t, dir, "config.yaml", `
apiVersion: v1alpha1
reservedCPUs: "0-3"
`)

	src := newFlagSource(t, []string{
		"--expose-pcie-roots=true",
	})

	result, err := Resolve(testr.New(t), []Source{
		FromFile(cfgFile),
		src,
	})

	require.NoError(t, err)
	assert.True(t, result.ExposePCIeRoots)
	assert.Equal(t, "0-3", result.ReservedCPUs)
}

func TestResolveValidation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		config    string
		args      []string
		wantRoot  string
		wantErr   string
		wantErrIs error
	}{
		{name: "defaults", wantRoot: "/var/lib/kubelet"},
		{name: "machine external", config: "groupBy: machine\nallocator: external\n", wantRoot: "/var/lib/kubelet"},
		{name: "machine CPU manager", config: "groupBy: machine\n", wantErr: `invalid allocator "cpumanager" with groupBy "machine": must be "external"`},
		{name: "individual mode ignores machine grouping", config: "cpuDeviceMode: individual\ngroupBy: machine\n", wantRoot: "/var/lib/kubelet"},
		{name: "empty checkpoint directory", config: "checkpointDir: \"\"\n", wantErr: "invalid checkpoint directory: path must not be empty"},
		{name: "relative checkpoint directory", config: "checkpointDir: relative/checkpoints\n", wantErr: `invalid checkpoint directory: path "relative/checkpoints" must be an absolute path`},
		{name: "invalid enum", config: "allocator: unknown\n", wantErr: `invalid allocator "unknown"`},
		{name: "empty enum", config: "allocator: \"\"\n", wantErr: `invalid allocator ""`},
		{name: "relocated root", args: []string{"--kubelet-root-dir=/mnt/a/../kubelet//"}, wantRoot: "/mnt/kubelet"},
		{name: "empty root", args: []string{"--kubelet-root-dir="}, wantErr: "must not be empty"},
		{name: "relative root", args: []string{"--kubelet-root-dir=relative/kubelet"}, wantErr: "must be an absolute path"},
		{name: "unknown feature gate", config: "featureGates:\n  UnknownGate: true\n", wantErr: `feature gate "UnknownGate"`, wantErrIs: v1alpha1.ErrUnknownFeatureGate},
		{name: "null featureGates", config: "featureGates: null\n", wantRoot: "/var/lib/kubelet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sources []Source
			if tc.config != "" {
				path := filepath.Join(t.TempDir(), "config.yaml")
				require.NoError(t, os.WriteFile(path, []byte(tc.config), 0600))
				sources = append(sources, FromFile(path))
			}

			sources = append(sources, newFlagSource(t, tc.args))

			got, err := Resolve(testr.New(t), sources)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				if tc.wantErrIs != nil {
					require.ErrorIs(t, err, tc.wantErrIs)
				}
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.wantRoot, got.KubeletRootDir)
			}
		})
	}
}
