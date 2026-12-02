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
// - pkg/kubelet/util/store.

package checkpoint

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

const (
	nameMaxLength = 250

	nameCharFmt      string = "[A-Za-z0-9]"
	nameExtCharFmt   string = "[-A-Za-z0-9_.]"
	qualifiedNameFmt string = "(" + nameCharFmt + nameExtCharFmt + "*)?" + nameCharFmt

	tmpPrefix = "."
)

var (
	// Name must consist of alphanumeric characters, '-', '_' or '.', and must start
	// and end with an alphanumeric character.
	nameRegex = regexp.MustCompile("^" + qualifiedNameFmt + "$")

	// errNameNotFound is returned when the named file does not exist.
	errNameNotFound = fmt.Errorf("name is not found")
)

// fileStore stores checkpoint data in files.
type fileStore struct {
	directoryPath string
}

func newFileStore(path string) (*fileStore, error) {
	if err := os.MkdirAll(path, 0755); err != nil {
		return nil, err
	}
	return &fileStore{directoryPath: path}, nil
}

// Write writes data to the named file.
func (store *fileStore) Write(name string, data []byte) error {
	if err := validateName(name); err != nil {
		return err
	}
	if err := os.MkdirAll(store.directoryPath, 0755); err != nil {
		return err
	}
	return writeFile(store.getPathByName(name), data)
}

// Read reads data from the named file.
func (store *fileStore) Read(name string) ([]byte, error) {
	if err := validateName(name); err != nil {
		return nil, err
	}

	data, err := os.ReadFile(store.getPathByName(name))
	if os.IsNotExist(err) {
		return data, errNameNotFound
	}
	return data, err
}

// getPathByName returns the full path of the file for the name.
func (store *fileStore) getPathByName(name string) string {
	return filepath.Join(store.directoryPath, name)
}

// validateName returns an error if the given name does not meet the requirement
// of the name format and length.
func validateName(name string) error {
	if len(name) <= nameMaxLength && nameRegex.MatchString(name) {
		return nil
	}
	return fmt.Errorf("invalid name: %q", name)
}

// writeFile writes data to path in a single transaction.
func writeFile(path string, data []byte) (retErr error) {
	tmpFile, err := os.CreateTemp(filepath.Dir(path), tmpPrefix)
	if err != nil {
		return err
	}

	tmpPath := tmpFile.Name()
	shouldClose := true

	defer func() {
		if shouldClose {
			if err := tmpFile.Close(); err != nil {
				if retErr == nil {
					retErr = fmt.Errorf("close error: %w", err)
				} else {
					retErr = fmt.Errorf("failed to close temp file after error %w; close error: %w", retErr, err)
				}
			}
		}

		if retErr != nil && tmpPath != "" {
			if err := removePath(tmpPath); err != nil {
				retErr = fmt.Errorf("failed to remove the temporary file (%q) after error %w; remove error: %w", tmpPath, retErr, err)
			}
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		return err
	}

	err = tmpFile.Close()
	shouldClose = false
	if err != nil {
		return err
	}

	return os.Rename(tmpPath, path)
}

func removePath(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
