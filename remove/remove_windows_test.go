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

package remove

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/googet/v3/goolib"
	"github.com/google/googet/v3/system"
	"golang.org/x/sys/windows/registry"
)

// TestUninstallPkgSkipUninstallerRemovesUninstallEntry checks that
// SkipUninstaller removes the "Add or remove programs" entry googet added for
// the package, which its uninstall command would otherwise have removed. The
// test writes to HKLM, so it needs an elevated token, as googet itself does.
func TestUninstallPkgSkipUninstallerRemovesUninstallEntry(t *testing.T) {
	if err := system.IsAdmin(); err != nil {
		t.Skipf("skipping HKLM uninstall-entry test without elevation: %v", err)
	}
	name := fmt.Sprintf("googet-test-skip-%d", time.Now().UnixNano())
	key := `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\GooGet - ` + name
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, key, registry.SET_VALUE)
	if err != nil {
		t.Fatalf("creating HKLM\\%s: %v", key, err)
	}
	k.Close()
	t.Cleanup(func() {
		if err := registry.DeleteKey(registry.LOCAL_MACHINE, key); err != nil && !errors.Is(err, registry.ErrNotExist) {
			t.Errorf("deleting HKLM\\%s: %v", key, err)
		}
	})

	f := newRemoveFixture(t, goolib.PkgSpec{Name: name, Install: goolib.ExecFile{Path: "setup.exe"}, Uninstall: goolib.ExecFile{Path: "uninstall.exe"}})
	if err := f.uninstall(t.Context(), SkipUninstaller); err != nil {
		t.Fatalf("uninstallPkg: %v", err)
	}
	f.checkNoRequests(t)
	f.checkRemoved(t)
	k, err = registry.OpenKey(registry.LOCAL_MACHINE, key, registry.QUERY_VALUE)
	if err == nil {
		k.Close()
		t.Errorf("HKLM\\%s still exists, want it removed", key)
	} else if !errors.Is(err, registry.ErrNotExist) {
		t.Errorf("opening HKLM\\%s: %v, want it not to exist", key, err)
	}
}

// TestUninstallPkgSkipUninstallerPreservesOtherCaseOwner checks that
// SkipUninstaller leaves an uninstall registry entry intact when its
// DisplayName names a different-cased package.
func TestUninstallPkgSkipUninstallerPreservesOtherCaseOwner(t *testing.T) {
	if err := system.IsAdmin(); err != nil {
		t.Skipf("skipping HKLM uninstall-entry test without elevation: %v", err)
	}
	ownerName := fmt.Sprintf("GooGetTestSkipOwner-%d", time.Now().UnixNano())
	otherName := strings.ToLower(ownerName)
	key := `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\GooGet - ` + ownerName
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, key, registry.SET_VALUE)
	if err != nil {
		t.Fatalf("creating HKLM\\%s: %v", key, err)
	}
	t.Cleanup(func() {
		if err := registry.DeleteKey(registry.LOCAL_MACHINE, key); err != nil && !errors.Is(err, registry.ErrNotExist) {
			t.Errorf("deleting HKLM\\%s: %v", key, err)
		}
	})
	wantDisplayName := "GooGet - " + ownerName
	if err := k.SetStringValue("DisplayName", wantDisplayName); err != nil {
		k.Close()
		t.Fatalf("SetStringValue(DisplayName): %v", err)
	}
	if err := k.SetStringValue("DisplayVersion", "1.0.0@1"); err != nil {
		k.Close()
		t.Fatalf("SetStringValue(DisplayVersion): %v", err)
	}
	k.Close()

	f := newRemoveFixture(t, goolib.PkgSpec{Name: otherName, Install: goolib.ExecFile{Path: "setup.exe"}, Uninstall: goolib.ExecFile{Path: "uninstall.exe"}})
	if err := f.uninstall(t.Context(), SkipUninstaller); err != nil {
		t.Fatalf("uninstallPkg: %v", err)
	}
	f.checkNoRequests(t)
	f.checkRemoved(t)

	k, err = registry.OpenKey(registry.LOCAL_MACHINE, key, registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("opening HKLM\\%s after SkipUninstaller for %q: %v, want key preserved", key, otherName, err)
	}
	defer k.Close()
	gotDisplayName, _, err := k.GetStringValue("DisplayName")
	if err != nil {
		t.Fatalf("reading DisplayName from HKLM\\%s: %v", key, err)
	}
	if gotDisplayName != wantDisplayName {
		t.Errorf("HKLM\\%s DisplayName = %q, want %q", key, gotDisplayName, wantDisplayName)
	}
	gotVersion, _, err := k.GetStringValue("DisplayVersion")
	if err != nil {
		t.Fatalf("reading DisplayVersion from HKLM\\%s: %v", key, err)
	}
	if gotVersion != "1.0.0@1" {
		t.Errorf("HKLM\\%s DisplayVersion = %q, want %q", key, gotVersion, "1.0.0@1")
	}
}
