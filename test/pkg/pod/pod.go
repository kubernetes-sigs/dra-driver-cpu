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

package pod

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

const (
	PollInterval = time.Second
	PollTimeout  = time.Minute * 2
)

func CreateSync(ctx context.Context, cs kubernetes.Interface, pod *v1.Pod) (*v1.Pod, error) {
	createdPod, err := cs.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("error creating pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	if err = WaitToBeRunning(ctx, cs, createdPod.Namespace, createdPod.Name); err != nil {
		return nil, err
	}

	// Get the newest pod after it becomes running and ready, some status may change after pod created, such as pod ip.
	return cs.CoreV1().Pods(createdPod.Namespace).Get(ctx, createdPod.Name, metav1.GetOptions{})
}

func DeleteSync(ctx context.Context, cs kubernetes.Interface, pod *v1.Pod) error {
	err := cs.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil // Already deleted
		}
		return fmt.Errorf("error deleting pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	return WaitToBeDeleted(ctx, cs, pod.Namespace, pod.Name)
}

func RunToCompletion(ctx context.Context, cs kubernetes.Interface, pod *v1.Pod) (*v1.Pod, error) {
	createdPod, err := cs.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("error creating pod %s/%s: %w", createdPod.Namespace, createdPod.Name, err)
	}
	_, err = WaitForPhase(ctx, cs, createdPod.Namespace, createdPod.Name, v1.PodSucceeded)
	if err != nil {
		return nil, err
	}
	// Get the newest pod after it becomes running and ready, some status may change after pod created, such as pod ip.
	return cs.CoreV1().Pods(createdPod.Namespace).Get(ctx, createdPod.Name, metav1.GetOptions{})
}

func WaitToBeRunning(ctx context.Context, cs kubernetes.Interface, podNamespace, podName string) error {
	var podPhase v1.PodPhase
	var notRunning []string
	err := wait.PollUntilContextTimeout(ctx, PollInterval, PollTimeout, true, func(ctx2 context.Context) (bool, error) {
		pod, err := cs.CoreV1().Pods(podNamespace).Get(ctx2, podName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}

		podPhase = pod.Status.Phase
		if podPhase != v1.PodRunning {
			notRunning = nil
			return false, nil
		}
		notRunning = nonRunningContainers(pod)
		return len(notRunning) == 0, nil
	})
	if err != nil {
		if len(notRunning) > 0 {
			return fmt.Errorf("pod=%s/%s is not Running; phase=%q; containers not running=%v; %w", podNamespace, podName, podPhase, notRunning, err)
		}
		return fmt.Errorf("pod=%s/%s is not Running; phase=%q; %w", podNamespace, podName, podPhase, err)
	}
	return nil
}

func nonRunningContainers(pod *v1.Pod) []string {
	running := make(map[string]bool, len(pod.Status.ContainerStatuses))
	for _, status := range pod.Status.ContainerStatuses {
		if status.State.Running != nil {
			running[status.Name] = true
		}
	}
	var notRunning []string
	for _, cnt := range pod.Spec.Containers {
		if !running[cnt.Name] {
			notRunning = append(notRunning, cnt.Name)
		}
	}
	return notRunning
}

func WaitToBeDeleted(ctx context.Context, cs kubernetes.Interface, podNamespace, podName string) error {
	immediate := true
	err := wait.PollUntilContextTimeout(ctx, PollInterval, PollTimeout, immediate, func(ctx2 context.Context) (done bool, err error) {
		_, err = cs.CoreV1().Pods(podNamespace).Get(ctx2, podName, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("pod=%s/%s was not deleted: %w", podNamespace, podName, err)
	}
	return nil
}

func WaitForPhase(ctx context.Context, cs kubernetes.Interface, podNamespace, podName string, desiredPhase v1.PodPhase) (v1.PodPhase, error) {
	immediate := true
	var podPhase v1.PodPhase
	err := wait.PollUntilContextTimeout(ctx, PollInterval, PollTimeout, immediate, func(ctx2 context.Context) (done bool, err error) {
		pod, err := cs.CoreV1().Pods(podNamespace).Get(ctx2, podName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}

		podPhase = pod.Status.Phase
		if podPhase == desiredPhase {
			return true, nil
		}
		return false, nil
	})
	return podPhase, err
}

// GetLogs gets the logs for the default (aka the first) container of a pod.
// If you need full control over the container to grab logs from, use GetLogsForContainer
func GetLogs(ctx context.Context, cs kubernetes.Interface, pod *v1.Pod) (string, error) {
	return GetLogsForContainer(ctx, cs, pod.Namespace, pod.Name, pod.Spec.Containers[0].Name)
}

func GetLogsForContainer(ctx context.Context, cs kubernetes.Interface, podNamespace, podName, containerName string) (string, error) {
	previous := false
	request := cs.CoreV1().RESTClient().Get().Resource("pods").Namespace(podNamespace).Name(podName).SubResource("log").Param("container", containerName).Param("previous", strconv.FormatBool(previous))
	logs, err := request.Do(ctx).Raw()
	if err != nil {
		return "", err
	}
	if strings.Contains(string(logs), "Internal Error") {
		return "", fmt.Errorf("fetched log contains \"Internal Error\": %q", string(logs))
	}
	return string(logs), err
}

func Exec(ctx context.Context, config *rest.Config, cs kubernetes.Interface, pod *v1.Pod, command ...string) (string, string, error) {
	return ExecForContainer(ctx, config, cs, pod.Namespace, pod.Name, pod.Spec.Containers[0].Name, command...)
}

func ExecForContainer(ctx context.Context, config *rest.Config, cs kubernetes.Interface, podNamespace, podName, containerName string, command ...string) (string, string, error) {
	request := cs.CoreV1().RESTClient().Post().
		Resource("pods").
		Namespace(podNamespace).
		Name(podName).
		SubResource("exec").
		VersionedParams(&v1.PodExecOptions{
			Container: containerName,
			Command:   command,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)

	executor, err := remotecommand.NewSPDYExecutor(config, http.MethodPost, request.URL())
	if err != nil {
		return "", "", err
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	})
	return stdout.String(), stderr.String(), err
}

func PinToNode(pod *v1.Pod, nodeName string) *v1.Pod {
	pod.Spec.NodeSelector = map[string]string{
		"kubernetes.io/hostname": nodeName,
	}
	return pod
}

func Identify(pod *v1.Pod) string {
	return pod.Namespace + "/" + pod.Name + "@" + pod.Spec.NodeName
}

// DRACPUDriverDaemonSetName is the name of the driver DaemonSet the test
// helpers look up in the configured namespace.
const DRACPUDriverDaemonSetName = "dracpu"

func GetDRACPUPod(ctx context.Context, cs kubernetes.Interface, nodeName, dracpuNamespace string) (*v1.Pod, error) {
	if dracpuNamespace == "" {
		dracpuNamespace = "kube-system"
	}

	daemonSet, err := cs.AppsV1().DaemonSets(dracpuNamespace).Get(ctx, DRACPUDriverDaemonSetName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("cannot get dracpu daemonset: %w", err)
	}

	labelSelector := metav1.FormatLabelSelector(daemonSet.Spec.Selector)
	pods, err := cs.CoreV1().Pods(daemonSet.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labelSelector,
		FieldSelector: "spec.nodeName=" + nodeName,
	})
	if err != nil {
		return nil, fmt.Errorf("cannot get dracpu pods: %w", err)
	}
	if len(pods.Items) != 1 {
		return nil, fmt.Errorf("found unexpected amount of dracpu pods: %d", len(pods.Items))
	}
	return &pods.Items[0], nil
}
