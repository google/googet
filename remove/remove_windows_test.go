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
