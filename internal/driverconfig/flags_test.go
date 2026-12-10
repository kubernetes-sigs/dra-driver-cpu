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
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"
)

func TestFlagSourceApply(t *testing.T) {
	initial := Config{
		Kubeconfig:                            "/initial/kubeconfig",
		BindAddress:                           "127.0.0.1:9090",
		KubeletRootDir:                        "/initial/kubelet",
		ExposePCIeRoots:                       true,
		HostnameOverride:                      "initial-node",
		ReservedCPUs:                          "0-3",
		CPUDeviceMode:                         "grouped",
		CPUGroupMode:                          "numa",
		SysFSOverlay:                          "/initial/sysfs",
		CheckpointDir:                         "/initial/checkpoints",
		PublishNodeAllocatableResourceMapping: true,
		Allocator:                             "external",
	}

	for _, tc := range []struct {
		name      string
		args      []string
		skipParse bool
		wantErr   error
		prepare   func(*Config) // alter the base case to create the test condition
		setup     func(*Config) // ensures the wanted fields are set as wanted
	}{
		{
			name: "unset flags preserve initial values",
		},
		{
			name:      "unparsed flags leave configuration unchanged",
			skipParse: true,
			wantErr:   ErrFlagsNotParsed,
		},
		{
			name:  "kubeconfig",
			args:  []string{"--kubeconfig=/new/kubeconfig"},
			setup: func(cfg *Config) { cfg.Kubeconfig = "/new/kubeconfig" },
		},
		{
			name:  "bind address",
			args:  []string{"--bind-address=127.0.0.1:9191"},
			setup: func(cfg *Config) { cfg.BindAddress = "127.0.0.1:9191" },
		},
		{
			name:  "kubelet root directory",
			args:  []string{"--kubelet-root-dir=/new/kubelet"},
			setup: func(cfg *Config) { cfg.KubeletRootDir = "/new/kubelet" },
		},
		{
			name:    "explicit true overrides false",
			args:    []string{"--expose-pcie-roots=true"},
			prepare: func(cfg *Config) { cfg.ExposePCIeRoots = false },
			setup:   func(cfg *Config) { cfg.ExposePCIeRoots = true },
		},
		{
			name:  "explicit false overrides true",
			args:  []string{"--expose-pcie-roots=false"},
			setup: func(cfg *Config) { cfg.ExposePCIeRoots = false },
		},
		{
			name:  "empty kubeconfig",
			args:  []string{"--kubeconfig="},
			setup: func(cfg *Config) { cfg.Kubeconfig = "" },
		},
		{
			name:  "empty bind address",
			args:  []string{"--bind-address="},
			setup: func(cfg *Config) { cfg.BindAddress = "" },
		},
		{
			name:  "empty kubelet root directory",
			args:  []string{"--kubelet-root-dir="},
			setup: func(cfg *Config) { cfg.KubeletRootDir = "" },
		},
		{
			name: "all driver flags apply together",
			args: []string{
				"--kubeconfig=/new/kubeconfig",
				"--bind-address=127.0.0.1:9191",
				"--kubelet-root-dir=/new/kubelet",
				"--expose-pcie-roots=false",
			},
			setup: func(cfg *Config) {
				cfg.Kubeconfig = "/new/kubeconfig"
				cfg.BindAddress = "127.0.0.1:9191"
				cfg.KubeletRootDir = "/new/kubelet"
				cfg.ExposePCIeRoots = false
			},
		},
		{
			name: "unrelated flags preserve initial values",
			args: []string{"--config=/some/config.yaml", "--v=4"},
		},
		{
			name:  "unrelated flags do not prevent an override",
			args:  []string{"--config=/some/config.yaml", "--v=4", "--kubeconfig=/new/kubeconfig"},
			setup: func(cfg *Config) { cfg.Kubeconfig = "/new/kubeconfig" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := initial
			if tc.prepare != nil {
				tc.prepare(&got)
			}
			want := got
			if tc.setup != nil {
				tc.setup(&want)
			}

			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			// check unrelated fields
			fs.String("config", "", "configuration file")
			fs.Int("v", 0, "verbosity")

			src, err := FromFlags(fs)
			require.NoError(t, err)
			if !tc.skipParse {
				require.NoError(t, fs.Parse(tc.args))
			}
			require.ErrorIs(t, src.Apply(testr.New(t), &got), tc.wantErr)
			require.Equal(t, want, got)
		})
	}
}

func TestFlagSourceApplyBeforeParseWithSetFlag(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	src, err := FromFlags(fs)
	require.NoError(t, err)
	require.NoError(t, fs.Set("kubeconfig", "/new/kubeconfig"))

	initial := Default()
	got := initial
	require.ErrorIs(t, src.Apply(testr.New(t), &got), ErrFlagsNotParsed)
	require.Equal(t, initial, got)

	require.NoError(t, fs.Parse(nil))
	require.NoError(t, src.Apply(testr.New(t), &got))
	want := initial
	want.Kubeconfig = "/new/kubeconfig"
	require.Equal(t, want, got)
}

func TestFromFlagsRejectsConflicts(t *testing.T) {
	registered := flag.NewFlagSet("registered", flag.ContinueOnError)
	_, err := FromFlags(registered)
	require.NoError(t, err)

	registered.VisitAll(func(f *flag.Flag) {
		name := f.Name
		// we use t.Run because this can be seen as a tabular test
		// implicitly carried through the outer VisitAll
		t.Run(name, func(t *testing.T) {
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			existing := fs.String(name, "existing", "existing flag")
			fs.String("unrelated", "untouched", "unrelated flag")

			var before []*flag.Flag
			fs.VisitAll(func(f *flag.Flag) { before = append(before, f) })

			_, err := FromFlags(fs)
			require.ErrorIs(t, err, ErrFlagAlreadyRegistered)
			require.ErrorContains(t, err, name)

			var after []*flag.Flag
			fs.VisitAll(func(f *flag.Flag) { after = append(after, f) })
			require.Equal(t, before, after)
			require.Equal(t, "existing", *existing)
		})
	})
}

func TestFromFlagsRejectsRepeatedConstruction(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	src, err := FromFlags(fs)
	require.NoError(t, err)

	_, err = FromFlags(fs)
	require.ErrorIs(t, err, ErrFlagAlreadyRegistered)

	require.NoError(t, fs.Parse([]string{"--kubeconfig=/new/kubeconfig", "--expose-pcie-roots"}))
	got := Default()
	require.NoError(t, src.Apply(testr.New(t), &got))
	want := Default()
	want.Kubeconfig = "/new/kubeconfig"
	want.ExposePCIeRoots = true
	require.Equal(t, want, got)
}
