//go:build !windows

/*
Copyright 2026 Google LLC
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

package verify

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/google/googet/v3/goolib"
)

// TestExtractVerifiedCommandStagingDirRollbackOnUmask checks that newly created
// staging directories are rolled back when MkdirAll fails partway through or
// os.CreateTemp fails on a read-only directory.
func TestExtractVerifiedCommandStagingDirRollbackOnUmask(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs non-root Unix permission enforcement")
	}
	gooPath := filepath.Join(t.TempDir(), "foo.noarch.1.0.0@1.goo")
	writeTrailingVerifyGoo(t, gooPath, goolib.CompressionGzip)
	sum := strings.Repeat("a", 64)

	for _, tc := range []struct {
		name       string
		verifyPath string
	}{
		{name: "create_temp_fails", verifyPath: "verify.sh"},
		{name: "partial_mkdirall_fails", verifyPath: "scripts/verify.sh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pointTempDirToMissing(t)
			dir := filepath.Join(t.TempDir(), "extract")
			t.Cleanup(func() { os.Chmod(dir, 0755) })
			// Mask out write bits so MkdirAll creates dir as 0555 and creating
			// either a child directory or the staging file inside it fails.
			oldMask := syscall.Umask(0222)
			t.Cleanup(func() { syscall.Umask(oldMask) })

			ps := newTestPackageState(gooPath, "", sum, tc.verifyPath)
			err := extractVerifiedCommand(ps, dir)
			if !errors.Is(err, os.ErrPermission) {
				t.Fatalf("extractVerifiedCommand(%s) = %v, want %v", tc.verifyPath, err, os.ErrPermission)
			}
			if _, statErr := os.Lstat(dir); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("Lstat(%q) = %v, want NotExist after rollback", dir, statErr)
			}
		})
	}
}
