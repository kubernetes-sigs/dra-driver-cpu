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
	"context"
	"os"
	"time"

	driverconfigv1alpha1 "github.com/kubernetes-sigs/dra-driver-cpu/api/driverconfig/v1alpha1"
	cpusetmatchers "github.com/kubernetes-sigs/dra-driver-cpu/test/matchers/cpuset"
	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/discovery"
	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/fixture"
	e2enode "github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/node"
	e2epod "github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/pod"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/cpuset"
	"k8s.io/utils/ptr"
)

// Labeled runtime-conformance: the CRI-O lane runs only this spec, since it covers
// CDI injection, cgroup and affinity enforcement, shared-pool exclusion and NRI recovery.
var _ = ginkgo.Describe("NRI Reconciliation on Restart", ginkgo.Serial, ginkgo.Ordered, ginkgo.ContinueOnFailure, ginkgo.Label("runtime-conformance"), func() {
	var (
		rootFxt           *fixture.Fixture
		targetNode        *v1.Node
		targetNodeCPUInfo discovery.DRACPUInfo
		dracpuTesterImage string
		allocatableCPUs   cpuset.CPUSet
		reservedCPUs      cpuset.CPUSet
		cpuDeviceMode     driverconfigv1alpha1.CPUDeviceMode
		groupBy           driverconfigv1alpha1.CPUGroupMode
		orgDaemonSet      *appsv1.DaemonSet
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
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot create fixture")
		infraFxt := rootFxt.WithPrefix("infra")
		gomega.Expect(infraFxt.Setup(ctx)).To(gomega.Succeed())
		ginkgo.DeferCleanup(infraFxt.Teardown)

		ginkgo.By("getting the daemonset configuration")
		orgDaemonSet, err = rootFxt.K8SClientset.AppsV1().DaemonSets(daemonSetNamespace).Get(ctx, "dracpu", metav1.GetOptions{})
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot get dracpu daemonset")
		gomega.Expect(orgDaemonSet.Spec.Template.Spec.Containers).ToNot(gomega.BeEmpty(), "no containers in dracpu daemonset")

		cfgValues, err := getDriverConfigValues(ctx, rootFxt.K8SClientset, daemonSetNamespace, orgDaemonSet)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot read dracpu driver config values")
		cpuDeviceMode = ptr.Deref(cfgValues.CPUDeviceMode, "")
		groupBy = ptr.Deref(cfgValues.GroupBy, "")

		// Find target node
		targetNode, err = e2enode.PickWorker(ctx, rootFxt.K8SClientset, 5*time.Second, 1*time.Minute, rootFxt.Log)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		rootFxt.Log.Info("using worker node", "nodeName", targetNode.Name)

		// Discover topology
		infoPod := discovery.MakePod(infraFxt.Namespace.Name, dracpuTesterImage)
		infoPod = e2epod.PinToNode(infoPod, targetNode.Name)
		infoPod, err = e2epod.RunToCompletion(ctx, infraFxt.K8SClientset, infoPod)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		data, err := e2epod.GetLogs(ctx, infraFxt.K8SClientset, infoPod)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		gomega.Expect(unmarshalLatestReport(data, &targetNodeCPUInfo)).To(gomega.Succeed())
		allocatableCPUs = makeCPUSetFromDiscoveredCPUInfo(targetNodeCPUInfo)
	})

	ginkgo.It("should recover shared pool mask and preserve exclusive mask after restart", func(ctx context.Context) {
		if cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeGrouped && groupBy == driverconfigv1alpha1.CPUGroupModeMachine {
			ginkgo.Skip("skipping this test in machine grouping mode as we do not configure opaque config in claim")
		}
		fxt := rootFxt.WithPrefix("reconciliation")
		gomega.Expect(fxt.Setup(ctx)).To(gomega.Succeed())
		ginkgo.DeferCleanup(fxt.Teardown)

		ginkgo.By("Creating Pod 1 with exclusive CPUs")
		claimTemplate := resourcev1.ResourceClaimTemplate{
			ObjectMeta: metav1.ObjectMeta{
				Name: "cpu-claim-reconcile-exclusive",
			},
			Spec: resourcev1.ResourceClaimTemplateSpec{
				Spec: makeResourceClaimSpec(2, cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeGrouped),
			},
		}
		createdClaimTemplate, err := fxt.K8SClientset.ResourceV1().ResourceClaimTemplates(fxt.Namespace.Name).Create(ctx, &claimTemplate, metav1.CreateOptions{})
		gomega.Expect(err).ToNot(gomega.HaveOccurred())

		driverConfig := getDriverConfig(ctx, fxt.K8SClientset)
		pod1 := makeTesterPodWithExclusiveCPUClaim(fxt.Namespace.Name, dracpuTesterImage, createdClaimTemplate.Name, 2, targetNode.Name, ptr.Deref(driverConfig.PublishNodeAllocatableResourceMapping, false))
		createdPod1, err := e2epod.CreateSync(ctx, fxt.K8SClientset, pod1)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())

		ginkgo.By("Verifying Pod 1 has correct exclusive CPU mask")
		alloc1 := getTesterCPUAllocation(ctx, fxt.K8SClientset, createdPod1, createdPod1.Spec.Containers[0].Name)
		fxt.Log.Info("Pod 1 CPU allocation", "cpuAssigned", alloc1.CPUAssigned.String())
		gomega.Expect(alloc1.CPUAssigned).To(cpusetmatchers.HaveSize(2), "Pod 1 did not get exclusive CPUs")
		exclusiveCPUs := alloc1.CPUAssigned
		// The runtime must agree with the driver: CDI-injected CPUs, cgroup cpuset and affinity.
		gomega.Expect(alloc1.CPUReported).To(cpusetmatchers.Equal(exclusiveCPUs), "CDI-reported CPUs differ from the cgroup cpuset")
		gomega.Expect(alloc1.CPUAffinity).To(cpusetmatchers.Equal(exclusiveCPUs), "Pod 1 affinity differs from the cgroup cpuset")

		ginkgo.By("Stopping cpu dra driver pod on target node")
		// Defer restoration of DaemonSet
		ginkgo.DeferCleanup(func(ctx context.Context) {
			ginkgo.By("Restoring NRI plugin DaemonSet")
			restoreDriverDaemonSet(ctx, rootFxt.K8SClientset, orgDaemonSet)
		})

		excludeNodeFromDriverDaemonSet(ctx, rootFxt.K8SClientset, targetNode.Name)

		ginkgo.By("Waiting for cpu dra driver pod to terminate on target node")
		waitForDriverPodTerminationOnNode(ctx, rootFxt.K8SClientset, targetNode.Name)

		ginkgo.By("Verifying Pod 1 still has correct exclusive CPU mask while NRI is down")
		alloc1Down := getTesterCPUAllocation(ctx, fxt.K8SClientset, createdPod1, createdPod1.Spec.Containers[0].Name)
		gomega.Expect(alloc1Down.CPUAssigned).To(cpusetmatchers.Equal(exclusiveCPUs), "Pod 1 CPU mask changed after NRI stopped")

		ginkgo.By("Creating Pod 2 (Best Effort) on target node")
		pod2 := makeTesterPodBestEffort(fxt.Namespace.Name, dracpuTesterImage)
		pod2 = e2epod.PinToNode(pod2, targetNode.Name)
		createdPod2, err := e2epod.CreateSync(ctx, fxt.K8SClientset, pod2)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())

		ginkgo.By("Verifying Pod 2 CPU mask is NOT restricted to shared pool (should be default/all)")
		alloc2 := getTesterCPUAllocation(ctx, fxt.K8SClientset, createdPod2, createdPod2.Spec.Containers[0].Name)
		fxt.Log.Info("Pod 2 CPU allocation (without NRI)", "cpuAssigned", alloc2.CPUAssigned.String())
		// Since NRI is down, pod2 is not restricted to shared pool CPUs and gets all online CPUs.
		gomega.Expect(alloc2.CPUAffinity).To(cpusetmatchers.Equal(allocatableCPUs), "Pod 2 CPU mask not equal to all CPUs")

		ginkgo.By("Bringing up the cpu dra driver on target node")
		restoreDriverDaemonSet(ctx, rootFxt.K8SClientset, orgDaemonSet)
		waitForDriverPodReadyOnNode(ctx, rootFxt.K8SClientset, targetNode.Name)

		ginkgo.By("Verifying Pod 1 still has correct exclusive CPU mask after NRI restart")
		alloc1Up := getTesterCPUAllocation(ctx, fxt.K8SClientset, createdPod1, createdPod1.Spec.Containers[0].Name)
		gomega.Expect(alloc1Up.CPUAssigned).To(cpusetmatchers.Equal(exclusiveCPUs), "Pod 1 CPU mask changed after NRI restarted")

		ginkgo.By("Verifying Pod 2 CPU mask IS restricted to shared pool (excludes Pod 1 CPUs)")
		gomega.Eventually(func(g gomega.Gomega) {
			alloc2Updated, err := readTesterCPUAllocation(ctx, fxt.K8SClientset, createdPod2, createdPod2.Spec.Containers[0].Name)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			fxt.Log.Info("Pod 2 CPU allocation (after NRI recovery)", "cpuAssigned", alloc2Updated.CPUAssigned.String())
			// pod2 must NOT contain the exclusive CPUs now
			g.Expect(alloc2Updated.CPUAssigned).To(cpusetmatchers.HaveNoOverlapWith(exclusiveCPUs), "Pod 2 still has access to exclusive CPUs")
		}).WithTimeout(suitePollTimeout).WithPolling(suitePollInterval).Should(gomega.Succeed(), "timed out waiting for Pod 2 CPU mask update")
	})
})
