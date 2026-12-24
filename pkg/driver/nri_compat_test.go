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

package driver

import (
	"context"
	"testing"

	"github.com/containerd/nri/pkg/api"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
)

// containerd 2.0, the oldest we support, has NRI v0.8 and sends RemoveContainer as a StateChange.
func TestNRICompatRemoveContainer(t *testing.T) {
	testcases := []struct {
		name   string
		remove func(context.Context, api.PluginService, *api.PodSandbox, *api.Container) error
	}{
		{
			name: "StateChange, NRI before v0.12",
			remove: func(ctx context.Context, plugin api.PluginService, pod *api.PodSandbox, ctr *api.Container) error {
				_, err := plugin.StateChange(ctx, &api.StateChangeEvent{Event: api.Event_REMOVE_CONTAINER, Pod: pod, Container: ctr})
				return err
			},
		},
		{
			name: "RemoveContainer RPC, NRI v0.12 and later",
			remove: func(ctx context.Context, plugin api.PluginService, pod *api.PodSandbox, ctr *api.Container) error {
				_, err := plugin.RemoveContainer(ctx, &api.RemoveContainerRequest{Pod: pod, Container: ctr})
				return err
			},
		},
	}
	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newMetricsTestDriver(t)
			_, plugin := startNRIPlugin(t, d)

			pod := &api.PodSandbox{Id: "sandbox", Uid: "pod"}
			container := &api.Container{Id: "container", Name: "app", PodSandboxId: pod.Id}
			_, _, err := d.CreateContainer(t.Context(), pod, container)
			require.NoError(t, err)
			require.NotNil(t, d.podState.GetContainerState(types.UID(pod.Uid), container.Name))

			require.NoError(t, tc.remove(t.Context(), plugin, pod, container))
			require.Nil(t, d.podState.GetContainerState(types.UID(pod.Uid), container.Name))
		})
	}
}
