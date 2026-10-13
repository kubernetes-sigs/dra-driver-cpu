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

package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// The kubelet API does not expose faults like "restart the kubelet" or "reboot
// the node", so tests inject them by acting on the container which backs the
// node. This only supports the kind setup: a docker-compatible container runtime
// CLI on the test host, and a node image which runs systemd. NewFaultInjector
// checks both assumptions and lets the caller skip the specs otherwise.

// runtimeEnvVar names the environment variable which overrides the container
// runtime CLI used for fault injection. The CLI must be docker-compatible.
const runtimeEnvVar = "DRACPU_E2E_NODE_RUNTIME"

const defaultRuntime = "docker"

// FaultInjector injects node-level faults, such as a kubelet restart or a node
// reboot, by driving the container runtime on the test host.
type FaultInjector struct {
	runtime  string
	nodeName string
}

// NewFaultInjector returns a FaultInjector for the node with the given name.
// It fails if the container runtime CLI is not available, or if no container
// named after the node exists. Callers use that failure to detect that node
// fault injection is not supported by the current cluster.
func NewFaultInjector(ctx context.Context, nodeName string) (*FaultInjector, error) {
	runtime := os.Getenv(runtimeEnvVar)
	if runtime == "" {
		runtime = defaultRuntime
	}
	runtimePath, err := exec.LookPath(runtime)
	if err != nil {
		return nil, fmt.Errorf("container runtime %q is not available: %w", runtime, err)
	}

	fi := &FaultInjector{runtime: runtimePath, nodeName: nodeName}

	version, err := fi.run(ctx, "--version")
	if err != nil {
		return nil, fmt.Errorf("cannot read the version of container runtime %q: %w", runtimePath, err)
	}
	if !strings.Contains(version, "Docker version") {
		return nil, fmt.Errorf("container runtime %q is not docker-compatible (version output %q); node fault injection only supports docker, set %s to a docker CLI", runtimePath, strings.TrimSpace(version), runtimeEnvVar)
	}

	if _, err := fi.run(ctx, "inspect", "--format", "{{.State.Status}}", nodeName); err != nil {
		return nil, fmt.Errorf("no container found for node %q: %w", nodeName, err)
	}

	if _, err := fi.exec(ctx, "systemctl", "--version"); err != nil {
		return nil, fmt.Errorf("node %q does not run systemd, which the kubelet restart needs: %w", nodeName, err)
	}
	return fi, nil
}

// Restart reboots the node by restarting the container which backs it. It
// returns once the container runtime reports the container as running again.
func (fi *FaultInjector) Restart(ctx context.Context) error {
	if _, err := fi.run(ctx, "restart", fi.nodeName); err != nil {
		return fmt.Errorf("failed to restart node %q: %w", fi.nodeName, err)
	}
	return nil
}

// exec runs a command inside the node and returns its standard output.
func (fi *FaultInjector) exec(ctx context.Context, command ...string) (string, error) {
	args := append([]string{"exec", fi.nodeName}, command...)
	out, err := fi.run(ctx, args...)
	if err != nil {
		return out, fmt.Errorf("failed to run %v on node %q: %w", command, fi.nodeName, err)
	}
	return out, nil
}

// RestartKubelet restarts the kubelet service inside the node.
func (fi *FaultInjector) RestartKubelet(ctx context.Context) error {
	_, err := fi.exec(ctx, "systemctl", "restart", "kubelet")
	return err
}

// KubeletActive reports whether the kubelet service inside the node is active.
// It uses "systemctl show" because "systemctl is-active" reports inactive and
// activating states through the exit code.
func (fi *FaultInjector) KubeletActive(ctx context.Context) (bool, error) {
	out, err := fi.exec(ctx, "systemctl", "show", "--property=ActiveState", "--value", "kubelet")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) == "active", nil
}

// KubeletInvocationID returns the invocation ID of the currently running
// kubelet service. systemd assigns a new ID for every service start, which
// makes it possible for callers to verify that a restart really happened.
func (fi *FaultInjector) KubeletInvocationID(ctx context.Context) (string, error) {
	out, err := fi.exec(ctx, "systemctl", "show", "--property=InvocationID", "--value", "kubelet")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(out)
	if id == "" {
		return "", fmt.Errorf("kubelet invocation ID is empty on node %q", fi.nodeName)
	}
	return id, nil
}

func (fi *FaultInjector) run(ctx context.Context, args ...string) (string, error) {
	out, stderr, exitCode, err := fi.runCommand(ctx, args...)
	if err != nil {
		return out, err
	}
	if exitCode != 0 {
		if stderr != "" {
			return out, fmt.Errorf("command exited with code %d: %s", exitCode, stderr)
		}
		return out, fmt.Errorf("command exited with code %d", exitCode)
	}
	return out, nil
}

// runCommand runs the container runtime CLI and reports its standard output,
// its standard error and its exit code. A non-zero exit code is not an error
// here: callers decide whether the code is expected.
func (fi *FaultInjector) runCommand(ctx context.Context, args ...string) (string, string, int, error) {
	cmd := exec.CommandContext(ctx, fi.runtime, args...) //nolint:gosec // the runtime CLI and its arguments come from the test, not from user input
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return string(out), strings.TrimSpace(string(exitErr.Stderr)), exitErr.ExitCode(), nil
		}
		return string(out), "", -1, err
	}
	return string(out), "", 0, nil
}
