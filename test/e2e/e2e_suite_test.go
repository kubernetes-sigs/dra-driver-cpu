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

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	dracpuapi "github.com/kubernetes-sigs/dra-driver-cpu/api"
	"github.com/kubernetes-sigs/dra-driver-cpu/api/allocation/v1alpha1"
	driverconfigv1alpha1 "github.com/kubernetes-sigs/dra-driver-cpu/api/driverconfig/v1alpha1"
	"github.com/kubernetes-sigs/dra-driver-cpu/internal/runtimecompat"
	podmatchers "github.com/kubernetes-sigs/dra-driver-cpu/test/matchers/pod"
	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/discovery"
	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/fixture"
	e2epod "github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/pod"
	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/portforward"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"k8s.io/utils/cpuset"
)

func TestE2E(t *testing.T) {
	klog.SetLoggerWithOptions(ginkgo.GinkgoLogr, klog.ContextualLogger(true))
	gomega.RegisterFailHandler(ginkgo.Fail)
	ginkgo.RunSpecs(t, "DRA CPU Driver E2E Suite")
}

// shared code which is not ready yet to be moved into a test/pkg/... package

const (
	argAllocator              = "--allocator="
	defaultDaemonSetNamespace = "kube-system"
	daemonSetLabel            = "app=dracpu"
	driverDaemonSetName       = e2epod.DRACPUDriverDaemonSetName
	suitePollInterval         = 2 * time.Second
	suitePollTimeout          = 2 * time.Minute
)

var daemonSetNamespace = getEnvDaemonSetNamespace()

func getEnvDaemonSetNamespace() string {
	if val := os.Getenv("DRACPU_E2E_DAEMONSET_NAMESPACE"); val != "" {
		return val
	}
	return defaultDaemonSetNamespace
}

func withDriverMetrics(ctx context.Context, kubeClient kubernetes.Interface, config *rest.Config, nodeName string, body func(metricsURL string)) {
	ginkgo.GinkgoHelper()
	pod, err := e2epod.GetDRACPUPod(ctx, kubeClient, nodeName, daemonSetNamespace)
	gomega.Expect(err).ToNot(gomega.HaveOccurred(), "find driver pod on node %q", nodeName)
	err = portforward.WithHTTP(ctx, kubeClient, config, pod, driverHTTPPort, ginkgo.GinkgoWriter, func(baseURL string) {
		body(baseURL + metricsPath)
	})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
}

func listDriverPods(ctx context.Context, client kubernetes.Interface) ([]v1.Pod, error) {
	podList, err := client.CoreV1().Pods(daemonSetNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: daemonSetLabel,
	})
	if err != nil {
		return nil, fmt.Errorf("listing pods with selector %q in %q: %w",
			daemonSetLabel, daemonSetNamespace, err)
	}
	return podList.Items, nil
}

func waitForRunningDriverPods(ctx context.Context, client kubernetes.Interface) []v1.Pod {
	ginkgo.GinkgoHelper()

	var pods []v1.Pod
	gomega.Eventually(func(g gomega.Gomega) {
		var err error
		pods, err = listDriverPods(ctx, client)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(pods).NotTo(gomega.BeEmpty(),
			"no dra-driver-cpu pods found with selector %q in namespace %q",
			daemonSetLabel, daemonSetNamespace)
		for _, pod := range pods {
			g.Expect(pod.Status.Phase).To(gomega.Equal(v1.PodRunning),
				"pod %q on node %q is not Running (phase=%s)",
				pod.Name, pod.Spec.NodeName, pod.Status.Phase)
		}
	}).WithTimeout(suitePollTimeout).WithPolling(suitePollInterval).Should(gomega.Succeed(),
		"timed out waiting for dra-driver-cpu pods to reach Running phase")

	return pods
}

func EventuallyFailedToCreate(ctx context.Context, fxt *fixture.Fixture, pod *v1.Pod) {
	ginkgo.GinkgoHelper()

	gomega.Eventually(func() *v1.Pod {
		pod, err := fxt.K8SClientset.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			return nil
		}
		return pod
	}).WithTimeout(time.Minute).WithPolling(2 * time.Second).Should(podmatchers.BeFailedToCreate(fxt.Log))
}

// expectExtraNodeAllocatableCPUs verifies the scheduler-populated extraNodeAllocatableResources
// on a pod using one CPU claim: with the node allocatable mapping enabled it must report the
// pod and per-container CPU entries, otherwise the field must be absent. The scheduler writes
// the status at PreBind, so it is final by the time the pod runs; polling is defensive.
func expectExtraNodeAllocatableCPUs(ctx context.Context, cs kubernetes.Interface, pod *v1.Pod, wantPodCPUs, wantContainerCPUs int64, nodeAllocatableMapping bool) {
	ginkgo.GinkgoHelper()

	if !nodeAllocatableMapping {
		current, err := cs.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		gomega.Expect(current.Status.ExtraNodeAllocatableResources).To(gomega.BeEmpty(),
			"extraNodeAllocatableResources must be absent when the node allocatable mapping is disabled")
		return
	}

	// Container entries must cover exactly the containers that reference a claim.
	var claimContainers []string
	for _, cnt := range pod.Spec.Containers {
		if len(cnt.Resources.Claims) > 0 {
			claimContainers = append(claimContainers, cnt.Name)
		}
	}
	gomega.Expect(claimContainers).ToNot(gomega.BeEmpty(),
		"pod %s/%s has no containers referencing resource claims", pod.Namespace, pod.Name)

	gomega.Eventually(func(ctx context.Context) (*v1.Pod, error) {
		return cs.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(2 * time.Second).
		Should(podmatchers.HaveExtraNodeAllocatableCPUs(claimContainers, wantPodCPUs, wantContainerCPUs))
}

// getDriverConfig fetches the dracpu DaemonSet and returns the deployed driver's
// configuration via getDriverConfigValues, preserving omitted fields.
func getDriverConfig(ctx context.Context, cs kubernetes.Interface) driverconfigv1alpha1.Config {
	ginkgo.GinkgoHelper()
	daemonSet, err := cs.AppsV1().DaemonSets(daemonSetNamespace).Get(ctx, driverDaemonSetName, metav1.GetOptions{})
	gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot get dracpu daemonset")
	values, err := getDriverConfigValues(ctx, cs, daemonSetNamespace, daemonSet)
	gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot read dracpu driver config values")
	return values
}

func makeCPUSetFromDiscoveredCPUInfo(cpuInfo discovery.DRACPUInfo) cpuset.CPUSet {
	coreIDs := make([]int, len(cpuInfo.CPUs))
	for idx, cpu := range cpuInfo.CPUs {
		coreIDs[idx] = cpu.CpuID
	}
	return cpuset.New(coreIDs...)
}

type CPUAllocation struct {
	// CPUAssigned is the CPUSet reported by cgroups
	CPUAssigned cpuset.CPUSet
	// CPUAffinity is the CPUSet matching the tester affinity
	CPUAffinity cpuset.CPUSet
	// CPUReported is the CPUSet reported by the environment variables
	CPUReported cpuset.CPUSet
}

func unmarshalLatestReport(data string, v any) error {
	lines := strings.Split(strings.TrimSpace(data), "\n")
	var lastErr error
	for _, line := range slices.Backward(lines) {
		err := json.Unmarshal([]byte(line), v)
		if err == nil {
			return nil
		}
		lastErr = err
	}
	return fmt.Errorf("no JSON line found in %d log lines: %w", len(lines), lastErr)
}

// getTesterCPUAllocation returns the CPU allocation reported by the named
// tester container. It is the fail-fast wrapper around readTesterCPUAllocation
// for callers that are not polling.
func getTesterCPUAllocation(ctx context.Context, cs kubernetes.Interface, pod *v1.Pod, containerName string) CPUAllocation {
	ginkgo.GinkgoHelper()

	alloc, err := readTesterCPUAllocation(ctx, cs, pod, containerName)
	gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot read the CPU allocation of %s/%s/%s", pod.Namespace, pod.Name, containerName)
	return alloc
}

// readTesterCPUAllocation reads the CPU allocation the named tester container
// reports. The tester re-reads its cgroup cpuset periodically, so the reported
// allocation reflects the container state at the time of its last report.
// It returns errors instead of failing the spec, so callers can poll it from an
// Eventually block.
func readTesterCPUAllocation(ctx context.Context, cs kubernetes.Interface, pod *v1.Pod, containerName string) (CPUAllocation, error) {
	data, err := e2epod.GetLogsForContainer(ctx, cs, pod.Namespace, pod.Name, containerName)
	if err != nil {
		return CPUAllocation{}, fmt.Errorf("get logs for %s/%s/%s: %w", pod.Namespace, pod.Name, containerName, err)
	}

	testerInfo := discovery.DRACPUTester{}
	if err := unmarshalLatestReport(data, &testerInfo); err != nil {
		return CPUAllocation{}, fmt.Errorf("read the tester report of %s/%s/%s: %w", pod.Namespace, pod.Name, containerName, err)
	}

	ret := CPUAllocation{}
	ret.CPUAssigned, err = cpuset.Parse(testerInfo.Allocation.CPUs)
	if err != nil {
		return CPUAllocation{}, fmt.Errorf("parse the assigned cpuset %q of %s/%s/%s: %w", testerInfo.Allocation.CPUs, pod.Namespace, pod.Name, containerName, err)
	}
	ret.CPUAffinity, err = cpuset.Parse(testerInfo.Runtimeinfo.CPUAffinity)
	if err != nil {
		return CPUAllocation{}, fmt.Errorf("parse the affinity cpuset %q of %s/%s/%s: %w", testerInfo.Runtimeinfo.CPUAffinity, pod.Namespace, pod.Name, containerName, err)
	}
	ret.CPUReported, err = testerInfo.Runtimeinfo.Environ.AssignedCPUSet()
	if err != nil && !errors.Is(err, discovery.ErrNotFound) { // no exclusive claims reports NotFound
		return CPUAllocation{}, fmt.Errorf("parse the assigned cpuset environment variable of %s/%s/%s: %w", pod.Namespace, pod.Name, containerName, err)
	}
	return ret, nil
}

// readCurrentCPUSet returns the CPU set the named tester container currently
// reports as assigned. It is the read side of CPU set assertions: a polling
// block reads the current state and applies a matcher to it.
func readCurrentCPUSet(ctx context.Context, cs kubernetes.Interface, pod *v1.Pod, containerName string) (cpuset.CPUSet, error) {
	alloc, err := readTesterCPUAllocation(ctx, cs, pod, containerName)
	if err != nil {
		return cpuset.New(), err
	}
	return alloc.CPUAssigned, nil
}

// currentCPUSetOf returns a function that reads the CPU set currently assigned
// to the pod's first container. The function returns errors instead of failing
// the spec, so it can be passed directly to Eventually and Consistently, which
// retry the read; the caller applies the matcher.
func currentCPUSetOf(ctx context.Context, cs kubernetes.Interface, pod *v1.Pod) func() (cpuset.CPUSet, error) {
	return func() (cpuset.CPUSet, error) {
		return readCurrentCPUSet(ctx, cs, pod, pod.Spec.Containers[0].Name)
	}
}

func excludeNodeFromDriverDaemonSet(ctx context.Context, cs kubernetes.Interface, nodeName string) {
	ginkgo.GinkgoHelper()

	gomega.Eventually(func(g gomega.Gomega) {
		ds, err := cs.AppsV1().DaemonSets(daemonSetNamespace).Get(ctx, driverDaemonSetName, metav1.GetOptions{})
		g.Expect(err).ToNot(gomega.HaveOccurred())

		req := v1.NodeSelectorRequirement{
			Key:      "kubernetes.io/hostname",
			Operator: v1.NodeSelectorOpNotIn,
			Values:   []string{nodeName},
		}
		if ds.Spec.Template.Spec.Affinity == nil {
			ds.Spec.Template.Spec.Affinity = &v1.Affinity{}
		}
		if ds.Spec.Template.Spec.Affinity.NodeAffinity == nil {
			ds.Spec.Template.Spec.Affinity.NodeAffinity = &v1.NodeAffinity{}
		}
		if ds.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
			ds.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &v1.NodeSelector{}
		}
		terms := ds.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		if len(terms) == 0 {
			ds.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms = []v1.NodeSelectorTerm{{
				MatchExpressions: []v1.NodeSelectorRequirement{req},
			}}
		} else {
			for i := range terms {
				terms[i].MatchExpressions = append(terms[i].MatchExpressions, req)
			}
		}

		_, err = cs.AppsV1().DaemonSets(daemonSetNamespace).Update(ctx, ds, metav1.UpdateOptions{})
		g.Expect(err).ToNot(gomega.HaveOccurred())
	}).WithTimeout(suitePollTimeout).WithPolling(suitePollInterval).Should(gomega.Succeed(), "failed to update DaemonSet affinity")
}

func restoreDriverDaemonSet(ctx context.Context, cs kubernetes.Interface, orgDaemonSet *appsv1.DaemonSet) {
	ginkgo.GinkgoHelper()

	gomega.Eventually(func(g gomega.Gomega) {
		ds, err := cs.AppsV1().DaemonSets(daemonSetNamespace).Get(ctx, driverDaemonSetName, metav1.GetOptions{})
		g.Expect(err).ToNot(gomega.HaveOccurred())

		ds.Spec = orgDaemonSet.Spec
		_, err = cs.AppsV1().DaemonSets(daemonSetNamespace).Update(ctx, ds, metav1.UpdateOptions{})
		g.Expect(err).ToNot(gomega.HaveOccurred())
	}).WithTimeout(suitePollTimeout).WithPolling(suitePollInterval).Should(gomega.Succeed())
}

func waitForDriverPodTerminationOnNode(ctx context.Context, cs kubernetes.Interface, nodeName string) {
	ginkgo.GinkgoHelper()

	gomega.Eventually(func(g gomega.Gomega) {
		pods, err := listDriverPods(ctx, cs)
		g.Expect(err).ToNot(gomega.HaveOccurred())

		terminated := true
		for _, pod := range pods {
			if pod.Spec.NodeName == nodeName && pod.Status.Phase != v1.PodFailed && pod.Status.Phase != v1.PodSucceeded {
				terminated = false
				break
			}
		}
		g.Expect(terminated).To(gomega.BeTrue(), "driver pod on node %q is still running", nodeName)
	}).WithTimeout(suitePollTimeout).WithPolling(suitePollInterval).Should(gomega.Succeed(), "timed out waiting for pod to terminate")
}

func waitForDriverPodReadyOnNode(ctx context.Context, cs kubernetes.Interface, nodeName string) {
	ginkgo.GinkgoHelper()

	gomega.Eventually(func(g gomega.Gomega) {
		pods, err := listDriverPods(ctx, cs)
		g.Expect(err).ToNot(gomega.HaveOccurred())

		ready := false
		for _, pod := range pods {
			if pod.Spec.NodeName != nodeName {
				continue
			}
			for _, containerStatus := range pod.Status.ContainerStatuses {
				if containerStatus.Ready {
					ready = true
					break
				}
			}
			if ready {
				break
			}
		}
		g.Expect(ready).To(gomega.BeTrue(), "driver pod on node %q is not ready", nodeName)
	}).WithTimeout(suitePollTimeout).WithPolling(suitePollInterval).Should(gomega.Succeed(), "timed out waiting for pod to become ready")
}

// discoverNodeCPUInfo runs the discovery image on the node and returns the CPU
// information it reports.
func discoverNodeCPUInfo(ctx context.Context, fxt *fixture.Fixture, nodeName, image string) (discovery.DRACPUInfo, error) {
	infoPod := discovery.MakePod(fxt.Namespace.Name, image)
	infoPod = e2epod.PinToNode(infoPod, nodeName)
	infoPod, err := e2epod.RunToCompletion(ctx, fxt.K8SClientset, infoPod)
	if err != nil {
		return discovery.DRACPUInfo{}, fmt.Errorf("create discovery pod: %w", err)
	}

	data, err := e2epod.GetLogs(ctx, fxt.K8SClientset, infoPod)
	if err != nil {
		return discovery.DRACPUInfo{}, fmt.Errorf("get discovery pod logs: %w", err)
	}

	var cpuInfo discovery.DRACPUInfo
	if err := unmarshalLatestReport(data, &cpuInfo); err != nil {
		return discovery.DRACPUInfo{}, fmt.Errorf("read discovered CPU information: %w", err)
	}
	return cpuInfo, nil
}

// discoverAvailableCPUs returns the CPUs the driver can allocate on the node,
// excluding the reserved CPUs.
func discoverAvailableCPUs(ctx context.Context, fxt *fixture.Fixture, nodeName, image string, reservedCPUs cpuset.CPUSet) (cpuset.CPUSet, error) {
	cpuInfo, err := discoverNodeCPUInfo(ctx, fxt, nodeName, image)
	if err != nil {
		return cpuset.New(), err
	}
	return makeCPUSetFromDiscoveredCPUInfo(cpuInfo).Difference(reservedCPUs), nil
}

// claimContainerResources returns the standard resources for a container using a CPU claim
// of numCPUs, following docs/user/workload-requirements.md for the given mode:
// with the node allocatable mapping the claim's CPUs must not be duplicated in the spec,
// without it they must be mirrored in requests and limits.
func claimContainerResources(numCPUs int64, nodeAllocatableMapping bool) (requests, limits v1.ResourceList) {
	ginkgo.GinkgoHelper()
	memQty, err := resource.ParseQuantity("256Mi") // random "low enough" value
	gomega.Expect(err).ToNot(gomega.HaveOccurred())

	requests = v1.ResourceList{v1.ResourceMemory: memQty}
	limits = v1.ResourceList{v1.ResourceMemory: memQty}
	if !nodeAllocatableMapping {
		cpuQty := resource.NewQuantity(numCPUs, resource.DecimalSI)
		requests[v1.ResourceCPU] = *cpuQty
		limits[v1.ResourceCPU] = *cpuQty
	}
	return requests, limits
}

func makeTesterPodWithExclusiveCPUClaim(ns, image, cpuClaimTemplateName string, numCPUs int64, nodeName string, nodeAllocatableMapping bool) *v1.Pod {
	ginkgo.GinkgoHelper()
	requests, limits := claimContainerResources(numCPUs, nodeAllocatableMapping)
	return makeTesterPodWithExclusiveCPUClaimResources(ns, image, cpuClaimTemplateName, nodeName, requests, limits)
}

// makeTesterPodWithExclusiveCPUClaimWithoutCPURequest deliberately omits the
// ordinary CPU request/limit. This allows the scheduler to place all DRA
// claims, so the test can exercise the driver's NRI handling when the shared
// pool is exhausted. The mirrored CPU request/limit behavior is covered by
// the regular claim tests and is expected to be scheduler-safe.
func makeTesterPodWithExclusiveCPUClaimWithoutCPURequest(ns, image, cpuClaimTemplateName, nodeName string) *v1.Pod {
	ginkgo.GinkgoHelper()
	memQty, err := resource.ParseQuantity("256Mi")
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	return makeTesterPodWithExclusiveCPUClaimResources(
		ns, image, cpuClaimTemplateName, nodeName,
		v1.ResourceList{v1.ResourceMemory: memQty},
		v1.ResourceList{v1.ResourceMemory: memQty},
	)
}

func makeTesterPodWithExclusiveCPUClaimResources(ns, image, cpuClaimTemplateName, nodeName string, requests, limits v1.ResourceList) *v1.Pod {
	ginkgo.GinkgoHelper()

	podWithClaim := &v1.Pod{
		GenerateName: "tester-pod-excl-cpu-claim-",
		Namespace:    ns,
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{
					Name:    "tester-container-1",
					Image:   image,
					Command: []string{"/dracputester"},
					Resources: v1.ResourceRequirements{
						Requests: requests,
						Limits:   limits,
						Claims: []v1.ResourceClaim{
							{
								Name: "tester-container-1-claim",
							},
						},
					},
				},
			},
			ResourceClaims: []v1.PodResourceClaim{
				{
					Name:                      "tester-container-1-claim",
					ResourceClaimTemplateName: new(cpuClaimTemplateName),
				},
			},
			RestartPolicy: v1.RestartPolicyAlways,
		},
	}
	return e2epod.PinToNode(podWithClaim, nodeName)
}

func makeTesterPodBestEffort(ns, image string) *v1.Pod {
	return &v1.Pod{
		GenerateName: "tester-pod-be-",
		Namespace:    ns,
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{
					Name:    "tester-container",
					Image:   image,
					Command: []string{"/dracputester"},
					// at the moment we depend on pod logs to learn the cpu allocation.
					// Therefore, the pod without resource claims, best-effort,
					// will loop periodically to provide the up to date information.
					// NOTE: We parse the last line of the logs to get the latest update.
				},
			},
			RestartPolicy: v1.RestartPolicyAlways,
		},
	}
}

func mustCreateBestEffortPod(ctx context.Context, fxt *fixture.Fixture, nodeName, dracpuTesterImage string) *v1.Pod {
	ginkgo.GinkgoHelper()
	stepf("creating a best-effort reference pod")
	pod := makeTesterPodBestEffort(fxt.Namespace.Name, dracpuTesterImage)
	pod = e2epod.PinToNode(pod, nodeName)
	pod, err := e2epod.CreateSync(ctx, fxt.K8SClientset, pod)
	gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot create tester pod: %v", err)
	return pod
}

func findArgInContainer(container *v1.Container, prefix string) (string, bool) {
	for _, arg := range container.Args {
		if after, ok := strings.CutPrefix(arg, prefix); ok {
			return after, true
		}
	}
	return "", false
}

// expectedSharedPool returns the cpuset of shared containers while exclusive
// claims hold allocatedCPUs.
func expectedSharedPool(sharedOnlyCPUs, availableCPUs, allocatedCPUs cpuset.CPUSet) cpuset.CPUSet {
	return availableCPUs.Difference(allocatedCPUs).Union(sharedOnlyCPUs)
}

// getDriverConfigValues reads the versioned ConfigMap, falling back to the
// legacy allocator flag when the deployment has no configuration file.
func getDriverConfigValues(ctx context.Context, client kubernetes.Interface, namespace string, ds *appsv1.DaemonSet) (driverconfigv1alpha1.Config, error) {
	var values driverconfigv1alpha1.Config
	cnt := &ds.Spec.Template.Spec.Containers[0]
	if _, ok := findArgInContainer(cnt, "--config="); ok {
		cm, err := client.CoreV1().ConfigMaps(namespace).Get(ctx, ds.Name+"-config", metav1.GetOptions{})
		if err != nil {
			return values, fmt.Errorf("getting driver config configmap for daemonset %s: %w", ds.Name, err)
		}
		cfg, err := driverconfigv1alpha1.Decode([]byte(cm.Data["config.yaml"]))
		if err != nil {
			return values, fmt.Errorf("decoding driver config configmap for daemonset %s: %w", ds.Name, err)
		}
		values = *cfg
	} else if val, ok := findArgInContainer(cnt, argAllocator); ok {
		values.Allocator = new(driverconfigv1alpha1.Allocator(val))
	}
	if err := values.Validate(); err != nil {
		return driverconfigv1alpha1.Config{}, fmt.Errorf("validating driver configuration for daemonset %s: %w", ds.Name, err)
	}
	return values, nil
}

func makeTesterPodWithNamedClaim(ns, image, nodeName string, nodeAllocatableMapping bool, claims ...*resourcev1.ResourceClaim) *v1.Pod {
	ginkgo.GinkgoHelper()
	requests, limits := claimContainerResources(countRequestedCPUs(claims), nodeAllocatableMapping)

	pod := &v1.Pod{
		GenerateName: "tester-pod-named-claim-",
		Namespace:    ns,
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{
					Name:    "tester-container-1",
					Image:   image,
					Command: []string{"/dracputester"},
					Resources: v1.ResourceRequirements{
						Requests: requests,
						Limits:   limits,
					},
				},
			},
			RestartPolicy: v1.RestartPolicyAlways,
		},
	}
	for idx, claim := range claims {
		claimName := claim.Name
		pod.Spec.Containers[0].Resources.Claims = append(pod.Spec.Containers[0].Resources.Claims, v1.ResourceClaim{
			Name: fmt.Sprintf("cpu-claim-%d", idx),
		})
		pod.Spec.ResourceClaims = append(pod.Spec.ResourceClaims, v1.PodResourceClaim{
			Name:              fmt.Sprintf("cpu-claim-%d", idx),
			ResourceClaimName: &claimName,
		})
	}
	return e2epod.PinToNode(pod, nodeName)
}

func makeTesterPodWithRequestsInContainer(ns, image, nodeName string, nodeAllocatableMapping bool, claimName string, requestNames ...string) *v1.Pod {
	ginkgo.GinkgoHelper()
	containers := make([]v1.Container, len(requestNames))
	for i, reqName := range requestNames {
		requests, limits := claimContainerResources(1, nodeAllocatableMapping)
		containers[i] = v1.Container{
			Name:    fmt.Sprintf("tester-container-%d", i),
			Image:   image,
			Command: []string{"/dracputester"},
			Resources: v1.ResourceRequirements{
				Requests: requests,
				Limits:   limits,
				Claims:   []v1.ResourceClaim{{Name: "cpu-claim", Request: reqName}},
			},
		}
	}
	pod := &v1.Pod{
		GenerateName: "tester-pod-per-request-",
		Namespace:    ns,
		Spec: v1.PodSpec{
			Containers: containers,
			ResourceClaims: []v1.PodResourceClaim{
				{
					Name:              "cpu-claim",
					ResourceClaimName: &claimName,
				},
			},
			RestartPolicy: v1.RestartPolicyAlways,
		},
	}
	return e2epod.PinToNode(pod, nodeName)
}

func makeResourceClaimSpec(cpus int, isConsumable bool, requestNames ...string) resourcev1.ResourceClaimSpec {
	if len(requestNames) == 0 {
		requestNames = []string{"request-cpus"}
	}
	requests := make([]resourcev1.DeviceRequest, len(requestNames))
	for i, name := range requestNames {
		if !isConsumable {
			requests[i] = resourcev1.DeviceRequest{
				Name: name,
				Exactly: &resourcev1.ExactDeviceRequest{
					DeviceClassName: dracpuapi.DriverName,
					Count:           int64(cpus),
				},
			}
			continue
		}
		requests[i] = resourcev1.DeviceRequest{
			Name: name,
			Exactly: &resourcev1.ExactDeviceRequest{
				DeviceClassName: dracpuapi.DriverName,
				Capacity: &resourcev1.CapacityRequirements{
					Requests: map[resourcev1.QualifiedName]resource.Quantity{
						"cpu": *resource.NewQuantity(int64(cpus), resource.DecimalSI),
					},
				},
			},
		}
	}
	return resourcev1.ResourceClaimSpec{
		Devices: resourcev1.DeviceClaim{
			Requests: requests,
		},
	}
}

func makeResourceClaimSpecWithOpaqueConfig(cpus int, isConsumable bool, cpusetStr string) resourcev1.ResourceClaimSpec {
	ginkgo.GinkgoHelper()
	spec := makeResourceClaimSpec(cpus, isConsumable)
	if cpusetStr != "" {
		config := v1alpha1.OpaqueConfig{
			APIVersion: v1alpha1.APIVersion,
			CPUConfig: v1alpha1.CPUConfig{
				CPUSet: cpusetStr,
			},
		}
		rawConfig, err := json.Marshal(config)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		spec.Devices.Config = []resourcev1.DeviceClaimConfiguration{
			{
				Requests: []string{spec.Devices.Requests[0].Name},
				Opaque: &resourcev1.OpaqueDeviceConfiguration{
					Driver: dracpuapi.DriverName,
					Parameters: runtime.RawExtension{
						Raw: rawConfig,
					},
				},
			},
		}
	}
	return spec
}

// countRequestedCPUs computes the CPU count for the exact CPU requests used by these tests.
func countRequestedCPUs(claims []*resourcev1.ResourceClaim) int64 {
	ginkgo.GinkgoHelper()

	var total int64
	for _, claim := range claims {
		gomega.Expect(claim).ToNot(gomega.BeNil(), "nil CPU claim")
		for _, request := range claim.Spec.Devices.Requests {
			gomega.Expect(request.Exactly).ToNot(gomega.BeNil(), "claim %s has unsupported request %s", claim.Name, request.Name)
			gomega.Expect(request.Exactly.AllocationMode).To(gomega.BeElementOf(resourcev1.DeviceAllocationMode(""), resourcev1.DeviceAllocationModeExactCount), "claim %s request %s has unsupported allocation mode", claim.Name, request.Name)

			count := request.Exactly.Count
			if count == 0 {
				count = 1 // ExactCount defaults to one device.
			}
			gomega.Expect(count).To(gomega.BeNumerically(">", 0), "claim %s request %s has invalid device count", claim.Name, request.Name)

			cpusPerDevice := int64(1) // In these tests, omitted capacity means one individual CPU device.
			if request.Exactly.Capacity != nil {
				// These e2e tests control the claim specs and always request the capacity as "cpu".
				quantity, found := request.Exactly.Capacity.Requests[resourcev1.QualifiedName("cpu")]
				gomega.Expect(found).To(gomega.BeTrue(), "claim %s request %s has no CPU capacity", claim.Name, request.Name)
				cpusPerDevice = quantity.Value()
				gomega.Expect(quantity.CmpInt64(cpusPerDevice)).To(gomega.Equal(0), "claim %s request %s has fractional CPU capacity", claim.Name, request.Name)
				gomega.Expect(cpusPerDevice).To(gomega.BeNumerically(">", 0), "claim %s request %s has invalid CPU capacity", claim.Name, request.Name)
			}
			total += count * cpusPerDevice
		}
	}
	gomega.Expect(total).To(gomega.BeNumerically(">", 0), "CPU claims request no CPUs")
	return total
}

// sharedCPUReclaimEnabled mirrors the driver's decision: an explicit setting
// wins, and when unset or auto the driver checks the runtime NRI reports, which is the
// one the kubelet reports as "<name>://<version>".
func sharedCPUReclaimEnabled(configured *driverconfigv1alpha1.SharedCPUReclaimPolicy, node *v1.Node) bool {
	if configured != nil {
		switch *configured {
		case driverconfigv1alpha1.SharedCPUReclaimEnabled:
			return true
		case driverconfigv1alpha1.SharedCPUReclaimDisabled:
			return false
		}
	}
	name, version, _ := strings.Cut(node.Status.NodeInfo.ContainerRuntimeVersion, "://")
	supported, _ := runtimecompat.SupportsUnsolicitedUpdate(name, version)
	return supported
}

func stepf(format string, args ...any) {
	ginkgo.GinkgoHelper()
	ginkgo.By(fmt.Sprintf(format, args...))
}
