/*
Copyright 2025 The Kubernetes Authors.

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

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"time"

	"github.com/go-logr/logr"
	dracpuapi "github.com/kubernetes-sigs/dra-driver-cpu/api"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/buildinfo"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/ctxlog"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/driverconfig"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/subcommands"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/driver"
	cpumetrics "github.com/kubernetes-sigs/dra-driver-cpu/pkg/metrics"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/sysfs"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/sys/unix"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/cpuset"
)

const (
	configFlagHelp = "Path to a YAML driver configuration file. Configuration values are applied in order: " +
		"built-in defaults, then file values, then explicit CLI flags. " +
		"Only values explicitly set on the command line override earlier layers. " +
		"If empty, only CLI flags and built-in defaults are used."
)

var configFile string

type readiness struct {
	mu       sync.RWMutex
	started  bool
	stopping bool
	ctx      context.Context
	synced   func() bool
}

func (r *readiness) setStarted(ctx context.Context, synced func() bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ctx = ctx
	r.synced = synced
	r.started = true
}

func (r *readiness) setStopping() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopping = true
}

func (r *readiness) ready() bool {
	r.mu.RLock()
	started, stopping, ctx, synced := r.started, r.stopping, r.ctx, r.synced
	r.mu.RUnlock()
	if !started || stopping || synced == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	return synced()
}

func newHTTPMux(isReady func() bool) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	readyHandler := func(w http.ResponseWriter, r *http.Request) {
		if !isReady() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
	mux.HandleFunc("/readyz", readyHandler)
	// Keep /healthz as a compatibility alias for readiness.
	mux.HandleFunc("/healthz", readyHandler)
	mux.Handle("/metrics", promhttp.Handler())
	return mux
}

func init() {
	// --config is kept outside Config to avoid a self-referential loop,
	// following the convention used by kubeadm and similar tools.
	flag.StringVar(&configFile, "config", "", configFlagHelp)
	flag.CommandLine.Usage = func() {
		printRootUsage(flag.CommandLine)
	}
}

func printRootUsage(fs *flag.FlagSet) {
	commandName := filepath.Base(fs.Name())
	if commandName == "." || commandName == string(filepath.Separator) {
		commandName = "dracpu"
	}

	fmt.Fprintf(fs.Output(), "Usage:\n  %s [flags]\n  %s gatherinfo [flags]\n  %s introspect metrics\n\nCompatibility paths:\n  dracpu-gatherinfo [flags]\n\nFlags:\n", commandName, commandName, commandName)
	fs.PrintDefaults()
}

func main() {
	if filepath.Base(os.Args[0]) == "dracpu-gatherinfo" {
		os.Args = append([]string{"dracpu", "gatherinfo"}, os.Args[1:]...)
	}

	flagSrc, err := driverconfig.FromFlags(flag.CommandLine)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dracpu: %v\n", err)
		os.Exit(1)
	}
	ctxlog.AddFlags(flag.CommandLine)
	flag.Parse()
	logger := ctxlog.Setup()

	if len(flag.Args()) > 0 {
		if flag.NFlag() > 0 {
			fmt.Fprintln(os.Stderr, "dracpu: root flags cannot be combined with subcommands")
			os.Exit(1)
		}
		opts := subcommands.Options{
			Logger: logger,
			Stdout: os.Stdout,
			Stderr: os.Stderr,
		}

		if err := subcommands.Run(flag.Args(), opts); err != nil {
			fmt.Fprintf(os.Stderr, "dracpu: %v\n", err)
			os.Exit(1)
		}
		return
	}

	cfg, err := driverconfig.Resolve(logger, []driverconfig.Source{
		// the ordering of Sources matters and determines the
		// precedence of layers (aka overrides).
		// Per our current policy, the priority (rightmost wins)
		// is defaults -> config -> flags.
		driverconfig.FromFile(configFile),
		flagSrc,
	})
	if err != nil {
		logger.Error(err, "failed to load configuration")
		os.Exit(1)
	}

	if err := runDriver(logger, cfg); err != nil {
		os.Exit(1)
	}
}

func runDriver(logger logr.Logger, cfg driverconfig.Config) error {
	if err := run(logger, cfg); err != nil {
		logger.Error(err, "failed to run")
		return err
	}
	return nil
}

func run(logger logr.Logger, cfg driverconfig.Config) error {
	printVersion(logger)
	logger.Info("configuration successfully loaded", "configuration", cfg.Dump())

	reservedCPUSet, err := cpuset.Parse(cfg.ReservedCPUs)
	if err != nil {
		return fmt.Errorf("failed to parse reserved CPUs: %w", err)
	}
	sharedOnlyCPUSet, err := cpuset.Parse(cfg.SharedOnlyCPUs)
	if err != nil {
		return fmt.Errorf("failed to parse shared-only CPUs: %w", err)
	}

	sfs, err := newSysFS(logger, cfg.SysFSOverlay)
	if err != nil {
		return err
	}

	var probes readiness
	defer probes.setStopping()

	mux := newHTTPMux(probes.ready)
	server := &http.Server{
		Handler:           mux,
		IdleTimeout:       120 * time.Second,
		ReadTimeout:       10 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
	}

	listener, err := net.Listen("tcp", cfg.BindAddress)
	if err != nil {
		return fmt.Errorf("failed to bind HTTP server to %s: %w", cfg.BindAddress, err)
	}

	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			logger.Error(err, "HTTP server failed")
		}
	}()

	kubeConfig := cfg.Kubeconfig
	var restConfig *rest.Config
	if kubeConfig != "" {
		restConfig, err = clientcmd.BuildConfigFromFlags("", kubeConfig)
	} else {
		// creates the in-cluster config
		restConfig, err = rest.InClusterConfig()
	}
	if err != nil {
		return fmt.Errorf("can not create client-go configuration: %w", err)
	}

	// use protobuf for better performance at scale
	// https://kubernetes.io/docs/reference/using-api/api-concepts/#alternate-representations-of-resources
	restConfig.AcceptContentTypes = "application/vnd.kubernetes.protobuf,application/json"
	restConfig.ContentType = "application/vnd.kubernetes.protobuf"

	// creates the clientset
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("can not create client-go client: %w", err)
	}

	nodeName, err := driverconfig.ResolveNodeName(cfg.HostnameOverride)
	if err != nil {
		return fmt.Errorf("can not obtain the node name, set hostnameOverride in the driver config or the NODE_NAME environment variable if you want to set it to a specific value: %w", err)
	}

	// Cancel the context on interactive interruption (SIGINT) or the default Pod
	// stop signal (SIGTERM), so a normal termination runs the graceful shutdown.
	ctx := ctxlog.NewContext(context.Background(), logger)
	ctx, stop := signal.NotifyContext(ctx, unix.SIGINT, unix.SIGTERM)
	defer stop()

	sharedCPUReclaim, err := cfg.ForceImmediateSharedCPUReclaim.Bool()
	if err != nil {
		return fmt.Errorf("configure immediate shared CPU reclaim: %w", err)
	}
	driverConfig := driver.Config{
		DriverName:                            dracpuapi.DriverName,
		NodeName:                              nodeName,
		ReservedCPUs:                          reservedCPUSet,
		SharedOnlyCPUs:                        sharedOnlyCPUSet,
		CPUDeviceMode:                         cfg.CPUDeviceMode,
		CPUDeviceGroupBy:                      cfg.CPUGroupMode,
		ExposePCIeRoots:                       cfg.ExposePCIeRoots,
		PublishNodeAllocatableResourceMapping: cfg.PublishNodeAllocatableResourceMapping,
		ForceImmediateSharedCPUReclaim:        sharedCPUReclaim,
		Metrics:                               cpumetrics.New(prometheus.DefaultRegisterer),
		KubeletRootDir:                        cfg.KubeletRootDir,
		CheckpointDir:                         cfg.CheckpointDir,
		Allocator:                             cfg.Allocator,
	}
	driverProviders := driver.Providers{
		K8SClient: clientset,
		SysFS:     sfs,
	}
	dracpu, err := driver.New(logger, driverProviders, &driverConfig)
	if err != nil {
		return fmt.Errorf("driver failed to initialize: %w", err)
	}
	asyncErr, err := dracpu.Start(ctx)
	if err != nil {
		return fmt.Errorf("driver failed to start: %w", err)
	}
	defer dracpu.Stop()
	probes.setStarted(ctx, dracpu.HasSynchronized)
	logger.Info("driver started")

	var fatalErr error

	select {
	case <-ctx.Done():
		// Restore the default signal behavior as soon as we start exiting, so a
		// second signal can force termination if graceful cleanup gets stuck.
		stop()
		logger.Info("exiting", "reason", "received signal")
	case err := <-asyncErr:
		stop()
		fatalErr = fmt.Errorf("NRI driver error: %w", err)
	}
	probes.setStopping()

	// Gracefully shutdown HTTP server
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if serverErr := server.Shutdown(shutdownCtx); serverErr != nil {
		fatalErr = errors.Join(fatalErr, fmt.Errorf("HTTP server shutdown error: %w", serverErr))
	}
	return fatalErr
}

func newSysFS(logger logr.Logger, overlayPath string) (sysfs.FS, error) {
	sfs, err := sysfs.NewOverlayFromFile(sysfs.Host(), overlayPath)
	if err != nil {
		return nil, err
	}

	if overlayPath != "" {
		logger.Info("loaded sysfs overlay", "path", overlayPath)
	}

	return sfs, nil
}

func printVersion(logger logr.Logger) {
	info := buildinfo.Read()
	if info == (buildinfo.Info{}) {
		return
	}
	logger.Info("dracpu", "goVersion", info.GoVersion, "build", info.VCSRevision, "time", info.VCSTime)
}
