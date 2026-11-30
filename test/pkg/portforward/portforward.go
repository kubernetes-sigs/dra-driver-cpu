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

package portforward

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	clientportforward "k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
)

const timeout = 10 * time.Second

func ForwardHTTP(startupCtx context.Context, kubeClient kubernetes.Interface, config *rest.Config, pod *v1.Pod, remotePort int) string {
	ginkgo.GinkgoHelper()
	transport, upgrader, err := spdy.RoundTripperFor(config)
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	url := kubeClient.CoreV1().RESTClient().Post().Namespace(pod.Namespace).
		Resource("pods").Name(pod.Name).SubResource("portforward").URL()
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport, Timeout: timeout}, http.MethodPost, url)

	// Metrics opens the tunnel in BeforeEach and uses it in It, after Ginkgo
	// cancels the BeforeEach context. DeferCleanup stops the tunnel at spec end.
	forwardParent := context.WithoutCancel(startupCtx)
	forwardCtx, stopForward := context.WithCancel(forwardParent)
	ready := make(chan struct{})
	forward, err := clientportforward.NewOnAddressesWithContext(
		forwardCtx,
		dialer,
		[]string{"127.0.0.1"},
		[]string{fmt.Sprintf("0:%d", remotePort)}, ready, ginkgo.GinkgoWriter, ginkgo.GinkgoWriter)
	gomega.Expect(err).ToNot(gomega.HaveOccurred(), "configure port-forward to %s/%s", pod.Namespace, pod.Name)

	done := make(chan struct{})
	var forwardErr error
	go func() {
		defer close(done)
		forwardErr = forward.ForwardPorts()
	}()
	ginkgo.DeferCleanup(func() {
		stopForward()
		<-done
		// Metrics specs deliberately remove the pod while its forward is open.
		if !errors.Is(forwardErr, clientportforward.ErrLostConnectionToPod) {
			gomega.Expect(forwardErr).ToNot(gomega.HaveOccurred(), "port-forward to %s/%s", pod.Namespace, pod.Name)
		}
	})

	var startupErr error
	select {
	case <-ready:
	case <-done:
		startupErr = forwardErr
		if startupErr == nil {
			startupErr = errors.New("forwarder exited before signaling readiness")
		}
	case <-startupCtx.Done():
		startupErr = startupCtx.Err()
	}
	gomega.Expect(startupErr).ToNot(gomega.HaveOccurred(), "open port-forward to %s/%s", pod.Namespace, pod.Name)

	ports, err := forward.GetPorts()
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	return fmt.Sprintf("http://127.0.0.1:%d", ports[0].Local)
}

func GetHTTPEndpoint(ctx context.Context, url string) (string, error) {
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("build GET %s: %w", url, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("GET %s: %w", url, err)
	}
	body, err := io.ReadAll(resp.Body)
	if err := errors.Join(err, resp.Body.Close()); err != nil {
		return "", fmt.Errorf("read GET %s response: %w", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return string(body), nil
}
