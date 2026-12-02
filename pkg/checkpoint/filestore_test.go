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

// taken from k/k @ 975cf3742dec751d579f525c490b281fe927fa5d:
// includes code from
// - pkg/kubelet/util/store/filestore_test.go
// - pkg/kubelet/util/store/store_test.go.
//
// Adapted to use a real temporary directory instead of the k/k filesystem
// abstraction, because the store copied here uses os directly. The upstream
// testStore helper is inlined into TestFileStore because it has one caller.
// TestValidateName is extended with empty, "..", "../escape", and the name
// length boundary cases.
//
// We should not test private data. In this case though, we make an exception
// because we are borrowing code and test from kubernetes. Since we are using
// only internally that code we borrowed from kubernetes (file store) we made
// it private. And we kept the test using the convention Test_privateFunction.

package checkpoint

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_fileStore(t *testing.T) {
	store, err := newFileStore(t.TempDir())
	require.NoError(t, err)

	testCases := []struct {
		name      string
		data      string
		expectErr bool
	}{
		{
			name:      "id1",
			data:      "data1",
			expectErr: false,
		},
		{
			name:      "id2",
			data:      "data2",
			expectErr: false,
		},
		{
			name:      "/id1",
			data:      "data1",
			expectErr: true,
		},
		{
			name:      ".id1",
			data:      "data1",
			expectErr: true,
		},
		{
			name:      "   ",
			data:      "data2",
			expectErr: true,
		},
		{
			name:      "___",
			data:      "data2",
			expectErr: true,
		},
	}

	// Test add data.
	for _, c := range testCases {
		t.Log("test case: ", c)
		_, err := store.Read(c.name)
		assert.Error(t, err)

		err = store.Write(c.name, []byte(c.data))
		if c.expectErr {
			assert.Error(t, err)
			continue
		}

		require.NoError(t, err)
		// Test read data by name.
		data, err := store.Read(c.name)
		require.NoError(t, err)
		assert.Equal(t, c.data, string(data))
	}
}

func Test_validateName(t *testing.T) {
	testcases := []struct {
		name  string
		valid bool
	}{
		{
			name:  "    ",
			valid: false,
		},
		{
			name:  "/foo/bar",
			valid: false,
		},
		{
			name:  ".foo",
			valid: false,
		},
		{
			name:  "a78768279290d33d0b82eaea43cb8346f500057cb5bd250e88c97a5585385d66",
			valid: true,
		},
		{
			name:  "a7.87-6_8",
			valid: true,
		},
		{
			name:  "a7.87-677-",
			valid: false,
		},
		{
			name:  "",
			valid: false,
		},
		{
			name:  "..",
			valid: false,
		},
		{
			name:  "../escape",
			valid: false,
		},
		{
			name:  strings.Repeat("a", nameMaxLength),
			valid: true,
		},
		{
			name:  strings.Repeat("a", nameMaxLength+1),
			valid: false,
		},
	}

	for _, tc := range testcases {
		if tc.valid {
			assert.NoError(t, validateName(tc.name))
		} else {
			assert.Error(t, validateName(tc.name))
		}
	}
}
