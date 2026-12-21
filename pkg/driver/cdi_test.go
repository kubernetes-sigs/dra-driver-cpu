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
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	cdiSpec "tags.cncf.io/container-device-interface/specs-go"
)

// getSpecFromCache is a test helper to verify WriteSpec succeeded.
// It forces a cache refresh and searches for the specific dynamically generated filename.
func getSpecFromCache(mgr *CdiManager, targetSpecName string) *cdiSpec.Spec {
	_ = mgr.cache.Refresh()
	specs := mgr.cache.GetVendorSpecs(testDriverName)
	for _, spec := range specs {
		if spec.GetClass() == cdiClass && filepath.Base(spec.GetPath()) == targetSpecName {
			return spec.Spec
		}
	}
	return nil
}

func TestAddDevice(t *testing.T) {
	testcases := []struct {
		name            string
		specKey         string
		deviceEnvs      map[string]string
		expectedVersion string
		expectedDevs    []cdiSpec.Device
		simulateErr     bool
		expectedError   string
	}{
		{
			name:    "successfully writes a single-device spec to disk",
			specKey: "claim-cpu-add-success",
			deviceEnvs: map[string]string{
				"claim-cpu-add-success": "CPU=2,3",
			},
			expectedVersion: "0.3.0",
			expectedDevs: []cdiSpec.Device{
				{
					Name: "claim-cpu-add-success",
					ContainerEdits: cdiSpec.ContainerEdits{
						Env: []string{"CPU=2,3"},
					},
				},
			},
		},
		{
			name:    "successfully writes multiple devices in sorted order into one spec file",
			specKey: "claim-cpu-multi",
			deviceEnvs: map[string]string{
				"claim-cpu-multi_req-b": "DRA_CPUSET_multi_req-b=2-3",
				"claim-cpu-multi_req-a": "DRA_CPUSET_multi_req-a=0-1",
			},
			expectedVersion: "0.3.0",
			expectedDevs: []cdiSpec.Device{
				{
					Name: "claim-cpu-multi_req-a",
					ContainerEdits: cdiSpec.ContainerEdits{
						Env: []string{"DRA_CPUSET_multi_req-a=0-1"},
					},
				},
				{
					Name: "claim-cpu-multi_req-b",
					ContainerEdits: cdiSpec.ContainerEdits{
						Env: []string{"DRA_CPUSET_multi_req-b=2-3"},
					},
				},
			},
		},
		{
			name:    "computes minimum required spec version for digit-prefixed device name",
			specKey: "0-claim-cpu",
			deviceEnvs: map[string]string{
				"0-claim-cpu": "CPU=2,3",
			},
			expectedVersion: "0.5.0",
			expectedDevs: []cdiSpec.Device{
				{
					Name: "0-claim-cpu",
					ContainerEdits: cdiSpec.ContainerEdits{
						Env: []string{"CPU=2,3"},
					},
				},
			},
		},
		{
			name:    "fails to write spec to disk",
			specKey: "claim-cpu-add-error",
			deviceEnvs: map[string]string{
				"claim-cpu-add-error": "CPU=2,3",
			},
			simulateErr:   true,
			expectedError: "failed to write CDI spec",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			logger := testr.New(t)
			tempCDIDir := t.TempDir()

			if tc.simulateErr {
				tempFile := filepath.Join(tempCDIDir, "invalid-dir-file")
				err := os.WriteFile(tempFile, []byte(""), 0600)
				require.NoError(t, err)
				tempCDIDir = tempFile
			}

			mgr, err := NewCdiManager(logger, testDriverName, tempCDIDir)
			require.NoError(t, err)

			expectedSpecName := mgr.getSpecName(tc.specKey)
			expectedFilePath := filepath.Join(tempCDIDir, expectedSpecName)

			err = mgr.AddDevice(logger, tc.specKey, tc.deviceEnvs)

			if tc.expectedError != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.expectedError)
				return
			}

			require.NoError(t, err)

			_, err = os.Stat(expectedFilePath)
			require.NoError(t, err, "expected CDI spec file to be created on disk")

			expectedSpec := &cdiSpec.Spec{
				Version: tc.expectedVersion,
				Kind:    testDriverName + "/" + cdiClass,
				Devices: tc.expectedDevs,
			}

			got := getSpecFromCache(mgr, expectedSpecName)
			if diff := cmp.Diff(expectedSpec, got); diff != "" {
				t.Errorf("unexpected spec diff: %v", diff)
			}
		})
	}
}

func TestRemoveDevice(t *testing.T) {
	testcases := []struct {
		name          string
		specKey       string
		deviceEnvs    map[string]string
		simulateErr   bool
		expectedError string
	}{
		{
			name:    "successfully removes an existing multi-device spec from disk",
			specKey: "claim-cpu-remove-success",
			deviceEnvs: map[string]string{
				"claim-cpu-remove-success_req-a": "CPU=4",
				"claim-cpu-remove-success_req-b": "CPU=5",
			},
		},
		{
			name:    "fails to remove spec when directory is actually a file",
			specKey: "claim-cpu-remove-error",
			deviceEnvs: map[string]string{
				"claim-cpu-remove-error": "CPU=4,5",
			},
			simulateErr:   true,
			expectedError: "failed to remove CDI spec",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			logger := testr.New(t)
			tempCDIDir := t.TempDir()

			if tc.simulateErr {
				tempFile := filepath.Join(tempCDIDir, "invalid-dir-file")
				err := os.WriteFile(tempFile, []byte(""), 0600)
				require.NoError(t, err)
				tempCDIDir = tempFile
			}

			mgr, err := NewCdiManager(logger, testDriverName, tempCDIDir)
			require.NoError(t, err)

			expectedSpecName := mgr.getSpecName(tc.specKey)
			expectedFilePath := filepath.Join(tempCDIDir, expectedSpecName)

			if !tc.simulateErr {
				err = mgr.AddDevice(logger, tc.specKey, tc.deviceEnvs)
				require.NoError(t, err)
			}

			err = mgr.RemoveDevice(logger, tc.specKey)

			if tc.expectedError != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.expectedError)
				return
			}

			require.NoError(t, err)

			_, err = os.Stat(expectedFilePath)
			require.Error(t, err, "expected an error when stating a deleted file")
			require.True(t, os.IsNotExist(err), "expected file to not exist on disk, but got: %v", err)

			gotAfterRemove := getSpecFromCache(mgr, expectedSpecName)
			require.Nil(t, gotAfterRemove, "expected spec to be nil in cache after removal")
		})
	}
}

func TestAddDeviceOverwrite(t *testing.T) {
	logger := testr.New(t)
	tempCDIDir := t.TempDir()

	mgr, err := NewCdiManager(logger, testDriverName, tempCDIDir)
	require.NoError(t, err)

	specKey := "claim-cpu-overwrite"
	expectedSpecName := mgr.getSpecName(specKey)

	assertFileCount := func(expected int) {
		files, err := os.ReadDir(tempCDIDir)
		require.NoError(t, err)
		require.Len(t, files, expected)
	}

	err = mgr.AddDevice(logger, specKey, map[string]string{specKey: "CPU=0,1"})
	require.NoError(t, err)
	assertFileCount(1)

	// Verify the cache has the initial spec
	spec1 := getSpecFromCache(mgr, expectedSpecName)
	require.NotNil(t, spec1)
	require.Equal(t, []string{"CPU=0,1"}, spec1.Devices[0].ContainerEdits.Env)

	// Call AddDevice again with the same specKey and same data
	err = mgr.AddDevice(logger, specKey, map[string]string{specKey: "CPU=0,1"})
	require.NoError(t, err)
	// Verify that we do not create a new file
	assertFileCount(1)
}

func TestGetDeviceEnv(t *testing.T) {
	logger := testr.New(t)
	tempCDIDir := t.TempDir()

	mgr, err := NewCdiManager(logger, testDriverName, tempCDIDir)
	require.NoError(t, err)

	specKey := "claim-cpu-get-env"
	err = mgr.AddDevice(logger, specKey, map[string]string{
		specKey + "_req-b": "DRA_CPUSET_claim-cpu-get-env_req-b=2-3",
		specKey + "_req-a": "DRA_CPUSET_claim-cpu-get-env_req-a=0-1",
	})
	require.NoError(t, err)
	err = mgr.Refresh()
	require.NoError(t, err)

	envs, err := mgr.GetDeviceEnv(specKey)
	require.NoError(t, err)
	require.Equal(t, []string{
		"DRA_CPUSET_claim-cpu-get-env_req-a=0-1",
		"DRA_CPUSET_claim-cpu-get-env_req-b=2-3",
	}, envs)
}

func TestRefreshKeepsValidDevicesWhenAnotherSpecIsInvalid(t *testing.T) {
	logger := testr.New(t)
	tempCDIDir := t.TempDir()

	mgr, err := NewCdiManager(logger, testDriverName, tempCDIDir)
	require.NoError(t, err)

	deviceName := "claim-cpu-valid"
	expectedEnv := "DRA_CPUSET_claim-cpu-valid=0,1"
	err = mgr.AddDevice(logger, deviceName, map[string]string{deviceName: expectedEnv})
	require.NoError(t, err)

	err = os.WriteFile(filepath.Join(tempCDIDir, "unrelated-invalid.json"), []byte("{"), 0600)
	require.NoError(t, err)
	require.Error(t, mgr.Refresh())

	envs, err := mgr.GetDeviceEnv(deviceName)
	require.NoError(t, err)
	require.Equal(t, []string{expectedEnv}, envs)
}

func TestGetDeviceEnvMissingDevice(t *testing.T) {
	logger := testr.New(t)
	tempCDIDir := t.TempDir()

	mgr, err := NewCdiManager(logger, testDriverName, tempCDIDir)
	require.NoError(t, err)

	_, err = mgr.GetDeviceEnv("missing-device")
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to find CDI spec")
}

func TestCheckLegacyNamedCDI(t *testing.T) {
	testcases := []struct {
		name     string
		files    []string
		expected []string
	}{
		{
			name: "no spec",
		},
		{
			name:     "spec written by 0.3.x",
			files:    []string{"dra.k8s.io-cpu_claim-abc.json"},
			expected: []string{"dra.k8s.io-cpu_claim-abc.json"},
		},
		{
			name:     "two specs written by 0.3.x",
			files:    []string{"dra.k8s.io-cpu_claim-abc.json", "dra.k8s.io-cpu_claim-def.json"},
			expected: []string{"dra.k8s.io-cpu_claim-abc.json", "dra.k8s.io-cpu_claim-def.json"},
		},
		{
			name:  "spec of another class under the old vendor",
			files: []string{"dra.k8s.io-memory_claim-abc.json"},
		},
		{
			name:  "spec written by this driver",
			files: []string{"cpu.kubernetes.io-cpu_claim-abc.json"},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			cdiDir := t.TempDir()
			for _, file := range tc.files {
				require.NoError(t, os.WriteFile(filepath.Join(cdiDir, file), nil, 0600))
			}

			err := checkLegacyNamedCDI(cdiDir)
			if len(tc.expected) == 0 {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errOldCDISpecs)
			for _, file := range tc.expected {
				require.ErrorContains(t, err, file)
			}
		})
	}
}

func TestCheckLegacyNamedCDIWithoutDirectory(t *testing.T) {
	require.NoError(t, checkLegacyNamedCDI(filepath.Join(t.TempDir(), "cdi")))
}

// The check must not pass when it cannot tell whether old specs remain.
func TestCheckLegacyNamedCDIWithUnreadableDirectory(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "cdi")
	require.NoError(t, os.WriteFile(notADir, nil, 0600))

	err := checkLegacyNamedCDI(notADir)

	require.Error(t, err)
	require.NotErrorIs(t, err, errOldCDISpecs)
}
