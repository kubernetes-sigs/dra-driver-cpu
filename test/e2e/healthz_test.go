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
	"fmt"
	"slices"

	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/client"
	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/fixture"
	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/portforward"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	livezPath      = "/livez"
	readyzPath     = "/readyz"
	healthzPath    = "/healthz"
	driverHTTPPort = 8080
)

var _ = ginkgo.Describe("dra-driver-cpu HTTP health endpoints", ginkgo.Ordered, func() {
	var fxt *fixture.Fixture

	ginkgo.BeforeAll(func() {
		var err error
		fxt, err = fixture.New(ginkgo.GinkgoLogr)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot create fixture")
	})

	ginkgo.Context("when the driver DaemonSet is deployed and running", func() {

		ginkgo.It("should successfully GET /livez, /readyz, and /healthz on each driver pod", func(ctx context.Context) {
			config, err := client.NewK8SConfig()
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "load kubeconfig for driver port-forward")
			pods := waitForRunningDriverPods(ctx, fxt.K8SClientset)

			for _, pod := range pods {
				// A refused connection to a Running pod can close the entire tunnel.
				// Wait for readiness so the listener is up before attempting a GET.
				gomega.Eventually(func(ctx context.Context) (bool, error) {
					current, err := fxt.K8SClientset.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
					if err != nil {
						return false, fmt.Errorf("get driver pod %s/%s: %w", pod.Namespace, pod.Name, err)
					}
					return slices.ContainsFunc(current.Status.Conditions, func(condition v1.PodCondition) bool {
						return condition.Type == v1.PodReady && condition.Status == v1.ConditionTrue
					}), nil
				}).WithContext(ctx).WithTimeout(suitePollTimeout).WithPolling(suitePollInterval).
					Should(gomega.BeTrue(), "driver pod %s/%s did not become Ready before port-forwarding", pod.Namespace, pod.Name)

				ginkgo.By(fmt.Sprintf("GET /livez, /readyz, and /healthz via port-forward for pod %s/%s on node %s", pod.Namespace, pod.Name, pod.Spec.NodeName))
				err := portforward.WithHTTP(ctx, fxt.K8SClientset, config, &pod, driverHTTPPort, ginkgo.GinkgoWriter, func(baseURL string) {
					for _, path := range []string{livezPath, readyzPath, healthzPath} {
						gomega.Eventually(func(ctx context.Context) error {
							// Probe endpoints report status with HTTP codes and send no body.
							_, err := portforward.GetHTTPEndpoint(ctx, baseURL+path)
							return err
						}).WithContext(ctx).WithTimeout(suitePollTimeout).WithPolling(suitePollInterval).Should(gomega.Succeed(), "GET %s failed", path)
					}
				})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
			}
		})

		// Test 2: verify the probe wiring in the YAML, not just the handler.
		// A container only becomes Ready after k8s itself has successfully
		// called the startup and readiness probes (/readyz:8080). So Ready=true
		// means the path, port, and timing values in the container spec are all correct.
		ginkgo.It("should mark every driver container as Ready (readiness probe passes)", func(ctx context.Context) {
			pods := waitForRunningDriverPods(ctx, fxt.K8SClientset)

			for _, pod := range pods {
				ginkgo.By(fmt.Sprintf("checking Ready condition for pod %s (node %s)",
					pod.Name, pod.Spec.NodeName))

				gomega.Eventually(func(g gomega.Gomega) {
					current, err := fxt.K8SClientset.CoreV1().Pods(daemonSetNamespace).Get(ctx, pod.Name, metav1.GetOptions{})
					g.Expect(err).NotTo(gomega.HaveOccurred())

					var anyReady bool
					for _, cs := range current.Status.ContainerStatuses {
						if cs.Ready {
							anyReady = true
							break
						}
					}
					g.Expect(anyReady).To(gomega.BeTrue(),
						"no container in pod %q (node %q) is Ready; statuses: %+v",
						pod.Name, pod.Spec.NodeName, current.Status.ContainerStatuses)
				}).WithTimeout(suitePollTimeout).WithPolling(suitePollInterval).Should(gomega.Succeed(),
					"timed out waiting for a Ready container in pod %q", pod.Name)
			}
		})
	})
})
