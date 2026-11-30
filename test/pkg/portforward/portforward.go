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

	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	clientportforward "k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
)

const timeout = 10 * time.Second

// WithHTTP runs body with the local URL of a ready tunnel and closes it before returning.
func WithHTTP(ctx context.Context, kubeClient kubernetes.Interface, config *rest.Config, pod *v1.Pod, remotePort int, output io.Writer, body func(baseURL string)) (resultErr error) {
	target := pod.Namespace + "/" + pod.Name
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("open port-forward to %s: %w", target, err)
	}
	transport, upgrader, err := spdy.RoundTripperFor(config)
	if err != nil {
		return fmt.Errorf("configure port-forward transport to %s: %w", target, err)
	}
	url := kubeClient.CoreV1().RESTClient().Post().Namespace(pod.Namespace).
		Resource("pods").Name(pod.Name).SubResource("portforward").URL()
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport, Timeout: timeout}, http.MethodPost, url)

	forwardCtx, stopForward := context.WithCancel(ctx)
	ready := make(chan struct{})
	forward, err := clientportforward.NewOnAddressesWithContext(forwardCtx, dialer,
		[]string{"127.0.0.1"}, []string{fmt.Sprintf("0:%d", remotePort)}, ready, output, output)
	if err != nil {
		stopForward()
		return fmt.Errorf("configure port-forward to %s: %w", target, err)
	}

	done := make(chan struct{})
	var forwardErr error
	go func() {
		defer close(done)
		forwardErr = forward.ForwardPorts()
	}()
	defer func() {
		stopForward()
		<-done
		if forwardErr != nil && !errors.Is(resultErr, forwardErr) {
			resultErr = errors.Join(resultErr, fmt.Errorf("port-forward to %s: %w", target, forwardErr))
		}
	}()

	select {
	case <-done:
		if forwardErr != nil {
			return fmt.Errorf("open port-forward to %s: %w", target, forwardErr)
		}
		return fmt.Errorf("port-forward to %s exited before use", target)
	case <-ctx.Done():
		return fmt.Errorf("open port-forward to %s: %w", target, ctx.Err())
	case <-ready:
	}

	ports, err := forward.GetPorts()
	if err != nil {
		return fmt.Errorf("get forwarded port to %s: %w", target, err)
	}
	body(fmt.Sprintf("http://127.0.0.1:%d", ports[0].Local))
	return nil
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
