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

package system

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/sys/windows"
)

// usersOwner makes Users the owner, which CheckEntries doesn't trust.
const usersOwner = "O:BU"

// newEntriesRoot returns a prepared googet root with repos and cache.
func newEntriesRoot(t *testing.T) string {
	t.Helper()
	requireElevated(t)
	root := filepath.Join(t.TempDir(), "googet")
	prepareRoot(t, root)
	for _, name := range testSubdirs {
		mkdir(t, filepath.Join(root, name))
	}
	return root
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0666); err != nil {
		t.Fatal(err)
	}
}

func checkEntriesOK(t *testing.T, root string) EntryReport {
	t.Helper()
	r, err := CheckEntries(root, defaultEntryPolicy())
	if err != nil {
		t.Fatalf("CheckEntries(%q) failed: %v", root, err)
	}
	return r
}

func checkMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("%q still exists (Lstat error: %v)", path, err)
	}
}

func sortedCopy(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

func checkContent(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Errorf("ReadFile(%q) = %q, %v; want %q", path, got, err, want)
	}
}

// fileSnapshot is the descriptor and modification time of a file.
type fileSnapshot struct {
	sd    []byte
	mtime time.Time
}

func snapshot(t *testing.T, path string) fileSnapshot {
	t.Helper()
	_, sd := descriptor(t, path)
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fileSnapshot{sd: sd, mtime: fi.ModTime()}
}

func checkSnapshot(t *testing.T, path string, before fileSnapshot) {
	t.Helper()
	checkUnchanged(t, path, before.sd)
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(before.mtime) {
		t.Errorf("modification time of %q changed from %v to %v", path, before.mtime, fi.ModTime())
	}
}

// checkQuarantined checks that r reports path as renamed and failing, and
// that the renamed file has data.
func checkQuarantined(t *testing.T, r EntryReport, path, data string) {
	t.Helper()
	newPath, ok := r.Quarantined[path]
	if !ok {
		t.Fatalf("CheckEntries = %+v, want %q renamed", r, path)
	}
	if filepath.Dir(newPath) != filepath.Dir(path) || !strings.HasPrefix(filepath.Base(newPath), filepath.Base(path)+".untrusted-") {
		t.Errorf("%q renamed to %q, want %s.untrusted-<n> in the same directory", path, newPath, filepath.Base(path))
	}
	checkMissing(t, path)
	checkContent(t, newPath, data)
	if len(r.Failures) != 1 || !strings.Contains(r.Failures[0], path) || !strings.Contains(r.Failures[0], newPath) {
		t.Errorf("CheckEntries failures = %q, want one about %q and %q", r.Failures, path, newPath)
	}
}

func currentUserSID(t *testing.T) string {
	t.Helper()
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	return u.User.Sid.String()
}

func TestCheckEntriesQuarantinesUntrustedConf(t *testing.T) {
	root := newEntriesRoot(t)
	conf := filepath.Join(root, "googet.conf")
	writeFile(t, conf, "proxyserver: x")
	setDescriptor(t, conf, usersOwner)
	r := checkEntriesOK(t, root)
	checkQuarantined(t, r, conf, "proxyserver: x")
	if len(r.Removed) > 0 {
		t.Errorf("CheckEntries removed %q, want nothing removed", r.Removed)
	}
	// The renamed file matches no rule, so the next check passes.
	if r := checkEntriesOK(t, root); r.Changed() || r.Failed() {
		t.Errorf("second CheckEntries = %+v, want no change", r)
	}
}

func TestCheckEntriesQuarantinesUntrustedRepo(t *testing.T) {
	root := newEntriesRoot(t)
	repo := filepath.Join(root, "repos", "x.repo")
	writeFile(t, repo, "- name: x")
	setDescriptor(t, repo, usersOwner)
	r := checkEntriesOK(t, root)
	checkQuarantined(t, r, repo, "- name: x")
	// This is the pattern that repo.ConfigFiles reads.
	if got, err := filepath.Glob(filepath.Join(root, "repos", "*.repo")); err != nil || len(got) > 0 {
		t.Errorf("Glob(*.repo) = %q, %v; want no repo files", got, err)
	}
}

func TestCheckEntriesFailsOnUntrustedDatabase(t *testing.T) {
	for _, name := range []string{"googet.db", "googet.db-journal", "googet.db-wal", "googet.db-shm", "googet.state", "googet.state.bak"} {
		t.Run(name, func(t *testing.T) {
			root := newEntriesRoot(t)
			path := filepath.Join(root, name)
			writeFile(t, path, "data")
			setDescriptor(t, path, usersOwner)
			before := snapshot(t, path)
			r := checkEntriesOK(t, root)
			if r.Changed() || len(r.Failures) != 1 || !strings.Contains(r.Failures[0], path) || !strings.Contains(r.Failures[0], sidUsers) {
				t.Errorf("CheckEntries = %+v, want one failure about %q and %s and no change", r, path, sidUsers)
			}
			checkContent(t, path, "data")
			checkSnapshot(t, path, before)
		})
	}
}

func TestCheckEntriesRemovesUntrustedLockAndLogs(t *testing.T) {
	root := newEntriesRoot(t)
	var paths []string
	for _, name := range []string{"googet.lock", "googet.log", "googet.log.old", "googet.log.old.2"} {
		p := filepath.Join(root, name)
		writeFile(t, p, "1234")
		setDescriptor(t, p, usersOwner)
		paths = append(paths, p)
	}
	r := checkEntriesOK(t, root)
	if diff := cmp.Diff(sortedCopy(paths), sortedCopy(r.Removed)); diff != "" || r.Failed() {
		t.Errorf("CheckEntries = %+v, want the lock and logs removed and no failure; Removed mismatch (-want +got):\n%s", r, diff)
	}
	for _, p := range paths {
		checkMissing(t, p)
	}
}

func TestCheckEntriesRemovesUntrustedCacheEntries(t *testing.T) {
	root := newEntriesRoot(t)
	cache := filepath.Join(root, "cache")
	pkg := filepath.Join(cache, "pkg.x86_64.1.0.goo")
	writeFile(t, pkg, "goo")
	setDescriptor(t, pkg, usersOwner)
	tree := filepath.Join(cache, "tree")
	mkdir(t, tree)
	mkdir(t, filepath.Join(tree, "sub"))
	readOnly := filepath.Join(tree, "sub", "file")
	writeFile(t, readOnly, "x")
	if err := os.Chmod(readOnly, 0444); err != nil {
		t.Fatal(err)
	}
	setDescriptor(t, tree, usersOwner)
	kept := filepath.Join(cache, "kept.goo")
	writeFile(t, kept, "kept")
	r := checkEntriesOK(t, root)
	if diff := cmp.Diff(sortedCopy([]string{pkg, tree}), sortedCopy(r.Removed)); diff != "" || r.Failed() {
		t.Errorf("CheckEntries = %+v, want the untrusted cache entries removed and no failure; Removed mismatch (-want +got):\n%s", r, diff)
	}
	checkMissing(t, pkg)
	checkMissing(t, tree)
	checkContent(t, kept, "kept")
}

func TestCheckEntriesRemovesLinks(t *testing.T) {
	root := newEntriesRoot(t)
	target := t.TempDir()
	sentinel := filepath.Join(target, "sentinel.repo")
	writeFile(t, sentinel, "- name: x")
	targetBefore := snapshot(t, target)
	sentinelBefore := snapshot(t, sentinel)
	repoLink := filepath.Join(root, "repos", "linked.repo")
	otherLink := filepath.Join(root, "repos", "other")
	cacheLink := filepath.Join(root, "cache", "linked")
	for _, l := range []string{repoLink, otherLink, cacheLink} {
		mklink(t, l, target)
	}
	fileLink := filepath.Join(root, "cache", "file.goo")
	if out, err := exec.Command("cmd", "/c", "mklink", fileLink, sentinel).CombinedOutput(); err != nil {
		t.Fatalf("mklink %q %q: %v\n%s", fileLink, sentinel, err, out)
	}
	r := checkEntriesOK(t, root)
	want := []string{repoLink, otherLink, fileLink, cacheLink}
	if diff := cmp.Diff(sortedCopy(want), sortedCopy(r.Removed)); diff != "" {
		t.Errorf("CheckEntries Removed mismatch (-want +got):\n%s", diff)
	}
	if len(r.Failures) != 1 || !strings.Contains(r.Failures[0], repoLink) {
		t.Errorf("CheckEntries failures = %q, want one about %q", r.Failures, repoLink)
	}
	for _, l := range want {
		checkMissing(t, l)
	}
	checkContent(t, sentinel, "- name: x")
	checkSnapshot(t, target, targetBefore)
	checkSnapshot(t, sentinel, sentinelBefore)
}

func TestCheckEntriesTreatsHardLinkAsUntrusted(t *testing.T) {
	root := newEntriesRoot(t)
	other := filepath.Join(t.TempDir(), "other")
	writeFile(t, other, "proxyserver: x")
	conf := filepath.Join(root, "googet.conf")
	if err := os.Link(other, conf); err != nil {
		t.Fatal(err)
	}
	r := checkEntriesOK(t, root)
	checkQuarantined(t, r, conf, "proxyserver: x")
	if !strings.Contains(r.Failures[0], "2 hard links") {
		t.Errorf("CheckEntries failure = %q, want it to mention the hard links", r.Failures[0])
	}
	checkContent(t, other, "proxyserver: x")
}

func TestCheckEntriesTreatsUsersWriteACEAsUntrusted(t *testing.T) {
	root := newEntriesRoot(t)
	conf := filepath.Join(root, "googet.conf")
	writeFile(t, conf, "x")
	setDescriptor(t, conf, "O:BAD:AI(A;;0x1301bf;;;BU)")
	if s, _ := descriptor(t, conf); s.OwnerSID != sidAdministrators {
		t.Fatalf("precondition: owner of %q = %s, want %s", conf, s.OwnerSID, sidAdministrators)
	}
	r := checkEntriesOK(t, root)
	checkQuarantined(t, r, conf, "x")
	if !strings.Contains(r.Failures[0], sidUsers) {
		t.Errorf("CheckEntries failure = %q, want it to mention %s", r.Failures[0], sidUsers)
	}
}

func TestCheckEntriesDistrustsLocalAccountOwner(t *testing.T) {
	root := newEntriesRoot(t)
	user := currentUserSID(t)
	if isTrustedOwner(user) {
		t.Skipf("the test runs as %s, which is already a trusted owner", user)
	}
	owner := "O:" + user
	conf := filepath.Join(root, "googet.conf")
	db := filepath.Join(root, "googet.db")
	lock := filepath.Join(root, "googet.lock")
	repo := filepath.Join(root, "repos", "x.repo")
	cache := filepath.Join(root, "cache", "x.goo")
	for _, p := range []string{conf, db, lock, repo, cache} {
		writeFile(t, p, "x")
		setDescriptor(t, p, owner)
	}
	r := checkEntriesOK(t, root)
	if diff := cmp.Diff(sortedCopy([]string{lock, cache}), sortedCopy(r.Removed)); diff != "" {
		t.Errorf("CheckEntries Removed mismatch (-want +got):\n%s", diff)
	}
	if _, ok := r.Quarantined[conf]; !ok {
		t.Errorf("CheckEntries = %+v, want %q quarantined", r, conf)
	}
	if _, ok := r.Quarantined[repo]; !ok {
		t.Errorf("CheckEntries = %+v, want %q quarantined", r, repo)
	}
	if len(r.Failures) != 3 {
		t.Errorf("CheckEntries failures = %q, want 3 (conf, repo, db)", r.Failures)
	}
	checkContent(t, db, "x")
	checkMissing(t, lock)
	checkMissing(t, cache)
}

func TestCheckEntriesLeavesHealthyRootUnchanged(t *testing.T) {
	root := newEntriesRoot(t)
	var paths []string
	for _, name := range []string{"googet.conf", "googet.db", "googet.db-journal", "googet.lock", "googet.log", "googet.log.old", "googet.state", `repos\x.repo`, `repos\notes.txt`, `cache\x.goo`} {
		p := filepath.Join(root, name)
		writeFile(t, p, "x")
		paths = append(paths, p)
	}
	mkdir(t, filepath.Join(root, "cache", "dir"))
	paths = append(paths, root, filepath.Join(root, "repos"), filepath.Join(root, "cache"), filepath.Join(root, "cache", "dir"))
	var before []fileSnapshot
	for _, p := range paths {
		before = append(before, snapshot(t, p))
	}
	if r := checkEntriesOK(t, root); r.Changed() || r.Failed() {
		t.Errorf("CheckEntries = %+v, want no change", r)
	}
	for i, p := range paths {
		checkSnapshot(t, p, before[i])
	}
}

func TestCheckEntriesWithoutRoot(t *testing.T) {
	requireElevated(t)
	root := filepath.Join(t.TempDir(), "googet")
	if r, err := CheckEntries(root, defaultEntryPolicy()); err == nil {
		t.Errorf("CheckEntries(%q) = %+v, want an error for a missing root", root, r)
	}
}

func TestCheckEntriesQuarantineNameCollisionDoesNotOverwrite(t *testing.T) {
	root := newEntriesRoot(t)
	origNow := now
	fixed := time.Unix(0, 9999)
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = origNow })

	conf := filepath.Join(root, "googet.conf")
	writeFile(t, conf, "incoming")
	setDescriptor(t, conf, usersOwner)

	existing := quarantinePath(conf, fixed)
	writeFile(t, existing, "existing")
	before := snapshot(t, existing)

	if r, err := CheckEntries(root, defaultEntryPolicy()); err == nil {
		t.Fatalf("CheckEntries with colliding target %q = %+v, want an error", existing, r)
	}
	checkContent(t, existing, "existing")
	checkSnapshot(t, existing, before)
	checkContent(t, conf, "incoming")
}

func TestCheckEntriesFileIDMismatchStopsRenameAndRemove(t *testing.T) {
	root := newEntriesRoot(t)
	conf := filepath.Join(root, "googet.conf")
	writeFile(t, conf, "v1")
	setDescriptor(t, conf, usersOwner)

	var info *entryInfo
	if err := withPrivileges(func() error {
		var err error
		info, err = inspectEntry(conf)
		return err
	}); err != nil || info == nil {
		t.Fatalf("inspectEntry(%q) = %v, %v; want entryInfo", conf, info, err)
	}

	// Replace the file so its volume file ID no longer matches info.
	if err := os.Remove(conf); err != nil {
		t.Fatal(err)
	}
	writeFile(t, conf, "v2")

	if err := withPrivileges(func() error {
		return quarantine(conf, info, "googet.conf.untrusted-1")
	}); err == nil || !strings.Contains(err.Error(), "changed while googet checked it") {
		t.Errorf("quarantine after file replacement = %v, want file-ID mismatch error", err)
	}
	checkContent(t, conf, "v2")

	if err := withPrivileges(func() error {
		return remove(conf, info)
	}); err == nil || !strings.Contains(err.Error(), "changed while googet checked it") {
		t.Errorf("remove after file replacement = %v, want file-ID mismatch error", err)
	}
	checkContent(t, conf, "v2")

	// Also verify openSame rejects a matching file ID when IsDir or IsLink
	// differs from what inspectEntry recorded.
	var current *entryInfo
	if err := withPrivileges(func() error {
		var err error
		current, err = inspectEntry(conf)
		return err
	}); err != nil || current == nil {
		t.Fatalf("inspectEntry(%q) = %v, %v; want entryInfo", conf, current, err)
	}
	for _, tc := range []struct {
		desc   string
		mutate func(*entryInfo)
	}{
		{"IsDir mismatch", func(e *entryInfo) { e.state.IsDir = true }},
		{"IsLink mismatch", func(e *entryInfo) { e.state.IsLink = true }},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			drifted := *current
			tc.mutate(&drifted)
			if err := withPrivileges(func() error {
				return quarantine(conf, &drifted, "googet.conf.untrusted-2")
			}); err == nil || !strings.Contains(err.Error(), "changed while googet checked it") {
				t.Errorf("quarantine with %s = %v, want type mismatch error", tc.desc, err)
			}
			checkContent(t, conf, "v2")
			if err := withPrivileges(func() error {
				return remove(conf, &drifted)
			}); err == nil || !strings.Contains(err.Error(), "changed while googet checked it") {
				t.Errorf("remove with %s = %v, want type mismatch error", tc.desc, err)
			}
			checkContent(t, conf, "v2")
		})
	}
}

func TestCheckEntriesRemovesUntrustedCacheTreeWithNestedLinks(t *testing.T) {
	root := newEntriesRoot(t)
	targetDir := t.TempDir()
	sentinel := filepath.Join(targetDir, "sentinel.txt")
	writeFile(t, sentinel, "keep")
	targetBefore := snapshot(t, targetDir)
	sentinelBefore := snapshot(t, sentinel)

	cache := filepath.Join(root, "cache")
	tree := filepath.Join(cache, "tree")
	sub := filepath.Join(tree, "sub")
	mkdir(t, tree)
	mkdir(t, sub)
	writeFile(t, filepath.Join(sub, "plain.txt"), "x")
	mklink(t, filepath.Join(sub, "nested_junction"), targetDir)
	if out, err := exec.Command("cmd", "/c", "mklink", "/D", filepath.Join(sub, "nested_dirlink"), targetDir).CombinedOutput(); err != nil {
		t.Fatalf("mklink /D: %v\n%s", err, out)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", filepath.Join(sub, "nested_filelink"), sentinel).CombinedOutput(); err != nil {
		t.Fatalf("mklink file: %v\n%s", err, out)
	}
	setDescriptor(t, tree, usersOwner)

	r := checkEntriesOK(t, root)
	if diff := cmp.Diff([]string{tree}, r.Removed); diff != "" || r.Failed() {
		t.Errorf("CheckEntries = %+v, want %q removed with no failure; Removed mismatch (-want +got):\n%s", r, tree, diff)
	}
	checkMissing(t, tree)
	checkContent(t, sentinel, "keep")
	checkSnapshot(t, targetDir, targetBefore)
	checkSnapshot(t, sentinel, sentinelBefore)
}

func TestRemoveDirectoryBlocksConcurrentRename(t *testing.T) {
	root := newEntriesRoot(t)
	cache := filepath.Join(root, "cache")
	tree := filepath.Join(cache, "tree")
	mkdir(t, tree)
	writeFile(t, filepath.Join(tree, "child.txt"), "x")
	setDescriptor(t, tree, usersOwner)

	access, share := removeAccess(true)
	if share&windows.FILE_SHARE_DELETE != 0 {
		t.Fatalf("removeAccess(true) share = %#x, want FILE_SHARE_DELETE omitted", share)
	}

	if err := withPrivileges(func() error {
		info, err := inspectEntry(tree)
		if err != nil {
			return err
		}
		h, err := openSame(tree, info, access, share)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(h)
		if err := os.Rename(tree, filepath.Join(cache, "renamed")); err == nil {
			t.Errorf("os.Rename(%q) succeeded while tree handle was open without FILE_SHARE_DELETE", tree)
		}
		return removeOpen(tree, h)
	}); err != nil {
		t.Fatalf("removing tree: %v", err)
	}
	checkMissing(t, tree)
}

func TestCheckEntriesHardLinksOnLogAndDB(t *testing.T) {
	root := newEntriesRoot(t)
	sentinelDir := t.TempDir()
	logSentinel := filepath.Join(sentinelDir, "log_sentinel")
	dbSentinel := filepath.Join(sentinelDir, "db_sentinel")
	writeFile(t, logSentinel, "log-data")
	writeFile(t, dbSentinel, "db-data")
	logBefore := snapshot(t, logSentinel)
	dbBefore := snapshot(t, dbSentinel)

	logPath := filepath.Join(root, "googet.log")
	dbPath := filepath.Join(root, "googet.db")
	if err := os.Link(logSentinel, logPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(dbSentinel, dbPath); err != nil {
		t.Fatal(err)
	}

	r := checkEntriesOK(t, root)
	if diff := cmp.Diff([]string{logPath}, r.Removed); diff != "" {
		t.Errorf("CheckEntries Removed mismatch (-want +got):\n%s", diff)
	}
	checkMissing(t, logPath)
	if len(r.Failures) != 1 || !strings.Contains(r.Failures[0], dbPath) || !strings.Contains(r.Failures[0], "2 hard links") {
		t.Errorf("CheckEntries failures = %q, want one about %q and 2 hard links", r.Failures, dbPath)
	}
	checkContent(t, dbPath, "db-data")
	checkContent(t, logSentinel, "log-data")
	checkContent(t, dbSentinel, "db-data")
	checkSnapshot(t, logSentinel, logBefore)
	checkSnapshot(t, dbSentinel, dbBefore)
}

func TestCheckEntriesHeldLocks(t *testing.T) {
	t.Run("held trusted lock is kept", func(t *testing.T) {
		root := newEntriesRoot(t)
		lockPath := filepath.Join(root, "googet.lock")
		cleanup, err := ObtainLock(lockPath, time.Hour)
		if err != nil {
			t.Fatalf("ObtainLock(%q): %v", lockPath, err)
		}
		defer cleanup()

		r := checkEntriesOK(t, root)
		if r.Changed() || r.Failed() {
			t.Errorf("CheckEntries with held trusted lock = %+v, want no change and no failure", r)
		}
		if _, err := os.Lstat(lockPath); err != nil {
			t.Errorf("trusted lock file missing after CheckEntries: %v", err)
		}
	})

	t.Run("held untrusted lock fails closed", func(t *testing.T) {
		root := newEntriesRoot(t)
		lockPath := filepath.Join(root, "googet.lock")
		writeFile(t, lockPath, "99999")
		setDescriptor(t, lockPath, usersOwner)

		// os.OpenFile on Windows omits FILE_SHARE_DELETE, blocking removal.
		f, err := os.OpenFile(lockPath, os.O_RDWR, 0600)
		if err != nil {
			t.Fatalf("opening untrusted lock: %v", err)
		}
		defer f.Close()

		if r, err := CheckEntries(root, defaultEntryPolicy()); err == nil {
			t.Errorf("CheckEntries with held untrusted lock = %+v, want an error", r)
		}
	})
}

func TestCheckEntriesRefusesLinkOrFileAtRootAndSubdir(t *testing.T) {
	requireElevated(t)
	target := t.TempDir()
	sentinel := filepath.Join(target, "x.repo")
	writeFile(t, sentinel, "keep")
	targetBefore := snapshot(t, target)

	rootLink := filepath.Join(t.TempDir(), "root_link")
	mklink(t, rootLink, target)
	if r, err := CheckEntries(rootLink, defaultEntryPolicy()); err == nil {
		t.Errorf("CheckEntries on junction root = %+v, want an error", r)
	}
	checkSnapshot(t, target, targetBefore)

	root := newEntriesRoot(t)
	repos := filepath.Join(root, "repos")
	if err := os.Remove(repos); err != nil {
		t.Fatal(err)
	}
	mklink(t, repos, target)
	if r, err := CheckEntries(root, defaultEntryPolicy()); err == nil {
		t.Errorf("CheckEntries with junction repos = %+v, want an error", r)
	}
	checkSnapshot(t, target, targetBefore)
}

func TestClearReadOnly(t *testing.T) {
	requireElevated(t)
	p := filepath.Join(t.TempDir(), "ro.txt")
	writeFile(t, p, "x")
	if err := os.Chmod(p, 0444); err != nil {
		t.Fatal(err)
	}
	h, err := openNoFollow(p, changeAccess, shareAll)
	if err != nil {
		t.Fatalf("openNoFollow(%q): %v", p, err)
	}
	defer windows.CloseHandle(h)
	if err := clearReadOnly(h); err != nil {
		t.Fatalf("clearReadOnly(%q): %v", p, err)
	}
	var b fileBasicInfo
	if err := windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&b)), uint32(unsafe.Sizeof(b))); err != nil {
		t.Fatalf("GetFileInformationByHandleEx: %v", err)
	}
	if b.FileAttributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
		t.Errorf("FILE_ATTRIBUTE_READONLY still set after clearReadOnly: %#x", b.FileAttributes)
	}
}

const (
	// fsctlGetExternalBacking is FSCTL_GET_EXTERNAL_BACKING:
	// CTL_CODE(FILE_DEVICE_FILE_SYSTEM, 196, METHOD_BUFFERED, FILE_ANY_ACCESS).
	fsctlGetExternalBacking = 0x00090310
	// wofProviderFile is WOF_PROVIDER_FILE, the provider compact /exe uses.
	wofProviderFile = 2
	// fileProviderCompressionXpress4K is FILE_PROVIDER_COMPRESSION_XPRESS4K.
	fileProviderCompressionXpress4K = 0
	// ioReparseTagWOF is IO_REPARSE_TAG_WOF.
	ioReparseTagWOF uint32 = 0x80000017
)

// wofBacking returns the WOF provider and compression algorithm backing the
// file at path. It uses FSCTL_GET_EXTERNAL_BACKING, which wof.sys answers for
// the files it manages even though it hides their IO_REPARSE_TAG_WOF reparse
// point from user-mode attribute queries. It returns
// ERROR_OBJECT_NOT_EXTERNALLY_BACKED if the file isn't WOF-backed.
func wofBacking(path string) (provider, algorithm uint32, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES, shareAll, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return 0, 0, err
	}
	defer windows.CloseHandle(h)
	// The output is a WOF_EXTERNAL_INFO followed, for WOF_PROVIDER_FILE, by a
	// FILE_PROVIDER_EXTERNAL_INFO_V1. Other providers return more data, so
	// leave trailing room in the buffer.
	type wofExternalInfo struct {
		Version  uint32
		Provider uint32
	}
	type fileProviderExternalInfoV1 struct {
		Version   uint32
		Algorithm uint32
		Flags     uint32
	}
	var out struct {
		wof  wofExternalInfo
		file fileProviderExternalInfoV1
		pad  [11]uint32
	}
	var n uint32
	if err := windows.DeviceIoControl(h, fsctlGetExternalBacking, nil, 0, (*byte)(unsafe.Pointer(&out)), uint32(unsafe.Sizeof(out)), &n, nil); err != nil {
		return 0, 0, err
	}
	if wantMin := uint32(unsafe.Sizeof(out.wof)); n < wantMin {
		return 0, 0, fmt.Errorf("FSCTL_GET_EXTERNAL_BACKING returned %d bytes, want at least %d", n, wantMin)
	}
	if out.wof.Provider != wofProviderFile {
		return out.wof.Provider, 0, nil
	}
	if wantMin := uint32(unsafe.Sizeof(out.wof) + unsafe.Sizeof(out.file)); n < wantMin {
		return 0, 0, fmt.Errorf("FSCTL_GET_EXTERNAL_BACKING returned %d bytes for WOF_PROVIDER_FILE, want at least %d", n, wantMin)
	}
	return out.wof.Provider, out.file.Algorithm, nil
}

func TestCheckEntriesWOFAndSymlinkAndPreOpenedWriter(t *testing.T) {
	t.Run("non-surrogate reparse point is treated as regular", func(t *testing.T) {
		requireElevated(t)
		// AF_UNIX socket paths are limited to 108 bytes on Windows, so keep the
		// temporary directory path short.
		tmp, err := os.MkdirTemp("", "gg")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		root := filepath.Join(tmp, "g")
		prepareRoot(t, root)
		logPath := filepath.Join(root, "googet.log")
		ln, err := net.Listen("unix", logPath)
		if err != nil {
			t.Fatalf("net.Listen(unix, %q): %v", logPath, err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		if err := ln.Close(); err != nil {
			t.Fatalf("closing unix listener: %v", err)
		}
		// Verify that Windows exposes FILE_ATTRIBUTE_REPARSE_POINT with a
		// non-surrogate tag (IO_REPARSE_TAG_AF_UNIX = 0x80000023) so this test
		// exercises isNameSurrogateReparse in both listDir and entryType.
		var tagInfo fileAttributeTagInfo
		h, err := openNoFollow(logPath, inspectAccess, shareAll)
		if err != nil {
			t.Fatalf("openNoFollow(%q): %v", logPath, err)
		}
		err = windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&tagInfo)), uint32(unsafe.Sizeof(tagInfo)))
		windows.CloseHandle(h)
		if err != nil {
			t.Fatalf("GetFileInformationByHandleEx(%q): %v", logPath, err)
		}
		const ioReparseTagAFUnix uint32 = 0x80000023
		if tagInfo.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 || tagInfo.ReparseTag != ioReparseTagAFUnix {
			t.Fatalf("precondition: %q attrs=%#x tag=%#x, want AF_UNIX reparse point (%#x)", logPath, tagInfo.FileAttributes, tagInfo.ReparseTag, ioReparseTagAFUnix)
		}
		if isNameSurrogateReparse(tagInfo.FileAttributes, tagInfo.ReparseTag) {
			t.Fatalf("precondition: isNameSurrogateReparse(%#x, %#x) = true, want false", tagInfo.FileAttributes, tagInfo.ReparseTag)
		}

		if r := checkEntriesOK(t, root); r.Changed() || r.Failed() {
			t.Errorf("CheckEntries on trusted non-surrogate reparse point = %+v, want no change and no failure", r)
		}
		if _, err := os.Lstat(logPath); err != nil {
			t.Errorf("trusted non-surrogate reparse point %q missing: %v", logPath, err)
		}

		// An untrusted non-surrogate reparse point is still removed cleanly.
		bu, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
		if err != nil {
			t.Fatalf("CreateWellKnownSid(Users): %v", err)
		}
		if err := withPrivileges(func() error {
			oh, err := openNoFollow(logPath, windows.WRITE_OWNER, shareAll)
			if err != nil {
				return err
			}
			defer windows.CloseHandle(oh)
			return windows.SetSecurityInfo(oh, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, bu, nil, nil, nil)
		}); err != nil {
			t.Fatalf("setting Users owner on %q: %v", logPath, err)
		}
		if r := checkEntriesOK(t, root); !slices.Equal(r.Removed, []string{logPath}) || r.Failed() {
			t.Errorf("CheckEntries on untrusted non-surrogate reparse point = %+v, want %q removed and no failure", r, logPath)
		}
		checkMissing(t, logPath)
	})

	t.Run("WOF-compressed log is treated as regular", func(t *testing.T) {
		root := newEntriesRoot(t)
		logPath := filepath.Join(root, "googet.log")
		content := strings.Repeat("googet log line for WOF compression\n", 2048)
		writeFile(t, logPath, content)
		out, err := exec.Command("compact", "/c", "/f", "/exe:xpress4k", logPath).CombinedOutput()
		if err != nil {
			t.Fatalf("compact /c /f /exe:xpress4k %q: %v\n%s", logPath, err, out)
		}
		// Check that compact applied WOF compression, so that the rest of this
		// subtest exercises the WOF path rather than a plain file.
		provider, algorithm, err := wofBacking(logPath)
		switch {
		case errors.Is(err, windows.ERROR_OBJECT_NOT_EXTERNALLY_BACKED), errors.Is(err, windows.ERROR_INVALID_FUNCTION), errors.Is(err, windows.ERROR_NOT_SUPPORTED):
			t.Skipf("compact succeeded but %q isn't WOF-compressed (%v), so this volume can't exercise the WOF path; compact output:\n%s", logPath, err, out)
		case err != nil:
			t.Fatalf("wofBacking(%q): %v", logPath, err)
		case provider != wofProviderFile || algorithm != fileProviderCompressionXpress4K:
			t.Fatalf("wofBacking(%q) = provider %d, algorithm %d; want WOF_PROVIDER_FILE (%d) with XPRESS4K (%d)", logPath, provider, algorithm, wofProviderFile, fileProviderCompressionXpress4K)
		}
		// wof.sys usually hides FILE_ATTRIBUTE_REPARSE_POINT on the files it
		// manages, so CheckEntries sees a regular file. If the attribute is
		// visible, it must carry the non-surrogate IO_REPARSE_TAG_WOF.
		h, err := openNoFollow(logPath, inspectAccess, shareAll)
		if err != nil {
			t.Fatalf("openNoFollow(%q): %v", logPath, err)
		}
		var tagInfo fileAttributeTagInfo
		err = windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&tagInfo)), uint32(unsafe.Sizeof(tagInfo)))
		windows.CloseHandle(h)
		if err != nil {
			t.Fatalf("GetFileInformationByHandleEx(%q): %v", logPath, err)
		}
		if tagInfo.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
			t.Logf("%q: FILE_ATTRIBUTE_REPARSE_POINT is hidden by wof.sys (attrs=%#x)", logPath, tagInfo.FileAttributes)
		} else if tagInfo.ReparseTag != ioReparseTagWOF || isNameSurrogateReparse(tagInfo.FileAttributes, tagInfo.ReparseTag) {
			t.Fatalf("%q: attrs=%#x tag=%#x, want the non-surrogate IO_REPARSE_TAG_WOF (%#x)", logPath, tagInfo.FileAttributes, tagInfo.ReparseTag, ioReparseTagWOF)
		}

		if r := checkEntriesOK(t, root); r.Changed() || r.Failed() {
			t.Errorf("CheckEntries on trusted WOF-compressed log = %+v, want no change and no failure", r)
		}
		checkContent(t, logPath, content)
		if provider, algorithm, err := wofBacking(logPath); err != nil || provider != wofProviderFile || algorithm != fileProviderCompressionXpress4K {
			t.Errorf("after CheckEntries, wofBacking(%q) = provider %d, algorithm %d, error %v; want WOF_PROVIDER_FILE (%d) with XPRESS4K (%d)", logPath, provider, algorithm, err, wofProviderFile, fileProviderCompressionXpress4K)
		}

		// An untrusted WOF-compressed log is still removed cleanly.
		setDescriptor(t, logPath, usersOwner)
		if r := checkEntriesOK(t, root); !slices.Equal(r.Removed, []string{logPath}) || r.Failed() {
			t.Errorf("CheckEntries on untrusted WOF-compressed log = %+v, want %q removed and no failure", r, logPath)
		}
		checkMissing(t, logPath)
	})

	t.Run("symlinked log is removed without touching target", func(t *testing.T) {
		root := newEntriesRoot(t)
		target := filepath.Join(t.TempDir(), "target.log")
		writeFile(t, target, "keep")
		before := snapshot(t, target)
		logPath := filepath.Join(root, "googet.log")
		if out, err := exec.Command("cmd", "/c", "mklink", logPath, target).CombinedOutput(); err != nil {
			t.Fatalf("mklink %q %q: %v\n%s", logPath, target, err, out)
		}
		r := checkEntriesOK(t, root)
		if !slices.Equal(r.Removed, []string{logPath}) || r.Failed() {
			t.Errorf("CheckEntries on symlinked log = %+v, want %q removed and no failure", r, logPath)
		}
		checkMissing(t, logPath)
		checkContent(t, target, "keep")
		checkSnapshot(t, target, before)
	})

	t.Run("pre-opened writer is isolated when copying to a new file or removing", func(t *testing.T) {
		root := newEntriesRoot(t)
		conf := filepath.Join(root, "googet.conf")
		writeFile(t, conf, "progress: true\n")
		setDescriptor(t, conf, usersOwner)
		logPath := filepath.Join(root, "googet.log")
		writeFile(t, logPath, "initial\n")
		setDescriptor(t, logPath, usersOwner)

		openSharedWriter := func(p string) windows.Handle {
			t.Helper()
			u, err := windows.UTF16PtrFromString(p)
			if err != nil {
				t.Fatal(err)
			}
			h, err := windows.CreateFile(u, windows.FILE_APPEND_DATA, shareAll, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
			if err != nil {
				t.Fatalf("opening shared writer for %q: %v", p, err)
			}
			t.Cleanup(func() { windows.CloseHandle(h) })
			return h
		}
		confWriter := openSharedWriter(conf)
		logWriter := openSharedWriter(logPath)

		r := checkEntriesOK(t, root)
		checkQuarantined(t, r, conf, "progress: true\n")
		if !strings.Contains(r.Failures[0], "copy its contents to a new file") || strings.Contains(r.Failures[0], "rename it back") {
			t.Errorf("quarantine failure = %q, want copy-to-new-file guidance and no rename-back guidance", r.Failures[0])
		}
		if !slices.Equal(r.Removed, []string{logPath}) {
			t.Errorf("CheckEntries Removed = %q, want [%q]", r.Removed, logPath)
		}
		checkMissing(t, logPath)

		// Copying quarantined contents to a new file creates a distinct file
		// object, so later writes on the pre-opened handle cannot change it.
		b, err := os.ReadFile(r.Quarantined[conf])
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, conf, string(b))
		writeFile(t, logPath, "fresh\n")

		var written uint32
		if err := windows.WriteFile(confWriter, []byte("extra\n"), &written, nil); err != nil {
			t.Fatalf("writing through pre-opened conf handle: %v", err)
		}
		if err := windows.WriteFile(logWriter, []byte("extra\n"), &written, nil); err != nil {
			t.Fatalf("writing through pre-opened log handle: %v", err)
		}
		checkContent(t, conf, "progress: true\n")
		checkContent(t, logPath, "fresh\n")
		if r := checkEntriesOK(t, root); r.Changed() || r.Failed() {
			t.Errorf("CheckEntries after creating fresh files = %+v, want clean", r)
		}
	})
}
