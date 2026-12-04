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

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/google/go-cmp/cmp"
	"github.com/google/googet/v2/client"
	"github.com/google/googet/v2/googetdb"
	"github.com/google/googet/v2/goolib"
	"github.com/google/googet/v2/system"
	"github.com/google/googet/v2/testutil"
	"golang.org/x/sys/windows"
)

func requireElevatedWindows(t *testing.T) {
	t.Helper()
	if system.IsAdmin() != nil {
		if os.Getenv("GITHUB_ACTIONS") != "" {
			t.Fatal("this test needs an elevated process")
		}
		t.Skip("needs an elevated process on Windows")
	}
}

type winTokenOwner struct {
	Owner *windows.SID
}

func getProcessTokenOwner(t *testing.T) *windows.SID {
	t.Helper()
	tok := windows.GetCurrentProcessToken()
	var size uint32
	_ = windows.GetTokenInformation(tok, windows.TokenOwner, nil, 0, &size)
	if size == 0 {
		t.Fatal("GetTokenInformation(TokenOwner) returned size 0")
	}
	buf := make([]byte, size)
	if err := windows.GetTokenInformation(tok, windows.TokenOwner, &buf[0], size, &size); err != nil {
		t.Fatalf("GetTokenInformation(TokenOwner): %v", err)
	}
	sid, err := windows.StringToSid((*winTokenOwner)(unsafe.Pointer(&buf[0])).Owner.String())
	if err != nil {
		t.Fatalf("StringToSid: %v", err)
	}
	return sid
}

func setProcessTokenOwner(t *testing.T, sid *windows.SID) {
	t.Helper()
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_DEFAULT|windows.TOKEN_QUERY, &tok); err != nil {
		t.Fatalf("OpenProcessToken: %v", err)
	}
	defer tok.Close()
	owner := winTokenOwner{Owner: sid}
	if err := windows.SetTokenInformation(tok, windows.TokenOwner, (*byte)(unsafe.Pointer(&owner)), uint32(unsafe.Sizeof(owner))); err != nil {
		t.Fatalf("SetTokenInformation(TokenOwner, %s): %v", sid, err)
	}
}

func fileOwnerSID(t *testing.T, path string) string {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(%q): %v", path, err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		t.Fatalf("sd.Owner(%q): %v", path, err)
	}
	return owner.String()
}

func TestRunPrepareRootBeforeSettingsInitWindows(t *testing.T) {
	requireElevatedWindows(t)

	t.Run("junction root does not read googet.conf", func(t *testing.T) {
		target := t.TempDir()
		if err := os.Mkdir(filepath.Join(target, "googet.conf"), 0755); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(t.TempDir(), "googet")
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", root, target).CombinedOutput(); err != nil {
			t.Fatalf("mklink /J %q %q: %v\n%s", root, target, err, out)
		}
		code, out := runGooget(t, true, "-root", root, "-system_log=false", "-noconfirm", "installed", "-format=json")
		if code != 1 {
			t.Errorf("exit code = %d, want 1; output:\n%s", code, out)
		}
		if !strings.Contains(out, "reparse point") {
			t.Errorf("output = %q, want reparse point error", out)
		}
		if strings.Contains(out, "panic") || strings.Contains(out, "Unable to initialize settings") {
			t.Errorf("output unexpectedly read googet.conf through junction:\n%s", out)
		}
	})

	t.Run("restricted root repaired before reading googet.conf", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "googet")
		if err := os.Mkdir(root, 0755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = system.PrepareRoot(root, nil) })
		confPath := filepath.Join(root, "googet.conf")
		if err := os.WriteFile(confPath, []byte("progress: false\n"), 0644); err != nil {
			t.Fatal(err)
		}
		// Give root an empty protected DACL so googet.conf inherits no read
		// access until PrepareRoot repairs root and propagates the canonical
		// DACL.
		sd, err := windows.SecurityDescriptorFromString("D:PAI")
		if err != nil {
			t.Fatalf("SecurityDescriptorFromString: %v", err)
		}
		dacl, _, err := sd.DACL()
		if err != nil {
			t.Fatalf("sd.DACL(): %v", err)
		}
		if err := windows.SetNamedSecurityInfo(root, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
			t.Fatalf("SetNamedSecurityInfo(%q): %v", root, err)
		}
		if _, err := os.ReadFile(confPath); err == nil {
			var sddl string
			if gotSD, gerr := windows.GetNamedSecurityInfo(confPath, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION); gerr == nil {
				sddl = gotSD.String()
			}
			t.Fatalf("precondition: %q is still readable after restricting root ACL (conf SDDL: %s)", confPath, sddl)
		}
		code, out := runGooget(t, true, "-root", root, "-system_log=false", "-noconfirm", "installed", "-format=json")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; output:\n%s", code, out)
		}
		if strings.Contains(out, "panic") || strings.Contains(out, "Unable to initialize settings") {
			t.Errorf("output unexpectedly reported conf error:\n%s", out)
		}
	})
}

// TestRunWithUserDefaultOwner checks how run() behaves when the process token's
// default owner is the user account rather than Administrators. Without
// SetDefaultOwnerAdministrators, files created on the first run are rejected on
// the second run; with it, every file and directory googet creates is owned by
// Administrators and later runs stay clean.
func TestRunWithUserDefaultOwner(t *testing.T) {
	requireElevatedWindows(t)
	const (
		sidBA = "S-1-5-32-544"
		sidSY = "S-1-5-18"
		sidTI = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
	)
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser: %v", err)
	}
	userSID := u.User.Sid.String()
	if userSID == sidBA || userSID == sidSY || userSID == sidTI {
		t.Skipf("the test runs as %s, which is already a trusted owner", userSID)
	}
	ba, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatalf("CreateWellKnownSid(BA): %v", err)
	}
	origOwner := getProcessTokenOwner(t)
	t.Cleanup(func() { setProcessTokenOwner(t, origOwner) })

	t.Run("without SetDefaultOwnerAdministrators, second run rejects own files", func(t *testing.T) {
		setProcessTokenOwner(t, u.User.Sid)
		root := filepath.Join(t.TempDir(), "googet")
		if code, out := runGooget(t, true, "-root", root, "-system_log=false", "-noconfirm", "addrepo", "test", "https://example.com/repo"); code != 0 {
			t.Fatalf("first run exit code = %d, want 0; output:\n%s", code, out)
		}
		cacheFile := filepath.Join(root, "cache", "item.rs")
		if err := os.WriteFile(cacheFile, []byte("[]"), 0644); err != nil {
			t.Fatal(err)
		}
		repoFile := filepath.Join(root, "repos", "test.repo")
		dbFile := filepath.Join(root, "googet.db")
		for _, p := range []string{dbFile, filepath.Join(root, "googet.log"), repoFile, cacheFile} {
			if got := fileOwnerSID(t, p); got != userSID {
				t.Fatalf("precondition: owner of %q = %s, want %s", p, got, userSID)
			}
		}
		code, out := runGooget(t, true, "-root", root, "-system_log=false", "-noconfirm", "clean")
		if code != 1 {
			t.Errorf("second run exit code = %d, want 1; output:\n%s", code, out)
		}
		if !strings.Contains(out, dbFile) {
			t.Errorf("second run output doesn't mention %q:\n%s", dbFile, out)
		}
		if m, _ := filepath.Glob(repoFile + ".untrusted-*"); len(m) != 1 {
			t.Errorf("quarantined copies of %q = %q, want one", repoFile, m)
		}
		if _, err := os.Lstat(cacheFile); !os.IsNotExist(err) {
			t.Errorf("%q still exists after second run (Lstat error: %v)", cacheFile, err)
		}
	})

	t.Run("with SetDefaultOwnerAdministrators, second run stays clean", func(t *testing.T) {
		setProcessTokenOwner(t, u.User.Sid)
		specs := []goolib.RepoSpec{
			{Source: "A.noarch.1.0.0@1.goo", PackageSpec: &goolib.PkgSpec{Name: "A", Arch: "noarch", Version: "1.0.0@1"}},
		}
		body, err := json.Marshal(specs)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/index" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)

		root := filepath.Join(t.TempDir(), "googet")
		realOwner := []string{childOwnerModeEnv + "=real"}
		if code, out := runGoogetEnv(t, true, realOwner, "-root", root, "-system_log=false", "-noconfirm", "addrepo", "test", srv.URL); code != 0 {
			t.Fatalf("addrepo exit code = %d, want 0; output:\n%s", code, out)
		}
		confFile := filepath.Join(root, "googet.conf")
		if err := os.WriteFile(confFile, []byte("allowunsafeurl: true\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("icacls", confFile, "/setowner", "*S-1-5-32-544").CombinedOutput(); err != nil {
			t.Fatalf("icacls %q /setowner: %v\n%s", confFile, err, out)
		}
		if code, out := runGoogetEnv(t, true, realOwner, "-root", root, "-system_log=false", "-noconfirm", "available"); code != 0 {
			t.Fatalf("first available exit code = %d, want 0; output:\n%s", code, out)
		}
		if code, out := runGoogetEnv(t, true, realOwner, "-root", root, "-system_log=false", "-noconfirm", "available"); code != 0 {
			t.Fatalf("second available exit code = %d, want 0; output:\n%s", code, out)
		}
		logBytes, err := os.ReadFile(filepath.Join(root, "googet.log"))
		if err != nil {
			t.Fatalf("reading googet.log: %v", err)
		}
		for _, forbidden := range []string{"Reset the permissions", "Removed or renamed entries"} {
			if strings.Contains(string(logBytes), forbidden) {
				t.Errorf("googet.log unexpectedly contains %q:\n%s", forbidden, logBytes)
			}
		}
		caches, err := filepath.Glob(filepath.Join(root, "cache", "*.rs"))
		if err != nil || len(caches) == 0 {
			t.Fatalf("cache *.rs files = %q (err %v), want at least one", caches, err)
		}
		paths := append([]string{
			root,
			filepath.Join(root, "googet.db"),
			filepath.Join(root, "googet.log"),
			filepath.Join(root, "repos"),
			filepath.Join(root, "repos", "test.repo"),
			filepath.Join(root, "cache"),
		}, caches...)
		for _, p := range paths {
			if got := fileOwnerSID(t, p); got != sidBA {
				t.Errorf("owner of %q = %s, want %s", p, got, sidBA)
			}
		}
	})

	t.Run("starting with Administrators default owner", func(t *testing.T) {
		setProcessTokenOwner(t, ba)
		root := filepath.Join(t.TempDir(), "googet")
		realOwner := []string{childOwnerModeEnv + "=real"}
		if code, out := runGoogetEnv(t, true, realOwner, "-root", root, "-system_log=false", "-noconfirm", "addrepo", "test", "https://example.com/repo"); code != 0 {
			t.Fatalf("addrepo exit code = %d, want 0; output:\n%s", code, out)
		}
		if code, out := runGoogetEnv(t, true, realOwner, "-root", root, "-system_log=false", "-noconfirm", "clean"); code != 0 {
			t.Fatalf("clean exit code = %d, want 0; output:\n%s", code, out)
		}
		logBytes, err := os.ReadFile(filepath.Join(root, "googet.log"))
		if err != nil {
			t.Fatalf("reading googet.log: %v", err)
		}
		for _, forbidden := range []string{"Reset the permissions", "Removed or renamed entries"} {
			if strings.Contains(string(logBytes), forbidden) {
				t.Errorf("googet.log unexpectedly contains %q:\n%s", forbidden, logBytes)
			}
		}
		for _, p := range []string{
			root,
			filepath.Join(root, "googet.db"),
			filepath.Join(root, "googet.log"),
			filepath.Join(root, "repos", "test.repo"),
		} {
			if got := fileOwnerSID(t, p); got != sidBA {
				t.Errorf("owner of %q = %s, want %s", p, got, sidBA)
			}
		}
	})
}

// TestRunUntrustedHotJournalWindows checks that an untrusted hot journal is
// neither rolled back by elevated lock-free installed nor opened by elevated
// update -dry_run, which fails the post-lock entry check before opening the DB.
func TestRunUntrustedHotJournalWindows(t *testing.T) {
	requireElevatedWindows(t)
	root := filepath.Join(t.TempDir(), "googet")
	if _, err := system.PrepareRoot(root, []string{"repos", "cache"}); err != nil {
		t.Fatalf("PrepareRoot(%q): %v", root, err)
	}
	dbFile := filepath.Join(root, "googet.db")
	db, err := googetdb.NewDB(dbFile)
	if err != nil {
		t.Fatalf("googetdb.NewDB: %v", err)
	}
	state := client.GooGetState{
		{PackageSpec: &goolib.PkgSpec{Name: "A", Arch: "noarch", Version: "1.0.0@1"}},
	}
	if err := db.WriteStateToDB(state); err != nil {
		db.Close()
		t.Fatalf("WriteStateToDB: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}
	makeHotJournal(t, root)
	journalFile := dbFile + "-journal"
	if out, err := exec.Command("icacls", dbFile, "/setowner", "*S-1-5-32-544").CombinedOutput(); err != nil {
		t.Fatalf("icacls %q /setowner: %v\n%s", dbFile, err, out)
	}
	if out, err := exec.Command("icacls", journalFile, "/setowner", "*S-1-5-32-545").CombinedOutput(); err != nil {
		t.Fatalf("icacls %q /setowner: %v\n%s", journalFile, err, out)
	}

	before := testutil.TreeSnapshot(t, root)
	dbBefore, err := os.ReadFile(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	journalBefore, err := os.ReadFile(journalFile)
	if err != nil {
		t.Fatal(err)
	}

	args := []string{"-root", root, "-system_log=false", "-noconfirm"}
	res := runGoogetSplit(t, true, append(args, "installed")...)
	if res.code == 0 {
		t.Errorf("elevated installed with untrusted hot journal exit code = 0, want failure; output:\n%s", res.output())
	}
	if !strings.Contains(res.output(), "googet update -dry_run") || !strings.Contains(res.output(), "lock") {
		t.Errorf("elevated installed output = %q, want hint to run a command that takes the lock", res.output())
	}
	if diff := cmp.Diff([]string{"loadConf", "execute"}, res.trace); diff != "" {
		t.Errorf("elevated installed trace mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(before, testutil.TreeSnapshot(t, root)); diff != "" {
		t.Errorf("elevated installed changed the root (-before +after):\n%s", diff)
	}

	res = runGoogetSplit(t, true, append(args, "update", "-dry_run")...)
	if res.code != 1 {
		t.Errorf("elevated update -dry_run with untrusted hot journal exit code = %d, want 1; output:\n%s", res.code, res.output())
	}
	if !strings.Contains(res.output(), journalFile) || !strings.Contains(res.output(), "Administrators, SYSTEM or TrustedInstaller") {
		t.Errorf("elevated update -dry_run output = %q, want untrusted-owner error for %q", res.output(), journalFile)
	}
	for _, forbidden := range []string{"createDB", "execute"} {
		for _, step := range res.trace {
			if step == forbidden {
				t.Errorf("elevated update -dry_run called %q despite untrusted hot journal; trace: %q", forbidden, res.trace)
			}
		}
	}
	if dbAfter, err := os.ReadFile(dbFile); err != nil || !bytes.Equal(dbAfter, dbBefore) {
		t.Errorf("googet.db changed (err %v); want untrusted hot journal not rolled back", err)
	}
	if journalAfter, err := os.ReadFile(journalFile); err != nil || !bytes.Equal(journalAfter, journalBefore) {
		t.Errorf("googet.db-journal changed (err %v); want it left untouched", err)
	}
}
