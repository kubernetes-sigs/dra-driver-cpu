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

package e2e

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	driverconfigv1alpha1 "github.com/kubernetes-sigs/dra-driver-cpu/api/driverconfig/v1alpha1"
	cpusetmatchers "github.com/kubernetes-sigs/dra-driver-cpu/test/matchers/cpuset"
	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/client"
	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/fixture"
	e2enode "github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/node"
	e2epod "github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/pod"
	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/portforward"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/cpuset"
	"k8s.io/utils/ptr"
)

const (
	// rebootPollInterval is the polling cadence shared by all the asynchronous
	// checks in this suite.
	rebootPollInterval = 2 * time.Second

	// rebootPollTimeout bounds a single asynchronous check. A node reboot on a
	// local cluster converges well within this budget; go test needs a larger
	// -timeout than its 10m default to turn a stuck suite into a clean failure
	// instead of a panic, which the Makefile provides.
	rebootPollTimeout = 3 * time.Minute

	// rebootConvergeGrace is how long the specs watch the driver for a second
	// prepare after a kubelet-only restart. Restarting the kubelet must not
	// re-prepare, so this is a negative check and the window is its strength.
	rebootConvergeGrace = 60 * time.Second

	prepareClaimsTotalMetric   = "dra_cpu_prepare_claims_total"
	unprepareClaimsTotalMetric = "dra_cpu_unprepare_claims_total"

	// rebootSpecLabel marks the specs which inject faults at the node level.
	// They need a cluster whose nodes run as containers on the test host.
	rebootSpecLabel = "node-fault"

	// nodeFaultOptInEnvVar opts in to the specs which reboot a worker node. They
	// are disruptive, so they stay disabled unless it is set to a true value.
	nodeFaultOptInEnvVar = "DRACPU_E2E_NODE_FAULT"
)

// This suite complements the unit coverage with a real cluster check of the
// behavior kubelet relies on after a node reboot: the node loses the CDI specs
// the driver wrote, so kubelet calls NodePrepareResources again and the driver
// must prepare the claim again without recording errors. The spec only pins down
// the CPU count, because a real reboot re-allocates the CPUs instead of reusing
// the previous set.
//
// The specs act on the container backing the node, so they need a kind-like
// cluster; they fail when the opt-in is set but that is not possible.
//
// The suite must stay Serial: the specs assert exact CPU equality, which only
// holds when the idle CPU pool is unchanged, so they need precise control over
// what else runs on the node.
var _ = ginkgo.Describe("Reboot and reprepare", ginkgo.Label(rebootSpecLabel), ginkgo.Serial, ginkgo.Ordered, ginkgo.ContinueOnFailure, func() {
	var (
		rootFxt                *fixture.Fixture
		targetNode             *v1.Node
		dracpuTesterImage      string
		cpuDeviceMode          driverconfigv1alpha1.CPUDeviceMode
		groupBy                driverconfigv1alpha1.CPUGroupMode
		allocator              driverconfigv1alpha1.Allocator
		nodeAllocatableMapping bool
		availableCPUs          cpuset.CPUSet
		portForwardConfig      *rest.Config
		injector               *e2enode.FaultInjector
		orgDaemonSet           *appsv1.DaemonSet
	)

	ginkgo.BeforeAll(func(ctx context.Context) {
		if enabled, _ := strconv.ParseBool(os.Getenv(nodeFaultOptInEnvVar)); !enabled {
			ginkgo.Skip(fmt.Sprintf("set %s=true to run the specs which reboot a worker node", nodeFaultOptInEnvVar))
		}

		dracpuTesterImage = os.Getenv("DRACPU_E2E_TEST_IMAGE")
		gomega.Expect(dracpuTesterImage).ToNot(gomega.BeEmpty(), "missing environment variable DRACPU_E2E_TEST_IMAGE")

		var err error
		rootFxt, err = fixture.New(ginkgo.GinkgoLogr)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot create fixture")

		infraFxt := rootFxt.WithPrefix("rebootinfra")
		gomega.Expect(infraFxt.Setup(ctx)).To(gomega.Succeed())
		ginkgo.DeferCleanup(infraFxt.Teardown)

		portForwardConfig, err = client.NewK8SConfig()
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot load the kubeconfig for the driver port-forward")

		stepf("reading the driver configuration")
		daemonSet, err := rootFxt.K8SClientset.AppsV1().DaemonSets(daemonSetNamespace).Get(ctx, driverDaemonSetName, metav1.GetOptions{})
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot get dracpu daemonset")
		orgDaemonSet = daemonSet
		cfgValues, err := getDriverConfigValues(ctx, rootFxt.K8SClientset, daemonSetNamespace, daemonSet)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot read dracpu driver config values")
		// The driver applies its defaults to the settings the configuration file
		// omits, so the test has to as well before it picks the claim format.
		cfgValues = applyConfigDefaults(cfgValues)
		cpuDeviceMode = ptr.Deref(cfgValues.CPUDeviceMode, driverconfigv1alpha1.CPUDeviceModeGrouped)
		groupBy = ptr.Deref(cfgValues.GroupBy, driverconfigv1alpha1.CPUGroupModeNUMANode)
		allocator = ptr.Deref(cfgValues.Allocator, driverconfigv1alpha1.AllocatorCPUManager)
		nodeAllocatableMapping = ptr.Deref(cfgValues.PublishNodeAllocatableResourceMapping, false)
		var reservedCPUs cpuset.CPUSet
		if reserved := ptr.Deref(cfgValues.ReservedCPUs, ""); reserved != "" {
			reservedCPUs, err = cpuset.Parse(reserved)
			gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot parse the driver reserved cpus")
		}
		rootFxt.Log.Info("driver configuration", "cpuDeviceMode", cpuDeviceMode, "groupBy", groupBy, "allocator", allocator)

		targetNode, err = e2enode.PickWorker(ctx, rootFxt.K8SClientset, 5*time.Second, time.Minute, rootFxt.Log)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		rootFxt.Log.Info("using worker node", "nodeName", targetNode.Name)

		// The specs ask for 2 CPUs, so the node needs at least one more for the
		// shared pool; without it the driver cannot prepare the claims at all.
		availableCPUs, err = discoverAvailableCPUs(ctx, infraFxt, targetNode.Name, dracpuTesterImage, reservedCPUs)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot discover the node CPUs")
		rootFxt.Log.Info("node CPU availability", "availableCPUs", availableCPUs.String(), "reservedCPUs", reservedCPUs.String())

		injector, err = e2enode.NewFaultInjector(ctx, targetNode.Name)
		if err != nil {
			ginkgo.Fail(fmt.Sprintf("%s is set, but node fault injection is not available for node %q: %v; unset it to skip these specs", nodeFaultOptInEnvVar, targetNode.Name, err))
		}
	})

	ginkgo.BeforeEach(func(ctx context.Context) {
		if availableCPUs.Size() < minCPUsAvailableForPodAllocation {
			ginkgo.Skip(fmt.Sprintf("these specs require at least %d available CPUs on the node", minCPUsAvailableForPodAllocation))
		}
		if cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeGrouped && groupBy == driverconfigv1alpha1.CPUGroupModeMachine {
			ginkgo.Skip("skipping this test in machine grouping mode as we do not configure opaque config in claim")
		}
		if allocator == driverconfigv1alpha1.AllocatorExternal {
			ginkgo.Skip("skipping this test with the external allocator as we do not configure the opaque cpuset it requires")
		}
	})

	ginkgo.It("re-prepares the claim and keeps the CPU count after a node reboot", func(ctx context.Context) {
		fxt := rootFxt.WithPrefix("nodereboot")
		gomega.Expect(fxt.Setup(ctx)).To(gomega.Succeed())
		ginkgo.DeferCleanup(fxt.Teardown)

		claim := createClaim(ctx, fxt, "claim-node-reboot", 2, cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeGrouped)
		createdPod := createTesterPod(ctx, fxt, dracpuTesterImage, targetNode.Name, nodeAllocatableMapping, claim)

		stepf("recording the CPUs assigned before the reboot")
		beforeCPUs := waitAssignedCPUs(ctx, fxt, createdPod)
		gomega.Expect(beforeCPUs).To(cpusetmatchers.HaveSize(2))
		fxt.Log.Info("pre-reboot allocation", "cpus", beforeCPUs.String(), "containerID", rebootContainerID(createdPod))

		stepf("rebooting node %q", targetNode.Name)
		gomega.Expect(injector.Restart(ctx)).To(gomega.Succeed())

		stepf("waiting for the node and the driver to come back")
		expectNodeReady(ctx, rootFxt.K8SClientset, targetNode.Name)
		waitForDriverPodReadyOnNode(ctx, rootFxt.K8SClientset, targetNode.Name)

		// The reboot does not unprepare the claim, so the driver allocates the
		// CPUs again and only their number is guaranteed to match.
		stepf("verifying the container comes back with the same number of CPUs")
		expectAssignedCPUCount(ctx, fxt, createdPod, beforeCPUs.Size())

		stepf("verifying prepare succeeded again and no error was recorded")
		// The node reboot does not unprepare the claim, so only the prepare
		// counter is expected to move.
		expectCounterSuccess(ctx, rootFxt, portForwardConfig, targetNode.Name, prepareClaimsTotalMetric, 1)
		expectNoDriverErrorResults(ctx, rootFxt, portForwardConfig, targetNode.Name)

		stepf("verifying the allocated CPU gauges reflect the re-prepared claim")
		withDriverMetrics(ctx, rootFxt.K8SClientset, portForwardConfig, targetNode.Name, func(metricsURL string) {
			gomega.Eventually(func(g gomega.Gomega) {
				rawMetrics, err := portforward.GetHTTPEndpoint(ctx, metricsURL)
				g.Expect(err).ToNot(gomega.HaveOccurred())
				snapshot, err := parseAllocationMetricSnapshot(rawMetrics)
				g.Expect(err).ToNot(gomega.HaveOccurred())
				g.Expect(snapshot.AllocatedCPUs).To(gomega.Equal(beforeCPUs.Size()))
				g.Expect(snapshot.ActiveResourceClaims).To(gomega.Equal(1))
			}).WithTimeout(rebootPollTimeout).WithPolling(rebootPollInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("does not re-prepare the claim on a kubelet restart", func(ctx context.Context) {
		fxt := rootFxt.WithPrefix("kubeletrestart")
		gomega.Expect(fxt.Setup(ctx)).To(gomega.Succeed())
		ginkgo.DeferCleanup(fxt.Teardown)

		claim := createClaim(ctx, fxt, "claim-kubelet-restart", 2, cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeGrouped)
		createdPod := createTesterPod(ctx, fxt, dracpuTesterImage, targetNode.Name, nodeAllocatableMapping, claim)

		stepf("recording the allocation and the prepare count before the kubelet restart")
		beforeCPUs := waitAssignedCPUs(ctx, fxt, createdPod)
		gomega.Expect(beforeCPUs).To(cpusetmatchers.HaveSize(2))
		beforeContainerID := rebootContainerID(createdPod)
		gomega.Expect(beforeContainerID).ToNot(gomega.BeEmpty(), "tester pod has no container yet")

		expectCounterSuccess(ctx, rootFxt, portForwardConfig, targetNode.Name, prepareClaimsTotalMetric, 1)
		expectNoDriverErrorResults(ctx, rootFxt, portForwardConfig, targetNode.Name)
		beforeKubeletInvocationID, err := injector.KubeletInvocationID(ctx)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		beforePrepare, err := rebootCounterValues(ctx, rootFxt, portForwardConfig, targetNode.Name, prepareClaimsTotalMetric)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		beforePrepareSuccess := beforePrepare["success"]
		fxt.Log.Info("pre-restart state", "cpus", beforeCPUs.String(), "containerID", beforeContainerID, "prepareSuccess", beforePrepareSuccess)

		stepf("restarting the kubelet on node %q", targetNode.Name)
		gomega.Expect(injector.RestartKubelet(ctx)).To(gomega.Succeed())

		stepf("waiting for the kubelet to be active again")
		var afterKubeletInvocationID string
		gomega.Eventually(func(g gomega.Gomega) {
			active, err := injector.KubeletActive(ctx)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			g.Expect(active).To(gomega.BeTrue())
			afterKubeletInvocationID, err = injector.KubeletInvocationID(ctx)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			g.Expect(afterKubeletInvocationID).ToNot(gomega.Equal(beforeKubeletInvocationID), "kubelet invocation ID did not change after restart")
		}).WithTimeout(rebootPollTimeout).WithPolling(rebootPollInterval).Should(gomega.Succeed())

		stepf("waiting for the driver metrics to be reachable again")
		waitForDriverMetrics(ctx, rootFxt, portForwardConfig, targetNode.Name)

		stepf("verifying the driver was not asked to prepare the claim again")
		// The kubelet keeps the claim's devices and CDI IDs in its DRA manager
		// state, so a kubelet-only restart must not trigger a second prepare.
		gomega.Consistently(func(g gomega.Gomega) {
			values, err := rebootCounterValues(ctx, rootFxt, portForwardConfig, targetNode.Name, prepareClaimsTotalMetric)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			g.Expect(values["success"]).To(gomega.Equal(beforePrepareSuccess))
			g.Expect(values["error"]).To(gomega.BeZero())

			current, err := fxt.K8SClientset.CoreV1().Pods(createdPod.Namespace).Get(ctx, createdPod.Name, metav1.GetOptions{})
			g.Expect(err).ToNot(gomega.HaveOccurred())
			g.Expect(rebootContainerID(current)).To(gomega.Equal(beforeContainerID), "container was recreated by a kubelet-only restart")
		}).WithTimeout(rebootConvergeGrace).WithPolling(rebootPollInterval).Should(gomega.Succeed())

		stepf("verifying the container kept the same CPUs")
		expectAssignedCPUs(ctx, fxt, createdPod, beforeCPUs)
	})

	ginkgo.It("keeps the same CPUs when the pod is deleted and recreated", func(ctx context.Context) {
		fxt := rootFxt.WithPrefix("podrecreate")
		gomega.Expect(fxt.Setup(ctx)).To(gomega.Succeed())
		ginkgo.DeferCleanup(fxt.Teardown)

		claim := createClaim(ctx, fxt, "claim-pod-recreate", 2, cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeGrouped)
		createdPod := createTesterPod(ctx, fxt, dracpuTesterImage, targetNode.Name, nodeAllocatableMapping, claim)

		stepf("recording the CPUs assigned to the first pod")
		beforeCPUs := waitAssignedCPUs(ctx, fxt, createdPod)
		gomega.Expect(beforeCPUs).To(cpusetmatchers.HaveSize(2))
		fxt.Log.Info("pre-recreate allocation", "cpus", beforeCPUs.String())

		expectCounterSuccess(ctx, rootFxt, portForwardConfig, targetNode.Name, prepareClaimsTotalMetric, 1)
		expectNoDriverErrorResults(ctx, rootFxt, portForwardConfig, targetNode.Name)
		beforePrepare, err := rebootCounterValues(ctx, rootFxt, portForwardConfig, targetNode.Name, prepareClaimsTotalMetric)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		beforePrepareSuccess := beforePrepare["success"]
		beforeUnprepare, err := rebootCounterValues(ctx, rootFxt, portForwardConfig, targetNode.Name, unprepareClaimsTotalMetric)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		beforeUnprepareSuccess := beforeUnprepare["success"]

		stepf("deleting the tester pod while keeping the claim")
		gomega.Expect(e2epod.DeleteSync(ctx, fxt.K8SClientset, createdPod)).To(gomega.Succeed())

		stepf("waiting for the driver to release the claim")
		gomega.Eventually(func(g gomega.Gomega) {
			values, err := rebootCounterValues(ctx, rootFxt, portForwardConfig, targetNode.Name, unprepareClaimsTotalMetric)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			g.Expect(values["success"]).To(gomega.BeNumerically(">=", beforeUnprepareSuccess+1))
			g.Expect(values["error"]).To(gomega.BeZero())
		}).WithTimeout(rebootPollTimeout).WithPolling(rebootPollInterval).Should(gomega.Succeed())

		recreatedPod := createTesterPod(ctx, fxt, dracpuTesterImage, targetNode.Name, nodeAllocatableMapping, claim)

		stepf("verifying the new container gets the same CPUs")
		// Serial suite: the idle CPU pool is unchanged, so exact reuse is expected.
		expectAssignedCPUs(ctx, fxt, recreatedPod, beforeCPUs)

		stepf("verifying the claim was prepared again without errors")
		expectCounterSuccess(ctx, rootFxt, portForwardConfig, targetNode.Name, prepareClaimsTotalMetric, beforePrepareSuccess+1)
		expectCounterSuccess(ctx, rootFxt, portForwardConfig, targetNode.Name, unprepareClaimsTotalMetric, beforeUnprepareSuccess+1)
		expectNoDriverErrorResults(ctx, rootFxt, portForwardConfig, targetNode.Name)
	})

	ginkgo.It("recovers the allocation state after a driver-only restart", func(ctx context.Context) {
		fxt := rootFxt.WithPrefix("driverrestart")
		gomega.Expect(fxt.Setup(ctx)).To(gomega.Succeed())
		ginkgo.DeferCleanup(fxt.Teardown)

		claim := createClaim(ctx, fxt, "claim-driver-restart", 2, cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeGrouped)
		createdPod := createTesterPod(ctx, fxt, dracpuTesterImage, targetNode.Name, nodeAllocatableMapping, claim)

		stepf("recording the allocation before the driver restart")
		beforeCPUs := waitAssignedCPUs(ctx, fxt, createdPod)
		gomega.Expect(beforeCPUs).To(cpusetmatchers.HaveSize(2))
		beforeContainerID := rebootContainerID(createdPod)
		gomega.Expect(beforeContainerID).ToNot(gomega.BeEmpty(), "tester pod has no container yet")
		expectCounterSuccess(ctx, rootFxt, portForwardConfig, targetNode.Name, prepareClaimsTotalMetric, 1)
		expectNoDriverErrorResults(ctx, rootFxt, portForwardConfig, targetNode.Name)
		fxt.Log.Info("pre-driver-restart state", "cpus", beforeCPUs.String(), "containerID", beforeContainerID)

		ginkgo.DeferCleanup(func(ctx context.Context) {
			restoreDriverDaemonSet(ctx, rootFxt.K8SClientset, orgDaemonSet)
		})

		stepf("stopping the driver on node %q", targetNode.Name)
		excludeNodeFromDriverDaemonSet(ctx, rootFxt.K8SClientset, targetNode.Name)
		waitForDriverPodTerminationOnNode(ctx, rootFxt.K8SClientset, targetNode.Name)

		stepf("starting the driver again on node %q", targetNode.Name)
		restoreDriverDaemonSet(ctx, rootFxt.K8SClientset, orgDaemonSet)
		waitForDriverPodReadyOnNode(ctx, rootFxt.K8SClientset, targetNode.Name)

		stepf("verifying the driver rebuilt its allocation state")
		withDriverMetrics(ctx, rootFxt.K8SClientset, portForwardConfig, targetNode.Name, func(metricsURL string) {
			gomega.Eventually(func(g gomega.Gomega) {
				rawMetrics, err := portforward.GetHTTPEndpoint(ctx, metricsURL)
				g.Expect(err).ToNot(gomega.HaveOccurred())
				snapshot, err := parseAllocationMetricSnapshot(rawMetrics)
				g.Expect(err).ToNot(gomega.HaveOccurred())
				g.Expect(snapshot.AllocatedCPUs).To(gomega.Equal(beforeCPUs.Size()))
				g.Expect(snapshot.ActiveResourceClaims).To(gomega.Equal(1))
			}).WithTimeout(rebootPollTimeout).WithPolling(rebootPollInterval).Should(gomega.Succeed())
		})

		stepf("verifying the driver rebuilt the state without being asked to prepare again")
		// The driver restores its stores from the checkpoint, or, without a usable
		// one, from the running containers' CDI environment through the NRI
		// Synchronize hook. Either way kubelet has no reason to prepare the claim
		// again, so the counters of the new driver process stay at zero.
		gomega.Consistently(func(g gomega.Gomega) {
			prepare, err := rebootCounterValues(ctx, rootFxt, portForwardConfig, targetNode.Name, prepareClaimsTotalMetric)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			g.Expect(prepare["success"]).To(gomega.BeZero())
			g.Expect(prepare["error"]).To(gomega.BeZero())

			unprepare, err := rebootCounterValues(ctx, rootFxt, portForwardConfig, targetNode.Name, unprepareClaimsTotalMetric)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			g.Expect(unprepare["success"]).To(gomega.BeZero())
			g.Expect(unprepare["error"]).To(gomega.BeZero())

			current, err := fxt.K8SClientset.CoreV1().Pods(createdPod.Namespace).Get(ctx, createdPod.Name, metav1.GetOptions{})
			g.Expect(err).ToNot(gomega.HaveOccurred())
			g.Expect(rebootContainerID(current)).To(gomega.Equal(beforeContainerID), "container was recreated by a driver-only restart")
		}).WithTimeout(rebootConvergeGrace).WithPolling(rebootPollInterval).Should(gomega.Succeed())

		stepf("verifying the container kept the same CPUs")
		expectAssignedCPUs(ctx, fxt, createdPod, beforeCPUs)
	})
})

// createClaim creates a ResourceClaim asking for the given number of CPUs and
// returns the created object.
func createClaim(ctx context.Context, fxt *fixture.Fixture, name string, cpus int, grouped bool) *resourcev1.ResourceClaim {
	ginkgo.GinkgoHelper()

	stepf("creating the ResourceClaim %q asking for %d CPUs", name, cpus)
	claim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: fxt.Namespace.Name,
			Name:      name,
		},
		Spec: makeResourceClaimSpec(cpus, grouped),
	}
	created, err := fxt.K8SClientset.ResourceV1().ResourceClaims(fxt.Namespace.Name).Create(ctx, claim, metav1.CreateOptions{})
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	return created
}

// createTesterPod creates a tester pod bound to an already allocated claim.
func createTesterPod(ctx context.Context, fxt *fixture.Fixture, image, nodeName string, nodeAllocatableMapping bool, claim *resourcev1.ResourceClaim) *v1.Pod {
	ginkgo.GinkgoHelper()

	stepf("creating a tester pod using the claim")
	pod := makeTesterPodWithNamedClaim(fxt.Namespace.Name, image, nodeName, nodeAllocatableMapping, claim)
	created, err := e2epod.CreateSync(ctx, fxt.K8SClientset, pod)
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	return created
}

// expectAssignedCPUs waits until the tester pod reports the expected CPUs.
func expectAssignedCPUs(ctx context.Context, fxt *fixture.Fixture, pod *v1.Pod, want cpuset.CPUSet) {
	ginkgo.GinkgoHelper()

	gomega.Eventually(func(g gomega.Gomega) {
		got, err := readTesterCPUAllocation(ctx, fxt.K8SClientset, pod, pod.Spec.Containers[0].Name)
		g.Expect(err).ToNot(gomega.HaveOccurred())
		g.Expect(got.CPUAssigned).To(gomega.Equal(want))
	}).WithTimeout(rebootPollTimeout).WithPolling(rebootPollInterval).Should(gomega.Succeed(), "tester pod %s did not report CPUs %s", e2epod.Identify(pod), want.String())
}

// expectAssignedCPUCount waits until the tester pod reports the expected number
// of CPUs. After a real node reboot the driver allocates the CPUs again, so
// only the count is guaranteed.
func expectAssignedCPUCount(ctx context.Context, fxt *fixture.Fixture, pod *v1.Pod, want int) {
	ginkgo.GinkgoHelper()

	gomega.Eventually(func(g gomega.Gomega) {
		got, err := readTesterCPUAllocation(ctx, fxt.K8SClientset, pod, pod.Spec.Containers[0].Name)
		g.Expect(err).ToNot(gomega.HaveOccurred())
		g.Expect(got.CPUAssigned.Size()).To(gomega.Equal(want), "tester pod %s reported CPUs %s", e2epod.Identify(pod), got.CPUAssigned.String())
	}).WithTimeout(rebootPollTimeout).WithPolling(rebootPollInterval).Should(gomega.Succeed(), "tester pod %s did not report %d CPUs", e2epod.Identify(pod), want)
}

// waitAssignedCPUs waits until the tester pod reports a non-empty CPU set and
// returns it.
func waitAssignedCPUs(ctx context.Context, fxt *fixture.Fixture, pod *v1.Pod) cpuset.CPUSet {
	ginkgo.GinkgoHelper()

	var cpus cpuset.CPUSet
	gomega.Eventually(func(g gomega.Gomega) {
		got, err := readTesterCPUAllocation(ctx, fxt.K8SClientset, pod, pod.Spec.Containers[0].Name)
		g.Expect(err).ToNot(gomega.HaveOccurred())
		g.Expect(got.CPUAssigned.Size()).To(gomega.BeNumerically(">", 0), "tester pod %s reported no CPUs", e2epod.Identify(pod))
		cpus = got.CPUAssigned
	}).WithTimeout(rebootPollTimeout).WithPolling(rebootPollInterval).Should(gomega.Succeed())
	return cpus
}

// expectCounterSuccess waits until the given counter recorded at least wantMin
// successful operations.
func expectCounterSuccess(ctx context.Context, fxt *fixture.Fixture, config *rest.Config, nodeName, metricName string, wantMin float64) {
	ginkgo.GinkgoHelper()

	gomega.Eventually(func(g gomega.Gomega) {
		values, err := rebootCounterValues(ctx, fxt, config, nodeName, metricName)
		g.Expect(err).ToNot(gomega.HaveOccurred())
		g.Expect(values["success"]).To(gomega.BeNumerically(">=", wantMin))
	}).WithTimeout(rebootPollTimeout).WithPolling(rebootPollInterval).Should(gomega.Succeed(), "not enough successful %s operations", metricName)
}

// expectNoDriverErrorResults verifies that the driver recorded neither a prepare
// nor an unprepare error.
//
// A counter exports no samples until it is first observed, so an absent
// unprepare counter means nothing was unprepared, which is not an error. The
// prepare counter is required instead: it anchors the check to an observed
// prepare, so the assertion cannot pass on a failed or empty scrape.
func expectNoDriverErrorResults(ctx context.Context, fxt *fixture.Fixture, config *rest.Config, nodeName string) {
	ginkgo.GinkgoHelper()

	gomega.Eventually(func(g gomega.Gomega) {
		rawMetrics, err := readDriverMetrics(ctx, fxt, config, nodeName)
		g.Expect(err).ToNot(gomega.HaveOccurred())

		prepare, err := rebootParseCounterValues(rawMetrics, prepareClaimsTotalMetric)
		g.Expect(err).ToNot(gomega.HaveOccurred())
		unprepare, err := rebootParseCounterValues(rawMetrics, unprepareClaimsTotalMetric)
		g.Expect(err).ToNot(gomega.HaveOccurred())

		g.Expect(prepare).ToNot(gomega.BeEmpty(), "the driver did not report any prepare result")
		g.Expect(prepare["error"]).To(gomega.BeZero(), "unexpected prepare errors")
		g.Expect(unprepare["error"]).To(gomega.BeZero(), "unexpected unprepare errors")
	}).WithTimeout(rebootPollTimeout).WithPolling(rebootPollInterval).Should(gomega.Succeed())
}

// expectNodeReady waits until the given node reports the Ready condition again.
func expectNodeReady(ctx context.Context, cs kubernetes.Interface, nodeName string) {
	ginkgo.GinkgoHelper()

	gomega.Eventually(func(g gomega.Gomega) {
		node, err := cs.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		g.Expect(err).ToNot(gomega.HaveOccurred())
		g.Expect(e2enode.IsReady(node)).To(gomega.BeTrue(), "node %q is not Ready", nodeName)
	}).WithTimeout(rebootPollTimeout).WithPolling(rebootPollInterval).Should(gomega.Succeed())
}

// rebootContainerID returns the ID of the first container of the pod, or an
// empty string when the container is not running yet.
func rebootContainerID(pod *v1.Pod) string {
	if len(pod.Status.ContainerStatuses) == 0 {
		return ""
	}
	return pod.Status.ContainerStatuses[0].ContainerID
}

// rebootCounterValues reads a labeled counter metric from the driver metrics
// endpoint of the node, keyed by label value. A counter which was never
// observed exports no samples at all, which is reported as an empty map.
func rebootCounterValues(ctx context.Context, fxt *fixture.Fixture, config *rest.Config, nodeName, metricName string) (map[string]float64, error) {
	rawMetrics, err := readDriverMetrics(ctx, fxt, config, nodeName)
	if err != nil {
		return nil, err
	}
	return rebootParseCounterValues(rawMetrics, metricName)
}

// readDriverMetrics fetches the driver metrics endpoint of the node through a
// port-forward. It returns errors instead of failing the spec, so callers can
// poll it while the kubelet rebuilds its pod state.
func readDriverMetrics(ctx context.Context, fxt *fixture.Fixture, config *rest.Config, nodeName string) (string, error) {
	pod, err := e2epod.GetDRACPUPod(ctx, fxt.K8SClientset, nodeName, daemonSetNamespace)
	if err != nil {
		return "", err
	}

	var rawMetrics string
	var bodyErr error
	err = portforward.WithHTTP(ctx, fxt.K8SClientset, config, pod, driverHTTPPort, ginkgo.GinkgoWriter, func(baseURL string) {
		rawMetrics, bodyErr = portforward.GetHTTPEndpoint(ctx, baseURL+metricsPath)
	})
	if err != nil {
		return "", err
	}
	return rawMetrics, bodyErr
}

// waitForDriverMetrics waits until the driver metrics endpoint of the node
// answers again. A kubelet restart briefly rejects connections to its pods.
func waitForDriverMetrics(ctx context.Context, fxt *fixture.Fixture, config *rest.Config, nodeName string) {
	ginkgo.GinkgoHelper()

	gomega.Eventually(func(g gomega.Gomega) {
		_, err := readDriverMetrics(ctx, fxt, config, nodeName)
		g.Expect(err).ToNot(gomega.HaveOccurred())
	}).WithTimeout(rebootPollTimeout).WithPolling(rebootPollInterval).Should(gomega.Succeed())
}

func rebootParseCounterValues(rawMetrics, metricName string) (map[string]float64, error) {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(rawMetrics))
	if err != nil {
		return nil, err
	}

	family, ok := families[metricName]
	if !ok {
		return map[string]float64{}, nil
	}

	values := map[string]float64{}
	for _, metric := range family.Metric {
		if metric.GetCounter() == nil {
			return nil, fmt.Errorf("metric %q is not a counter", metricName)
		}
		result := ""
		for _, label := range metric.Label {
			if label.GetName() == "result" {
				result = label.GetValue()
			}
		}
		values[result] = metric.GetCounter().GetValue()
	}
	return values, nil
}

// applyConfigDefaults fills the settings the configuration file omits with the
// driver defaults, so the test reads the effective configuration.
func applyConfigDefaults(cfg driverconfigv1alpha1.Config) driverconfigv1alpha1.Config {
	def := driverconfigv1alpha1.Default()
	cfg.CPUDeviceMode = cmp.Or(cfg.CPUDeviceMode, def.CPUDeviceMode)
	cfg.GroupBy = cmp.Or(cfg.GroupBy, def.GroupBy)
	cfg.Allocator = cmp.Or(cfg.Allocator, def.Allocator)
	return cfg
}
