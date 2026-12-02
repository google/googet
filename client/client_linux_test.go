/*
Copyright 2026 Google Inc. All Rights Reserved.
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

package client

import (
	"os"
	"path/filepath"
	"testing"
)

// assertNoOpenHandle fails the test if this process still holds a file
// descriptor for name, as listed in /proc/self/fd.
func assertNoOpenHandle(t *testing.T, name string) {
	t.Helper()
	want, err := filepath.EvalSymlinks(name)
	if err != nil {
		t.Fatalf("resolving %q: %v", name, err)
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("listing open file descriptors: %v", err)
	}
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
		if err != nil {
			// The descriptor used to read the directory is gone by now.
			continue
		}
		if target == want {
			t.Errorf("file descriptor %s is still open on %q", fd.Name(), name)
		}
	}
}
