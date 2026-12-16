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

package oswrap

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestNormPath(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	for _, tc := range []struct {
		path, want string
	}{
		{`C:\foo\bar`, `\\?\C:\foo\bar`},
		{`C:\foo\..\bar\.\baz`, `\\?\C:\bar\baz`},
		{`C:/foo/bar`, `\\?\C:\foo\bar`},
		{`rel\file`, `\\?\` + filepath.Join(cwd, `rel\file`)},
		{`\\server\share\x`, `\\?\UNC\server\share\x`},
		{`//server/share/x`, `\\?\UNC\server\share\x`},
		{`\\server\share\a\..\x`, `\\?\UNC\server\share\x`},
		{`\\?\C:\foo\..\bar`, `\\?\C:\foo\..\bar`},
		{`\\?\UNC\server\share\x`, `\\?\UNC\server\share\x`},
		{`\\.\pipe\name`, `\\.\pipe\name`},
		{`//?/C:/foo`, `\\?\C:\foo`},
		{`//./pipe/x`, `\\.\pipe\x`},
	} {
		got, err := normPath(tc.path)
		if err != nil {
			t.Errorf("normPath(%q): %v", tc.path, err)
			continue
		}
		if got != tc.want {
			t.Errorf("normPath(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

// TestRemoveNormPathError checks that Remove and RemoveAll return the normPath
// error instead of nil when the path can't be normalized.
func TestRemoveNormPathError(t *testing.T) {
	t.Chdir(t.TempDir())
	// A NUL makes filepath.Abs fail. The path must not start with \\?\ or
	// \\.\, because normPath returns such paths without calling Abs.
	const name = "rel\x00path"
	// The file named by the part before the NUL must survive.
	if err := os.WriteFile("rel", nil, 0644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		desc   string
		remove func(string) error
	}{
		{"Remove", Remove},
		{"RemoveAll", RemoveAll},
	} {
		if err := tc.remove(name); !errors.Is(err, syscall.EINVAL) {
			t.Errorf("%s(%q) = %v, want %v", tc.desc, name, err, syscall.EINVAL)
		}
		if _, err := os.Stat("rel"); err != nil {
			t.Errorf("%s(%q) removed %q: %v", tc.desc, name, "rel", err)
		}
	}
}

// TestRemoveEmptyPathProtected checks that Remove and RemoveAll reject an empty
// path with the protected-path error before normalizing it.
func TestRemoveEmptyPathProtected(t *testing.T) {
	for _, tc := range []struct {
		desc   string
		remove func(string) error
	}{
		{"Remove", Remove},
		{"RemoveAll", RemoveAll},
	} {
		if err := tc.remove(""); err == nil || !strings.Contains(err.Error(), "appears to be protected") {
			t.Errorf("%s(%q) = %v, want the protected-path error", tc.desc, "", err)
		}
	}
}

// writeTemp writes content to a new file in a temporary directory and returns
// its path.
func writeTemp(t *testing.T, content string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(name, []byte(content), 0644); err != nil {
		t.Fatalf("writing %q: %v", name, err)
	}
	return name
}

func TestOpenSharedAllowsRenameAndRemove(t *testing.T) {
	name := writeTemp(t, "content")
	f, err := OpenShared(name)
	if err != nil {
		t.Fatalf("OpenShared(%q): %v", name, err)
	}
	defer f.Close()

	renamed := name + ".new"
	if err := os.Rename(name, renamed); err != nil {
		t.Fatalf("os.Rename while the file is open with OpenShared: %v", err)
	}
	// The open handle keeps reading the renamed file.
	if b, err := io.ReadAll(f); err != nil || string(b) != "content" {
		t.Errorf("reading after the rename = %q, %v; want %q, nil", b, err, "content")
	}
	if err := os.Remove(renamed); err != nil {
		t.Errorf("os.Remove while the file is open with OpenShared: %v", err)
	}
}

func TestOsOpenBlocksRename(t *testing.T) {
	// The contrast with os.Open shows that the sharing in OpenShared is what
	// lets the rename through. This documents why OpenShared exists rather
	// than testing googet code, so it skips if a Go release makes os.Open
	// share delete access.
	name := writeTemp(t, "content")
	f, err := os.Open(name)
	if err != nil {
		t.Fatalf("os.Open(%q): %v", name, err)
	}
	defer f.Close()
	err = os.Rename(name, name+".new")
	if err == nil {
		t.Skip("os.Open shares delete access in this Go release, so OpenShared is no longer needed for it")
	}
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Errorf("os.Rename while the file is open with os.Open = %v, want a sharing violation", err)
	}
}

func TestOpenSharedDirectory(t *testing.T) {
	dir := t.TempDir()
	f, err := OpenShared(dir)
	if err == nil {
		f.Close()
		t.Fatalf("OpenShared(directory) = nil error, want an error")
	}
}

func TestOpenSharedLongPath(t *testing.T) {
	// Longer than MAX_PATH (260), which CreateFile only accepts with the
	// \\?\ prefix that normPath adds.
	dir := filepath.Join(t.TempDir(), strings.Repeat("d", 100), strings.Repeat("e", 100), strings.Repeat("f", 100))
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("creating %q: %v", dir, err)
	}
	name := filepath.Join(dir, "file")
	if err := os.WriteFile(name, []byte("long"), 0644); err != nil {
		t.Fatalf("writing %q: %v", name, err)
	}
	b, err := ReadFileShared(name)
	if err != nil || string(b) != "long" {
		t.Errorf("ReadFileShared(%d-character path) = %q, %v; want %q, nil", len(name), b, err, "long")
	}
}

// TestWriteFileAtomicWhileOpenShared checks that WriteFileAtomic replaces a
// file that a reader holds open through OpenShared and closes shortly after.
// Under legacy rename semantics the first renames fail with a sharing error,
// and WriteFileAtomic must retry until the reader's handle is closed.
//
// This is an integration smoke test. It can only fail without the retry where
// Windows uses legacy rename semantics; under POSIX rename semantics the first
// rename succeeds while the reader's handle is open. TestRetryWhile covers the
// retry loop deterministically.
func TestWriteFileAtomicWhileOpenShared(t *testing.T) {
	name := writeTemp(t, "old")
	f, err := OpenShared(name)
	if err != nil {
		t.Fatalf("OpenShared: %v", err)
	}
	closed := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		closed <- f.Close()
	}()
	err = WriteFileAtomic(name, []byte("new"), 0644)
	if cerr := <-closed; cerr != nil {
		t.Errorf("closing the reader's handle: %v", cerr)
	}
	if err != nil {
		t.Fatalf("WriteFileAtomic while a reader holds the file open: %v", err)
	}
	if b, err := os.ReadFile(name); err != nil || string(b) != "new" {
		t.Errorf("after WriteFileAtomic, %q holds %q (error %v), want %q", name, b, err, "new")
	}
}

// TestWriteFileAtomicPersistentTargetNoRetry checks that WriteFileAtomic
// fails at once, without the sharing-error retries, when the target is a
// directory or a read-only file.
func TestWriteFileAtomicPersistentTargetNoRetry(t *testing.T) {
	dir := t.TempDir()
	subdir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subdir, 0755); err != nil {
		t.Fatal(err)
	}
	readOnly := filepath.Join(dir, "read-only")
	if err := os.WriteFile(readOnly, []byte("old"), 0444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(readOnly, 0644) })
	origSleep := retrySleep
	t.Cleanup(func() { retrySleep = origSleep })
	for _, name := range []string{subdir, readOnly} {
		var sleeps int
		retrySleep = func(time.Duration) { sleeps++ }
		err := WriteFileAtomic(name, []byte("new"), 0644)
		if err == nil {
			t.Errorf("WriteFileAtomic(%q) succeeded, want an error", name)
			continue
		}
		if sleeps != 0 {
			t.Errorf("WriteFileAtomic(%q) retried %d times before failing with %v, want 0", name, sleeps, err)
		}
	}
}

func TestIsTransientShareErrorWindows(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{windows.ERROR_ACCESS_DENIED, true},
		{windows.ERROR_SHARING_VIOLATION, true},
		{windows.ERROR_DELETE_PENDING, true},
		{&os.PathError{Op: "open", Path: "x", Err: windows.ERROR_SHARING_VIOLATION}, true},
		{&os.PathError{Op: "open", Path: "x", Err: windows.ERROR_ACCESS_DENIED}, true},
		{&os.PathError{Op: "open", Path: "x", Err: windows.ERROR_FILE_NOT_FOUND}, false},
		{windows.ERROR_PATH_NOT_FOUND, false},
		{errors.New("other"), false},
		{nil, false},
	} {
		if got := IsTransientShareError(tc.err); got != tc.want {
			t.Errorf("IsTransientShareError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
