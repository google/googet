//go:build windows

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
	"testing"

	"golang.org/x/sys/windows"
)

// assertNoOpenHandle fails the test if this process still holds a handle to
// name. Opening the file with share mode 0 fails with a sharing violation
// while any other handle is open, even one that shares delete access.
func assertNoOpenHandle(t *testing.T, name string) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatalf("encoding %q: %v", name, err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Errorf("opening %q with share mode 0: %v; a handle to it is still open", name, err)
		return
	}
	windows.CloseHandle(h)
}

// TestIsCacheMissWindows checks that a sharing error from a writer replacing
// or removing the cache file counts as a cache miss.
func TestIsCacheMissWindows(t *testing.T) {
	for _, errno := range []windows.Errno{windows.ERROR_SHARING_VIOLATION, windows.ERROR_DELETE_PENDING} {
		err := &os.PathError{Op: "open", Path: "x.rs", Err: errno}
		if !isCacheMiss(err) {
			t.Errorf("isCacheMiss(%v) = false, want true", err)
		}
	}
}
