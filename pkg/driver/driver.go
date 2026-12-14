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

package driver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
	"github.com/go-logr/logr"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/ctxlog"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/driverconfig"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/checkpoint"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/cpuallocator"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/cpuinfo"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/device"
	cpumetrics "github.com/kubernetes-sigs/dra-driver-cpu/pkg/metrics"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/store"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/sysfs"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	drametadatav1alpha1 "k8s.io/dynamic-resource-allocation/api/metadata/v1alpha1"
	drametadatav1beta1 "k8s.io/dynamic-resource-allocation/api/metadata/v1beta1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	registerapi "k8s.io/kubelet/pkg/apis/pluginregistration/v1"
	"k8s.io/utils/cpuset"
)

const (
	// maxAttempts is the number of consecutive NRI Run failures before the driver gives up.
	maxAttempts = 5
	// nriRetryInitialBackoff and nriRetryMaxBackoff bound the exponential delay between
	// consecutive NRI reconnect attempts so a container runtime restart (typically 1-5s)
	// does not exhaust the retry budget immediately.
	nriRetryInitialBackoff = 1 * time.Second
	nriRetryMaxBackoff     = 16 * time.Second
	// nriRetryResetAfter is how long plugin.Run must stay connected before a later
	// disconnect resets the consecutive retry counter and backoff.
	nriRetryResetAfter = 30 * time.Second
	// registrationPollInterval and registrationTimeout bound the wait for kubelet to
	// acknowledge the plugin at startup
	registrationPollInterval = 1 * time.Second
	registrationTimeout      = 30 * time.Second
	// initialSyncWait bounds how long Prepare waits for the first Synchronize
	// after a restart. It covers the NRI connection plus the 2s NRI request
	// timeout, and stays well under kubelet's 45s DRA call timeout.
	initialSyncWait = 5 * time.Second
)

const opIDLen = 8

// KubeletPlugin is an interface that describes the methods used from kubeletplugin.Helper.
type KubeletPlugin interface {
	PublishResources(context.Context, resourceslice.DriverResources) error
	RegistrationStatus() *registerapi.RegistrationStatus
	Stop()
}

type cdiManager interface {
	AddDevice(logger logr.Logger, specKey string, deviceEnvs map[string]string) error
	Refresh() error
	GetDeviceEnv(specKey string) ([]string, error)
	RemoveDevice(logger logr.Logger, specKey string) error
}

// CPUInfoProvider is an interface for getting CPU information.
type CPUInfoProvider interface {
	GetCPUTopology(logger logr.Logger) (*cpuinfo.CPUTopology, error)
}

// CPUAllocator abstracts the behavior of a cpu allocator code. The caller MUST call
// * Allocate - to get the optimal (according to the backend policy) set of the given size within the available set
// * Validate - to ensure the optimal set returned by Allocate is consistent with in-flight and consolidated allocations
// GetPreferredCPUs is optional and allows the users (or external scheduler) to specify which available CPUs should
// be prioritized in the current allocation request.
// The caller CAN call it, and if it does, it MUST call it first, before Allocate; the caller should then feed the
// preferred CPUs to Allocate(). If the caller doesn't need or want to call GetPreferredCPUs, it must use an empty
// CPU set where preferred CPUs are required.
type CPUAllocator interface {
	// GetPreferredCPUs retrieves the allocation hint for the current allocation cycle.
	// An allocation hint is a CPU set that the allocator must honor: all CPUs allocated in this cycle must belong to
	// that set, or the allocation fails; if there are more preferred CPUs than required, the allocator is free
	// to pick any subset that fulfills the request. If there are less preferred CPUs than required, the allocator
	// is free to pick extra CPUs as it sees fit.
	// The preferred CPU set is per-request. Should the allocation result split across different results (e.g. count > 1),
	// The allocator must ensure that each allocation result is a non-overlapping subset of the preferred set.
	// The allocator can reject any hint entirely by design. If the allocator rejects hint entirely, it must
	// return cpuallocator.ErrUnsupportedPreferredCPUs.
	// If the allocator fails to fetch a hint, or detects an illegal hint, it must return a different custom error.
	GetPreferredCPUs(logger logr.Logger, allocation *resourceapi.AllocationResult, alloc resourceapi.DeviceRequestAllocationResult) (cpuset.CPUSet, error)
	// Allocate reserves <count> CPUs for the claim from the intersection of preferredCPUs and availableCPUs.
	// The allocator can pick CPUs from the provided set according to its own implementation, the result of each Allocate
	// call must be idempotent (calls with the same parameters must yield the same result).
	// if preferredCPUs is empty, the allocator is free to pick CPUs from availableCPUs according to its implementation.
	Allocate(logger logr.Logger, availableCPUs, preferredCPUs cpuset.CPUSet, count int) (cpuset.CPUSet, error)
	// Validate verifies performed allocation (cpus) is consistent with all the other active
	// claims already prepared on this node (preparedCPUs) and with the other allocations
	// performed in the same batch (assignedCPUs, claim asking for two or more allocations).
	// Returns error detailing the inconsistency, nil if the allocation is correct.
	Validate(cpus, assignedCPUs, preparedCPUs cpuset.CPUSet) error
}

// CPUDriver is the structure that holds all the driver runtime information.
type CPUDriver struct {
	// stateMu protects the store pointers and complete DRA/NRI state operations.
	// Acquire it before store locks; never call into the runtime while holding it.
	stateMu         sync.Mutex
	hasSynchronized bool
	// initialSync is closed when hasSynchronized first becomes true.
	initialSync     chan struct{}
	initialSyncWait time.Duration
	// checkpointRestored is true when the allocation state was loaded from the
	// checkpoint at startup, so the first Synchronize can trust it like a warm one.
	checkpointRestored bool

	driverName              string
	nodeName                string
	kubeClient              kubernetes.Interface
	draPlugin               KubeletPlugin
	nriPlugin               stub.Stub
	podState                *store.PodState
	allocationState         *store.AllocationState
	checkpointMgr           checkpoint.Manager
	cdiMgr                  cdiManager
	topology                deviceTopology
	cpuDeviceMode           driverconfig.CPUDeviceMode
	cpuDeviceGroupBy        driverconfig.CPUGroupMode
	pcieRootMapper          *store.PCIeRootMapper
	devicesPerResourceSlice int
	metrics                 Recorder
	health                  healthTracker
	kubeletRootDir          string
	cdiDir                  string
	cpuAllocator            CPUAllocator

	// reconcile holds state for the forceImmediateSharedCPUReclaim feature; nil when disabled.
	reconcile *reconcileState

	// forceImmediateSharedCPUReclaim is the configured setting; nil means
	// Configure decides from the runtime on every NRI connection.
	forceImmediateSharedCPUReclaim *bool
}

// reconcileState groups the fields of the forceImmediateSharedCPUReclaim feature.
// It is nil while the feature is off, so the hooks need no separate flag.
type reconcileState struct {
	// containerUpdater is the NRI stub used to push the wider cpuset; nil until
	// Start has created it.
	containerUpdater containerUpdater
}

// containerUpdater is the one stub method the driver needs, so tests can fake it.
type containerUpdater interface {
	UpdateContainers([]*api.ContainerUpdate) ([]*api.ContainerUpdate, error)
}

// deviceHealthEntry is the last known health of a single device.
type deviceHealthEntry struct {
	status  kubeletplugin.HealthStatus
	message string
}

// deviceTopology holds the CPU topology and device-to-CPU/socket/NUMA
// mappings. Set once in New(), read-only after that.
type deviceTopology struct {
	device.Inventory
	device.Mapping
	deviceSlices [][]resourceapi.Device
}

// Providers group the interfaces the CPUDriver depends on
type Providers struct {
	CPUInfo   CPUInfoProvider
	SysFS     sysfs.FS
	K8SClient kubernetes.Interface
}

func (pr Providers) EnsureCPUInfo() CPUInfoProvider {
	if pr.CPUInfo == nil {
		return cpuinfo.NewSystemCPUInfo(pr.EnsureSysFS())
	}
	return pr.CPUInfo
}

func (pr Providers) EnsureSysFS() sysfs.FS {
	if pr.SysFS == nil {
		return sysfs.Host()
	}
	return pr.SysFS
}

// Config is the configuration for the CPUDriver.
type Config struct {
	DriverName       string
	NodeName         string
	ReservedCPUs     cpuset.CPUSet
	SharedOnlyCPUs   cpuset.CPUSet
	CPUDeviceMode    driverconfig.CPUDeviceMode
	CPUDeviceGroupBy driverconfig.CPUGroupMode
	Allocator        driverconfig.Allocator
	ExposePCIeRoots  bool
	Metrics          Recorder
	// KubeletRootDir is the kubelet root directory, from which the registrar
	// and plugin data directories are derived. Required and absolute:
	// driverconfig.Resolve refuses an empty or relative value, and New takes it as
	// given rather than checking it again.
	KubeletRootDir string
	// CheckpointDir (required) is the directory used by the allocation state checkpoint.
	CheckpointDir string
	// PublishNodeAllocatableResourceMapping publishes KEP-5517 nodeAllocatableResources mappings in
	// ResourceSlice devices. Requires the DRANodeAllocatableResources feature gate to be enabled in the cluster.
	PublishNodeAllocatableResourceMapping bool
	// ForceImmediateSharedCPUReclaim pushes released CPUs to running shared containers
	// right after Unprepare, with an unsolicited NRI UpdateContainers call.
	// Unset: decided from the runtime version; true: force on; false: force off.
	ForceImmediateSharedCPUReclaim *bool
}

func (cfg Config) DevicesPerResourceSlice() int {
	if cfg.ExposePCIeRoots {
		// We use the lower "advanced features" limit because the driver
		// may set list-type attributes (StringValues) such as PCIe roots.
		return resourceapi.ResourceSliceMaxDevicesWithAdvancedFeatures
	}
	return resourceapi.ResourceSliceMaxDevices
}

// New creates and initializes a CPUDriver, preparing all internal state.
// No external listeners or goroutines are started; call Start to begin serving.
func New(logger logr.Logger, providers Providers, config *Config) (*CPUDriver, error) {
	logger = logger.WithValues("driver", config.DriverName)

	metricsRecorder := config.Metrics
	if metricsRecorder == nil {
		metricsRecorder = cpumetrics.Noop()
	}
	plugin := &CPUDriver{
		initialSync:     make(chan struct{}),
		initialSyncWait: initialSyncWait,
		driverName:      config.DriverName,
		nodeName:        config.NodeName,
		kubeClient:      providers.K8SClient,
		topology: deviceTopology{
			Inventory: device.Inventory{
				ReservedCPUs:   config.ReservedCPUs,
				SharedOnlyCPUs: config.SharedOnlyCPUs,
			},
		},
		cpuDeviceMode:           config.CPUDeviceMode,
		cpuDeviceGroupBy:        config.CPUDeviceGroupBy,
		pcieRootMapper:          store.NewPCIeRootMapper(),
		devicesPerResourceSlice: config.DevicesPerResourceSlice(),
		metrics:                 metricsRecorder,
		health:                  newHealthTracker(),
		kubeletRootDir:          config.KubeletRootDir,
		cdiDir:                  cdiSpecDir,
	}
	plugin.forceImmediateSharedCPUReclaim = config.ForceImmediateSharedCPUReclaim
	if force := config.ForceImmediateSharedCPUReclaim; force != nil && *force {
		plugin.reconcile = &reconcileState{}
	}

	if config.CheckpointDir == "" {
		return nil, fmt.Errorf("missing checkpoint directory")
	}
	manager, err := checkpoint.NewManager(logger, config.CheckpointDir, "allocation_state")
	if err != nil {
		return nil, fmt.Errorf("failed to create checkpoint manager: %w", err)
	}
	plugin.checkpointMgr = manager

	topo, err := providers.EnsureCPUInfo().GetCPUTopology(logger)
	if err != nil {
		return nil, fmt.Errorf("failed to get CPU topology: %w", err)
	}
	if topo == nil {
		return nil, fmt.Errorf("failed to get CPU topology: topology is nil")
	}
	plugin.topology.CPUTopology = topo
	managedCPUs := plugin.topology.ManagedCPUs()
	logger.V(2).Info("detected topology-validated CPUs", "cpus", managedCPUs.String())

	if config.ExposePCIeRoots {
		if err := plugin.pcieRootMapper.Probe(logger, providers.EnsureSysFS(), managedCPUs); err != nil {
			return nil, fmt.Errorf("failed to list PCIe domains: %w", err)
		}
	}

	if !config.SharedOnlyCPUs.IsEmpty() {
		// Shared-only CPUs go into container cpusets as is, so they must be
		// online in the kernel; the topology-validated set may omit valid CPUs.
		onlineCPUs, err := cpuinfo.ReadOnlineCPUs(providers.EnsureSysFS())
		if err != nil {
			return nil, fmt.Errorf("failed to read online CPUs: %w", err)
		}
		if !config.SharedOnlyCPUs.IsSubsetOf(onlineCPUs) {
			return nil, fmt.Errorf("sharedOnlyCPUs %q are not all online (online CPUs %q)", config.SharedOnlyCPUs.String(), onlineCPUs.String())
		}
		if overlap := config.SharedOnlyCPUs.Intersection(config.ReservedCPUs); !overlap.IsEmpty() {
			logger.Info("sharedOnlyCPUs overlap reservedCPUs, containers without a claim will run on the overlapping CPUs", "cpus", overlap.String())
		}
	}
	plugin.allocationState = store.NewAllocationState(topo, store.AllocationStateConfig{
		NodeName:               config.NodeName,
		ReservedCPUs:           config.ReservedCPUs,
		SharedOnlyCPUs:         config.SharedOnlyCPUs,
		IntraPodSharingAllowed: config.PublishNodeAllocatableResourceMapping,
	})
	// Fail closed: a checkpoint we cannot trust must not be replaced by guesses from the runtime env.
	restored, err := plugin.allocationState.LoadState(logger, manager)
	if err != nil {
		return nil, fmt.Errorf("failed to load allocation state checkpoint: %w", err)
	}
	plugin.checkpointRestored = restored
	logger.Info("allocation state checkpoint", "restored", restored, "path", manager.GetPath())
	plugin.refreshAllocationMetrics()
	plugin.podState = store.NewPodState()

	exposeExtAttrs := false
	logger.Info("creating CPU allocator", "method", config.Allocator)
	switch config.Allocator {
	case driverconfig.AllocatorExternal:
		plugin.cpuAllocator = cpuallocator.NewExternal(config.DriverName, managedCPUs, config.ReservedCPUs, config.SharedOnlyCPUs)
		exposeExtAttrs = true
	default:
		// TODO: we do publish coreID in individual mode. Therefore, this is a breaking change
		// because it changes the IDs. We would need at least another attribute to publish the
		// raw, hardware coreID. But all of this is moot because individual mode is slated to
		// be removed once we reach consensus in https://github.com/kubernetes-sigs/dra-driver-cpu/issues/399
		plugin.cpuAllocator = cpuallocator.NewCPUManager(config.DriverName, cpuinfo.DisambiguateTopology(logger, topo))
	}

	result, err := device.Build(device.BuildInput{
		Inventory:                             plugin.topology.Inventory,
		Layout:                                device.FindLayout(plugin.cpuDeviceMode, plugin.cpuDeviceGroupBy),
		PCIeRootMapper:                        plugin.pcieRootMapper,
		PublishNodeAllocatableResourceMapping: config.PublishNodeAllocatableResourceMapping,
		ExposeExtAttrs:                        exposeExtAttrs,
	})
	if err != nil {
		return nil, err
	}

	plugin.topology.Mapping = result.Mapping
	if len(result.Devices) > 0 {
		// Chunk devices into slices of at most devicesPerResourceSlice
		plugin.topology.deviceSlices = slices.Collect(slices.Chunk(result.Devices, plugin.devicesPerResourceSlice))
	}

	for _, d := range result.Devices {
		plugin.health.devices[d.Name] = &deviceHealthEntry{
			status:  kubeletplugin.HealthStatusHealthy,
			message: "device initialized",
		}
	}

	return plugin, nil
}

// registrarDir is the kubelet plugin registration directory, always
// <kubelet-root>/plugins_registry.
func registrarDir(kubeletRootDir string) string {
	return filepath.Join(kubeletRootDir, "plugins_registry")
}

// pluginDataDir is the per-driver directory where the DRA socket is created. It
// includes the driver name because the kubeletplugin contract requires it not
// to be shared with other kubelet plugins.
func pluginDataDir(kubeletRootDir, driverName string) string {
	return filepath.Join(kubeletRootDir, "plugins", driverName)
}

// unixPathMax is the longest pathname a Unix domain socket can be bound to:
// sun_path is 108 bytes and the kernel needs the terminating NUL.
const unixPathMax = 107

// checkSocketPathFits rejects a kubelet root that leaves no room for the socket
// the kubeletplugin helper binds underneath it. The registrar path is the longer
// of the two the helper binds, so checking it covers both.
//
// Not in Config.Validate with the root's other checks because the length depends
// on the driver name, which the config does not carry. sun_path is a byte
// buffer, so this counts bytes rather than characters.
//
// The name is <driver>-reg.sock while rolling updates are off. Turning them on
// puts the UID in it, which this budget and the chart's both have to follow, and
// RegistrarSocketFilename cannot pin the name back because the two options are
// mutually exclusive.
func checkSocketPathFits(kubeletRootDir, driverName string) error {
	socket := filepath.Join(registrarDir(kubeletRootDir), driverName+"-reg.sock")
	if len(socket) > unixPathMax {
		return fmt.Errorf("kubelet registrar socket path %q is %d bytes, over the %d-byte limit for a Unix socket path: kubeletRootDir has %d bytes to spend and is using %d",
			socket, len(socket), unixPathMax,
			unixPathMax-(len(socket)-len(kubeletRootDir)), len(kubeletRootDir))
	}
	return nil
}

// Start registers the plugin with kubelet, starts the NRI plugin, and begins
// async resource publication. Setup must have been called first.
func (cp *CPUDriver) Start(ctx context.Context) (<-chan error, error) {
	ctx, logger := ctxlog.WithValues(ctx, "driver", cp.driverName)

	asyncErr := make(chan error, 1)

	if err := checkSocketPathFits(cp.kubeletRootDir, cp.driverName); err != nil {
		return asyncErr, err
	}
	// Check before registering, so the driver never publishes CPUs that 0.3.x claims still hold.
	if err := checkLegacyNamedCDI(cp.cdiDir); err != nil {
		return asyncErr, err
	}

	driverPluginPath := pluginDataDir(cp.kubeletRootDir, cp.driverName)
	if err := os.MkdirAll(driverPluginPath, 0750); err != nil {
		return asyncErr, fmt.Errorf("failed to create plugin path %s: %w", driverPluginPath, err)
	}

	cdiMgr, err := NewCdiManager(logger, cp.driverName, cp.cdiDir)
	if err != nil {
		return asyncErr, fmt.Errorf("failed to create CDI manager: %w", err)
	}
	cp.cdiMgr = cdiMgr

	kubeletOpts := []kubeletplugin.Option{
		kubeletplugin.DriverName(cp.driverName),
		kubeletplugin.NodeName(cp.nodeName),
		kubeletplugin.KubeClient(cp.kubeClient),
		kubeletplugin.RegistrarDirectoryPath(registrarDir(cp.kubeletRootDir)),
		kubeletplugin.PluginDataDirectoryPath(driverPluginPath),
		kubeletplugin.EnableDeviceMetadata(true, []schema.GroupVersion{
			drametadatav1beta1.SchemeGroupVersion,
			drametadatav1alpha1.SchemeGroupVersion,
		}),
		kubeletplugin.HealthService(true),
	}
	d, err := kubeletplugin.Start(ctx, cp, kubeletOpts...)
	if err != nil {
		return asyncErr, fmt.Errorf("start kubelet plugin: %w", err)
	}
	cp.draPlugin = d
	if err := waitForRegistration(ctx, d, registrarDir(cp.kubeletRootDir), registrationPollInterval, registrationTimeout); err != nil {
		return asyncErr, err
	}

	// register the NRI plugin
	nriOpts := []stub.Option{
		stub.WithPluginName(cp.driverName),
		stub.WithPluginIdx("00"),
		// https://github.com/containerd/nri/pull/173
		// Otherwise it silently exits the program
		stub.WithOnClose(func() {
			logger.Info("NRI plugin closed")
		}),
	}
	stub, err := stub.New(cp, nriOpts...)
	if err != nil {
		return asyncErr, fmt.Errorf("failed to create plugin stub: %w", err)
	}
	cp.nriPlugin = stub
	if cp.reconcile != nil {
		cp.reconcile.containerUpdater = stub
	}

	retryPolicy := defaultNRIRetryPolicy()
	go func() {
		if err := runNRIPluginWithRetry(ctx, cp.nriPlugin, retryPolicy); err != nil && ctx.Err() == nil {
			logger.Error(err, "NRI plugin failed to be restarted", "maxAttempts", retryPolicy.maxAttempts)
			asyncErr <- err
		}
	}()

	// publish available resources
	go cp.PublishResources(ctx)

	// periodically (every healthResendInterval) resend device health so
	// the kubelet's lease on it does not expire (see WatchHealthStatus in
	// health.go)
	go cp.healthResendLoop(ctx)

	return asyncErr, nil
}

// Stop stops the CPUDriver.
func (cp *CPUDriver) Stop() {
	cp.health.Stop()
	cp.nriPlugin.Stop()
	cp.draPlugin.Stop()
}

func getDeviceAttributes(deviceSlices [][]resourceapi.Device, deviceName string) (map[resourceapi.QualifiedName]resourceapi.DeviceAttribute, bool) {
	for _, slice := range deviceSlices {
		for _, dev := range slice {
			if dev.Name == deviceName {
				return dev.Attributes, true
			}
		}
	}
	return nil, false
}

// Shutdown is called when the runtime is shutting down.
func (cp *CPUDriver) Shutdown(ctx context.Context) {
	logger := ctxlog.FromContext(ctx)
	logger.Info("runtime shutting down")
}

// waitForRegistration waits for kubelet to report the plugin as registered. On timeout
// it reports the last reason kubelet gave for refusing, or that it never reported at all.
func waitForRegistration(ctx context.Context, p KubeletPlugin, registrarPath string, interval, timeout time.Duration) error {
	logger := ctxlog.FromContext(ctx)
	var lastRejection string
	var sawStatus bool
	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(context.Context) (bool, error) {
		status := p.RegistrationStatus()
		if status == nil {
			return false, nil
		}
		sawStatus = true
		// Kubelet retries from scratch, so keep the newest reason but do not stop here.
		// Only the newest survives to the error, so an earlier one is logged instead of lost.
		if status.Error != "" && status.Error != lastRejection {
			if lastRejection != "" {
				logger.Info("kubelet gave a new reason for refusing the plugin", "previous", lastRejection, "current", status.Error)
			}
			lastRejection = status.Error
		}
		return status.PluginRegistered, nil
	})
	// Only a timeout is worth explaining; a cancelled context is the caller shutting down.
	if !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	switch {
	case lastRejection != "":
		return fmt.Errorf("kubelet did not register the plugin, last rejection was %q: %w", lastRejection, err)
	case sawStatus:
		return fmt.Errorf("kubelet did not register the plugin and reported no reason: %w", err)
	default:
		return fmt.Errorf("kubelet never reported a registration status, check that it watches %s: %w", registrarPath, err)
	}
}

type nriRunner interface {
	Run(context.Context) error
}

type nriRetryPolicy struct {
	maxAttempts int
	backoff     wait.Backoff
	resetAfter  time.Duration
	now         func() time.Time
	sleep       func(context.Context, time.Duration) error
}

func defaultNRIRetryPolicy() nriRetryPolicy {
	return nriRetryPolicy{
		maxAttempts: maxAttempts,
		backoff: wait.Backoff{
			Duration: nriRetryInitialBackoff,
			Factor:   2,
			Cap:      nriRetryMaxBackoff,
			Steps:    math.MaxInt32,
		},
		resetAfter: nriRetryResetAfter,
		now:        time.Now,
		sleep:      sleepWithContext,
	}
}

func (p nriRetryPolicy) validate() error {
	if p.maxAttempts <= 0 {
		return fmt.Errorf("invalid NRI retry maxAttempts %d: must be positive", p.maxAttempts)
	}
	if p.backoff.Duration < 0 {
		return fmt.Errorf("invalid NRI retry backoff duration %v: must be non-negative", p.backoff.Duration)
	}
	if p.backoff.Cap < 0 {
		return fmt.Errorf("invalid NRI retry backoff cap %v: must be non-negative", p.backoff.Cap)
	}
	if p.backoff.Cap > 0 && p.backoff.Duration > p.backoff.Cap {
		return fmt.Errorf("invalid NRI retry backoff duration %v: must not exceed cap %v", p.backoff.Duration, p.backoff.Cap)
	}
	if p.backoff.Factor < 0 {
		return fmt.Errorf("invalid NRI retry backoff factor %v: must be non-negative", p.backoff.Factor)
	}
	if p.now == nil {
		return fmt.Errorf("invalid NRI retry policy: now function must be set")
	}
	if p.sleep == nil {
		return fmt.Errorf("invalid NRI retry policy: sleep function must be set")
	}
	return nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func runNRIPluginWithRetry(ctx context.Context, plugin nriRunner, policy nriRetryPolicy) error {
	logger := ctxlog.FromContext(ctx)
	if err := policy.validate(); err != nil {
		return err
	}

	backoff := policy.backoff
	var lastErr error
	for attempts := 0; ; {
		startedAt := policy.now()
		err := plugin.Run(ctx)
		if ctx.Err() != nil {
			logger.Info("NRI plugin stopped", "reason", "context cancelled")
			return ctx.Err()
		}
		lastErr = err

		// A session that stayed up long enough proves the connection was healthy,
		// so a later runtime restart starts from a fresh retry budget.
		if policy.resetAfter > 0 && policy.now().Sub(startedAt) >= policy.resetAfter {
			attempts = 0
			backoff = policy.backoff
			if err != nil {
				logger.Info("NRI plugin disconnected, restarting", "err", err)
			} else {
				logger.Info("NRI plugin disconnected, restarting")
			}
			continue
		}

		attempts++
		if attempts >= policy.maxAttempts {
			break
		}

		delay := backoff.Step()
		if err != nil {
			logger.Info("NRI plugin failed, restarting", "attempt", attempts, "maxAttempts", policy.maxAttempts, "backoff", delay, "err", err)
		} else {
			logger.Info("NRI plugin exited unexpectedly, restarting", "attempt", attempts, "maxAttempts", policy.maxAttempts, "backoff", delay)
		}

		if err := policy.sleep(ctx, delay); err != nil {
			if ctx.Err() != nil {
				logger.Info("NRI plugin stopped", "reason", "context cancelled")
				return ctx.Err()
			}
			return err
		}
	}

	if lastErr != nil {
		return fmt.Errorf("NRI plugin failed after %d consecutive attempts: %w", policy.maxAttempts, lastErr)
	}
	return fmt.Errorf("NRI plugin exited unexpectedly after %d consecutive attempts", policy.maxAttempts)
}

// generateShortID generates a non-crypto safe unique ID in cases on which a full UUID would be a overkill.
func generateShortID(length int) string {
	const hexDigits = "0123456789abcdef"
	b := make([]byte, length)
	for i := range b {
		b[i] = hexDigits[rand.IntN(len(hexDigits))] //nolint:gosec
	}
	return string(b)
}
