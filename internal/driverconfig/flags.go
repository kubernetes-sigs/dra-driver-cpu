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
	"errors"
	"flag"
	"fmt"
	"reflect"

	"github.com/go-logr/logr"
)

var (
	ErrFlagAlreadyRegistered = errors.New("flag already registered")
	ErrFlagsNotParsed        = errors.New("flags not parsed")
)

// params holds the mapping, through struct tags, between flags and config fields.
// Keep this mapping in sync if adding new flags.
// Fields needs to be exported for reflect access, but this type is actually
// private to FlagSource - not even the driverconfig packlage
type params struct {
	Kubeconfig      string `flag:"kubeconfig" config:"Kubeconfig"`
	BindAddress     string `flag:"bind-address" config:"BindAddress"`
	KubeletRootDir  string `flag:"kubelet-root-dir" config:"KubeletRootDir"`
	ExposePCIeRoots bool   `flag:"expose-pcie-roots" config:"ExposePCIeRoots"`
}

// driverFlagUsage keeps the binding between flags and driverFlagUsage. Long driverFlagUsage won't fit nicely in struct tags
var driverFlagUsage map[string]string = map[string]string{
	"kubeconfig":        "The absolute path to the kubeconfig file",
	"bind-address":      "The address to bind the HTTP server for /livez, /readyz, /healthz (deprecated), and /metrics endpoints",
	"expose-pcie-roots": "Discover and expose PCIe roots as device attributes. Requires the DRAListTypeAttributes=true Feature Gate in the cluster.",
	"kubelet-root-dir":  "The kubelet root directory. The plugin registration and plugin data directories are derived from it as <root>/plugins_registry and <root>/plugins/<driver-name>. The Helm chart supplies this together with the matching hostPath mounts; set it only if the kubelet --root-dir is not the default /var/lib/kubelet.",
}

// FlagSource extracts the tunables from a FlagSet.
// Construct it before parsing and call Apply only after parsing succeeds.
type FlagSource struct {
	flagset *flag.FlagSet
	cmdline *params
}

func (fs FlagSource) Name() string {
	return "flags"
}

// FromFlags initializes a FlagSource by binding the flags to its internal fields.
// It returns an error without registering any flags if a driver flag already exists.
func FromFlags(flagset *flag.FlagSet) (FlagSource, error) {
	defaults := Default()
	cmdline := &params{
		Kubeconfig:      defaults.Kubeconfig,
		BindAddress:     defaults.BindAddress,
		KubeletRootDir:  defaults.KubeletRootDir,
		ExposePCIeRoots: defaults.ExposePCIeRoots,
	}
	// check loop: prevent panics from flag package if FromFlags is repeatedly called against the same FlagSet
	for field := range reflect.TypeFor[params]().Fields() {
		name := field.Tag.Get("flag")
		if flagset.Lookup(name) != nil {
			return FlagSource{}, fmt.Errorf("register flag %q: %w", name, ErrFlagAlreadyRegistered)
		}
	}
	values := reflect.ValueOf(cmdline).Elem()
	// binding loop: maps cmdline fields to flags
	for field := range reflect.TypeFor[params]().Fields() {
		name := field.Tag.Get("flag")
		target := values.FieldByIndex(field.Index).Addr().Interface()
		// shadowing suggested by linter: `typeSwitchVar: 2 cases can benefit from type switch with assignment (gocritic)`
		switch target := target.(type) {
		case *string:
			flagset.StringVar(target, name, *target, driverFlagUsage[name])
		case *bool:
			flagset.BoolVar(target, name, *target, driverFlagUsage[name])
		}
	}
	return FlagSource{
		flagset: flagset,
		cmdline: cmdline,
	}, nil
}

// Apply() relays the configuration from the flagset source to the given Config.
// Must be called only after flagset.Parse().
func (fs FlagSource) Apply(logger logr.Logger, cfg *Config) error {
	if !fs.flagset.Parsed() {
		return ErrFlagsNotParsed
	}
	// Visit allows unset flags to preserve values from earlier sources.
	values := reflect.ValueOf(fs.cmdline).Elem()
	config := reflect.ValueOf(cfg).Elem()
	fs.flagset.Visit(func(f *flag.Flag) {
		for field := range reflect.TypeFor[params]().Fields() {
			if field.Tag.Get("flag") != f.Name {
				continue
			}
			config.FieldByName(field.Tag.Get("config")).Set(values.FieldByIndex(field.Index))
			//                                                key     value
			logger.V(6).Info("overrides", "stage", fs.Name(), f.Name, f.Value.String())
			return
		}
	})
	return nil
}
