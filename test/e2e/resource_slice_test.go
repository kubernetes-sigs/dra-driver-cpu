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

	dracpuapi "github.com/kubernetes-sigs/dra-driver-cpu/api"
	driverconfigv1alpha1 "github.com/kubernetes-sigs/dra-driver-cpu/api/driverconfig/v1alpha1"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/device"
	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/fixture"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	"k8s.io/utils/ptr"
)

var _ = ginkgo.Describe("Resource Attributes", ginkgo.Ordered, ginkgo.ContinueOnFailure, func() {
	var (
		fxt                    *fixture.Fixture
		cpuDeviceMode          driverconfigv1alpha1.CPUDeviceMode
		groupBy                driverconfigv1alpha1.CPUGroupMode
		allocator              driverconfigv1alpha1.Allocator
		slices                 []resourcev1.ResourceSlice
		listTypeAttributes     bool
		nodeAllocatableMapping bool
	)

	ginkgo.BeforeAll(func(ctx context.Context) {
		var err error
		fxt, err = fixture.New(ginkgo.GinkgoLogr)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot create fixture")

		ginkgo.By("reading daemonset configuration")
		daemonSet, err := fxt.K8SClientset.AppsV1().DaemonSets(daemonSetNamespace).Get(ctx, "dracpu", metav1.GetOptions{})
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot get dracpu daemonset")
		gomega.Expect(daemonSet.Spec.Template.Spec.Containers).ToNot(gomega.BeEmpty())

		cfgValues, err := getDriverConfigValues(ctx, fxt.K8SClientset, daemonSetNamespace, daemonSet)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot read dracpu driver config values")
		cpuDeviceMode = ptr.Deref(cfgValues.CPUDeviceMode, "")
		groupBy = ptr.Deref(cfgValues.GroupBy, "")
		allocator = ptr.Deref(cfgValues.Allocator, "")
		listTypeAttributes = cfgValues.FeatureGates[driverconfigv1alpha1.DRAListTypeAttributes]
		nodeAllocatableMapping = cfgValues.FeatureGates[driverconfigv1alpha1.DRANodeAllocatableResources]
		fxt.Log.Info("daemonset configuration", "cpuDeviceMode", cpuDeviceMode, "groupBy", groupBy, "allocator", allocator, "listTypeAttributes", listTypeAttributes, "nodeAllocatableMapping", nodeAllocatableMapping)

		ginkgo.By("listing ResourceSlices for driver " + dracpuapi.DriverName)
		sliceList, err := fxt.K8SClientset.ResourceV1().ResourceSlices().List(ctx, metav1.ListOptions{
			FieldSelector: "spec.driver=" + dracpuapi.DriverName,
		})
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot list ResourceSlices")
		gomega.Expect(sliceList.Items).ToNot(gomega.BeEmpty(), "no ResourceSlices found for driver %s", dracpuapi.DriverName)
		slices = sliceList.Items
		fxt.Log.Info("found ResourceSlices", "count", len(slices))
	})

	ginkgo.It("should have devices in ResourceSlices", func() {
		totalDevices := 0
		for _, slice := range slices {
			totalDevices += len(slice.Spec.Devices)
		}
		gomega.Expect(totalDevices).To(gomega.BeNumerically(">", 0), "no devices found across all ResourceSlices")
	})

	ginkgo.It("should have correct base attributes on every device", func() {
		type attrCheck struct {
			name    resourcev1.QualifiedName
			checker func(resourcev1.DeviceAttribute) bool
		}

		isInt := func(a resourcev1.DeviceAttribute) bool { return a.IntValue != nil }
		isBool := func(a resourcev1.DeviceAttribute) bool { return a.BoolValue != nil }
		isString := func(a resourcev1.DeviceAttribute) bool { return a.StringValue != nil }

		var checks []attrCheck
		switch cpuDeviceMode {
		case driverconfigv1alpha1.CPUDeviceModeIndividual:
			checks = []attrCheck{
				// DRA standard attributes first
				{deviceattribute.StandardDeviceAttributeNUMANode, isInt},
				// Driver specific attributes next
				{device.AttributeSocketID, isInt},
				{device.AttributeSMTEnabled, isBool},
				{device.AttributeCacheL3ID, isInt},
				{device.AttributeCoreType, isString},
				{device.AttributeCoreID, isInt},
				{device.AttributeCPUID, isInt},
			}
		default:
			switch groupBy {
			case driverconfigv1alpha1.CPUGroupModeMachine:
				checks = []attrCheck{
					{device.AttributeSMTEnabled, isBool},
					{device.AttributeNumCPUs, isInt},
				}
			case driverconfigv1alpha1.CPUGroupModeNUMANode:
				checks = []attrCheck{
					// DRA standard attributes first
					{deviceattribute.StandardDeviceAttributeNUMANode, isInt},
					// Driver specific attributes next
					{device.AttributeSocketID, isInt},
					{device.AttributeSMTEnabled, isBool},
					{device.AttributeNumCPUs, isInt},
				}
			case driverconfigv1alpha1.CPUGroupModeSocket:
				checks = []attrCheck{
					{device.AttributeSocketID, isInt},
					{device.AttributeSMTEnabled, isBool},
					{device.AttributeNumCPUs, isInt},
				}
			default:
				ginkgo.Fail("unknown CPU device group-by configuration: " + string(groupBy))
			}
		}

		for _, slice := range slices {
			for _, dev := range slice.Spec.Devices {
				for _, check := range checks {
					attr, ok := dev.Attributes[check.name]
					gomega.Expect(ok).To(gomega.BeTrue(),
						"device %q in slice %q missing attribute %s", dev.Name, slice.Name, check.name)
					gomega.Expect(check.checker(attr)).To(gomega.BeTrue(),
						"device %q in slice %q attribute %s has wrong type", dev.Name, slice.Name, check.name)
				}
			}
		}
	})

	ginkgo.It("should publish SMT layouts only for grouped external allocation", func() {
		expectSMTLayout := cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeGrouped && allocator == driverconfigv1alpha1.AllocatorExternal

		for _, slice := range slices {
			for _, dev := range slice.Spec.Devices {
				attr, ok := dev.Attributes[device.AttributeSMTLayout]
				if !expectSMTLayout {
					gomega.Expect(ok).To(gomega.BeFalse(),
						"device %q in slice %q must not have an SMT layout", dev.Name, slice.Name)
					continue
				}
				gomega.Expect(ok).To(gomega.BeTrue(),
					"device %q in slice %q missing SMT layout", dev.Name, slice.Name)
				gomega.Expect(attr.StringValue).ToNot(gomega.BeNil(),
					"device %q in slice %q SMT layout has wrong type", dev.Name, slice.Name)
				gomega.Expect(*attr.StringValue).ToNot(gomega.BeEmpty(),
					"device %q in slice %q has an empty SMT layout", dev.Name, slice.Name)

				siblings, err := device.DecodeSMTLayout(*attr.StringValue)
				gomega.Expect(err).ToNot(gomega.HaveOccurred(),
					"device %q in slice %q has an invalid SMT layout", dev.Name, slice.Name)
				gomega.Expect(siblings).ToNot(gomega.BeEmpty(),
					"device %q in slice %q SMT layout contains no CPUs", dev.Name, slice.Name)
			}
		}
	})

	ginkgo.It("should publish node allocatable cpu mappings only when enabled", func() {
		for _, slice := range slices {
			for _, dev := range slice.Spec.Devices {
				if !nodeAllocatableMapping {
					gomega.Expect(dev.NodeAllocatableResources).To(gomega.BeEmpty(),
						"device %q in slice %q must not have nodeAllocatableResources when publishing is disabled", dev.Name, slice.Name)
					continue
				}

				gomega.Expect(dev.NodeAllocatableResources).To(gomega.HaveKey(v1.ResourceCPU),
					"device %q in slice %q has no cpu node allocatable mapping", dev.Name, slice.Name)
				nar := dev.NodeAllocatableResources[v1.ResourceCPU]
				gomega.Expect(nar.Mapping).ToNot(gomega.BeNil(), "device %q: mapping must be set", dev.Name)
				gomega.Expect(nar.Overhead).To(gomega.BeNil(), "device %q: overhead must not be set", dev.Name)
				if cpuDeviceMode == driverconfigv1alpha1.CPUDeviceModeIndividual {
					gomega.Expect(nar.Mapping.DeviceMultiplier).ToNot(gomega.BeNil(), "device %q: deviceMultiplier must be set", dev.Name)
					gomega.Expect(nar.Mapping.DeviceMultiplier.Cmp(resource.MustParse("1"))).To(gomega.BeZero(),
						"device %q: deviceMultiplier must be 1", dev.Name)
				} else {
					gomega.Expect(nar.Mapping.CapacityKey).ToNot(gomega.BeNil(), "device %q: capacityKey must be set", dev.Name)
					gomega.Expect(string(*nar.Mapping.CapacityKey)).To(gomega.Equal("cpu"))
					gomega.Expect(nar.Mapping.CapacityMultiplier).ToNot(gomega.BeNil(), "device %q: capacityMultiplier must be set", dev.Name)
					gomega.Expect(nar.Mapping.CapacityMultiplier.Cmp(resource.MustParse("1"))).To(gomega.BeZero(),
						"device %q: capacityMultiplier must be 1", dev.Name)
				}
			}
		}
	})

	ginkgo.It("should publish valid PCIe root attributes only when enabled", func() {
		if !listTypeAttributes {
			for _, slice := range slices {
				for _, dev := range slice.Spec.Devices {
					gomega.Expect(dev.Attributes).ToNot(gomega.HaveKey(deviceattribute.StandardDeviceAttributePCIeRoot),
						"device %q in slice %q must not have %s when DRAListTypeAttributes is disabled",
						dev.Name, slice.Name, deviceattribute.StandardDeviceAttributePCIeRoot)
				}
			}
			return
		}

		devicesWithPCIeRoots := 0

		for _, slice := range slices {
			for _, dev := range slice.Spec.Devices {
				_, hasPCIeRoots := dev.Attributes[deviceattribute.StandardDeviceAttributePCIeRoot]
				if !hasPCIeRoots {
					continue
				}
				devicesWithPCIeRoots++
			}
		}

		if devicesWithPCIeRoots == 0 {
			// Skip is more explicit than passing the tests doing nothing.
			// It's the strongest signal we get until we find a way to inspect the system before
			// the suite runs and set expectations accordingly.
			ginkgo.Skip("No PCIe roots reported on this system")
		}

		for _, slice := range slices {
			for _, dev := range slice.Spec.Devices {
				pcieRoots, ok := dev.Attributes[deviceattribute.StandardDeviceAttributePCIeRoot]
				if !ok {
					continue
				}
				gomega.Expect(pcieRoots.StringValues).ToNot(gomega.BeEmpty(),
					"device %q in slice %q has resource.kubernetes.io/pcieRoot but StringValues is empty", dev.Name, slice.Name)
			}
		}
	})
})
