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

package system

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/googet/v3/client"
	"github.com/google/googet/v3/goolib"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func TestSpecUninstall(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ps     goolib.PkgSpec
		want   goolib.ExecFile
		wantOK bool
	}{
		{
			name:   "uninstall script",
			ps:     goolib.PkgSpec{Uninstall: goolib.ExecFile{Path: "u.ps1", Args: []string{"x"}, ExitCodes: []int{3}}},
			want:   goolib.ExecFile{Path: "u.ps1", Args: []string{"x"}, ExitCodes: []int{3}},
			wantOK: true,
		},
		{
			name: "msix keeps uninstall args and exit codes",
			ps: goolib.PkgSpec{
				Install:   goolib.ExecFile{Path: "app.msix", Args: []string{"install-arg"}},
				Uninstall: goolib.ExecFile{Args: []string{"a"}, ExitCodes: []int{5}},
			},
			want:   goolib.ExecFile{Path: "app.msix", Args: []string{"a"}, ExitCodes: []int{5}},
			wantOK: true,
		},
		{
			name:   "msixbundle",
			ps:     goolib.PkgSpec{Install: goolib.ExecFile{Path: `sub\app.msixbundle`}},
			want:   goolib.ExecFile{Path: `sub\app.msixbundle`},
			wantOK: true,
		},
		{
			name: "uninstall script wins over msix",
			ps: goolib.PkgSpec{
				Install:   goolib.ExecFile{Path: "app.msix"},
				Uninstall: goolib.ExecFile{Path: "u.ps1", Args: []string{"y"}},
			},
			want:   goolib.ExecFile{Path: "u.ps1", Args: []string{"y"}},
			wantOK: true,
		},
		{
			name:   "msi from registry",
			ps:     goolib.PkgSpec{Install: goolib.ExecFile{Path: "setup.msi"}},
			wantOK: false,
		},
		{
			name:   "exe from registry",
			ps:     goolib.PkgSpec{Install: goolib.ExecFile{Path: "setup.exe"}},
			wantOK: false,
		},
		{
			// The extension comparison is case sensitive, as it was before
			// specUninstall.
			name:   "upper case MSIX",
			ps:     goolib.PkgSpec{Install: goolib.ExecFile{Path: "app.MSIX"}},
			wantOK: false,
		},
		{
			name:   "files only",
			ps:     goolib.PkgSpec{},
			wantOK: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := specUninstall(&tc.ps)
			if ok != tc.wantOK {
				t.Errorf("specUninstall() ok = %v, want %v", ok, tc.wantOK)
			}
			if ok {
				if diff := cmp.Diff(tc.want, got); diff != "" {
					t.Errorf("specUninstall() mismatch (-want +got):\n%s", diff)
				}
			}
		})
	}
}

func TestRemoveUninstallEntryMissing(t *testing.T) {
	name := fmt.Sprintf("googet-test-missing-%d", time.Now().UnixNano())
	if err := RemoveUninstallEntry(name); err != nil {
		t.Errorf("RemoveUninstallEntry(%q) = %v, want nil for a missing entry", name, err)
	}
}

var uninstallTestSeq atomic.Uint64

// uniqueUninstallPkgName returns a unique package name with the given prefix
// so HKLM uninstall tests do not collide across subtests or runs.
func uniqueUninstallPkgName(prefix string) string {
	return fmt.Sprintf("%s-%d-%d", prefix, time.Now().UnixNano(), uninstallTestSeq.Add(1))
}

// requireElevatedHKLM skips the test when the process is not elevated because
// the uninstall tests write to HKLM.
func requireElevatedHKLM(t *testing.T) {
	t.Helper()
	if err := IsAdmin(); err != nil {
		t.Skipf("skipping HKLM uninstall-entry test without elevation: %v", err)
	}
}

// cleanupUninstallKey registers a cleanup that deletes the HKLM uninstall key
// for name if it exists.
func cleanupUninstallKey(t *testing.T, name string) {
	t.Helper()
	key := uninstallBase + uninstallDisplayNamePrefix + name
	t.Cleanup(func() {
		if err := registry.DeleteKey(registry.LOCAL_MACHINE, key); err != nil && !errors.Is(err, registry.ErrNotExist) {
			t.Errorf("deleting HKLM\\%s: %v", key, err)
		}
	})
}

// uninstallKeyExists reports whether the HKLM uninstall key for name exists.
func uninstallKeyExists(t *testing.T, name string) bool {
	t.Helper()
	key := uninstallBase + uninstallDisplayNamePrefix + name
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, key, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return false
	}
	if err != nil {
		t.Fatalf("opening HKLM\\%s: %v", key, err)
	}
	k.Close()
	return true
}

// readUninstallValues reads the core string values written by
// addUninstallEntry. The boolean reports whether the key exists.
func readUninstallValues(t *testing.T, name string) (map[string]string, bool) {
	t.Helper()
	key := uninstallBase + uninstallDisplayNamePrefix + name
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, key, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("opening HKLM\\%s: %v", key, err)
	}
	defer k.Close()

	got := make(map[string]string, 4)
	for _, valueName := range []string{"DisplayName", "DisplayVersion", "UninstallString", "InstallLocation"} {
		v, _, err := k.GetStringValue(valueName)
		if err != nil {
			t.Fatalf("reading %s from HKLM\\%s: %v", valueName, key, err)
		}
		got[valueName] = v
	}
	return got, true
}

// wantUninstallValues builds the expected registry string values written by
// addUninstallEntry for name.
func wantUninstallValues(root, dir, name, version string) map[string]string {
	exe := filepath.Join(root, "googet.exe")
	return map[string]string{
		"DisplayName":     uninstallDisplayNamePrefix + name,
		"DisplayVersion":  version,
		"UninstallString": fmt.Sprintf("%s -noconfirm remove %s", exe, name),
		"InstallLocation": dir,
	}
}

func TestAddUninstallEntryCaseCollisionPreservesOwner(t *testing.T) {
	requireElevatedHKLM(t)
	root := t.TempDir()
	t.Setenv("GooGetRoot", root)

	ownerName := uniqueUninstallPkgName("GooGetTestAdd")
	otherName := strings.ToLower(ownerName)
	cleanupUninstallKey(t, ownerName)

	ownerDir := filepath.Join(t.TempDir(), "owner")
	otherDir := filepath.Join(t.TempDir(), "other")
	if err := addUninstallEntry(ownerDir, &goolib.PkgSpec{Name: ownerName, Version: "1.0.0@1"}); err != nil {
		t.Fatalf("addUninstallEntry(%q): %v", ownerName, err)
	}

	if err := addUninstallEntry(otherDir, &goolib.PkgSpec{Name: otherName, Version: "2.0.0@1"}); err != nil {
		t.Fatalf("addUninstallEntry(%q): %v", otherName, err)
	}

	got, exists := readUninstallValues(t, ownerName)
	if !exists {
		t.Fatalf("uninstall entry for %q missing after adding %q", ownerName, otherName)
	}
	want := wantUninstallValues(root, ownerDir, ownerName, "1.0.0@1")
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("uninstall entry values changed after adding %q (-want +got):\n%s", otherName, diff)
	}
}

func TestRemoveUninstallEntryCaseCollisionPreservesOwner(t *testing.T) {
	requireElevatedHKLM(t)
	root := t.TempDir()
	t.Setenv("GooGetRoot", root)

	ownerName := uniqueUninstallPkgName("GooGetTestRemove")
	otherName := strings.ToLower(ownerName)
	cleanupUninstallKey(t, ownerName)

	ownerDir := filepath.Join(t.TempDir(), "owner")
	if err := addUninstallEntry(ownerDir, &goolib.PkgSpec{Name: ownerName, Version: "1.0.0@1"}); err != nil {
		t.Fatalf("addUninstallEntry(%q): %v", ownerName, err)
	}

	if err := RemoveUninstallEntry(otherName); err != nil {
		t.Fatalf("RemoveUninstallEntry(%q): %v", otherName, err)
	}

	got, exists := readUninstallValues(t, ownerName)
	if !exists {
		t.Fatalf("uninstall entry for %q was removed by RemoveUninstallEntry(%q), want it kept", ownerName, otherName)
	}
	want := wantUninstallValues(root, ownerDir, ownerName, "1.0.0@1")
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("uninstall entry values changed after RemoveUninstallEntry(%q) (-want +got):\n%s", otherName, diff)
	}
}

func TestAddAndRemoveUninstallEntrySamePackage(t *testing.T) {
	requireElevatedHKLM(t)
	root := t.TempDir()
	t.Setenv("GooGetRoot", root)

	pkgName := uniqueUninstallPkgName("GooGetTestSame")
	cleanupUninstallKey(t, pkgName)

	dirV1 := filepath.Join(t.TempDir(), "v1")
	dirV2 := filepath.Join(t.TempDir(), "v2")
	if err := addUninstallEntry(dirV1, &goolib.PkgSpec{Name: pkgName, Version: "1.0.0@1"}); err != nil {
		t.Fatalf("addUninstallEntry(%q) v1: %v", pkgName, err)
	}
	if err := addUninstallEntry(dirV2, &goolib.PkgSpec{Name: pkgName, Version: "2.0.0@1"}); err != nil {
		t.Fatalf("addUninstallEntry(%q) v2: %v", pkgName, err)
	}

	got, exists := readUninstallValues(t, pkgName)
	if !exists {
		t.Fatalf("uninstall entry for %q missing after same-package update", pkgName)
	}
	want := wantUninstallValues(root, dirV2, pkgName, "2.0.0@1")
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("uninstall entry values after update (-want +got):\n%s", diff)
	}

	if err := RemoveUninstallEntry(pkgName); err != nil {
		t.Fatalf("RemoveUninstallEntry(%q): %v", pkgName, err)
	}
	if uninstallKeyExists(t, pkgName) {
		t.Errorf("uninstall entry for %q still exists after RemoveUninstallEntry(%q), want it deleted", pkgName, pkgName)
	}
}

var nonOwnedDisplayNameCases = []struct {
	name  string
	setup func(t *testing.T, k registry.Key)
}{
	{
		name:  "empty_key_no_display_name",
		setup: func(t *testing.T, k registry.Key) {},
	},
	{
		name: "non_string_dword_display_name",
		setup: func(t *testing.T, k registry.Key) {
			if err := k.SetDWordValue("DisplayName", 1); err != nil {
				t.Fatalf("SetDWordValue(DisplayName): %v", err)
			}
		},
	},
	{
		name: "foreign_display_name",
		setup: func(t *testing.T, k registry.Key) {
			if err := k.SetStringValue("DisplayName", "Third-Party App 1.0"); err != nil {
				t.Fatalf("SetStringValue(DisplayName): %v", err)
			}
		},
	},
}

// createUninstallKey creates an HKLM uninstall key for name, registers cleanup
// to remove it, and invokes setup (if non-nil) while closing the handle before
// returning or running t.Cleanup.
func createUninstallKey(t *testing.T, name string, setup func(*testing.T, registry.Key)) {
	t.Helper()
	cleanupUninstallKey(t, name)
	key := uninstallBase + uninstallDisplayNamePrefix + name
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, key, registry.SET_VALUE)
	if err != nil {
		t.Fatalf("creating HKLM\\%s: %v", key, err)
	}
	defer k.Close()
	if setup != nil {
		setup(t, k)
	}
}

func TestReadUninstallDisplayName(t *testing.T) {
	requireElevatedHKLM(t)

	tests := []struct {
		name    string
		setup   func(t *testing.T, k registry.Key)
		access  uint32
		wantVal string
		wantErr error
	}{
		{
			name: "string_value",
			setup: func(t *testing.T, k registry.Key) {
				if err := k.SetStringValue("DisplayName", "GooGet - WinSCP"); err != nil {
					t.Fatalf("SetStringValue(DisplayName): %v", err)
				}
			},
			access:  registry.QUERY_VALUE,
			wantVal: "GooGet - WinSCP",
		},
		{
			name:    "missing_value",
			access:  registry.QUERY_VALUE,
			wantErr: errUninstallValueNotExist,
		},
		{
			name: "non_string_dword_value",
			setup: func(t *testing.T, k registry.Key) {
				if err := k.SetDWordValue("DisplayName", 1); err != nil {
					t.Fatalf("SetDWordValue(DisplayName): %v", err)
				}
			},
			access:  registry.QUERY_VALUE,
			wantErr: errUninstallValueUnexpectedType,
		},
		{
			name: "write_only_handle_passthrough",
			setup: func(t *testing.T, k registry.Key) {
				if err := k.SetStringValue("DisplayName", "GooGet - WinSCP"); err != nil {
					t.Fatalf("SetStringValue(DisplayName): %v", err)
				}
			},
			access:  registry.SET_VALUE,
			wantErr: windows.ERROR_ACCESS_DENIED,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pkgName := uniqueUninstallPkgName("GooGetTestReadDisplayName")
			createUninstallKey(t, pkgName, tc.setup)
			key := uninstallBase + uninstallDisplayNamePrefix + pkgName
			k, err := registry.OpenKey(registry.LOCAL_MACHINE, key, tc.access)
			if err != nil {
				t.Fatalf("opening HKLM\\%s: %v", key, err)
			}
			defer k.Close()

			got, err := readUninstallDisplayName(k)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("readUninstallDisplayName() err = %v, want %v", err, tc.wantErr)
			}
			if got != tc.wantVal {
				t.Errorf("readUninstallDisplayName() = %q, want %q", got, tc.wantVal)
			}
		})
	}
}

func TestRemoveUninstallEntryNonOwnedEntries(t *testing.T) {
	requireElevatedHKLM(t)

	for _, tc := range nonOwnedDisplayNameCases {
		t.Run(tc.name, func(t *testing.T) {
			pkgName := uniqueUninstallPkgName("GooGetTestRemoveNonOwned")
			createUninstallKey(t, pkgName, tc.setup)

			if err := RemoveUninstallEntry(pkgName); err != nil {
				t.Fatalf("RemoveUninstallEntry(%q): %v", pkgName, err)
			}
			if uninstallKeyExists(t, pkgName) {
				t.Errorf("uninstall entry for %q still exists after RemoveUninstallEntry(%q), want it deleted", pkgName, pkgName)
			}
		})
	}
}

func TestAddUninstallEntryOverwritesNonOwnedEntries(t *testing.T) {
	requireElevatedHKLM(t)
	root := t.TempDir()
	t.Setenv("GooGetRoot", root)

	for _, tc := range nonOwnedDisplayNameCases {
		t.Run(tc.name, func(t *testing.T) {
			pkgName := uniqueUninstallPkgName("GooGetTestAddNonOwned")
			createUninstallKey(t, pkgName, tc.setup)

			dir := filepath.Join(t.TempDir(), "install")
			if err := addUninstallEntry(dir, &goolib.PkgSpec{Name: pkgName, Version: "1.0.0@1"}); err != nil {
				t.Fatalf("addUninstallEntry(%q): %v", pkgName, err)
			}

			got, exists := readUninstallValues(t, pkgName)
			if !exists {
				t.Fatalf("uninstall entry for %q missing after addUninstallEntry", pkgName)
			}
			want := wantUninstallValues(root, dir, pkgName, "1.0.0@1")
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("uninstall entry values after overwrite (-want +got):\n%s", diff)
			}
		})
	}
}

func TestUninstallCaseCollisionPreservesOwner(t *testing.T) {
	requireElevatedHKLM(t)
	root := t.TempDir()
	t.Setenv("GooGetRoot", root)

	ownerName := uniqueUninstallPkgName("GooGetTestUninstall")
	otherName := strings.ToLower(ownerName)
	cleanupUninstallKey(t, ownerName)

	ownerDir := filepath.Join(t.TempDir(), "owner")
	if err := addUninstallEntry(ownerDir, &goolib.PkgSpec{Name: ownerName, Version: "1.0.0@1"}); err != nil {
		t.Fatalf("addUninstallEntry(%q): %v", ownerName, err)
	}

	otherUninstallDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(otherUninstallDir, "uninstall.cmd"), []byte("@exit /b 0\r\n"), 0644); err != nil {
		t.Fatalf("writing uninstall.cmd: %v", err)
	}
	if err := Uninstall(otherUninstallDir, &client.PackageState{
		PackageSpec: &goolib.PkgSpec{
			Name:      otherName,
			Uninstall: goolib.ExecFile{Path: "uninstall.cmd"},
		},
	}); err != nil {
		t.Fatalf("Uninstall(%q): %v", otherName, err)
	}

	got, exists := readUninstallValues(t, ownerName)
	if !exists {
		t.Fatalf("uninstall entry for %q was removed by Uninstall(%q), want it kept", ownerName, otherName)
	}
	want := wantUninstallValues(root, ownerDir, ownerName, "1.0.0@1")
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("uninstall entry values changed after Uninstall(%q) (-want +got):\n%s", otherName, diff)
	}

	ownerUninstallDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ownerUninstallDir, "uninstall.cmd"), []byte("@exit /b 0\r\n"), 0644); err != nil {
		t.Fatalf("writing uninstall.cmd: %v", err)
	}
	if err := Uninstall(ownerUninstallDir, &client.PackageState{
		PackageSpec: &goolib.PkgSpec{
			Name:      ownerName,
			Uninstall: goolib.ExecFile{Path: "uninstall.cmd"},
		},
	}); err != nil {
		t.Fatalf("Uninstall(%q): %v", ownerName, err)
	}
	if uninstallKeyExists(t, ownerName) {
		t.Errorf("uninstall entry for %q still exists after Uninstall(%q), want it deleted", ownerName, ownerName)
	}
}
