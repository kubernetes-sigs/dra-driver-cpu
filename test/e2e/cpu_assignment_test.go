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
	"fmt"
	"os"
	"sort"
	"time"

	dracpuapi "github.com/kubernetes-sigs/dra-driver-cpu/api"
	driverconfigv1alpha1 "github.com/kubernetes-sigs/dra-driver-cpu/api/driverconfig/v1alpha1"
	cpusetmatchers "github.com/kubernetes-sigs/dra-driver-cpu/test/matchers/cpuset"
	resourceclaimmatchers "github.com/kubernetes-sigs/dra-driver-cpu/test/matchers/resourceclaim"
	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/discovery"
	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/fixture"
	e2enode "github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/node"
	e2epod "github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/pod"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/cpuset"
	"k8s.io/utils/ptr"
)

const (
	maxExclusivePods = 10
	cpusPerClaim     = 2
	// should be at least cpusPerClaim + 1 to leave some CPUs for the shared pool
	minCPUsAvailableForPodAllocation = 3
)

/*
gingko flags explained:

- Serial:
because the tests want to change the CPU allocation, which is a giant blob of node shared state.
- Ordered:
to do the relatively costly initial resource discovery on the target node only once
- ContinueOnFailure
to mitigate the problem that ordered suites stop on the first failure, so an initial failure can mask
a cascade of latter failure; this makes the tests failure troubleshooting painful, as we would need
to fix failures one by one vs in batches.

Note that using "Ordered" may introduce subtle bugs caused by incorrect tests which pollute or leak
state. We should keep looking for ways to eventually remove "Ordered".
Please note "Serial" is however unavoidable because we manage the shared node state.
*/
var _ = ginkgo.Describe("CPU Allocation", ginkgo.Serial, ginkgo.Ordered, ginkgo.ContinueOnFailure, func() {
	var (
		rootFxt                        *fixture.Fixture
		targetNode                     *v1.Node
		targetNodeCPUInfo              discovery.DRACPUInfo
		availableCPUs                  cpuset.CPUSet
		dracpuTesterImage              string
		reservedCPUs                   cpuset.CPUSet
		cpuDeviceMode                  driverconfigv1alpha1.CPUDeviceMode
		groupBy                        driverconfigv1alpha1.CPUGroupMode
		publishNodeAllocatableMapping  bool
		forceImmediateSharedCPUReclaim bool
		sharedOnlyCPUs                 cpuset.CPUSet
	)

	ginkgo.BeforeAll(func(ctx context.Context) {
		// early cheap check before to create the Fixture, so we use GinkgoLogr directly
		dracpuTesterImage = os.Getenv("DRACPU_E2E_TEST_IMAGE")
		gomega.Expect(dracpuTesterImage).ToNot(gomega.BeEmpty(), "missing environment variable DRACPU_E2E_TEST_IMAGE")
		ginkgo.GinkgoLogr.Info("discovery image", "pullSpec", dracpuTesterImage)

		var err error
		if reservedCPUVal := os.Getenv("DRACPU_E2E_RESERVED_CPUS"); len(reservedCPUVal) > 0 {
			reservedCPUs, err = cpuset.Parse(reservedCPUVal)
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			ginkgo.GinkgoLogr.Info("reserved CPUs", "value", reservedCPUs.String())
		}

		rootFxt, err = fixture.New(ginkgo.GinkgoLogr)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot create root fixture: %v", err)
		infraFxt := rootFxt.WithPrefix("infra")
		gomega.Expect(infraFxt.Setup(ctx)).To(gomega.Succeed())
		ginkgo.DeferCleanup(infraFxt.Teardown)

		ginkgo.By("checking the daemonset configuration matches the test configuration")
		daemonSet, err := rootFxt.K8SClientset.AppsV1().DaemonSets(daemonSetNamespace).Get(ctx, "dracpu", metav1.GetOptions{})
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot get dracpu daemonset")
		gomega.Expect(daemonSet.Spec.Template.Spec.Containers).ToNot(gomega.BeEmpty(), "no containers in dracpu daemonset")
		cfgValues, err := getDriverConfigValues(ctx, rootFxt.K8SClientset, daemonSetNamespace, daemonSet)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot read dracpu driver config values")
		var dsReservedCPUs cpuset.CPUSet
		if len(ptr.Deref(cfgValues.ReservedCPUs, "")) > 0 {
			dsReservedCPUs, err = cpuset.Parse(ptr.Deref(cfgValues.ReservedCPUs, ""))
			gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot parse daemonset reserved cpus: %v", err)
		}
		cpuDeviceMode = ptr.Deref(cfgValues.CPUDeviceMode, "")
		groupBy = ptr.Deref(cfgValues.GroupBy, "")
		rootFxt.Log.Info("daemonset reservedCPUs configuration", "cpus", dsReservedCPUs.String())
		gomega.Expect(dsReservedCPUs).To(cpusetmatchers.Equal(reservedCPUs), "daemonset reserved cpus do not match test reserved cpus")
		rootFxt.Log.Info("daemonset cpuDeviceMode configuration", "mode", cpuDeviceMode, "groupBy", groupBy)
		driverConfig := getDriverConfig(ctx, rootFxt.K8SClientset)
		publishNodeAllocatableMapping = ptr.Deref(driverConfig.PublishNodeAllocatableResourceMapping, false)
		rootFxt.Log.Info("driver node allocatable mapping", "enabled", publishNodeAllocatableMapping)
		if len(ptr.Deref(driverConfig.SharedOnlyCPUs, "")) > 0 {
			sharedOnlyCPUs, err = cpuset.Parse(ptr.Deref(driverConfig.SharedOnlyCPUs, ""))
			gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot parse driver shared-only cpus: %v", err)
		}
		rootFxt.Log.Info("driver shared-only CPUs", "cpus", sharedOnlyCPUs.String())

		targetNode, err = e2enode.PickWorker(ctx, rootFxt.K8SClientset, 5*time.Second, 1*time.Minute, rootFxt.Log)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		rootFxt.Log.Info("using worker node", "nodeName", targetNode.Name)
		forceImmediateSharedCPUReclaim = sharedCPUReclaimEnabled(driverConfig.ForceImmediateSharedCPUReclaim, targetNode)
		rootFxt.Log.Info("driver force immediate shared CPU reclaim", "enabled", forceImmediateSharedCPUReclaim,
			"configured", driverConfig.ForceImmediateSharedCPUReclaim, "runtime", targetNode.Status.NodeInfo.ContainerRuntimeVersion)

		infoPod := discovery.MakePod(infraFxt.Namespace.Name, dracpuTesterImage)
		infoPod = e2epod.PinToNode(infoPod, targetNode.Name)
		infoPod, err = e2epod.RunToCompletion(ctx, infraFxt.K8SClientset, infoPod)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot create discovery pod: %v", err)
		data, err := e2epod.GetLogs(ctx, infraFxt.K8SClientset, infoPod)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot get logs from discovery pod: %v", err)
		gomega.Expect(unmarshalLatestReport(data, &targetNodeCPUInfo)).To(gomega.Succeed())

		allocatableCPUs := makeCPUSetFromDiscoveredCPUInfo(targetNodeCPUInfo)
		availableCPUs = allocatableCPUs.Difference(reservedCPUs).Difference(sharedOnlyCPUs)
		if reservedCPUs.Size() > 0 {
			gomega.Expect(availableCPUs).To(cpusetmatchers.HaveNoOverlapWith(reservedCPUs))
		}
		rootFxt.Log.Info("checking worker node", "nodeName", infoPod.Spec.NodeName, "coreCount", len(targetNodeCPUInfo.CPUs), "allocatableCPUs", allocatableCPUs.String(), "reservedCPUs", reservedCPUs.String(), "availableCPUs", availableCPUs.String())
	})

	ginkgo.When("setting resource claims", func() {
		var fxt *fixture.Fixture

		ginkgo.BeforeEach(func(ctx context.Context) {
			fxt = rootFxt.WithPrefix("with-claims")
		})

		// do expensive setup at the last available time,
		// enabling per-spec skip logic
		ginkgo.JustBeforeEach(func(ctx context.Context) {
			gomega.Expect(fxt.Setup(ctx)).To(gomega.Succeed())
		})

		ginkgo.AfterEach(func(ctx context.Context) {
			gomega.Expect(fxt.Teardown(ctx)).To(gomega.Succeed())
		})

		ginkgo.It("should fail to create a container with malformed DRA_CPUSET env", ginkgo.Label("negative"), func(ctx context.Context) {
			pod := makeTesterPodBestEffort(fxt.Namespace.Name, dracpuTesterImage)
			pod.GenerateName = "tester-pod-malformed-dra-cpuset-"
			pod.Spec.RestartPolicy = v1.RestartPolicyNever
			pod.Spec.Containers[0].Env = []v1.EnvVar{
				{Name: "DRA_CPUSET_malformed_claim", Value: "a-b"},
			}
			pod = e2epod.PinToNode(pod, targetNode.Name)

			createdPod, err := fxt.K8SClientset.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{})
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			EventuallyFailedToCreate(ctx, fxt, createdPod)
		})

		ginkgo.Context("for exclusive CPU allocation", func() {
			// TODO: check and ensure cpumanager configuration?

			ginkgo.BeforeEach(func(ctx context.Context) {
				stepf("checking the target nodes has at least %d allocatable cpus", minCPUsAvailableForPodAllocation)
				if availableCPUs.Size() < minCPUsAvailableForPodAllocation {
					ginkgo.Skip(fmt.Sprintf("exclusive allocation tests require at least %d cpus in the worker node", minCPUsAvailableForPodAllocation))
				}
				stepf("found target nodes with %d allocatable cpus", len(targetNodeCPUInfo.CPUs))
			})

			mustCreateClaimTemplate := func(ctx context.Context, fxt *fixture.Fixture, name string, claimSize int) string {
				ginkgo.GinkgoHelper()
				claimTemplate := resourcev1.ResourceClaimTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name: name,
					},
					Spec: resourcev1.ResourceClaimTemplateSpec{
						Spec: makeResourceClaimSpec(claimSize, cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeGrouped),
					},
				}
				createdClaimTemplate, err := fxt.K8SClientset.ResourceV1().ResourceClaimTemplates(fxt.Namespace.Name).Create(ctx, &claimTemplate, metav1.CreateOptions{})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				return createdClaimTemplate.Name
			}

			// mustRunExclusivePod runs a pod consuming claimSize CPUs through the template
			// and checks the CPUs are driver-managed and disjoint from alreadyAllocated.
			mustRunExclusivePod := func(ctx context.Context, fxt *fixture.Fixture, claimTemplateName string, claimSize int, alreadyAllocated cpuset.CPUSet) (*v1.Pod, cpuset.CPUSet) {
				ginkgo.GinkgoHelper()
				exclusivePod := makeTesterPodWithExclusiveCPUClaimWithoutCPURequest(fxt.Namespace.Name, dracpuTesterImage, claimTemplateName, targetNode.Name)
				createdExclusivePod, err := e2epod.CreateSync(ctx, fxt.K8SClientset, exclusivePod)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				allocation := getTesterCPUAllocation(ctx, fxt.K8SClientset, createdExclusivePod, createdExclusivePod.Spec.Containers[0].Name)
				gomega.Expect(allocation.CPUAssigned).To(cpusetmatchers.HaveSize(claimSize), "the DRA pod should consume its requested CPU pool")
				gomega.Expect(allocation.CPUAssigned).To(cpusetmatchers.BeSubsetOf(availableCPUs), "the DRA pod should consume only driver-managed CPUs")
				gomega.Expect(allocation.CPUAssigned).To(cpusetmatchers.HaveNoOverlapWith(alreadyAllocated), "DRA pod allocations must not overlap")
				expectNodeAllocatableClaimStatus(ctx, fxt.K8SClientset, createdExclusivePod, int64(claimSize), publishNodeAllocatableMapping)
				return createdExclusivePod, allocation.CPUAssigned
			}

			ginkgo.It("should allocate exclusive CPUs and remove from the shared pool", func(ctx context.Context) {
				if cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeGrouped && groupBy == driverconfigv1alpha1.CPUGroupModeMachine {
					ginkgo.Skip("skipping this test in machine grouping mode as we do not configure opaque config in claim")
				}
				stepf("creating a best-effort reference pod")
				shrPod1 := mustCreateBestEffortPod(ctx, fxt, targetNode.Name, dracpuTesterImage)

				stepf("checking the best-effort reference pod %s has access to all the non-reserved node CPUs through the shared pool", e2epod.Identify(shrPod1))
				sharedAllocPre := getTesterCPUAllocation(ctx, fxt.K8SClientset, shrPod1, shrPod1.Spec.Containers[0].Name)
				fxt.Log.Info("checking shared allocation", "pod", e2epod.Identify(shrPod1), "cpuAllocated", sharedAllocPre.CPUAssigned.String(), "cpuAffinity", sharedAllocPre.CPUAffinity.String())

				numCPUs := availableCPUs.Size()
				// Ensure at least 1 CPU is available for the shared pool
				maxExclusiveCpus := max(numCPUs-1, 0)
				numPods := min(maxExclusiveCpus/cpusPerClaim, maxExclusivePods)

				fxt.Log.Info("Creating pods requesting exclusive CPUs", "numPods", numPods, "cpusPerClaim", cpusPerClaim)
				var exclPods []*v1.Pod
				allAllocatedCPUs := cpuset.New()

				claimTemplate := resourcev1.ResourceClaimTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name: fmt.Sprintf("cpu-request-%d-excl", cpusPerClaim),
					},
					Spec: resourcev1.ResourceClaimTemplateSpec{
						Spec: makeResourceClaimSpec(cpusPerClaim, cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeGrouped),
					},
				}
				createdClaimTemplate, err := fxt.K8SClientset.ResourceV1().ResourceClaimTemplates(fxt.Namespace.Name).Create(ctx, &claimTemplate, metav1.CreateOptions{})
				for i := range numPods {
					gomega.Expect(err).ToNot(gomega.HaveOccurred())
					pod := makeTesterPodWithExclusiveCPUClaim(fxt.Namespace.Name, dracpuTesterImage, createdClaimTemplate.Name, int64(cpusPerClaim), targetNode.Name, publishNodeAllocatableMapping)
					createdPod, err := e2epod.CreateSync(ctx, fxt.K8SClientset, pod)
					gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot create tester pod %d: %v", i, err)
					exclPods = append(exclPods, createdPod)
				}

				stepf("Verifying CPU allocations for each exclusive pod")
				for i, pod := range exclPods {
					alloc := getTesterCPUAllocation(ctx, fxt.K8SClientset, pod, pod.Spec.Containers[0].Name)
					fxt.Log.Info("Checking exclusive CPU allocation", "pod", e2epod.Identify(pod), "cpuAllocated", alloc.CPUAssigned.String())
					gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.HaveSize(cpusPerClaim), "Pod %d did not get %d CPUs", i, cpusPerClaim)
					gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.BeSubsetOf(availableCPUs), "Pod %d got CPUs outside available set", i)
					gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.HaveNoOverlapWith(allAllocatedCPUs), "Pod %d has overlapping CPUs", i)
					allAllocatedCPUs = allAllocatedCPUs.Union(alloc.CPUAssigned)
					// The scheduler reports the claim's CPUs in the pod status when the
					// driver publishes node allocatable mappings; the field must be absent
					// otherwise.
					expectNodeAllocatableClaimStatus(ctx, fxt.K8SClientset, pod, int64(cpusPerClaim), publishNodeAllocatableMapping)
				}
				gomega.Expect(allAllocatedCPUs).To(cpusetmatchers.HaveSize(numPods * cpusPerClaim))
				expectedSharedCPUs := expectedSharedPool(sharedOnlyCPUs, availableCPUs, allAllocatedCPUs)
				rootFxt.Log.Info("All exclusive allocation", "pod", "exclusive CPUs", allAllocatedCPUs.String(), "expected Shared CPUs", expectedSharedCPUs.String())

				stepf("checking the shared pool does not include anymore the exclusively allocated CPUs")

				stepf("creating a second best-effort reference pod")
				shrPod2 := mustCreateBestEffortPod(ctx, fxt, targetNode.Name, dracpuTesterImage)
				gomega.Eventually(observeAssignedCPUs(ctx, fxt, shrPod2)).WithTimeout(1*time.Minute).WithPolling(5*time.Second).Should(cpusetmatchers.Equal(expectedSharedCPUs), "the best-effort pod %s does not have the expected shared CPU set", e2epod.Identify(shrPod2))

				ginkgo.By("checking the CPU pool of the best-effort pod created before the pods with CPU resource claims")
				gomega.Eventually(observeAssignedCPUs(ctx, fxt, shrPod1)).WithTimeout(1*time.Minute).WithPolling(5*time.Second).Should(cpusetmatchers.Equal(expectedSharedCPUs), "the best-effort pod %s does not have the expected shared CPU set", e2epod.Identify(shrPod1))

				stepf("deleting the pods with exclusive CPUs")
				for _, pod := range exclPods {
					gomega.Expect(e2epod.DeleteSync(ctx, fxt.K8SClientset, pod)).To(gomega.Succeed(), "cannot delete pod %s", e2epod.Identify(pod))
				}

				expectSharedPodsAfterRelease(ctx, fxt, forceImmediateSharedCPUReclaim, expectedSharedCPUs, expectedSharedPool(sharedOnlyCPUs, availableCPUs, cpuset.New()), shrPod1, shrPod2)
			})

			ginkgo.It("should reject a claim that would exhaust the shared pool while shared containers exist", ginkgo.Label("negative"), func(ctx context.Context) {
				if cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeGrouped && groupBy == driverconfigv1alpha1.CPUGroupModeMachine {
					ginkgo.Skip("skipping this test in machine grouping mode as we do not configure opaque config in claim")
				}
				if availableCPUs.IsEmpty() {
					ginkgo.Skip("need at least one driver-managed CPU for this test")
				}
				if publishNodeAllocatableMapping {
					ginkgo.Skip("skipping this test with node allocatable mapping enabled: scheduler-side accounting prevents exhausting the shared pool")
				}
				if !sharedOnlyCPUs.IsEmpty() {
					ginkgo.Skip("skipping this test with sharedOnlyCPUs set: the shared-only CPUs keep the shared pool non-empty, so the claim is accepted")
				}

				stepf("creating ResourceClaims which consume all driver-managed CPUs")
				claimSizes := claimSizesCoveringAvailableCPUs(targetNodeCPUInfo, availableCPUs, cpuDeviceMode, groupBy)

				exclusiveAllocation := cpuset.New()
				var blockedPod *v1.Pod
				for i, claimSize := range claimSizes {
					claimTemplateName := mustCreateClaimTemplate(ctx, fxt, fmt.Sprintf("cpu-request-all-excl-%d", i), claimSize)
					if i == len(claimSizes)-1 {
						// The last claim would exhaust the shared pool. Existing kube-system
						// containers are shared containers, so the driver must reject the claim
						// during Prepare instead of letting NRI send an empty CPUSet update.
						exclusivePod := makeTesterPodWithExclusiveCPUClaimWithoutCPURequest(fxt.Namespace.Name, dracpuTesterImage, claimTemplateName, targetNode.Name)
						createdExclusivePod, err := fxt.K8SClientset.CoreV1().Pods(exclusivePod.Namespace).Create(ctx, exclusivePod, metav1.CreateOptions{})
						gomega.Expect(err).ToNot(gomega.HaveOccurred())
						blockedPod = createdExclusivePod
						continue
					}
					_, allocated := mustRunExclusivePod(ctx, fxt, claimTemplateName, claimSize, exclusiveAllocation)
					exclusiveAllocation = exclusiveAllocation.Union(allocated)
				}
				gomega.Expect(exclusiveAllocation.Size()+claimSizes[len(claimSizes)-1]).To(gomega.Equal(availableCPUs.Size()), "the DRA Claims should consume the complete driver-managed CPU pool")

				// The claim is rejected during Prepare, so the pod stays Pending and
				// never starts: preparing it would leave no CPUs for the shared pool,
				// which NRI cannot represent.
				stepf("verifying the claim that would exhaust the shared pool stays blocked")
				gomega.Consistently(func() v1.PodPhase {
					pod, getErr := fxt.K8SClientset.CoreV1().Pods(blockedPod.Namespace).Get(ctx, blockedPod.Name, metav1.GetOptions{})
					if getErr != nil {
						return v1.PodUnknown
					}
					return pod.Status.Phase
				}).WithTimeout(45*time.Second).WithPolling(2*time.Second).ShouldNot(gomega.Equal(v1.PodRunning), "a claim which would exhaust the shared pool must stay blocked")

				// Because the exhausting claim is never prepared, the shared pool keeps
				// its CPUs: existing and new shared containers must keep working.
				stepf("creating a shared pod while the exhausting claim stays blocked")
				sharedAfter := makeTesterPodBestEffort(fxt.Namespace.Name, dracpuTesterImage)
				sharedAfter = e2epod.PinToNode(sharedAfter, targetNode.Name)
				createdSharedAfter, err := e2epod.CreateSync(ctx, fxt.K8SClientset, sharedAfter)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				expectedCPUs := availableCPUs.Difference(exclusiveAllocation)
				gomega.Eventually(observeAssignedCPUs(ctx, fxt, createdSharedAfter)).WithTimeout(1*time.Minute).WithPolling(5*time.Second).Should(cpusetmatchers.Equal(expectedCPUs), "the shared pod %s does not have the expected shared CPU set", e2epod.Identify(createdSharedAfter))
			})

			ginkgo.It("should keep shared containers on the shared-only CPUs when claims take every driver-managed CPU", func(ctx context.Context) {
				if cpuDeviceMode == "grouped" && groupBy == "machine" {
					ginkgo.Skip("skipping this test in machine grouping mode as we do not configure opaque config in claim")
				}
				if sharedOnlyCPUs.IsEmpty() {
					ginkgo.Skip("this test requires sharedOnlyCPUs")
				}

				fullSharedPool := availableCPUs.Union(sharedOnlyCPUs)

				stepf("creating a best-effort reference pod")
				shrPod1 := mustCreateBestEffortPod(ctx, fxt, targetNode.Name, dracpuTesterImage)
				gomega.Eventually(observeAssignedCPUs(ctx, fxt, shrPod1)).WithTimeout(1*time.Minute).WithPolling(5*time.Second).Should(cpusetmatchers.Equal(fullSharedPool), "the best-effort pod %s does not have the expected shared CPU set", e2epod.Identify(shrPod1))

				stepf("creating ResourceClaims which consume all driver-managed CPUs")
				var exclPods []*v1.Pod
				exclusiveAllocation := cpuset.New()
				for i, claimSize := range claimSizesCoveringAvailableCPUs(targetNodeCPUInfo, availableCPUs, cpuDeviceMode, groupBy) {
					claimTemplateName := mustCreateClaimTemplate(ctx, fxt, fmt.Sprintf("cpu-request-all-excl-shared-%d", i), claimSize)
					pod, allocated := mustRunExclusivePod(ctx, fxt, claimTemplateName, claimSize, exclusiveAllocation)
					exclPods = append(exclPods, pod)
					exclusiveAllocation = exclusiveAllocation.Union(allocated)
				}
				gomega.Expect(exclusiveAllocation).To(cpusetmatchers.Equal(availableCPUs), "the DRA Claims should consume the complete driver-managed CPU pool")

				stepf("checking the shared containers fall back to the shared-only CPUs")
				gomega.Eventually(observeAssignedCPUs(ctx, fxt, shrPod1)).WithTimeout(1*time.Minute).WithPolling(5*time.Second).Should(cpusetmatchers.Equal(sharedOnlyCPUs), "the best-effort pod %s does not have the expected shared CPU set", e2epod.Identify(shrPod1))

				stepf("creating a best-effort pod while every driver-managed CPU is claimed")
				shrPod2 := mustCreateBestEffortPod(ctx, fxt, targetNode.Name, dracpuTesterImage)
				gomega.Eventually(observeAssignedCPUs(ctx, fxt, shrPod2)).WithTimeout(1*time.Minute).WithPolling(5*time.Second).Should(cpusetmatchers.Equal(sharedOnlyCPUs), "the best-effort pod %s does not have the expected shared CPU set", e2epod.Identify(shrPod2))

				stepf("deleting the pods with exclusive CPUs")
				for _, pod := range exclPods {
					gomega.Expect(e2epod.DeleteSync(ctx, fxt.K8SClientset, pod)).To(gomega.Succeed(), "cannot delete pod %s", e2epod.Identify(pod))
				}

				stepf("checking a new best-effort pod gets the full shared pool back")
				shrPod3 := mustCreateBestEffortPod(ctx, fxt, targetNode.Name, dracpuTesterImage)
				gomega.Eventually(observeAssignedCPUs(ctx, fxt, shrPod3)).WithTimeout(1*time.Minute).WithPolling(5*time.Second).Should(cpusetmatchers.Equal(fullSharedPool), "the best-effort pod %s does not have the expected shared CPU set", e2epod.Identify(shrPod3))
			})

			ginkgo.It("should allocate non-overlapping CPUs for multiple requests in the same grouped claim", func(ctx context.Context) {
				if cpuDeviceMode != driverconfigv1alpha1.CPUDeviceModeGrouped {
					ginkgo.Skip("this test only applies to grouped CPU device mode")
				}
				if groupBy == driverconfigv1alpha1.CPUGroupModeMachine {
					ginkgo.Skip("skipping this test in machine grouping mode as we do not configure opaque config in claim")
				}
				desiredTotalCPUs := 2
				if availableCPUs.Size() < desiredTotalCPUs {
					ginkgo.Skip("need at least 2 available CPUs for this test")
				}

				stepf("creating a ResourceClaim with two requests each asking for 1 CPU")
				cpuClaim := &resourcev1.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:    fxt.Namespace.Name,
						GenerateName: "claim-multi-request-",
					},
					Spec: resourcev1.ResourceClaimSpec{
						Devices: resourcev1.DeviceClaim{
							Requests: []resourcev1.DeviceRequest{
								{
									Name: "request-0",
									Exactly: &resourcev1.ExactDeviceRequest{
										DeviceClassName: dracpuapi.DriverName,
										Capacity: &resourcev1.CapacityRequirements{
											Requests: map[resourcev1.QualifiedName]resource.Quantity{
												"cpu": *resource.NewQuantity(1, resource.DecimalSI),
											},
										},
									},
								},
								{
									Name: "request-1",
									Exactly: &resourcev1.ExactDeviceRequest{
										DeviceClassName: dracpuapi.DriverName,
										Capacity: &resourcev1.CapacityRequirements{
											Requests: map[resourcev1.QualifiedName]resource.Quantity{
												"cpu": *resource.NewQuantity(1, resource.DecimalSI),
											},
										},
									},
								},
							},
						},
					},
				}
				createdClaim, err := fxt.K8SClientset.ResourceV1().ResourceClaims(fxt.Namespace.Name).Create(ctx, cpuClaim, metav1.CreateOptions{})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				stepf("creating a pod consuming the multi-request claim")
				pod := makeTesterPodWithNamedClaim(fxt.Namespace.Name, dracpuTesterImage, targetNode.Name, publishNodeAllocatableMapping, createdClaim)
				createdPod, err := e2epod.CreateSync(ctx, fxt.K8SClientset, pod)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				stepf("verifying the claim allocation produced one result per request")
				allocatedClaim, err := fxt.K8SClientset.ResourceV1().ResourceClaims(fxt.Namespace.Name).Get(ctx, createdClaim.Name, metav1.GetOptions{})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(allocatedClaim).To(resourceclaimmatchers.HaveAllocationResultFor("request-0", "request-1"))
				gomega.Expect(allocatedClaim).To(resourceclaimmatchers.HaveAllocationResultsAllConsuming("cpu", 1))

				stepf("verifying the pod got 2 distinct CPUs with no overlap")
				alloc := getTesterCPUAllocation(ctx, fxt.K8SClientset, createdPod, createdPod.Spec.Containers[0].Name)
				fxt.Log.Info("multi-request claim allocation", "cpuAssigned", alloc.CPUAssigned.String())
				gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.HaveSize(desiredTotalCPUs), "expected 2 distinct CPUs allocated")
				gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.BeSubsetOf(availableCPUs), "allocated CPUs must be within available set")
				gomega.Expect(alloc.CPUReported).To(cpusetmatchers.Equal(alloc.CPUAssigned), "assigned and reported CPUs do not match")
			})

			verifyPerRequestClaim := func(ctx context.Context, claimSpec resourcev1.ResourceClaimSpec, podRequests, expectedAllocResults []string) {
				ginkgo.GinkgoHelper()
				sharedPod := mustCreateBestEffortPod(ctx, fxt, targetNode.Name, dracpuTesterImage)

				cpuClaim := &resourcev1.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:    fxt.Namespace.Name,
						GenerateName: "claim-per-request-",
					},
					Spec: claimSpec,
				}
				createdClaim, err := fxt.K8SClientset.ResourceV1().ResourceClaims(fxt.Namespace.Name).Create(ctx, cpuClaim, metav1.CreateOptions{})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				pod := makeTesterPodWithRequestsInContainer(fxt.Namespace.Name, dracpuTesterImage, targetNode.Name, publishNodeAllocatableMapping, createdClaim.Name, podRequests...)
				createdPod, err := e2epod.CreateSync(ctx, fxt.K8SClientset, pod)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				allocatedClaim, err := fxt.K8SClientset.ResourceV1().ResourceClaims(fxt.Namespace.Name).Get(ctx, createdClaim.Name, metav1.GetOptions{})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(allocatedClaim).To(resourceclaimmatchers.HaveAllocationResultFor(expectedAllocResults...))

				expectNodeAllocatableClaimStatus(ctx, fxt.K8SClientset, createdPod, int64(len(podRequests)), publishNodeAllocatableMapping)

				allocated := cpuset.New()
				for _, cnt := range createdPod.Spec.Containers {
					alloc := getTesterCPUAllocation(ctx, fxt.K8SClientset, createdPod, cnt.Name)
					fxt.Log.Info("per-request claim allocation", "container", cnt.Name, "cpus", alloc.CPUAssigned.String())
					gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.HaveSize(1))
					gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.BeSubsetOf(availableCPUs))
					gomega.Expect(alloc.CPUReported).To(cpusetmatchers.Equal(alloc.CPUAssigned))
					gomega.Expect(alloc.CPUAffinity).To(cpusetmatchers.Equal(alloc.CPUAssigned))
					gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.HaveNoOverlapWith(allocated))
					allocated = allocated.Union(alloc.CPUAssigned)
				}

				expectedShared := expectedSharedPool(sharedOnlyCPUs, availableCPUs, allocated)
				gomega.Eventually(observeAssignedCPUs(ctx, fxt, sharedPod)).WithTimeout(1*time.Minute).WithPolling(5*time.Second).
					Should(cpusetmatchers.Equal(expectedShared), "shared pod %s does not exclude both request CPUs", e2epod.Identify(sharedPod))
			}

			ginkgo.It("should assign per-request CPUs to containers referencing individual requests of a multi-request claim", func(ctx context.Context) {
				isGrouped := cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeGrouped
				if isGrouped && groupBy == driverconfigv1alpha1.CPUGroupModeMachine {
					ginkgo.Skip("skipping this test in machine grouping mode as we do not configure opaque config in claim")
				}
				reqs := []string{"request-0", "request-1"}
				verifyPerRequestClaim(ctx, makeResourceClaimSpec(1, isGrouped, reqs...), reqs, reqs)
			})

			ginkgo.It("should assign per-request CPUs when a multi-request claim uses FirstAvailable", func(ctx context.Context) {
				isGrouped := cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeGrouped
				if isGrouped && groupBy == driverconfigv1alpha1.CPUGroupModeMachine {
					ginkgo.Skip("skipping this test in machine grouping mode as we do not configure opaque config in claim")
				}
				spec := makeResourceClaimSpec(1, isGrouped, "request-exact")
				makeSubReq := func(name string, selectors []resourcev1.DeviceSelector) resourcev1.DeviceSubRequest {
					sub := resourcev1.DeviceSubRequest{
						Name:            name,
						DeviceClassName: dracpuapi.DriverName,
						Selectors:       selectors,
					}
					if isGrouped {
						sub.Capacity = &resourcev1.CapacityRequirements{
							Requests: map[resourcev1.QualifiedName]resource.Quantity{
								"cpu": *resource.NewQuantity(1, resource.DecimalSI),
							},
						}
					} else {
						sub.Count = 1
					}
					return sub
				}
				spec.Devices.Requests = append(spec.Devices.Requests, resourcev1.DeviceRequest{
					Name: "request-prioritized",
					FirstAvailable: []resourcev1.DeviceSubRequest{
						makeSubReq("prefer-unavailable", []resourcev1.DeviceSelector{
							{CEL: &resourcev1.CELDeviceSelector{Expression: fmt.Sprintf(`device.attributes[%q].socketID == -1`, dracpuapi.DriverName)}},
						}),
						makeSubReq("fallback", nil),
					},
				})
				verifyPerRequestClaim(ctx, spec, []string{"request-exact", "request-prioritized"}, []string{"request-exact", "request-prioritized/fallback"})
			})

			ginkgo.It("should allocate non-overlapping CPUs for multiple claims", func(ctx context.Context) {
				if cpuDeviceMode != driverconfigv1alpha1.CPUDeviceModeGrouped {
					ginkgo.Skip("this test only applies to grouped CPU device mode")
				}
				if groupBy == driverconfigv1alpha1.CPUGroupModeMachine {
					ginkgo.Skip("skipping this test in machine grouping mode as we do not configure opaque config in claim")
				}
				desiredTotalCPUs := 2
				if availableCPUs.Size() < desiredTotalCPUs {
					ginkgo.Skip("need at least 2 available CPUs for this test")
				}

				var createdClaims []*resourcev1.ResourceClaim
				for range desiredTotalCPUs {
					stepf("creating a ResourceClaim for each 1 CPU")
					cpuClaim := &resourcev1.ResourceClaim{
						ObjectMeta: metav1.ObjectMeta{
							Namespace:    fxt.Namespace.Name,
							GenerateName: "claim-multi-",
						},
						Spec: resourcev1.ResourceClaimSpec{
							Devices: resourcev1.DeviceClaim{
								Requests: []resourcev1.DeviceRequest{
									{
										Name: "request-0",
										Exactly: &resourcev1.ExactDeviceRequest{
											DeviceClassName: dracpuapi.DriverName,
											Capacity: &resourcev1.CapacityRequirements{
												Requests: map[resourcev1.QualifiedName]resource.Quantity{
													"cpu": *resource.NewQuantity(1, resource.DecimalSI),
												},
											},
										},
									},
								},
							},
						},
					}
					crClaim, err := fxt.K8SClientset.ResourceV1().ResourceClaims(fxt.Namespace.Name).Create(ctx, cpuClaim, metav1.CreateOptions{})
					gomega.Expect(err).ToNot(gomega.HaveOccurred())
					createdClaims = append(createdClaims, crClaim)
				}

				stepf("creating a pod consuming the multi-request claim")
				pod := makeTesterPodWithNamedClaim(fxt.Namespace.Name, dracpuTesterImage, targetNode.Name, publishNodeAllocatableMapping, createdClaims...)
				createdPod, err := e2epod.CreateSync(ctx, fxt.K8SClientset, pod)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				stepf("verifying the claim allocation produced one result per request")
				for _, createdClaim := range createdClaims {
					allocatedClaim, err := fxt.K8SClientset.ResourceV1().ResourceClaims(fxt.Namespace.Name).Get(ctx, createdClaim.Name, metav1.GetOptions{})
					gomega.Expect(err).ToNot(gomega.HaveOccurred())
					gomega.Expect(allocatedClaim).To(resourceclaimmatchers.HaveAllocationResultFor("request-0"))
					gomega.Expect(allocatedClaim).To(resourceclaimmatchers.HaveAllocationResultsAllConsuming("cpu", 1))
				}

				stepf("verifying the pod got 2 distinct CPUs with no overlap")
				alloc := getTesterCPUAllocation(ctx, fxt.K8SClientset, createdPod, createdPod.Spec.Containers[0].Name)
				fxt.Log.Info("multi-request claim allocation", "cpuAssigned", alloc.CPUAssigned.String())
				gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.HaveSize(desiredTotalCPUs), "expected 2 distinct CPUs allocated")
				gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.BeSubsetOf(availableCPUs), "allocated CPUs must be within available set")
				gomega.Expect(alloc.CPUReported).To(cpusetmatchers.Equal(alloc.CPUAssigned), "assigned and reported CPUs do not match")
			})

			ginkgo.It("should allocate non-overlapping CPUs for request with count > 1 in the same grouped claim", func(ctx context.Context) {
				if cpuDeviceMode != driverconfigv1alpha1.CPUDeviceModeGrouped {
					ginkgo.Skip("this test only applies to grouped CPU device mode")
				}
				if groupBy == driverconfigv1alpha1.CPUGroupModeMachine {
					ginkgo.Skip("this test is not supported in machine mode")
				}
				desiredTotalCPUs := 2
				// TODO: to be verified. As in kube 1.37 this seems a scheduler limitation because the allocator
				// seems to scan the resource inventory only forward, so if the ResourceSlice only expose one device,
				// the allocator can't circle back regardless of shareability.
				// Seems to work fine with multiple devices though.
				if groupBy == driverconfigv1alpha1.CPUGroupModeSocket && len(targetNodeCPUInfo.BySocket()) < desiredTotalCPUs {
					// we need at least desiredTotalCPUs distinct socket devices
					ginkgo.Skip("skipping this test because it requires at least 2 distinct socket devices")
				}
				if groupBy == driverconfigv1alpha1.CPUGroupModeNUMANode && len(targetNodeCPUInfo.ByNUMANode()) < desiredTotalCPUs {
					// same scheduler limitation as above, applied to NUMA-node grouped devices
					ginkgo.Skip("skipping this test because it requires at least 2 distinct NUMA-node devices")
				}
				if availableCPUs.Size() < desiredTotalCPUs {
					ginkgo.Skip("need at least 2 available CPUs for this test")
				}

				stepf("creating a ResourceClaim with a requests asking for 1 CPU with count 2")
				cpuClaim := &resourcev1.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:    fxt.Namespace.Name,
						GenerateName: "claim-multicount-request-",
					},
					Spec: resourcev1.ResourceClaimSpec{
						Devices: resourcev1.DeviceClaim{
							Requests: []resourcev1.DeviceRequest{
								{
									Name: "request-multi",
									Exactly: &resourcev1.ExactDeviceRequest{
										DeviceClassName: dracpuapi.DriverName,
										Count:           int64(desiredTotalCPUs),
										Capacity: &resourcev1.CapacityRequirements{
											Requests: map[resourcev1.QualifiedName]resource.Quantity{
												"cpu": *resource.NewQuantity(1, resource.DecimalSI),
											},
										},
									},
								},
							},
						},
					},
				}
				createdClaim, err := fxt.K8SClientset.ResourceV1().ResourceClaims(fxt.Namespace.Name).Create(ctx, cpuClaim, metav1.CreateOptions{})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				stepf("creating a pod consuming the multi-request claim")
				pod := makeTesterPodWithNamedClaim(fxt.Namespace.Name, dracpuTesterImage, targetNode.Name, publishNodeAllocatableMapping, createdClaim)
				createdPod, err := e2epod.CreateSync(ctx, fxt.K8SClientset, pod)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				stepf("verifying the pod got 2 distinct CPUs with no overlap")
				alloc := getTesterCPUAllocation(ctx, fxt.K8SClientset, createdPod, createdPod.Spec.Containers[0].Name)
				fxt.Log.Info("multi-request claim allocation", "cpuAssigned", alloc.CPUAssigned.String())
				gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.HaveSize(desiredTotalCPUs), "expected 2 distinct CPUs allocated")
				gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.BeSubsetOf(availableCPUs), "allocated CPUs must be within available set")
			})

			ginkgo.It("should reuse the same grouped device for request with count > 1 when only one device matches", func(ctx context.Context) {
				if cpuDeviceMode != driverconfigv1alpha1.CPUDeviceModeGrouped {
					ginkgo.Skip("this test only applies to grouped CPU device mode")
				}
				if groupBy != driverconfigv1alpha1.CPUGroupModeNUMANode {
					// TODO: extend this test to support socket grouping as well.
					ginkgo.Skip("this test currently only applies to NUMA-node grouping")
				}
				desiredTotalCPUs := 2
				if availableCPUs.Size() < desiredTotalCPUs {
					ginkgo.Skip("need at least 2 available CPUs for this test")
				}

				selectorValue := 0
				eligibleCPUs := cpuset.New()
				for _, info := range targetNodeCPUInfo.ByNUMANode() {
					groupCPUs := info.CPUs.Intersection(availableCPUs)
					if groupCPUs.Size() < desiredTotalCPUs {
						continue
					}
					selectorValue = info.NUMANodeID
					eligibleCPUs = groupCPUs
					break
				}
				if eligibleCPUs.Size() == 0 {
					ginkgo.Skip("need one NUMA-node grouped device with at least 2 allocatable CPUs for this test")
				}

				stepf("creating a ResourceClaim where only one grouped device is eligible")
				cpuClaim := &resourcev1.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:    fxt.Namespace.Name,
						GenerateName: "claim-same-device-multicount-",
					},
					Spec: resourcev1.ResourceClaimSpec{
						Devices: resourcev1.DeviceClaim{
							Requests: []resourcev1.DeviceRequest{
								{
									Name: "request-same-device",
									Exactly: &resourcev1.ExactDeviceRequest{
										DeviceClassName: dracpuapi.DriverName,
										Count:           int64(desiredTotalCPUs),
										Capacity: &resourcev1.CapacityRequirements{
											Requests: map[resourcev1.QualifiedName]resource.Quantity{
												"cpu": *resource.NewQuantity(1, resource.DecimalSI),
											},
										},
										Selectors: []resourcev1.DeviceSelector{
											{
												CEL: &resourcev1.CELDeviceSelector{
													// the 0-th node is always present
													Expression: fmt.Sprintf(`device.attributes["resource.kubernetes.io"].numaNode == %d`, selectorValue),
												},
											},
										},
									},
								},
							},
						},
					},
				}
				createdClaim, err := fxt.K8SClientset.ResourceV1().ResourceClaims(fxt.Namespace.Name).Create(ctx, cpuClaim, metav1.CreateOptions{})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				stepf("creating a pod consuming the claim")
				pod := makeTesterPodWithNamedClaim(fxt.Namespace.Name, dracpuTesterImage, targetNode.Name, publishNodeAllocatableMapping, createdClaim)
				createdPod, err := e2epod.CreateSync(ctx, fxt.K8SClientset, pod)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				stepf("verifying the claim allocation expanded into two results on the same device")
				allocatedClaim, err := fxt.K8SClientset.ResourceV1().ResourceClaims(fxt.Namespace.Name).Get(ctx, createdClaim.Name, metav1.GetOptions{})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(allocatedClaim).To(resourceclaimmatchers.ReuseSameDeviceForRequest("request-same-device", desiredTotalCPUs))

				stepf("verifying the pod got 2 distinct CPUs from the selected grouped device")
				alloc := getTesterCPUAllocation(ctx, fxt.K8SClientset, createdPod, createdPod.Spec.Containers[0].Name)
				fxt.Log.Info("same-device multi-count allocation", "cpuAssigned", alloc.CPUAssigned.String(), "selectorValue", selectorValue)
				gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.HaveSize(desiredTotalCPUs), "expected 2 distinct CPUs allocated")
				gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.BeSubsetOf(eligibleCPUs), "allocated CPUs must come from the selected grouped device")
			})

			ginkgo.It("should allocate non-overlapping CPUs for request with count > 1 in the same grouped claim forcing spread", func(ctx context.Context) {
				if cpuDeviceMode != driverconfigv1alpha1.CPUDeviceModeGrouped {
					ginkgo.Skip("this test only applies to grouped CPU device mode")
				}
				if groupBy != driverconfigv1alpha1.CPUGroupModeNUMANode {
					ginkgo.Skip("skipping this test because it requires grouping by NUMA node")
				}
				desiredTotalCPUs := 2
				if availableCPUs.Size() < desiredTotalCPUs {
					ginkgo.Skip("need at least 2 available CPUs for this test")
				}
				numaInfo := targetNodeCPUInfo.ByNUMANode()
				eligibleNUMANodes := 0
				for _, info := range numaInfo {
					if info.CPUs.Intersection(availableCPUs).Size() > 0 {
						eligibleNUMANodes++
					}
				}
				if eligibleNUMANodes < desiredTotalCPUs {
					ginkgo.Skip("need at least 2 available NUMA Nodes for this test")
				}
				// TODO: tighten the check to ensure we have at least 1 free CPU on each NUMA node.
				// We don't account for consumed CPUs (not enough data, not clear if worth fetching it)
				// only for static configuration, hence under/over count is possible.
				// This is mitigated by the fact the tests run serially and  clean up after themselves.
				distinctNUMA := resourcev1.FullyQualifiedName("resource.kubernetes.io/numaNode")

				stepf("creating a ResourceClaim with a requests asking for 1 CPU with count 2")
				cpuClaim := &resourcev1.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:    fxt.Namespace.Name,
						GenerateName: "claim-multicount-request-",
					},
					Spec: resourcev1.ResourceClaimSpec{
						Devices: resourcev1.DeviceClaim{
							Requests: []resourcev1.DeviceRequest{
								{
									Name: "request-multi",
									Exactly: &resourcev1.ExactDeviceRequest{
										DeviceClassName: dracpuapi.DriverName,
										Count:           int64(desiredTotalCPUs),
										Capacity: &resourcev1.CapacityRequirements{
											Requests: map[resourcev1.QualifiedName]resource.Quantity{
												"cpu": *resource.NewQuantity(1, resource.DecimalSI),
											},
										},
									},
								},
							},
							Constraints: []resourcev1.DeviceConstraint{
								{
									Requests:          []string{"request-multi"},
									DistinctAttribute: &distinctNUMA,
								},
							},
						},
					},
				}
				createdClaim, err := fxt.K8SClientset.ResourceV1().ResourceClaims(fxt.Namespace.Name).Create(ctx, cpuClaim, metav1.CreateOptions{})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				stepf("creating a pod consuming the multi-request claim")
				pod := makeTesterPodWithNamedClaim(fxt.Namespace.Name, dracpuTesterImage, targetNode.Name, publishNodeAllocatableMapping, createdClaim)
				createdPod, err := e2epod.CreateSync(ctx, fxt.K8SClientset, pod)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				stepf("verifying the pod got 2 distinct CPUs with no overlap")
				alloc := getTesterCPUAllocation(ctx, fxt.K8SClientset, createdPod, createdPod.Spec.Containers[0].Name)
				fxt.Log.Info("multi-request claim allocation", "cpuAssigned", alloc.CPUAssigned.String())
				gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.HaveSize(desiredTotalCPUs), "expected 2 distinct CPUs allocated")
				gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.BeSubsetOf(availableCPUs), "allocated CPUs must be within available set")
				gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.BeDistributedAcrossNUMANodes(numaInfo, desiredTotalCPUs), "allocated CPUs must be evenly spread across NUMA nodes")
			})

			ginkgo.It("should allocate exclusive CPUs using opaque config for machine grouping mode", func(ctx context.Context) {
				if cpuDeviceMode != driverconfigv1alpha1.CPUDeviceModeGrouped || groupBy != driverconfigv1alpha1.CPUGroupModeMachine {
					ginkgo.Skip("this test only applies to grouped CPU device mode with machine grouping")
				}
				if availableCPUs.Size() < 3 {
					ginkgo.Skip("need at least 3 available CPUs for this test")
				}

				availableList := availableCPUs.UnsortedList()
				claim1CPUs := cpuset.New(availableList[0])
				claim2CPUs := cpuset.New(availableList[1])

				claimCPUs := claim1CPUs.Union(claim2CPUs)
				expectedSharedCPUs := expectedSharedPool(sharedOnlyCPUs, availableCPUs, claimCPUs)
				initialSharedCPUs := expectedSharedPool(sharedOnlyCPUs, availableCPUs, cpuset.New())

				stepf("creating a best-effort pod")
				shrPod1 := mustCreateBestEffortPod(ctx, fxt, targetNode.Name, dracpuTesterImage)
				gomega.Eventually(observeAssignedCPUs(ctx, fxt, shrPod1)).WithTimeout(1*time.Minute).WithPolling(5*time.Second).Should(cpusetmatchers.Equal(initialSharedCPUs), "the best-effort pod %s does not have the expected available CPU set", e2epod.Identify(shrPod1))

				claimsAndCPUSets := []struct {
					name   string
					cpuset cpuset.CPUSet
				}{
					{name: "claim-machine-0", cpuset: claim1CPUs},
					{name: "claim-machine-1", cpuset: claim2CPUs},
				}

				var exclPods []*v1.Pod
				for _, tc := range claimsAndCPUSets {
					stepf("creating ResourceClaim %s with cpuset %s", tc.name, tc.cpuset.String())

					claim := &resourcev1.ResourceClaim{
						ObjectMeta: metav1.ObjectMeta{
							Namespace: fxt.Namespace.Name,
							Name:      tc.name,
						},
						Spec: makeResourceClaimSpecWithOpaqueConfig(1, true, tc.cpuset.String()),
					}
					createdClaim, err := fxt.K8SClientset.ResourceV1().ResourceClaims(fxt.Namespace.Name).Create(ctx, claim, metav1.CreateOptions{})
					gomega.Expect(err).ToNot(gomega.HaveOccurred())

					stepf("creating pod referencing %s", tc.name)
					pod := makeTesterPodWithNamedClaim(fxt.Namespace.Name, dracpuTesterImage, targetNode.Name, publishNodeAllocatableMapping, createdClaim)
					createdPod, err := e2epod.CreateSync(ctx, fxt.K8SClientset, pod)
					gomega.Expect(err).ToNot(gomega.HaveOccurred())
					exclPods = append(exclPods, createdPod)
				}

				stepf("verifying CPU assignments for each pod match their custom cpuset overrides")
				for i, pod := range exclPods {
					alloc := getTesterCPUAllocation(ctx, fxt.K8SClientset, pod, pod.Spec.Containers[0].Name)
					expectedSet := claimsAndCPUSets[i].cpuset
					fxt.Log.Info("pod allocation verification", "pod", pod.Name, "assigned", alloc.CPUAssigned.String(), "expected", expectedSet.String())
					gomega.Expect(alloc.CPUAssigned).To(cpusetmatchers.Equal(expectedSet))
				}

				stepf("creating a second best-effort pod")
				shrPod2 := mustCreateBestEffortPod(ctx, fxt, targetNode.Name, dracpuTesterImage)
				gomega.Eventually(observeAssignedCPUs(ctx, fxt, shrPod2)).WithTimeout(1*time.Minute).WithPolling(5*time.Second).Should(cpusetmatchers.Equal(expectedSharedCPUs), "the best-effort pod %s does not have the expected shared CPU set", e2epod.Identify(shrPod2))

				ginkgo.By("checking the CPU pool of the best-effort pod created before the pods with CPU resource claims")
				gomega.Eventually(observeAssignedCPUs(ctx, fxt, shrPod1)).WithTimeout(1*time.Minute).WithPolling(5*time.Second).Should(cpusetmatchers.Equal(expectedSharedCPUs), "the best-effort pod %s does not have the expected shared CPU set", e2epod.Identify(shrPod1))

				stepf("deleting the pods with exclusive CPUs")
				for _, pod := range exclPods {
					gomega.Expect(e2epod.DeleteSync(ctx, fxt.K8SClientset, pod)).To(gomega.Succeed(), "cannot delete pod %s", e2epod.Identify(pod))
				}

				expectSharedPodsAfterRelease(ctx, fxt, forceImmediateSharedCPUReclaim, expectedSharedCPUs, initialSharedCPUs, shrPod1, shrPod2)
			})
		})
	})
})

// expectSharedPodsAfterRelease checks the shared pods once the exclusive pods are
// gone. Without forceImmediateSharedCPUReclaim a running shared container keeps its
// last cpuset until its next CreateContainer or Synchronize; with it the driver
// widens the container onto the whole pool right after Unprepare, without any
// container lifecycle event.
func expectSharedPodsAfterRelease(ctx context.Context, fxt *fixture.Fixture, reconcile bool, lastSharedCPUs, allCPUs cpuset.CPUSet, pods ...*v1.Pod) {
	ginkgo.GinkgoHelper()
	expected := lastSharedCPUs
	if reconcile {
		ginkgo.By("checking existing shared containers are widened onto the released CPUs")
		expected = allCPUs
	} else {
		ginkgo.By("checking existing shared containers keep their last cpuset until the next CreateContainer or Synchronize")
	}
	for _, pod := range pods {
		gomega.Eventually(observeAssignedCPUs(ctx, fxt, pod)).WithTimeout(1*time.Minute).WithPolling(5*time.Second).Should(cpusetmatchers.Equal(expected), "the best-effort pod %s does not have the expected shared CPU set", e2epod.Identify(pod))
	}
	if !reconcile {
		return
	}
	// Hold the widened cpuset for a while so a late or repeated update that
	// narrows the containers again shows up.
	for _, pod := range pods {
		gomega.Consistently(observeAssignedCPUs(ctx, fxt, pod)).WithTimeout(20*time.Second).WithPolling(5*time.Second).Should(cpusetmatchers.Equal(expected), "the best-effort pod %s lost the released CPUs again", e2epod.Identify(pod))
	}
}

// claimSizesCoveringAvailableCPUs returns claim sizes that together take every
// driver-managed CPU. A claim cannot span devices, so NUMA node and socket
// grouping get one claim per group.
func claimSizesCoveringAvailableCPUs(cpuInfo discovery.DRACPUInfo, availableCPUs cpuset.CPUSet, cpuDeviceMode driverconfigv1alpha1.CPUDeviceMode, groupBy driverconfigv1alpha1.CPUGroupMode) []int {
	if cpuDeviceMode != driverconfigv1alpha1.CPUDeviceModeGrouped || (groupBy != driverconfigv1alpha1.CPUGroupModeNUMANode && groupBy != driverconfigv1alpha1.CPUGroupModeSocket) {
		return []int{availableCPUs.Size()}
	}
	byGroup := map[int]int{}
	for _, cpu := range cpuInfo.CPUs {
		if availableCPUs.Contains(cpu.CpuID) {
			groupID := cpu.NUMANodeID
			if groupBy == driverconfigv1alpha1.CPUGroupModeSocket {
				groupID = cpu.SocketID
			}
			byGroup[groupID]++
		}
	}
	claimSizes := make([]int, 0, len(byGroup))
	for _, size := range byGroup {
		claimSizes = append(claimSizes, size)
	}
	// Allocate the largest group request first so the scheduler cannot
	// consume a large device for a smaller request.
	sort.Sort(sort.Reverse(sort.IntSlice(claimSizes)))
	return claimSizes
}
