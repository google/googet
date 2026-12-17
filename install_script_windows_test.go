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
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/google/go-cmp/cmp"
	"github.com/google/googet/v3/goolib"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// smokeKinds add a FullLanguage subset, with both ways of starting a script,
// to constrainedKinds.
var smokeKinds = []runnerKind{constrainedCommand, fullCommand, fullFile}

// icacls.exe trustee arguments for the trustees of canonicalRootACEs.
const (
	administratorsArg = "*S-1-5-32-544"
	systemArg         = "*S-1-5-18"
	usersArg          = "*S-1-5-32-545"
)

// canonicalGrants are the icacls.exe arguments that grant canonicalRootACEs.
var canonicalGrants = []string{administratorsArg + ":(OI)(CI)F", systemArg + ":(OI)(CI)F", usersArg + ":(OI)(CI)RX"}

// canonicalRootDACL is the DACL install.ps1 sets on the GooGet root.
var canonicalRootDACL = "D:P" + strings.Join(canonicalRootACEs, "")

// inheritedRootACEs returns the entries that a child directory (flags
// "OICIID") or file (flags "ID") inherits from a canonical root.
func inheritedRootACEs(flags string) []string {
	var aces []string
	for _, ace := range canonicalRootACEs {
		aces = append(aces, strings.Replace(ace, ";OICI;", ";"+flags+";", 1))
	}
	return aces
}

// requireElevated skips the test when the process is not elevated, except on
// GitHub Actions, where the runners are elevated and a skip would hide a
// failure.
func requireElevated(t *testing.T) {
	t.Helper()
	if windows.GetCurrentProcessToken().IsElevated() {
		return
	}
	if onGitHubActions() {
		t.Fatal("install.ps1 tests must run elevated on GitHub Actions")
	}
	t.Skip("install.ps1 tests require an elevated process")
}

// onGitHubActions reports whether the tests run on a GitHub Actions runner,
// which is discarded after the job.
func onGitHubActions() bool {
	return os.Getenv("GITHUB_ACTIONS") != ""
}

// runInstallScript runs install.ps1 in r against root, leaving the machine
// environment unchanged.
func runInstallScript(t *testing.T, r scriptRunner, root string) (string, error) {
	t.Helper()
	return r.invoke(t, nil, installScriptPath(t), "-GooGetRoot", root, "-SkipEnvironment")
}

// checkNoLanguageError fails the test if out reports that PowerShell blocked
// a construct of install.ps1, rather than install.ps1 reporting a problem.
func checkNoLanguageError(t *testing.T, out string) {
	t.Helper()
	normalized := strings.ToLower(strings.Join(strings.Fields(out), " "))
	for _, s := range []string{"core types", "language mode"} {
		if strings.Contains(normalized, s) {
			t.Errorf("install.ps1 output reports a language mode error (%q):\n%s", s, out)
		}
	}
}

// ownerAndDACL returns the owner and DACL of path in SDDL form.
func ownerAndDACL(t *testing.T, path string) string {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(%q): %v", path, err)
	}
	return sd.String()
}

// parseOwnerAndDACL splits an SDDL string of the form O:<owner>D:<flags><aces>
// into its owner, DACL flags and access control entries.
func parseOwnerAndDACL(sddl string) (owner, flags string, aces []string, err error) {
	rest, ok := strings.CutPrefix(sddl, "O:")
	if !ok {
		return "", "", nil, fmt.Errorf("no owner in %q", sddl)
	}
	owner, dacl, ok := strings.Cut(rest, "D:")
	if !ok {
		return "", "", nil, fmt.Errorf("no DACL in %q", sddl)
	}
	flags, entries, _ := strings.Cut(dacl, "(")
	if entries != "" {
		for _, e := range strings.SplitAfter("("+entries, ")") {
			if e != "" {
				aces = append(aces, e)
			}
		}
	}
	return owner, flags, aces, nil
}

// verifyInheritedFileSDDL checks that sddl has owner BA, an unprotected DACL,
// and exactly the ACEs inherited from a canonical root.
func verifyInheritedFileSDDL(sddl string) error {
	owner, flags, aces, err := parseOwnerAndDACL(sddl)
	if err != nil {
		return err
	}
	wantInherited := [][]string{inheritedRootACEs("ID"), inheritedRootACEs("OICIID")}
	slices.Sort(aces)
	if owner != "BA" || strings.Contains(flags, "P") || !slices.ContainsFunc(wantInherited, func(w []string) bool {
		return slices.Equal(aces, slices.Sorted(slices.Values(w)))
	}) {
		return fmt.Errorf("got %s, want owner BA and inherited canonical ACEs %q", sddl, wantInherited)
	}
	return nil
}

// aceTypeAndTrustee returns the type and trustee fields of an access control
// entry in SDDL form.
func aceTypeAndTrustee(ace string) (string, string) {
	fields := strings.Split(strings.Trim(ace, "()"), ";")
	if len(fields) < 6 {
		return "", ""
	}
	return fields[0], fields[5]
}

// checkCanonicalRoot checks that root has the owner Administrators and a
// protected DACL with the canonical entries and the entries extra.
func checkCanonicalRoot(t *testing.T, root string, extra ...string) {
	t.Helper()
	sddl := ownerAndDACL(t, root)
	t.Logf("%s: %s", root, sddl)
	owner, flags, aces, err := parseOwnerAndDACL(sddl)
	if err != nil {
		t.Fatal(err)
	}
	if owner != "BA" {
		t.Errorf("owner of %s = %q, want BA", root, owner)
	}
	if !strings.Contains(flags, "P") {
		t.Errorf("DACL flags of %s = %q, want protected (P)", root, flags)
	}
	slices.Sort(aces)
	want := slices.Sorted(slices.Values(append(slices.Clone(canonicalRootACEs), extra...)))
	if diff := cmp.Diff(want, aces); diff != "" {
		t.Errorf("DACL entries of %s mismatch (-want +got):\n%s", root, diff)
	}
}

// checkEmptyDir fails the test unless dir has no entries.
func checkEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("%s has entries %q, want none", dir, names)
	}
}

// makeJunction creates a directory junction at link pointing to target and
// removes it before the enclosing temporary directories are removed.
func makeJunction(t *testing.T, link, target string) {
	t.Helper()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J %s %s: %v\n%s", link, target, err, out)
	}
	t.Cleanup(func() {
		if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("removing junction %s: %v", link, err)
		}
	})
}

// makeSymlink creates a file symbolic link at link pointing to target and
// removes it before the enclosing temporary directories are removed.
func makeSymlink(t *testing.T, link, target string) {
	t.Helper()
	if out, err := exec.Command("cmd", "/c", "mklink", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink %s %s: %v\n%s", link, target, err, out)
	}
	t.Cleanup(func() {
		if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("removing symlink %s: %v", link, err)
		}
	})
}

// makeDirSymlink creates a directory symbolic link at link pointing to target
// and removes it before the enclosing temporary directories are removed.
func makeDirSymlink(t *testing.T, link, target string) {
	t.Helper()
	if out, err := exec.Command("cmd", "/c", "mklink", "/D", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /D %s %s: %v\n%s", link, target, err, out)
	}
	t.Cleanup(func() {
		if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("removing directory symlink %s: %v", link, err)
		}
	})
}

func isReparsePoint(t *testing.T, path string) bool {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	attrs, err := windows.GetFileAttributes(p)
	if err != nil {
		t.Fatalf("GetFileAttributes(%q): %v", path, err)
	}
	return attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

// fileTimes returns the last write and change times of path without
// following a reparse point. Writing a security descriptor updates the
// change time.
func fileTimes(t *testing.T, path string) [2]int64 {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		t.Fatalf("CreateFile(%q): %v", path, err)
	}
	defer windows.CloseHandle(h)
	// info has the layout of FILE_BASIC_INFO.
	var info struct {
		creationTime, lastAccessTime, lastWriteTime, changeTime int64
		fileAttributes, _                                       uint32
	}
	if err := windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		t.Fatalf("GetFileInformationByHandleEx(%q): %v", path, err)
	}
	return [2]int64{info.lastWriteTime, info.changeTime}
}

// withPrivilege runs fn on a locked OS thread that impersonates the process
// with the named privilege enabled. The process token, and so the token of
// any child process, is left unchanged.
func withPrivilege(t *testing.T, name string, fn func()) {
	t.Helper()
	runtime.LockOSThread()
	if err := windows.ImpersonateSelf(windows.SecurityImpersonation); err != nil {
		runtime.UnlockOSThread()
		t.Fatalf("ImpersonateSelf: %v", err)
	}
	defer func() {
		if err := windows.RevertToSelf(); err != nil {
			// The thread stays locked so that it exits with the goroutine.
			t.Errorf("RevertToSelf: %v", err)
			return
		}
		runtime.UnlockOSThread()
	}()
	var token windows.Token
	if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, false, &token); err != nil {
		t.Fatalf("OpenThreadToken: %v", err)
	}
	defer token.Close()
	var luid windows.LUID
	if err := windows.LookupPrivilegeValue(nil, windows.StringToUTF16Ptr(name), &luid); err != nil {
		t.Fatalf("LookupPrivilegeValue(%s): %v", name, err)
	}
	privileges := windows.Tokenprivileges{
		PrivilegeCount: 1,
		Privileges:     [1]windows.LUIDAndAttributes{{Luid: luid, Attributes: windows.SE_PRIVILEGE_ENABLED}},
	}
	if err := windows.AdjustTokenPrivileges(token, false, &privileges, 0, nil, nil); err != nil {
		t.Fatalf("AdjustTokenPrivileges(%s): %v", name, err)
	}
	fn()
}

// setSecurity sets the owner and, if dacl is not empty, the DACL of path from
// SDDL, for example setSecurity(t, path, "BU", "D:P(A;;FA;;;BU)"). A DACL with
// the P flag, or a NULL DACL ("D:NO_ACCESS_CONTROL"), is set as protected.
// SeRestorePrivilege is enabled so that any owner can be set.
func setSecurity(t *testing.T, path, owner, dacl string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString("O:" + owner + dacl)
	if err != nil {
		t.Fatalf("SecurityDescriptorFromString(%q): %v", "O:"+owner+dacl, err)
	}
	ownerSID, _, err := sd.Owner()
	if err != nil {
		t.Fatal(err)
	}
	info := windows.SECURITY_INFORMATION(windows.OWNER_SECURITY_INFORMATION)
	var acl *windows.ACL
	if dacl != "" {
		if acl, _, err = sd.DACL(); err != nil {
			t.Fatal(err)
		}
		control, _, err := sd.Control()
		if err != nil {
			t.Fatal(err)
		}
		info |= windows.DACL_SECURITY_INFORMATION
		if acl == nil || control&windows.SE_DACL_PROTECTED != 0 {
			info |= windows.PROTECTED_DACL_SECURITY_INFORMATION
		} else {
			info |= windows.UNPROTECTED_DACL_SECURITY_INFORMATION
		}
	}
	withPrivilege(t, "SeRestorePrivilege", func() {
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, info, ownerSID, nil, acl, nil); err != nil {
			t.Fatalf("SetNamedSecurityInfo(%q, %q): %v", path, "O:"+owner+dacl, err)
		}
	})
}

// resetSecurityOnCleanup gives path back to Administrators before the
// temporary directories are removed. A directory gets an inheritable entry
// that grants everyone full control, so that its children can be removed
// too, and a file gets a NULL DACL.
func resetSecurityOnCleanup(t *testing.T, path string) {
	t.Helper()
	t.Cleanup(func() {
		fi, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		dacl := "D:NO_ACCESS_CONTROL"
		if err == nil && fi.IsDir() {
			dacl = "D:P(A;OICI;FA;;;WD)"
		}
		setSecurity(t, path, "BA", dacl)
	})
}

// resetDirEntriesOnCleanup resets the security descriptor and file attributes
// of every entry in dir during test cleanup so temporary directories can be
// removed even when a test leaves restricted or read-only artifacts behind.
func resetDirEntriesOnCleanup(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, de := range entries {
			entryPath := filepath.Join(dir, de.Name())
			dacl := "D:NO_ACCESS_CONTROL"
			if de.IsDir() {
				dacl = "D:P(A;OICI;FA;;;WD)"
			}
			setSecurity(t, entryPath, "BA", dacl)
			if p16, err := windows.UTF16PtrFromString(entryPath); err != nil {
				t.Errorf("UTF16PtrFromString(%q): %v", entryPath, err)
			} else if err := windows.SetFileAttributes(p16, windows.FILE_ATTRIBUTE_NORMAL); err != nil {
				t.Errorf("restoring attributes on %q: %v", entryPath, err)
			}
		}
	})
}

// isRepairSibling reports whether path is a direct child of dir whose base name
// starts with prefix (matched case-insensitively).
func isRepairSibling(path, dir, prefix string) bool {
	return strings.EqualFold(filepath.Dir(path), dir) &&
		strings.HasPrefix(strings.ToLower(filepath.Base(path)), strings.ToLower(prefix))
}

// verifyIsolatedResetSteps verifies that steps ran successful /setowner
// followed by /reset on the same moved-aside repair artifact matching
// artifactPrefix in livePath's directory and never targeted livePath in place.
// It returns the matched artifact path.
func verifyIsolatedResetSteps(steps []permissionStep, livePath, artifactPrefix string) (string, error) {
	dir := filepath.Dir(livePath)
	var setOwnerPath, resetPath string
	setOwnerIdx, resetIdx := -1, -1
	for i, s := range steps {
		if s.Label != "icacls" || len(s.Args) < 2 {
			continue
		}
		target := s.Args[0]
		if strings.EqualFold(target, livePath) {
			return "", fmt.Errorf("icacls ran in place on live path %s: %v", livePath, s)
		}
		if !isRepairSibling(target, dir, artifactPrefix) {
			continue
		}
		if s.Exit != 0 {
			return "", fmt.Errorf("icacls failed on %s: %v", target, s)
		}
		switch s.Args[1] {
		case "/setowner":
			if setOwnerIdx >= 0 {
				return "", fmt.Errorf("unexpected duplicate /setowner on %s in steps %v", target, steps)
			}
			setOwnerPath, setOwnerIdx = target, i
		case "/reset":
			if resetIdx >= 0 {
				return "", fmt.Errorf("unexpected duplicate /reset on %s in steps %v", target, steps)
			}
			resetPath, resetIdx = target, i
		default:
			return "", fmt.Errorf("unexpected icacls action %q on %s in steps %v", s.Args[1], target, steps)
		}
	}
	if setOwnerIdx < 0 || resetIdx < 0 || setOwnerIdx >= resetIdx || !strings.EqualFold(setOwnerPath, resetPath) {
		return "", fmt.Errorf("steps = %v, want /setowner then /reset on the same %s* sibling in %s", steps, artifactPrefix, dir)
	}
	return setOwnerPath, nil
}

// newRoot creates a directory named GooGet in a new temporary directory,
// sets its owner and DACL with setSecurity, and gives it back to
// Administrators when the test ends.
func newRoot(t *testing.T, owner, dacl string) string {
	t.Helper()
	return newRootIn(t, t.TempDir(), owner, dacl)
}

// newRootIn is newRoot with the directory created in parent.
func newRootIn(t *testing.T, parent, owner, dacl string) string {
	t.Helper()
	root := filepath.Join(parent, "GooGet")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	resetSecurityOnCleanup(t, root)
	setSecurity(t, root, owner, dacl)
	return root
}

// registryValue is a registry string value and its type.
type registryValue struct {
	value  string
	kind   uint32
	exists bool
}

const machineEnvironmentKey = `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`

// rawMachineEnvironment returns the unexpanded machine GooGetRoot and Path.
func rawMachineEnvironment(t *testing.T) (googetRoot, path registryValue) {
	t.Helper()
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, machineEnvironmentKey, registry.QUERY_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	read := func(name string) registryValue {
		v, kind, err := k.GetStringValue(name)
		if errors.Is(err, registry.ErrNotExist) {
			return registryValue{}
		}
		if err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		return registryValue{value: v, kind: kind, exists: true}
	}
	return read("GooGetRoot"), read("Path")
}

// restoreMachineEnvironmentOnCleanup writes back the machine GooGetRoot and
// Path read now when the test ends.
func restoreMachineEnvironmentOnCleanup(t *testing.T) {
	t.Helper()
	googetRoot, path := rawMachineEnvironment(t)
	t.Cleanup(func() {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, machineEnvironmentKey, registry.QUERY_VALUE|registry.SET_VALUE)
		if err != nil {
			t.Fatal(err)
		}
		defer k.Close()
		for _, entry := range []struct {
			name string
			v    registryValue
		}{
			{name: "GooGetRoot", v: googetRoot},
			{name: "Path", v: path},
		} {
			switch {
			case !entry.v.exists:
				err = k.DeleteValue(entry.name)
				if errors.Is(err, registry.ErrNotExist) {
					err = nil
				}
			case entry.v.kind == registry.EXPAND_SZ:
				err = k.SetExpandStringValue(entry.name, entry.v.value)
			default:
				err = k.SetStringValue(entry.name, entry.v.value)
			}
			if err != nil {
				t.Errorf("restoring machine %s: %v", entry.name, err)
			}
		}
	})
}

func checkMachineEnvironmentUnchanged(t *testing.T, rootBefore, pathBefore registryValue) {
	t.Helper()
	rootAfter, pathAfter := rawMachineEnvironment(t)
	if diff := cmp.Diff(rootBefore, rootAfter, cmp.AllowUnexported(registryValue{})); diff != "" {
		t.Errorf("machine GooGetRoot changed (-before +after):\n%s", diff)
	}
	if diff := cmp.Diff(pathBefore, pathAfter, cmp.AllowUnexported(registryValue{})); diff != "" {
		t.Errorf("machine Path changed (-before +after):\n%s", diff)
	}
}

// envGuard records the machine GooGetRoot and Path when a test starts.
type envGuard struct {
	// mayUpdate is whether install.ps1 may update the machine environment,
	// which is true on GitHub Actions, where it is restored when the test
	// ends.
	mayUpdate              bool
	rootBefore, pathBefore registryValue
}

// guardMachineEnvironment returns an envGuard for the current machine
// environment, and restores it when the test ends if install.ps1 may update
// it.
func guardMachineEnvironment(t *testing.T) envGuard {
	t.Helper()
	g := envGuard{mayUpdate: onGitHubActions()}
	if g.mayUpdate {
		restoreMachineEnvironmentOnCleanup(t)
	}
	g.rootBefore, g.pathBefore = rawMachineEnvironment(t)
	return g
}

// unchanged checks that the machine GooGetRoot and Path are as they were when
// g was created.
func (g envGuard) unchanged(t *testing.T) {
	t.Helper()
	checkMachineEnvironmentUnchanged(t, g.rootBefore, g.pathBefore)
}

// installedFor checks that install.ps1 set the machine GooGetRoot and Path
// for root if it may update them, and that they are unchanged otherwise.
func (g envGuard) installedFor(t *testing.T, root string) {
	t.Helper()
	if g.mayUpdate {
		checkMachineEnvironmentSet(t, root)
		return
	}
	g.unchanged(t)
}

// environmentArgs returns the install.ps1 arguments for the machine
// environment and the envGuard from guardMachineEnvironment. On GitHub
// Actions it returns no arguments, so that the tests cover the order of the
// steps of install.ps1.
func environmentArgs(t *testing.T) ([]string, envGuard) {
	t.Helper()
	g := guardMachineEnvironment(t)
	if g.mayUpdate {
		return nil, g
	}
	return []string{"-SkipEnvironment"}, g
}

// requireGitHubActions skips the test, which changes the machine as why
// describes, unless it runs on a GitHub Actions runner, which is discarded
// after the job.
func requireGitHubActions(t *testing.T, why string) {
	t.Helper()
	if !onGitHubActions() {
		t.Skip(why + "; runs only on GitHub Actions")
	}
}

// checkOutputContains verifies that out contains want after collapsing
// PowerShell console line wrapping.
func checkOutputContains(t *testing.T, target, out, want string) {
	t.Helper()
	normalized := strings.Join(strings.Fields(out), " ")
	if !strings.Contains(normalized, want) {
		t.Errorf("install.ps1 output on %s missing %q:\n%s", target, want, out)
	}
}

// runInstallScriptExpectingFailure runs install.ps1 in r against root,
// expects it to fail with output containing wantErr, and checks that the
// machine GooGetRoot and Path are unchanged.
func runInstallScriptExpectingFailure(t *testing.T, r scriptRunner, root, wantErr string) {
	t.Helper()
	if wantErr == "" {
		t.Fatal("wantErr must not be empty")
	}
	envArgs, env := environmentArgs(t)
	out, err := r.invoke(t, nil, installScriptPath(t), append([]string{"-GooGetRoot", root}, envArgs...)...)
	if err == nil {
		t.Errorf("install.ps1 succeeded on %s, want failure\n%s", root, out)
	} else {
		t.Logf("install.ps1: %v\n%s", err, out)
		checkOutputContains(t, root, out, wantErr)
		checkNoLanguageError(t, out)
	}
	env.unchanged(t)
}

// installResult is the output and exit code of one run of install.ps1.
type installResult struct {
	out  string
	code int
}

// runInstallScriptEach runs install.ps1 in one session of r once for each of
// roots, with args appended, and returns the result of each run.
func runInstallScriptEach(t *testing.T, r scriptRunner, roots []string, args ...string) []installResult {
	t.Helper()
	var statements []string
	for i, root := range roots {
		statements = append(statements,
			fmt.Sprintf("Write-Output 'BEGIN %d'", i),
			"$global:LASTEXITCODE = 0",
			psInvocation(installScriptPath(t), append([]string{"-GooGetRoot", root}, args...)),
			fmt.Sprintf("Write-Output ('END %d ' + $LASTEXITCODE)", i))
	}
	statements = append(statements, "$global:LASTEXITCODE = 0")
	out, err := r.run(t, nil, strings.Join(statements, "; "))
	if err != nil {
		t.Fatalf("running install.ps1 %d times: %v\n%s", len(roots), err, out)
	}
	results := make([]installResult, len(roots))
	done := make([]bool, len(roots))
	current := -1
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if rest, ok := strings.CutPrefix(line, "BEGIN "); ok && current < 0 {
			if current, err = strconv.Atoi(rest); err != nil || current < 0 || current >= len(roots) {
				t.Fatalf("unexpected line %q in:\n%s", line, out)
			}
			lines = nil
			continue
		}
		if rest, ok := strings.CutPrefix(line, fmt.Sprintf("END %d ", current)); ok && current >= 0 {
			code, err := strconv.Atoi(rest)
			if err != nil {
				t.Fatalf("unexpected line %q in:\n%s", line, out)
			}
			results[current] = installResult{out: strings.Join(lines, "\n"), code: code}
			done[current] = true
			current = -1
			continue
		}
		lines = append(lines, line)
	}
	for i, ok := range done {
		if !ok {
			t.Fatalf("no result for run %d (%s) in:\n%s", i, roots[i], out)
		}
	}
	return results
}

// Environment variables that make the test binary stand in for icacls.exe
// and record the steps of install.ps1; see recordStep.
const (
	stepLogEnv   = "GOOGET_TEST_STEP_LOG"
	stepPathsEnv = "GOOGET_TEST_STEP_SNAPSHOT_PATHS"
	// stepPlantEnv names a file that is created before each icacls.exe call.
	stepPlantEnv = "GOOGET_TEST_STEP_PLANT"
	// stepAddACEEnv is an entry that is added to the target of each
	// icacls.exe call that does not target an ACL directory.
	stepAddACEEnv = "GOOGET_TEST_STEP_ADD_ACE"
	// stepFailEnv is a regular expression that makes each icacls.exe call
	// whose arguments, joined by spaces, match it exit with code 5.
	stepFailEnv = "GOOGET_TEST_STEP_FAIL"
	// stepSwapEnv is a JSON array of the path that a swap step moves the root
	// to and the target of the junction that replaces it.
	stepSwapEnv = "GOOGET_TEST_STEP_SWAP"
)

// init runs recordStep in place of icacls.exe when replayRootPermissions
// starts this test binary as its icacls shim. It uses init rather than
// TestMain so that other test files in the package can define TestMain.
func init() {
	if log := os.Getenv(stepLogEnv); log != "" {
		os.Exit(recordStep(log, os.Args[1:]))
	}
}

// permissionStep is a step of install.ps1 recorded by recordStep.
type permissionStep struct {
	// Label is icacls, Swap or the name of the command that made the step.
	Label string `json:"label"`
	// Args are the arguments of icacls.exe, or the target of the step.
	Args []string `json:"args"`
	Exit int      `json:"exit"`
	// SDDL maps each recorded path, and the target of the step, to its owner
	// and DACL after the step.
	SDDL map[string]string `json:"sddl"`
	// target is the path that the step changes or checks.
	target string
}

// recordStep runs in place of icacls.exe when replayRootPermissions runs
// install.ps1. It makes the step that args select, appends the step and the
// owner and DACL of each path in stepPathsEnv and of the target of the step
// to log, and returns the exit code of the step:
//
//   - "-cmdlet", a name and a target record a PowerShell command; see
//     recordCmdletStep.
//   - "-swap" and the root replace the root with a junction; see
//     swapAsFilteredUser.
//   - Any other arguments run icacls.exe; see runIcaclsStep.
func recordStep(log string, args []string) int {
	fail := func(err error) int {
		fmt.Fprintf(os.Stderr, "recording step %q: %v\n", args, err)
		return 99
	}
	var step permissionStep
	var err error
	switch {
	case len(args) == 3 && args[0] == "-cmdlet":
		step, err = recordCmdletStep(args[1], args[2])
		step.target = args[2]
	case len(args) == 2 && args[0] == "-swap":
		step = permissionStep{Label: "Swap", Args: args[1:], target: args[1]}
		// Exit code 1 means that access was denied; any other error fails
		// the recorder.
		if err = swapAsFilteredUser(args[1]); errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			step.Exit, err = 1, nil
		}
	default:
		step, err = runIcaclsStep(args)
	}
	if err != nil {
		return fail(err)
	}
	var paths []string
	if err := json.Unmarshal([]byte(os.Getenv(stepPathsEnv)), &paths); err != nil {
		return fail(err)
	}
	if target := step.target; target != "" && !slices.Contains(paths, target) {
		paths = append(paths, target)
	}
	step.SDDL = map[string]string{}
	for _, p := range paths {
		sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			step.SDDL[p] = "error: " + err.Error()
			continue
		}
		step.SDDL[p] = sd.String()
	}
	line, err := json.Marshal(step)
	if err != nil {
		return fail(err)
	}
	f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return fail(err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return fail(err)
	}
	if err := f.Close(); err != nil {
		return fail(err)
	}
	return step.Exit
}

// recordCmdletStep records that the PowerShell command name ran on target.
func recordCmdletStep(name, target string) (permissionStep, error) {
	return permissionStep{Label: name, Args: []string{target}}, nil
}

// icaclsTarget returns the path that an icacls.exe call with args changes:
// args[0], or for /restore, the entry that the file names in args[0].
func icaclsTarget(args []string) (string, error) {
	if len(args) < 3 || args[1] != "/restore" {
		return args[0], nil
	}
	data, err := os.ReadFile(args[2])
	if err != nil {
		return "", err
	}
	leaf, err := aclFileLeaf(data)
	if err != nil {
		return "", fmt.Errorf("%s: %v", args[2], err)
	}
	return filepath.Join(args[0], leaf), nil
}

// encodeACLFile returns a file for icacls /restore that sets the DACL sddl
// on leaf, in the form install.ps1 writes: UTF-16LE with a byte order mark,
// and lines that end with CRLF.
func encodeACLFile(leaf, sddl string) []byte {
	var data []byte
	for _, u := range utf16.Encode([]rune("\ufeff" + leaf + "\r\n" + sddl + "\r\n")) {
		data = binary.LittleEndian.AppendUint16(data, u)
	}
	return data
}

// aclFileLeaf returns the entry that data, a file for icacls /restore,
// names.
func aclFileLeaf(data []byte) (string, error) {
	if len(data) < 2 || len(data)%2 != 0 {
		return "", errors.New("not UTF-16")
	}
	units := make([]uint16, len(data)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(data[2*i:])
	}
	text := strings.TrimPrefix(string(utf16.Decode(units)), "\ufeff")
	leaf, _, _ := strings.Cut(text, "\r\n")
	return leaf, nil
}

// runIcaclsStep creates the file named by stepPlantEnv, then runs icacls.exe
// with args unless they match stepFailEnv, and then adds the entry in
// stepAddACEEnv to the DACL of the target of the call, unless it is an ACL
// directory; see icaclsTarget.
func runIcaclsStep(args []string) (permissionStep, error) {
	step := permissionStep{Label: "icacls", Args: args}
	if len(args) == 0 {
		return step, errors.New("no arguments")
	}
	target, err := icaclsTarget(args)
	if err != nil {
		return step, err
	}
	step.target = target
	if plant := os.Getenv(stepPlantEnv); plant != "" {
		if err := os.WriteFile(plant, nil, 0644); err != nil {
			return step, err
		}
	}
	failing := os.Getenv(stepFailEnv)
	matched, err := regexp.MatchString(failing, strings.Join(args, " "))
	if err != nil {
		return step, err
	}
	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "icacls.exe"), args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if failing != "" && matched {
		step.Exit = 5
	} else if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return step, err
		}
		step.Exit = exitErr.ExitCode()
	}
	if ace := os.Getenv(stepAddACEEnv); ace != "" && !isACLDirectory(target) {
		if err := addACE(target, ace); err != nil {
			return step, err
		}
	}
	return step, nil
}

// swapAsFilteredUser moves root to the first path in stepSwapEnv as a user
// who is not an administrator, and then replaces it with a junction to the
// second path.
func swapAsFilteredUser(root string) error {
	var paths []string
	if err := json.Unmarshal([]byte(os.Getenv(stepSwapEnv)), &paths); err != nil {
		return err
	}
	if len(paths) != 2 {
		return fmt.Errorf("%s = %q, want two paths", stepSwapEnv, paths)
	}
	tok, err := filteredToken()
	if err != nil {
		return err
	}
	defer tok.Close()
	// The process exits after this step, so the thread stays locked.
	runtime.LockOSThread()
	if err := windows.SetThreadToken(nil, tok); err != nil {
		return fmt.Errorf("SetThreadToken: %v", err)
	}
	renameErr := os.Rename(root, paths[0])
	if err := windows.RevertToSelf(); err != nil {
		return fmt.Errorf("RevertToSelf: %v", err)
	}
	if renameErr != nil {
		return renameErr
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", root, paths[1]).CombinedOutput(); err != nil {
		return fmt.Errorf("mklink /J %s %s: %v\n%s", root, paths[1], err, out)
	}
	return nil
}

var (
	advapi32                  = windows.NewLazySystemDLL("advapi32.dll")
	procCreateRestrictedToken = advapi32.NewProc("CreateRestrictedToken")
	procAccessCheck           = advapi32.NewProc("AccessCheck")
)

// filteredToken returns an impersonation token derived from the process
// token with BUILTIN\Administrators marked deny-only and privileges removed,
// which models a user who is not an administrator.
func filteredToken() (windows.Token, error) {
	var procTok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &procTok); err != nil {
		return 0, fmt.Errorf("OpenProcessToken: %v", err)
	}
	defer procTok.Close()
	ba, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return 0, fmt.Errorf("CreateWellKnownSid: %v", err)
	}
	disable := []windows.SIDAndAttributes{{Sid: ba}}
	const disableMaxPrivilege = 0x1
	var restricted windows.Token
	r1, _, e1 := procCreateRestrictedToken.Call(
		uintptr(procTok),
		disableMaxPrivilege,
		uintptr(len(disable)),
		uintptr(unsafe.Pointer(&disable[0])),
		0, 0, 0, 0,
		uintptr(unsafe.Pointer(&restricted)),
	)
	if r1 == 0 {
		return 0, fmt.Errorf("CreateRestrictedToken: %v", e1)
	}
	defer restricted.Close()
	var imp windows.Token
	if err := windows.DuplicateTokenEx(restricted, windows.TOKEN_IMPERSONATE|windows.TOKEN_QUERY, nil, windows.SecurityImpersonation, windows.TokenImpersonation, &imp); err != nil {
		return 0, fmt.Errorf("DuplicateTokenEx: %v", err)
	}
	return imp, nil
}

// fileAllAccess is FILE_ALL_ACCESS.
const fileAllAccess = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1ff

// accessGranted reports whether AccessCheck grants mask to tok on a file
// system object whose owner and DACL are sddl, an owner and DACL recorded by
// recordStep.
func accessGranted(tok windows.Token, sddl string, mask uint32) (bool, error) {
	// AccessCheck needs a group, which does not affect these rights.
	sd, err := windows.SecurityDescriptorFromString(strings.Replace(sddl, "D:", "G:SYD:", 1))
	if err != nil {
		return false, err
	}
	mapping := struct{ read, write, execute, all uint32 }{
		windows.FILE_GENERIC_READ, windows.FILE_GENERIC_WRITE, windows.FILE_GENERIC_EXECUTE, fileAllAccess,
	}
	var privileges struct {
		count, control uint32
		privileges     [16]windows.LUIDAndAttributes
	}
	privilegesLen := uint32(unsafe.Sizeof(privileges))
	var granted uint32
	var status int32
	r1, _, e1 := procAccessCheck.Call(
		uintptr(unsafe.Pointer(sd)),
		uintptr(tok),
		uintptr(mask),
		uintptr(unsafe.Pointer(&mapping)),
		uintptr(unsafe.Pointer(&privileges)),
		uintptr(unsafe.Pointer(&privilegesLen)),
		uintptr(unsafe.Pointer(&granted)),
		uintptr(unsafe.Pointer(&status)),
	)
	if r1 == 0 {
		return false, fmt.Errorf("AccessCheck(%s, %#x): %v", sddl, mask, e1)
	}
	return status != 0, nil
}

// addACE appends ace, in SDDL form, to the DACL of path unless the DACL
// already has it.
func addACE(path, ace string) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	sddl := sd.String()
	if strings.Contains(sddl, ace) {
		return nil
	}
	updated, err := windows.SecurityDescriptorFromString(sddl + ace)
	if err != nil {
		return err
	}
	dacl, _, err := updated.DACL()
	if err != nil {
		return err
	}
	control, _, err := updated.Control()
	if err != nil {
		return err
	}
	info := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.UNPROTECTED_DACL_SECURITY_INFORMATION)
	if control&windows.SE_DACL_PROTECTED != 0 {
		info = windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, info, nil, nil, dacl, nil)
}

// replayOptions configure replayRootPermissions.
type replayOptions struct {
	// snapshot lists the paths whose owner and DACL are recorded after each
	// step.
	snapshot []string
	// plant names a file that is created before each icacls.exe call.
	plant string
	// addACE is an entry that is added to the target of each icacls.exe
	// call that does not target an ACL directory.
	addACE string
	// setEnvironment runs Set-GooGetEnvironment after
	// Set-GooGetRootPermissions, as the main block of install.ps1 does.
	setEnvironment bool
	// afterFirstRead is PowerShell code that runs once, after the first
	// Get-Acl call returns.
	afterFirstRead string
	// fail is a regular expression that makes each icacls.exe call whose
	// arguments, joined by spaces, match it fail without changes.
	fail string
	// afterACLFileWrite and afterACLFileRead are PowerShell code that runs
	// after install.ps1 writes and reads back the file for icacls /restore.
	// $LiteralPath is the file.
	afterACLFileWrite, afterACLFileRead string
	// afterACLDirectoryLock is PowerShell code that runs after icacls.exe
	// sets the entries of the ACL directory. $path is the directory.
	afterACLDirectoryLock string
	// recordAsserts records each Assert-RegularDirectory call as a step,
	// before the check runs.
	recordAsserts bool
	// stopsPipeline marks a run whose hooks stop the pipeline. The runner
	// may then be unable to print the language mode, so the run is checked
	// for it only if it is printed.
	stopsPipeline bool
	// script, if not empty, is the copy of install.ps1 to run.
	script string
	// swapBeforeRestore, if not empty, is the path that a user who is not an
	// administrator tries to move the root to right before icacls /restore
	// writes it, and swapTarget is the target of the junction that then
	// replaces the root. The attempt is recorded as a Swap step whose exit
	// code is 0 if it succeeded and 1 if access was denied.
	swapBeforeRestore, swapTarget string
	// failFirstGetAcl, if not empty, makes the first Get-Acl call for that path
	// throw an access error.
	failFirstGetAcl string
}

// replayRootPermissions dot-sources install.ps1 in r and runs
// Set-GooGetRootPermissions on root, with icacls.exe replaced by this test
// binary so that the owner and DACL of o.snapshot are
// recorded after every step. It returns the output and the recorded steps,
// and removes any ACL directory left behind when the test ends.
func replayRootPermissions(t *testing.T, r scriptRunner, root string, o replayOptions) (string, []permissionStep, error) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "steps.log")
	paths, err := json.Marshal(append([]string{}, o.snapshot...))
	if err != nil {
		t.Fatal(err)
	}
	env := []string{stepLogEnv + "=" + log, stepPathsEnv + "=" + string(paths)}
	for _, e := range []struct{ name, value string }{
		{stepPlantEnv, o.plant},
		{stepAddACEEnv, o.addACE},
		{stepFailEnv, o.fail},
	} {
		if e.value != "" {
			env = append(env, e.name+"="+e.value)
		}
	}
	aclFile := psIsACLDirectoryPath("$LiteralPath")
	main := "$root = Resolve-GooGetRootPath " + psQuote(root) + "; Set-GooGetRootPermissions $root"
	if o.setEnvironment {
		main += "; Set-GooGetEnvironment $root"
	}
	script := o.script
	if script == "" {
		script = installScriptPath(t)
	}
	statements := []string{
		". " + psQuote(script),
		"$icacls = " + psQuote(exe),
		"function Set-Content { param($LiteralPath, $Value, $Encoding) Microsoft.PowerShell.Management\\Set-Content -LiteralPath $LiteralPath -Value $Value -Encoding $Encoding; if " + aclFile + " { " + o.afterACLFileWrite + " } }",
		"function Get-Content { param($LiteralPath, $Encoding) Microsoft.PowerShell.Management\\Get-Content -LiteralPath $LiteralPath -Encoding $Encoding; if " + aclFile + " { " + o.afterACLFileRead + " } }",
	}
	swap := ""
	if o.swapBeforeRestore != "" {
		swapPaths, err := json.Marshal([]string{o.swapBeforeRestore, o.swapTarget})
		if err != nil {
			t.Fatal(err)
		}
		env = append(env, stepSwapEnv+"="+string(swapPaths))
		swap = "& $icacls '-swap' " + psQuote(root) + " | Out-Host"
	}
	statements = append(statements,
		"$invokeGooGetIcacls = ${function:Invoke-GooGetIcacls}",
		"function Invoke-GooGetIcacls { param([string]$path, [string[]]$arguments, [string]$target) "+
			"if ($arguments[0] -ceq '/restore') { "+swap+" }; "+
			"& $invokeGooGetIcacls @PSBoundParameters; "+
			"if (($arguments[0] -ceq '/inheritance:r') -and "+psIsACLDirectoryPath("$path")+") { "+o.afterACLDirectoryLock+" } }")
	if o.recordAsserts {
		statements = append(statements,
			"$assertRegularDirectory = ${function:Assert-RegularDirectory}",
			"function Assert-RegularDirectory { param([string]$path) & $icacls '-cmdlet' 'Assert-RegularDirectory' $path | Out-Host; & $assertRegularDirectory $path }")
	}
	if o.afterFirstRead != "" && o.failFirstGetAcl != "" {
		t.Fatal("replayOptions: afterFirstRead and failFirstGetAcl cannot both be set")
	}
	if o.afterFirstRead != "" {
		statements = append(statements,
			"$global:afterFirstReadDone = $false",
			"function Get-Acl { param($LiteralPath) Microsoft.PowerShell.Security\\Get-Acl -LiteralPath $LiteralPath; "+
				"if (-not $global:afterFirstReadDone) { $global:afterFirstReadDone = $true; "+o.afterFirstRead+" } }")
	} else if o.failFirstGetAcl != "" {
		statements = append(statements,
			"$global:failFirstGetAclDone = $false",
			"function Get-Acl { param($LiteralPath) "+
				"if ((-not $global:failFirstGetAclDone) -and ($LiteralPath -eq "+psQuote(o.failFirstGetAcl)+")) { "+
				"$global:failFirstGetAclDone = $true; throw 'Access is denied' }; "+
				"Microsoft.PowerShell.Security\\Get-Acl -LiteralPath $LiteralPath }")
	}
	// break, like a stopped pipeline, skips catch blocks but runs finally
	// blocks. The loop ends it, and the run then reports INTERRUPTED.
	statements = append(statements,
		"$replayDone = $false",
		"foreach ($once in 1) { try { "+main+"; $replayDone = $true } catch { Write-Host $_.Exception.Message; $replayDone = $true; $global:LASTEXITCODE = 1 } }",
		"if (-not $replayDone) { Write-Host 'INTERRUPTED'; $global:LASTEXITCODE = 1 }")
	var out string
	var runErr error
	if o.stopsPipeline {
		var rawOut, mode string
		rawOut, runErr = r.runRaw(env, strings.Join(statements, "; "))
		if out, mode = splitLanguageMode(rawOut); mode != "" && mode != r.mode {
			t.Fatalf("%s: language mode after the command = %q, want %q\n%s", r.host.name, mode, r.mode, rawOut)
		}
	} else {
		out, runErr = r.run(t, env, strings.Join(statements, "; "))
	}
	var steps []permissionStep
	data, err := os.ReadFile(log)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var s permissionStep
		if err := json.Unmarshal(line, &s); err != nil {
			t.Fatalf("parsing %s: %v", line, err)
		}
		steps = append(steps, s)
	}
	for i, s := range steps {
		t.Logf("step %d: %s %q (exit %d): %v", i+1, s.Label, s.Args, s.Exit, s.SDDL)
	}
	directories := aclDirectories(steps)
	t.Cleanup(func() {
		for _, p := range directories {
			if err := os.RemoveAll(p); err != nil {
				t.Errorf("removing %s: %v", p, err)
			}
		}
	})
	return out, steps, runErr
}

// icaclsSIDArgument matches the trustee arguments that install.ps1 passes to
// icacls.exe.
var icaclsSIDArgument = regexp.MustCompile(`^\*S-1-[0-9]+(-[0-9]+)*(:\(OI\)\(CI\)(F|RX))?$`)

// rootDenyArgument is the entry that install.ps1 adds to the root before it
// writes the canonical DACL.
const rootDenyArgument = "*S-1-1-0:(DE,WDAC,WO,WD,AD,WEA,WA)"

// rootDenyRemoveArgs are the icacls.exe arguments that remove the deny entry
// after a failed repair.
var rootDenyRemoveArgs = []string{"/remove:d", "*S-1-1-0"}

// entryRepairArgs are the icacls.exe arguments of the two steps that repair
// an entry in the root.
var entryRepairArgs = [][]string{{"/setowner", administratorsArg}, {"/reset"}}

// isEntryPath reports whether path is a direct entry of root or of its repos
// or cache directory, which install.ps1 checks and repairs.
func isEntryPath(root, path string) bool {
	dir := filepath.Dir(path)
	return dir == root || dir == filepath.Join(root, "repos") || dir == filepath.Join(root, "cache")
}

// aclDirectoryPrefix is the prefix of the name of the directory that
// install.ps1 creates in Program Files for the file of icacls /restore.
const aclDirectoryPrefix = "GooGetAcl"

// psIsACLDirectoryPath returns a PowerShell expression that is true if the
// variable v names an ACL directory or a path in one.
func psIsACLDirectoryPath(v string) string {
	return "(" + v + " -clike (Join-Path $env:ProgramFiles " + psQuote(aclDirectoryPrefix+"*") + "))"
}

// isACLDirectory reports whether path is an ACL directory of install.ps1.
func isACLDirectory(path string) bool {
	return regexp.MustCompile(`^` + regexp.QuoteMeta(filepath.Join(os.Getenv("ProgramFiles"), aclDirectoryPrefix)) + `[0-9]+$`).MatchString(path)
}

// isRestore reports whether s is an icacls.exe /restore call.
func isRestore(s permissionStep) bool {
	return s.Label == "icacls" && len(s.Args) > 2 && s.Args[1] == "/restore"
}

// aclDirectories returns the ACL directories that steps use.
func aclDirectories(steps []permissionStep) []string {
	var paths []string
	for _, s := range steps {
		p := ""
		switch {
		case isRestore(s):
			p = filepath.Dir(s.Args[2])
		case s.Label != "icacls" && len(s.Args) != 0:
			p = s.Args[0]
		}
		if isACLDirectory(p) && !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	return paths
}

// checkACLDirectoriesRemoved fails the test unless steps use an ACL
// directory and every ACL directory that they use is gone.
func checkACLDirectoriesRemoved(t *testing.T, steps []permissionStep) {
	t.Helper()
	paths := aclDirectories(steps)
	if len(paths) == 0 {
		t.Errorf("Set-GooGetRootPermissions did not use an ACL directory")
	}
	for _, p := range paths {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("ACL directory %s was left behind (Lstat: %v)", p, err)
		}
	}
}

// programFilesACLDirectories returns the ACL directories in Program Files.
func programFilesACLDirectories(t *testing.T) []string {
	t.Helper()
	dir := os.Getenv("ProgramFiles")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, e := range entries {
		if p := filepath.Join(dir, e.Name()); isACLDirectory(p) {
			paths = append(paths, p)
		}
	}
	return paths
}

// checkNoNewACLDirectories fails the test if Program Files has an ACL
// directory that is not in before.
func checkNoNewACLDirectories(t *testing.T, before []string) {
	t.Helper()
	for _, p := range programFilesACLDirectories(t) {
		if !slices.Contains(before, p) {
			t.Errorf("ACL directory %s was left behind", p)
		}
	}
}

// checkIcaclsArguments checks that every icacls.exe call in steps ends with
// /L /Q and either targets root with options that set the owner, set
// canonical entries or add or remove the deny entry, naming trustees by SID,
// sets the owner and entries of an ACL directory, restores a file in an ACL
// directory to the parent of root, or repairs an entry that isEntryPath
// accepts.
func checkIcaclsArguments(t *testing.T, root string, steps []permissionStep) {
	t.Helper()
	for i, s := range steps {
		if s.Label != "icacls" {
			continue
		}
		n := len(s.Args)
		if n < 3 || s.Args[n-2] != "/L" || s.Args[n-1] != "/Q" {
			t.Errorf("step %d: icacls %q, want /L /Q last", i+1, s.Args)
			continue
		}
		args := s.Args[1 : n-2]
		switch {
		case isRestore(s):
			if s.Args[0] != filepath.Dir(root) || len(args) != 2 || !isACLDirectory(filepath.Dir(args[1])) || filepath.Base(args[1]) != "acl.txt" {
				t.Errorf("step %d: icacls %q, want a restore of an ACL file to %s", i+1, s.Args, filepath.Dir(root))
			}
		case isACLDirectory(s.Args[0]):
			if !slices.Equal(args, []string{"/setowner", administratorsArg}) && !slices.Equal(args, aclDirectoryLockArgs) {
				t.Errorf("step %d: icacls %q has unexpected arguments for an ACL directory", i+1, s.Args)
			}
		case isEntryPath(root, s.Args[0]):
			if !slices.ContainsFunc(entryRepairArgs, func(want []string) bool { return slices.Equal(args, want) }) {
				t.Errorf("step %d: icacls %q has unexpected arguments for an entry", i+1, s.Args)
			}
		case s.Args[0] != root:
			t.Errorf("step %d: icacls %q, want %s first", i+1, s.Args, root)
		case slices.Equal(args, []string{"/deny", rootDenyArgument}), slices.Equal(args, rootDenyRemoveArgs):
		default:
			for _, a := range args {
				if strings.HasPrefix(a, "/") && !slices.Contains([]string{"/setowner", "/inheritance:r", "/grant:r"}, a) || !strings.HasPrefix(a, "/") && !icaclsSIDArgument.MatchString(a) {
					t.Errorf("step %d: icacls %q has unexpected argument %q", i+1, s.Args, a)
				}
			}
		}
	}
}

// aclDirectoryLockArgs are the icacls.exe arguments that restrict an ACL
// directory to Administrators and SYSTEM.
var aclDirectoryLockArgs = []string{"/inheritance:r", "/grant:r", administratorsArg + ":(OI)(CI)F", systemArg + ":(OI)(CI)F"}

// repairSequence is the sequence of steps of a repair, as summarized by
// checkRepairSequence.
var repairSequence = []string{
	"Assert-RegularDirectory root",
	"icacls root /setowner",
	"icacls root /inheritance:r",
	"icacls root /deny",
	"Assert-RegularDirectory root",
	"Assert-RegularDirectory acl",
	"icacls acl /setowner",
	"Assert-RegularDirectory acl",
	"icacls acl /inheritance:r",
	"Assert-RegularDirectory acl",
	"Assert-RegularDirectory root",
	"icacls parent /restore",
	"Assert-RegularDirectory acl",
	"Assert-RegularDirectory root",
}

// checkRepairSequence checks that steps, recorded with recordAsserts, are
// repairSequence, apart from the repairs of entries in root, and that root,
// which must be in the snapshot, has the canonical owner and DACL, plus extra,
// after icacls /restore.
func checkRepairSequence(t *testing.T, root string, steps []permissionStep, extra ...string) {
	t.Helper()
	var got []string
	restore := -1
	for i, s := range steps {
		target, option := "", ""
		if len(s.Args) != 0 {
			target = s.Args[0]
		}
		if isEntryPath(root, target) {
			continue
		}
		if len(s.Args) > 1 {
			option = s.Args[1]
		}
		switch {
		case target == root:
			target = "root"
		case target == filepath.Dir(root):
			target = "parent"
		case isACLDirectory(target):
			target = "acl"
		}
		got = append(got, strings.TrimSpace(s.Label+" "+target+" "+option))
		if isRestore(s) {
			restore = i
		}
	}
	if diff := cmp.Diff(repairSequence, got); diff != "" {
		t.Errorf("repair steps mismatch (-want +got):\n%s", diff)
		return
	}
	written := steps[restore].SDDL[root]
	owner, flags, aces, err := parseOwnerAndDACL(written)
	if err != nil {
		t.Error(err)
		return
	}
	slices.Sort(aces)
	want := slices.Sorted(slices.Values(append(slices.Clone(canonicalRootACEs), extra...)))
	if owner != "BA" || !strings.Contains(flags, "P") || !slices.Equal(aces, want) {
		t.Errorf("after icacls /restore, %s is %s, want owner BA and a protected DACL with %q", root, written, want)
	}
}

// Directory access rights.
const (
	fileAddFile         = 0x2
	fileAddSubdirectory = 0x4
)

// lockedRights are the rights that no user who is not an administrator may
// have on the root from the deny step on, or on an ACL directory.
var lockedRights = []struct {
	name string
	mask uint32
}{
	{"DELETE", windows.DELETE},
	{"WRITE_DAC", windows.WRITE_DAC},
	{"WRITE_OWNER", windows.WRITE_OWNER},
	{"FILE_ADD_FILE", fileAddFile},
	{"FILE_ADD_SUBDIRECTORY", fileAddSubdirectory},
	{"FILE_WRITE_DATA", windows.FILE_WRITE_DATA},
	{"FILE_WRITE_EA", windows.FILE_WRITE_EA},
	{"FILE_WRITE_ATTRIBUTES", windows.FILE_WRITE_ATTRIBUTES},
}

// checkLocked checks that a user who is not an administrator has none of
// lockedRights on path after step i of steps.
func checkLocked(t *testing.T, tok windows.Token, path string, steps []permissionStep, i int) {
	t.Helper()
	sddl := steps[i].SDDL[path]
	for _, right := range lockedRights {
		granted, err := accessGranted(tok, sddl, right.mask)
		if err != nil {
			t.Errorf("after step %d, %s: %v", i+1, path, err)
		} else if granted {
			t.Errorf("after step %d (%s %q), a user who is not an administrator has %s on %s: %s", i+1, steps[i].Label, steps[i].Args, right.name, path, sddl)
		}
	}
}

// checkRootLockedAfterDeny checks that, from the step that adds the deny
// entry to root on, a user who is not an administrator has none of
// lockedRights on root, and that such a user never has them on a recorded
// state of an ACL directory.
func checkRootLockedAfterDeny(t *testing.T, root string, steps []permissionStep) {
	t.Helper()
	tok, err := filteredToken()
	if err != nil {
		t.Fatal(err)
	}
	defer tok.Close()
	first := slices.IndexFunc(steps, func(s permissionStep) bool {
		return s.Label == "icacls" && len(s.Args) > 2 && s.Args[0] == root && s.Args[1] == "/deny"
	})
	if first < 0 {
		t.Errorf("no step adds the deny entry to %s", root)
		return
	}
	for i := first; i < len(steps); i++ {
		checkLocked(t, tok, root, steps, i)
	}
	recorded := false
	for i, s := range steps {
		for path, sddl := range s.SDDL {
			if isACLDirectory(path) && !strings.HasPrefix(sddl, "error: ") {
				checkLocked(t, tok, path, steps, i)
				recorded = true
			}
		}
	}
	if !recorded {
		t.Errorf("no step recorded the ACL directory")
	}
}

// checkNarrowingOnly checks each state of path recorded in steps against its
// owner and DACL before the run, before. The owner must stay the same or be
// BA. An allow entry for a trustee other than BA and SY must be in before,
// possibly as an inherited entry, or in canonical. A deny entry in before may
// only be removed once every such allow entry is in canonical.
func checkNarrowingOnly(t *testing.T, path, before string, canonical []string, steps []permissionStep) {
	t.Helper()
	ownerBefore, _, acesBefore, err := parseOwnerAndDACL(before)
	if err != nil {
		t.Fatal(err)
	}
	explicitBefore := slices.Clone(acesBefore)
	for _, ace := range acesBefore {
		if fields := strings.Split(strings.Trim(ace, "()"), ";"); len(fields) > 1 && strings.Contains(fields[1], "ID") {
			fields[1] = strings.Replace(fields[1], "ID", "", 1)
			explicitBefore = append(explicitBefore, "("+strings.Join(fields, ";")+")")
		}
	}
	for i, s := range steps {
		where := fmt.Sprintf("after step %d (%s %s), %s", i+1, s.Label, strings.Join(s.Args, " "), path)
		owner, _, aces, err := parseOwnerAndDACL(s.SDDL[path])
		if err != nil {
			t.Errorf("%s: %v", where, err)
			continue
		}
		if owner != ownerBefore && owner != "BA" {
			t.Errorf("%s: owner is %s, before %s", where, owner, ownerBefore)
		}
		narrowed := true
		for _, ace := range aces {
			kind, trustee := aceTypeAndTrustee(ace)
			if kind != "A" || trustee == "BA" || trustee == "SY" || slices.Contains(canonical, ace) {
				continue
			}
			narrowed = false
			if !slices.Contains(explicitBefore, ace) {
				t.Errorf("%s: %s grants %s, which it did not before (%s)", where, s.SDDL[path], ace, before)
			}
		}
		if narrowed {
			continue
		}
		for _, ace := range acesBefore {
			if kind, _ := aceTypeAndTrustee(ace); kind == "D" && !slices.Contains(aces, ace) {
				t.Errorf("%s: deny entry %s was removed before the allow entries were narrowed: %s", where, ace, s.SDDL[path])
			}
		}
	}
}

func TestInstallScriptCreatesProtectedRoot(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, smokeKinds, func(t *testing.T, r scriptRunner) {
		root := filepath.Join(t.TempDir(), "GooGet")
		if out, err := runInstallScript(t, r, root); err != nil {
			t.Fatalf("install.ps1 failed: %v\n%s", err, out)
		}
		checkCanonicalRoot(t, root)
		checkEmptyDir(t, root)
	})
}

func TestInstallScriptRepairsInheritedACL(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, smokeKinds, func(t *testing.T, r scriptRunner) {
		root := filepath.Join(t.TempDir(), "GooGet")
		if err := os.Mkdir(root, 0755); err != nil {
			t.Fatal(err)
		}
		if _, flags, _, err := parseOwnerAndDACL(ownerAndDACL(t, root)); err != nil {
			t.Fatal(err)
		} else if strings.Contains(flags, "P") {
			t.Fatalf("precondition: DACL of new directory %s is already protected", root)
		}

		if out, err := runInstallScript(t, r, root); err != nil {
			t.Fatalf("install.ps1 failed: %v\n%s", err, out)
		}
		checkCanonicalRoot(t, root)

		// Running it again must succeed and leave the root canonical.
		if out, err := runInstallScript(t, r, root); err != nil {
			t.Fatalf("install.ps1 (second run) failed: %v\n%s", err, out)
		}
		checkCanonicalRoot(t, root)
	})
}

func TestInstallScriptRefusesJunction(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, smokeKinds, func(t *testing.T, r scriptRunner) {
		target := filepath.Join(t.TempDir(), "target")
		if err := os.Mkdir(target, 0755); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(t.TempDir(), "GooGet")
		makeJunction(t, root, target)
		before := ownerAndDACL(t, target)

		runInstallScriptExpectingFailure(t, r, root, "not a regular directory")

		if after := ownerAndDACL(t, target); after != before {
			t.Errorf("security descriptor of junction target changed:\nbefore: %s\nafter:  %s", before, after)
		}
		if !isReparsePoint(t, root) {
			t.Errorf("%s is no longer a junction", root)
		}
	})
}

func TestInstallScriptSkipEnvironment(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := filepath.Join(t.TempDir(), "GooGet")
		rootBefore, pathBefore := rawMachineEnvironment(t)

		if out, err := runInstallScript(t, r, root); err != nil {
			t.Fatalf("install.ps1 failed: %v\n%s", err, out)
		}

		checkMachineEnvironmentUnchanged(t, rootBefore, pathBefore)
	})
}

func TestInstallScriptRepairsUntrustedRoot(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range []struct {
			name, owner, dacl string
			// kept are the extra entries that the repair keeps.
			kept []string
		}{
			{name: "UsersOwnerInheritedDACL", owner: "BU"},
			{name: "ExplicitUsersWriteEntry", owner: "BU", dacl: "D:(A;OICI;0x1301bf;;;BU)"},
			{name: "ProtectedUsersFullControl", owner: "BU", dacl: "D:P(A;OICI;FA;;;BU)(A;OICI;FA;;;BA)(A;OICI;FA;;;WD)"},
			{name: "OwnerRightsAndCreatorOwner", owner: "BU", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)(A;OICIIO;FA;;;CO)"},
			{name: "NullDACL", owner: "BU", dacl: "D:NO_ACCESS_CONTROL"},
			{name: "AdministratorsReadOnly", owner: "BU", dacl: "D:P(A;;0x1200a9;;;BA)(A;;0x1200a9;;;SY)(A;;FA;;;BU)"},
			{name: "ReadOnlyExtraEntries", owner: "BU", dacl: "D:P(A;OICI;FA;;;BU)(A;OICI;FR;;;S-1-5-21-1-2-3-500)(A;OICIIO;GR;;;WD)", kept: []string{"(A;OICI;FR;;;S-1-5-21-1-2-3-500)", "(A;OICIIO;GR;;;WD)"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := filepath.Join(t.TempDir(), "GooGet")
				if err := os.Mkdir(root, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "googet.exe"), nil, 0644); err != nil {
					t.Fatal(err)
				}
				resetSecurityOnCleanup(t, root)
				setSecurity(t, root, tc.owner, tc.dacl)
				t.Logf("before: %s", ownerAndDACL(t, root))

				if out, err := runInstallScript(t, r, root); err != nil {
					t.Fatalf("install.ps1 failed: %v\n%s", err, out)
				}
				checkCanonicalRoot(t, root, tc.kept...)
			})
		}
	})
}

// longPath converts any 8.3 short names in path to their long form.
func longPath(t *testing.T, path string) string {
	t.Helper()
	long := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetLongPathName(windows.StringToUTF16Ptr(path), &long[0], uint32(len(long)))
	if err != nil {
		t.Fatalf("GetLongPathName(%q): %v", path, err)
	}
	return windows.UTF16ToString(long[:n])
}

// shortPath converts path to its 8.3 short form where the volume has short
// names.
func shortPath(t *testing.T, path string) string {
	t.Helper()
	short := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetShortPathName(windows.StringToUTF16Ptr(path), &short[0], uint32(len(short)))
	if err != nil {
		t.Fatalf("GetShortPathName(%q): %v", path, err)
	}
	return windows.UTF16ToString(short[:n])
}

// mountFAT32Volume creates a FAT32 virtual disk in dir, mounts it and returns
// its root directory. It runs only on GitHub Actions because it changes the
// volumes of the machine.
func mountFAT32Volume(t *testing.T, dir string) string {
	t.Helper()
	requireGitHubActions(t, "mounts a virtual disk")
	drives, err := windows.GetLogicalDrives()
	if err != nil {
		t.Fatal(err)
	}
	letter := byte(0)
	for l := byte('Z'); l >= 'G'; l-- {
		if drives&(1<<(l-'A')) == 0 {
			letter = l
			break
		}
	}
	if letter == 0 {
		t.Fatal("no free drive letter")
	}
	// diskpart identifies an attached virtual disk by its long path, and
	// TEMP can contain 8.3 short names.
	dir = longPath(t, dir)
	vhd := filepath.Join(dir, "fat32.vhd")
	runDiskpart := func(scriptName string, commands ...string) (string, error) {
		script := filepath.Join(dir, scriptName)
		if err := os.WriteFile(script, []byte(strings.Join(commands, "\r\n")+"\r\n"), 0644); err != nil {
			return "", err
		}
		out, err := exec.Command("diskpart.exe", "/s", script).CombinedOutput()
		return string(out), err
	}
	t.Cleanup(func() {
		if _, err := os.Stat(vhd); errors.Is(err, os.ErrNotExist) {
			return
		}
		if out, err := runDiskpart("diskpart-detach.txt",
			fmt.Sprintf(`select vdisk file="%s"`, vhd),
			"detach vdisk",
		); err != nil {
			t.Errorf("detaching vdisk %s: %v\n%s", vhd, err, out)
		}
	})
	if out, err := runDiskpart("diskpart-attach.txt",
		fmt.Sprintf(`create vdisk file="%s" maximum=64 type=expandable`, vhd),
		fmt.Sprintf(`select vdisk file="%s"`, vhd),
		"attach vdisk",
		"create partition primary",
		"format fs=fat32 quick label=GOOGETTEST",
		fmt.Sprintf("assign letter=%c", letter),
	); err != nil {
		t.Fatalf("diskpart attach %s: %v\n%s", vhd, err, out)
	}
	return fmt.Sprintf("%c:\\", letter)
}

func TestInstallScriptRefusesUnusableRoot(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		// TestInstallScriptPathGrammar covers the path grammar. These cases
		// cover the main block and the filesystem checks.
		for _, tc := range []struct {
			name string
			// wantErr is a locale-independent substring expected in the failure output.
			wantErr string
			// setup creates the fixture under dir and returns the root and the
			// paths whose security descriptors must not change.
			setup func(t *testing.T, dir string) (root string, unchanged []string)
		}{
			{
				name:    "RelativeDot",
				wantErr: "must be an absolute path",
				setup: func(t *testing.T, dir string) (string, []string) {
					return ".", nil
				},
			},
			{
				name:    "VolumeRoot",
				wantErr: "volume root",
				setup: func(t *testing.T, dir string) (string, []string) {
					return `C:\`, []string{`C:\`}
				},
			},
			{
				name:    "File",
				wantErr: "not a regular directory",
				setup: func(t *testing.T, dir string) (string, []string) {
					root := filepath.Join(dir, "GooGet")
					if err := os.WriteFile(root, []byte("x"), 0644); err != nil {
						t.Fatal(err)
					}
					return root, []string{root}
				},
			},
			{
				name:    "Junction",
				wantErr: "not a regular directory",
				setup: func(t *testing.T, dir string) (string, []string) {
					target := filepath.Join(dir, "target")
					if err := os.Mkdir(target, 0755); err != nil {
						t.Fatal(err)
					}
					root := filepath.Join(dir, "GooGet")
					makeJunction(t, root, target)
					return root, []string{target}
				},
			},
			{
				name:    "JunctionTrailingBackslash",
				wantErr: "not a regular directory",
				setup: func(t *testing.T, dir string) (string, []string) {
					target := filepath.Join(dir, "target")
					if err := os.Mkdir(target, 0755); err != nil {
						t.Fatal(err)
					}
					root := filepath.Join(dir, "GooGet")
					makeJunction(t, root, target)
					return root + `\`, []string{target}
				},
			},
			{
				name:    "DanglingJunction",
				wantErr: "not a regular directory",
				setup: func(t *testing.T, dir string) (string, []string) {
					root := filepath.Join(dir, "GooGet")
					makeJunction(t, root, filepath.Join(dir, "missing"))
					return root, nil
				},
			},
			{
				name:    "GooGetExeDirectory",
				wantErr: "not a regular file",
				setup: func(t *testing.T, dir string) (string, []string) {
					root := filepath.Join(dir, "GooGet")
					if err := os.MkdirAll(filepath.Join(root, "googet.exe"), 0755); err != nil {
						t.Fatal(err)
					}
					return root, []string{root}
				},
			},
			{
				name:    "GooGetExeJunction",
				wantErr: "not a regular file",
				setup: func(t *testing.T, dir string) (string, []string) {
					target := filepath.Join(dir, "target")
					if err := os.Mkdir(target, 0755); err != nil {
						t.Fatal(err)
					}
					root := filepath.Join(dir, "GooGet")
					if err := os.Mkdir(root, 0755); err != nil {
						t.Fatal(err)
					}
					makeJunction(t, filepath.Join(root, "googet.exe"), target)
					return root, []string{root, target}
				},
			},
			{
				name:    "GooGetExeDanglingJunction",
				wantErr: "not a regular file",
				setup: func(t *testing.T, dir string) (string, []string) {
					root := filepath.Join(dir, "GooGet")
					if err := os.Mkdir(root, 0755); err != nil {
						t.Fatal(err)
					}
					makeJunction(t, filepath.Join(root, "googet.exe"), filepath.Join(dir, "missing"))
					return root, []string{root}
				},
			},
			{
				name:    "GooGetExeDanglingSymlink",
				wantErr: "not a regular file",
				setup: func(t *testing.T, dir string) (string, []string) {
					root := filepath.Join(dir, "GooGet")
					if err := os.Mkdir(root, 0755); err != nil {
						t.Fatal(err)
					}
					makeSymlink(t, filepath.Join(root, "googet.exe"), filepath.Join(dir, "missing"))
					return root, []string{root}
				},
			},
			{
				name:    "GooGetExeInUnreadableRoot",
				wantErr: "UnauthorizedAccessException",
				setup: func(t *testing.T, dir string) (string, []string) {
					root := filepath.Join(dir, "GooGet")
					if err := os.Mkdir(root, 0755); err != nil {
						t.Fatal(err)
					}
					googetExe := filepath.Join(root, "googet.exe")
					if err := os.WriteFile(googetExe, nil, 0644); err != nil {
						t.Fatal(err)
					}
					// Register root cleanup after googet.exe so LIFO cleanup
					// restores root first and makes googet.exe reachable.
					resetSecurityOnCleanup(t, googetExe)
					resetSecurityOnCleanup(t, root)
					setSecurity(t, googetExe, "BU", "D:P(D;;FA;;;BA)(A;;FA;;;BU)")
					setSecurity(t, root, "BU", "D:P(D;;FA;;;BA)(A;;FA;;;BU)")
					return root, nil
				},
			},
			{
				// The ACL steps fail on a volume without persistent ACLs.
				name:    "FAT32Volume",
				wantErr: "were not applied",
				setup: func(t *testing.T, dir string) (string, []string) {
					return filepath.Join(mountFAT32Volume(t, dir), "GooGet"), nil
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				root, unchanged := tc.setup(t, dir)
				before := map[string]string{}
				for _, p := range unchanged {
					before[p] = ownerAndDACL(t, p)
				}

				runInstallScriptExpectingFailure(t, r, root, tc.wantErr)

				for _, p := range unchanged {
					if after := ownerAndDACL(t, p); after != before[p] {
						t.Errorf("security descriptor of %s changed:\nbefore: %s\nafter:  %s", p, before[p], after)
					}
				}
				if _, err := os.Lstat(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("Lstat(%s) = %v, want not exist", filepath.Join(dir, "missing"), err)
				}
			})
		}
	})
}

func TestInstallScriptRefusesUncanonicalPath(t *testing.T) {
	requireElevated(t)
	const unc = "must be on a local volume; network (UNC) paths are not supported"
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		dir := t.TempDir()
		target := filepath.Join(dir, "GooGet")
		cases := []struct{ root, wantErr string }{
			{target + ".", "invalid segments"},
			{target + " ", "invalid segments"},
			{target + `\.`, "invalid segments"},
			{target + `\..`, "invalid segments"},
			{dir + `\x\..\GooGet`, "invalid segments"},
			{dir + `\\GooGet`, "invalid segments"},
			{target + `\NUL`, "invalid segments"},
			{target + `\nul.txt`, "invalid segments"},
			{target + `\COM1`, "invalid segments"},
			{target + `\CONIN$`, "invalid segments"},
			{target + ":ads", "invalid segments"},
			{target + "::$INDEX_ALLOCATION", "invalid segments"},
			{dir + `\Goo*`, "invalid segments"},
			{dir + `\Goo?`, "invalid segments"},
			{dir + `\Goo<x`, "invalid segments"},
			{`C:\...`, "invalid segments"},
			{`C:\ `, "invalid segments"},
			{`C:\.`, "invalid segments"},
			{`C:\x\..`, "invalid segments"},
			{`\\server\share\GooGet`, unc},
			{`//server/share/GooGet`, unc},
			{`\\server\share\...`, unc},
			{`\\server\share`, unc},
			{`\\server\share\`, unc},
			{`\\localhost\C$`, unc},
			{`\\localhost\C$\GooGet`, unc},
			{`//server/share`, unc},
			{`\\?\UNC\server\share\GooGet`, "must be an absolute path"},
			{`\\?\C:\GooGet`, "must be an absolute path"},
			{`\\.\C:\GooGet`, "must be an absolute path"},
			{`\??\C:\GooGet`, "must be an absolute path"},
		}
		unchanged := []string{dir, `C:\`}
		before := map[string]string{}
		for _, p := range unchanged {
			before[p] = ownerAndDACL(t, p)
		}
		args, env := environmentArgs(t)
		roots := make([]string, len(cases))
		for i, tc := range cases {
			roots[i] = tc.root
		}

		results := runInstallScriptEach(t, r, roots, args...)

		for i, tc := range cases {
			if results[i].code == 0 {
				t.Errorf("install.ps1 succeeded on %q, want failure\n%s", tc.root, results[i].out)
				continue
			}
			checkOutputContains(t, tc.root, results[i].out, tc.wantErr)
			checkNoLanguageError(t, results[i].out)
		}
		for _, p := range unchanged {
			if after := ownerAndDACL(t, p); after != before[p] {
				t.Errorf("security descriptor of %s changed:\nbefore: %s\nafter:  %s", p, before[p], after)
			}
		}
		checkEmptyDir(t, dir)
		env.unchanged(t)
	})
}

func TestInstallScriptAcceptsUnusualPaths(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		dir := longPath(t, t.TempDir())
		long := filepath.Join(dir, "LongDirectoryName")
		if err := os.Mkdir(long, 0755); err != nil {
			t.Fatal(err)
		}
		short := shortPath(t, long)
		t.Logf("short form of %s: %s", long, short)
		cases := []struct{ root, want string }{
			{dir + `\Goo [1] Get`, dir + `\Goo [1] Get`},
			{dir + `\Goo'Get`, dir + `\Goo'Get`},
			{dir + `\Goo$Get`, dir + `\Goo$Get`},
			{dir + `\Gö Gét €`, dir + `\Gö Gét €`},
			{strings.ReplaceAll(dir, `\`, "/") + "/GooGet/", dir + `\GooGet`},
			{dir + `\Goo Get\`, dir + `\Goo Get`},
			{short + `\GooGet`, long + `\GooGet`},
		}
		roots := make([]string, len(cases))
		for i, tc := range cases {
			roots[i] = tc.root
		}

		results := runInstallScriptEach(t, r, roots, "-SkipEnvironment")

		for i, tc := range cases {
			if results[i].code != 0 {
				t.Errorf("install.ps1 failed on %q with exit code %d:\n%s", tc.root, results[i].code, results[i].out)
				continue
			}
			checkCanonicalRoot(t, tc.want)
		}
	})
}

func TestInstallScriptRefusesJunctionUnderRoot(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		if err := os.Mkdir(target, 0755); err != nil {
			t.Fatal(err)
		}
		targetFile := filepath.Join(target, "file.txt")
		if err := os.WriteFile(targetFile, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(dir, "GooGet")
		if err := os.Mkdir(root, 0755); err != nil {
			t.Fatal(err)
		}
		makeJunction(t, filepath.Join(root, "repos"), target)
		checked := []string{target, targetFile}
		before := map[string]string{target: ownerAndDACL(t, target), targetFile: ownerAndDACL(t, targetFile)}

		runInstallScriptExpectingFailure(t, r, root, filepath.Join(root, "repos")+" because it is not a regular file or directory")
		// The root itself is repaired before its entries are checked.
		checkCanonicalRoot(t, root)

		for _, p := range checked {
			if after := ownerAndDACL(t, p); after != before[p] {
				t.Errorf("security descriptor of %s changed:\nbefore: %s\nafter:  %s", p, before[p], after)
			}
		}
	})
}

func TestInstallScriptRootWithSpaces(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, smokeKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range []struct {
			name     string
			suffix   string
			existing bool
		}{
			{name: "New"},
			{name: "NewTrailingBackslash", suffix: `\`},
			{name: "ExistingTrailingBackslash", suffix: `\`, existing: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := filepath.Join(t.TempDir(), "Goo Get Root")
				if tc.existing {
					if err := os.Mkdir(root, 0755); err != nil {
						t.Fatal(err)
					}
				}
				if out, err := runInstallScript(t, r, root+tc.suffix); err != nil {
					t.Fatalf("install.ps1 failed: %v\n%s", err, out)
				}
				checkCanonicalRoot(t, root)
			})
		}
	})
}

// appendMachinePath adds entry to the machine Path, keeping its type.
func appendMachinePath(t *testing.T, entry string) {
	t.Helper()
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, machineEnvironmentKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	path, kind, err := k.GetStringValue("Path")
	if err != nil {
		t.Fatal(err)
	}
	if kind == registry.EXPAND_SZ {
		err = k.SetExpandStringValue("Path", path+";"+entry)
	} else {
		err = k.SetStringValue("Path", path+";"+entry)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestInstallScriptSetsEnvironment(t *testing.T) {
	requireElevated(t)
	requireGitHubActions(t, "changes the machine environment")
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		// Use the long form of TEMP so that the expected value does not
		// depend on 8.3 short names.
		dir := longPath(t, t.TempDir())
		for _, tc := range []struct {
			name, root, input string
			// pathEntry, if not empty, is added to the machine Path first.
			pathEntry string
		}{
			{name: "TrailingBackslash", root: filepath.Join(dir, "Goo Get"), input: filepath.Join(dir, "Goo Get") + `\`},
			{name: "ForwardSlashes", root: filepath.Join(dir, "GooGet"), input: strings.ReplaceAll(filepath.Join(dir, "GooGet"), `\`, "/") + "/"},
			{name: "Brackets", root: filepath.Join(dir, "Goo [1] Get"), input: filepath.Join(dir, "Goo [1] Get")},
			{name: "UnbalancedBracket", root: filepath.Join(dir, "Goo [Get"), input: filepath.Join(dir, "Goo [Get")},
			{name: "PathHasLongerEntry", root: filepath.Join(dir, "Collide"), input: filepath.Join(dir, "Collide"), pathEntry: filepath.Join(dir, "Collide2")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				restoreMachineEnvironmentOnCleanup(t)
				if tc.pathEntry != "" {
					appendMachinePath(t, tc.pathEntry)
				}
				_, pathBefore := rawMachineEnvironment(t)
				// The second run must leave the environment as the first set it.
				for run := 1; run <= 2; run++ {
					if out, err := r.invoke(t, nil, installScriptPath(t), "-GooGetRoot", tc.input); err != nil {
						t.Fatalf("install.ps1 (run %d) failed: %v\n%s", run, err, out)
					}
				}
				checkCanonicalRoot(t, tc.root)
				googetRoot, path := rawMachineEnvironment(t)
				if googetRoot.value != tc.root {
					t.Errorf("machine GooGetRoot = %q, want %q", googetRoot.value, tc.root)
				}
				if n := strings.Count(";"+path.value+";", ";"+tc.root+";"); n != 1 {
					t.Errorf("machine Path = %q, want it to contain %q once", path.value, tc.root)
				}
				if path.kind != pathBefore.kind {
					t.Errorf("machine Path type = %d, want %d", path.kind, pathBefore.kind)
				}
			})
		}
	})
}

// setMachineEnvironmentValue sets name in the machine Environment key to value
// with the given registry type (REG_SZ or REG_EXPAND_SZ).
func setMachineEnvironmentValue(t *testing.T, name, value string, kind uint32) {
	t.Helper()
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, machineEnvironmentKey, registry.SET_VALUE)
	if err != nil {
		t.Fatalf("opening machine Environment key to set %s: %v", name, err)
	}
	defer k.Close()
	switch kind {
	case registry.EXPAND_SZ:
		err = k.SetExpandStringValue(name, value)
	case registry.SZ:
		err = k.SetStringValue(name, value)
	default:
		t.Fatalf("unsupported registry kind %d for machine %s", kind, name)
	}
	if err != nil {
		t.Fatalf("setting machine %s (kind %d): %v", name, kind, err)
	}
}

// deleteMachineEnvironmentValue removes name from the machine Environment key.
func deleteMachineEnvironmentValue(t *testing.T, name string) {
	t.Helper()
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, machineEnvironmentKey, registry.SET_VALUE)
	if err != nil {
		t.Fatalf("opening machine Environment key to delete %s: %v", name, err)
	}
	defer k.Close()
	if err := k.DeleteValue(name); err != nil && !errors.Is(err, registry.ErrNotExist) {
		t.Fatalf("deleting machine %s: %v", name, err)
	}
}

// freshEnvironmentBlockPath builds a fresh environment block from the registry
// via CreateEnvironmentBlock (bInherit=false) and returns its expanded PATH.
func freshEnvironmentBlockPath(t *testing.T) string {
	t.Helper()
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE, &tok); err != nil {
		t.Fatalf("OpenProcessToken: %v", err)
	}
	defer tok.Close()
	env, err := tok.Environ(false)
	if err != nil {
		t.Fatalf("Token.Environ(false): %v", err)
	}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "PATH") {
			return v
		}
	}
	return ""
}

// pathContainsEntry reports whether semicolon-delimited path contains root,
// ignoring case and trailing backslashes.
func pathContainsEntry(path, root string) bool {
	want := strings.TrimRight(root, `\`)
	for _, entry := range strings.Split(path, ";") {
		if strings.EqualFold(strings.TrimRight(entry, `\`), want) {
			return true
		}
	}
	return false
}

type machineRootSeed int

const (
	machineRootUnset machineRootSeed = iota
	machineRootSameSZ
	machineRootSameExpandSZ
	machineRootOtherSZ
)

// seedMachineRoot initializes HKLM GooGetRoot according to seed.
func seedMachineRoot(t *testing.T, seed machineRootSeed, root string) {
	t.Helper()
	switch seed {
	case machineRootUnset:
		deleteMachineEnvironmentValue(t, "GooGetRoot")
	case machineRootSameSZ:
		setMachineEnvironmentValue(t, "GooGetRoot", root, registry.SZ)
	case machineRootSameExpandSZ:
		setMachineEnvironmentValue(t, "GooGetRoot", root, registry.EXPAND_SZ)
	case machineRootOtherSZ:
		setMachineEnvironmentValue(t, "GooGetRoot", filepath.Join(filepath.Dir(root), "OtherRoot"), registry.SZ)
	default:
		t.Fatalf("unexpected machineRootSeed %d", seed)
	}
}

// TestInstallScriptPathKeepsStoredEntries checks that install.ps1 leaves
// existing machine Path entries byte-for-byte as stored (including %VAR%
// entries and non-ASCII text), preserves the Path value type, counts
// %GooGetRoot% as the root only when Windows expands it in a fresh environment
// block, and avoids duplicating entries that already expand to the root.
func TestInstallScriptPathKeepsStoredEntries(t *testing.T) {
	requireElevated(t)
	requireGitHubActions(t, "changes the machine environment")
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		dir := longPath(t, t.TempDir())
		for _, tc := range []struct {
			name string
			kind uint32
			// suffix is appended to the current machine Path after trimming
			// any trailing ';' to build the test seed.
			suffix      string
			machineRoot machineRootSeed
			// wantRootKind is the expected HKLM GooGetRoot registry kind after
			// install.ps1 runs; zero defaults to registry.SZ.
			wantRootKind uint32
			processRoot  bool
			extraEnv     []string
			wantAppended bool
			// skipOracle skips the CreateEnvironmentBlock check for cases
			// whose expansion depends on a process-only test variable.
			skipOracle bool
		}{
			{
				name:         "ExpandStringVariableEntry",
				kind:         registry.EXPAND_SZ,
				suffix:       `;%SystemRoot%\GooGetPathTest`,
				wantAppended: true,
			},
			{
				name:         "StringVariableEntry",
				kind:         registry.SZ,
				suffix:       `;%SystemRoot%\GooGetPathTest`,
				wantAppended: true,
			},
			{
				name:         "ExpandStringNonASCII",
				kind:         registry.EXPAND_SZ,
				suffix:       `;%SystemRoot%\GooGetPathTest;C:\Prüfung\工具`,
				wantAppended: true,
			},
			{
				name:         "StringNonASCII",
				kind:         registry.SZ,
				suffix:       `;%SystemRoot%\GooGetPathTest;C:\Prüfung\工具`,
				wantAppended: true,
			},
			{
				name:        "ExpandStringRootVariable",
				kind:        registry.EXPAND_SZ,
				suffix:      ";%GooGetRoot%",
				machineRoot: machineRootSameSZ,
				processRoot: true,
			},
			{
				name:        "ExpandStringRootVariableNotInProcess",
				kind:        registry.EXPAND_SZ,
				suffix:      ";%GooGetRoot%",
				machineRoot: machineRootSameSZ,
			},
			{
				name:        "ExpandStringRootVariableTrailingBackslash",
				kind:        registry.EXPAND_SZ,
				suffix:      `;%googetroot%\`,
				machineRoot: machineRootSameSZ,
			},
			{
				name:        "ExpandStringRootVariableOtherMachineRoot",
				kind:        registry.EXPAND_SZ,
				suffix:      ";%GooGetRoot%",
				machineRoot: machineRootOtherSZ,
			},
			{
				name:         "ExpandStringRootVariableWhenRootIsExpandSZ",
				kind:         registry.EXPAND_SZ,
				suffix:       ";%GooGetRoot%",
				machineRoot:  machineRootSameExpandSZ,
				wantRootKind: registry.EXPAND_SZ,
				wantAppended: true,
			},
			{
				name:         "ExpandStringRootVariableWhenRootIsExpandSZInProcess",
				kind:         registry.EXPAND_SZ,
				suffix:       ";%GooGetRoot%",
				machineRoot:  machineRootSameExpandSZ,
				wantRootKind: registry.EXPAND_SZ,
				processRoot:  true,
				wantAppended: true,
			},
			{
				name:         "StringRootVariable",
				kind:         registry.SZ,
				suffix:       ";%GooGetRoot%",
				machineRoot:  machineRootSameSZ,
				processRoot:  true,
				wantAppended: true,
			},
			{
				name:       "ExpandStringOtherVarExpandsToRoot",
				kind:       registry.EXPAND_SZ,
				suffix:     `;%GooGetPathTestDir%\ExpandStringOtherVarExpandsToRoot`,
				extraEnv:   []string{"GooGetPathTestDir=" + dir},
				skipOracle: true,
			},
			{
				name:         "ExpandStringTrailingSemicolon",
				kind:         registry.EXPAND_SZ,
				suffix:       `;%SystemRoot%\GooGetPathTest;`,
				wantAppended: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				restoreMachineEnvironmentOnCleanup(t)
				root := filepath.Join(dir, tc.name)
				_, original := rawMachineEnvironment(t)
				before := strings.TrimRight(original.value, ";") + tc.suffix
				setMachineEnvironmentValue(t, "Path", before, tc.kind)
				seedMachineRoot(t, tc.machineRoot, root)
				wantRootKind := tc.wantRootKind
				if wantRootKind == 0 {
					wantRootKind = registry.SZ
				}
				env := slices.Clone(tc.extraEnv)
				if tc.processRoot {
					env = append(env, "GooGetRoot="+root)
				}
				if out, err := r.invoke(t, env, installScriptPath(t), "-GooGetRoot", root); err != nil {
					t.Fatalf("install.ps1(-GooGetRoot %q) failed: %v\n%s", root, err, out)
				}
				want := before
				if tc.wantAppended {
					if strings.HasSuffix(before, ";") {
						want = before + root
					} else {
						want = before + ";" + root
					}
				}
				gotRoot, path := rawMachineEnvironment(t)
				wantRoot := registryValue{value: root, kind: wantRootKind, exists: true}
				if diff := cmp.Diff(wantRoot, gotRoot, cmp.AllowUnexported(registryValue{})); diff != "" {
					t.Errorf("install.ps1(-GooGetRoot %q): machine GooGetRoot mismatch (-want +got):\n%s", root, diff)
				}
				wantPath := registryValue{value: want, kind: tc.kind, exists: true}
				if diff := cmp.Diff(wantPath, path, cmp.AllowUnexported(registryValue{})); diff != "" {
					t.Errorf("install.ps1(-GooGetRoot %q): machine Path mismatch (-want +got):\n%s", root, diff)
				}
				if !tc.skipOracle {
					if gotPath := freshEnvironmentBlockPath(t); !pathContainsEntry(gotPath, root) {
						t.Errorf("install.ps1(-GooGetRoot %q): fresh CreateEnvironmentBlock PATH = %q, want entry %q", root, gotPath, root)
					}
				}
			})
		}
	})
}

func TestInstallScriptPathIdempotence(t *testing.T) {
	requireElevated(t)
	requireGitHubActions(t, "changes the machine environment")
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		dir := longPath(t, t.TempDir())
		for _, tc := range []struct {
			name        string
			kind        uint32
			suffix      string
			machineRoot machineRootSeed
			processRoot bool
		}{
			{name: "ExpandStringVariableEntry", kind: registry.EXPAND_SZ, suffix: `;%SystemRoot%\GooGetIdem`, machineRoot: machineRootUnset},
			{name: "ExpandStringRootVariable", kind: registry.EXPAND_SZ, suffix: ";%GooGetRoot%", machineRoot: machineRootSameSZ},
			{name: "ExpandStringRootVariableExpandSZRootInProcess", kind: registry.EXPAND_SZ, suffix: ";%GooGetRoot%", machineRoot: machineRootSameExpandSZ, processRoot: true},
			{name: "StringRootVariable", kind: registry.SZ, suffix: ";%GooGetRoot%", machineRoot: machineRootSameSZ},
			{name: "ExpandStringTrailingSemicolon", kind: registry.EXPAND_SZ, suffix: `;%SystemRoot%\GooGetIdem;`, machineRoot: machineRootUnset},
		} {
			t.Run(tc.name, func(t *testing.T) {
				restoreMachineEnvironmentOnCleanup(t)
				root := filepath.Join(dir, tc.name)
				_, orig := rawMachineEnvironment(t)
				setMachineEnvironmentValue(t, "Path", strings.TrimRight(orig.value, ";")+tc.suffix, tc.kind)
				seedMachineRoot(t, tc.machineRoot, root)
				var env []string
				if tc.processRoot {
					env = []string{"GooGetRoot=" + root}
				}
				if out, err := r.invoke(t, env, installScriptPath(t), "-GooGetRoot", root); err != nil {
					t.Fatalf("install.ps1(-GooGetRoot %q) run 1 failed: %v\n%s", root, err, out)
				}
				rootAfter1, pathAfter1 := rawMachineEnvironment(t)
				if out, err := r.invoke(t, env, installScriptPath(t), "-GooGetRoot", root); err != nil {
					t.Fatalf("install.ps1(-GooGetRoot %q) run 2 failed: %v\n%s", root, err, out)
				}
				checkMachineEnvironmentUnchanged(t, rootAfter1, pathAfter1)
			})
		}
	})
}

func TestInstallScriptPathEmpty(t *testing.T) {
	requireElevated(t)
	requireGitHubActions(t, "changes the machine environment")
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		dir := longPath(t, t.TempDir())
		for _, tc := range []struct {
			name string
			kind uint32
		}{
			{name: "EmptyExpandSZ", kind: registry.EXPAND_SZ},
			{name: "EmptySZ", kind: registry.SZ},
		} {
			t.Run(tc.name, func(t *testing.T) {
				restoreMachineEnvironmentOnCleanup(t)
				root := filepath.Join(dir, tc.name)
				setMachineEnvironmentValue(t, "Path", "", tc.kind)
				deleteMachineEnvironmentValue(t, "GooGetRoot")
				if out, err := r.invoke(t, nil, installScriptPath(t), "-GooGetRoot", root); err != nil {
					t.Fatalf("install.ps1(-GooGetRoot %q) failed: %v\n%s", root, err, out)
				}
				gotRoot, path := rawMachineEnvironment(t)
				wantRoot := registryValue{value: root, kind: registry.SZ, exists: true}
				if diff := cmp.Diff(wantRoot, gotRoot, cmp.AllowUnexported(registryValue{})); diff != "" {
					t.Errorf("install.ps1(-GooGetRoot %q): machine GooGetRoot mismatch (-want +got):\n%s", root, diff)
				}
				wantPath := registryValue{value: root, kind: tc.kind, exists: true}
				if diff := cmp.Diff(wantPath, path, cmp.AllowUnexported(registryValue{})); diff != "" {
					t.Errorf("install.ps1(-GooGetRoot %q): machine Path mismatch (-want +got):\n%s", root, diff)
				}
				if gotPath := freshEnvironmentBlockPath(t); !pathContainsEntry(gotPath, root) {
					t.Errorf("install.ps1(-GooGetRoot %q): fresh CreateEnvironmentBlock PATH = %q, want entry %q", root, gotPath, root)
				}
			})
		}
	})
}

func TestInstallScriptMissingPathFailsClosed(t *testing.T) {
	requireElevated(t)
	requireGitHubActions(t, "changes the machine environment")
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		restoreMachineEnvironmentOnCleanup(t)
		dir := longPath(t, t.TempDir())
		root := filepath.Join(dir, "MissingPath")
		other := filepath.Join(dir, "OtherBefore")
		setMachineEnvironmentValue(t, "GooGetRoot", other, registry.SZ)
		deleteMachineEnvironmentValue(t, "Path")
		rootBefore, pathBefore := rawMachineEnvironment(t)
		out, err := r.invoke(t, nil, installScriptPath(t), "-GooGetRoot", root)
		if err == nil {
			t.Fatalf("install.ps1(-GooGetRoot %q) succeeded with missing machine Path; output:\n%s", root, out)
		}
		checkOutputContains(t, root, out, "machine Path environment variable is missing or not a string")
		checkMachineEnvironmentUnchanged(t, rootBefore, pathBefore)
	})
}

func TestInstallScriptPathFreshnessAndLength(t *testing.T) {
	requireElevated(t)
	requireGitHubActions(t, "changes the machine environment")
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		restoreMachineEnvironmentOnCleanup(t)
		dir := longPath(t, t.TempDir())
		_, orig := rawMachineEnvironment(t)
		base := strings.TrimRight(orig.value, ";")

		seeds := []struct {
			name string
			path string
		}{
			{name: "First", path: base + `;%SystemRoot%\GooGetFresh1`},
			{name: "Long16K", path: base + strings.Repeat(`;C:\GooGetLongPathSeg`, 700) + `;%SystemRoot%\GooGetFreshLong`},
			{name: "Third", path: base + `;%SystemRoot%\GooGetFresh3`},
		}
		for _, s := range seeds {
			root := filepath.Join(dir, s.name)
			setMachineEnvironmentValue(t, "Path", s.path, registry.EXPAND_SZ)
			if out, err := r.invoke(t, nil, installScriptPath(t), "-GooGetRoot", root); err != nil {
				t.Errorf("%s: install.ps1(-GooGetRoot %q) failed: %v\n%s", s.name, root, err, out)
				continue
			}
			_, got := rawMachineEnvironment(t)
			want := s.path + ";" + root
			if got.value != want {
				t.Errorf("%s: install.ps1(-GooGetRoot %q): machine Path segments mismatch (-want +got):\n%s", s.name, root, cmp.Diff(strings.Split(want, ";"), strings.Split(got.value, ";")))
			}
			if !got.exists || got.kind != registry.EXPAND_SZ {
				t.Errorf("%s: install.ps1(-GooGetRoot %q): machine Path exists=%t kind=%d, want exists=true kind=%d (REG_EXPAND_SZ)", s.name, root, got.exists, got.kind, registry.EXPAND_SZ)
			}
		}

		// A ~16K non-ASCII Path must either be preserved losslessly (if
		// Win32_Environment returns it) or fail closed without modifying the
		// registry (if Win32_Environment omits it and reg.exe cannot safely
		// read non-ASCII entries through the console code page).
		nonASCIILong := base + strings.Repeat(`;C:\GooGetLongPathSeg`, 700) + `;%SystemRoot%\GooGetFreshLong;C:\Prüfung\工具`
		nonASCIIRoot := filepath.Join(dir, "Long16KNonASCII")
		setMachineEnvironmentValue(t, "Path", nonASCIILong, registry.EXPAND_SZ)
		rootBefore, pathBefore := rawMachineEnvironment(t)
		out, err := r.invoke(t, nil, installScriptPath(t), "-GooGetRoot", nonASCIIRoot)
		if err != nil {
			checkOutputContains(t, nonASCIIRoot, out, "cannot safely read non-ASCII")
			checkMachineEnvironmentUnchanged(t, rootBefore, pathBefore)
		} else {
			_, got := rawMachineEnvironment(t)
			want := nonASCIILong + ";" + nonASCIIRoot
			if got.value != want {
				t.Errorf("Long16KNonASCII: install.ps1(-GooGetRoot %q): machine Path segments mismatch (-want +got):\n%s", nonASCIIRoot, cmp.Diff(strings.Split(want, ";"), strings.Split(got.value, ";")))
			}
			if !got.exists || got.kind != registry.EXPAND_SZ {
				t.Errorf("Long16KNonASCII: install.ps1(-GooGetRoot %q): machine Path exists=%t kind=%d, want exists=true kind=%d (REG_EXPAND_SZ)", nonASCIIRoot, got.exists, got.kind, registry.EXPAND_SZ)
			}
		}
	})
}

// runInstallScriptFromPwsh starts install.ps1 in r.host from pwsh so r.host
// inherits pwsh's PSModulePath, verifying the language mode and exit status.
func runInstallScriptFromPwsh(t *testing.T, pwsh psHost, r scriptRunner, root string, extraArgs ...string) {
	t.Helper()
	// Windows PowerShell inherits PSModulePath from pwsh, as it does when
	// googet.exe is started from pwsh. Clearing or setting it here would hide
	// the failure these tests are for.
	args := append([]string{"-GooGetRoot", root}, extraArgs...)
	words := []string{"&", psQuote(r.host.exe)}
	for _, a := range r.commandArgs(psInvocation(installScriptPath(t), args)) {
		words = append(words, psQuote(a))
	}
	command := "Write-Output ('PSModulePath: ' + $env:PSModulePath); " + strings.Join(words, " ") + "; exit $LASTEXITCODE"
	rawOut, err := exec.Command(pwsh.exe, "-NoProfile", "-NonInteractive", "-Command", command).CombinedOutput()
	t.Logf("pwsh: %v\n%s", err, rawOut)
	if _, mode := splitLanguageMode(string(rawOut)); mode != r.mode {
		t.Fatalf("language mode of %s after install.ps1(-GooGetRoot %q) = %q, want %q", r.host.name, root, mode, r.mode)
	}
	if err != nil {
		t.Fatalf("install.ps1(-GooGetRoot %q) started from pwsh failed: %v", root, err)
	}
}

func TestInstallScriptWindowsPowerShellFromPwsh(t *testing.T) {
	requireElevated(t)
	hosts := powerShellHosts()
	windowsPowerShell, pwsh := hosts[0], hosts[1]
	requireHost(t, windowsPowerShell)
	requireHost(t, pwsh)
	for _, k := range []runnerKind{constrainedCommand, fullCommand} {
		t.Run(k.String(), func(t *testing.T) {
			r := scriptRunner{host: windowsPowerShell, runnerKind: k}
			requireFullLanguage(t, r)
			if r.mode == constrainedLanguage {
				requireConstrainedLanguage(t, r)
			}
			root := newRoot(t, "BU", "")
			runInstallScriptFromPwsh(t, pwsh, r, root, "-SkipEnvironment")
			checkCanonicalRoot(t, root)
		})
	}
}

func TestInstallScriptWindowsPowerShellFromPwshEnvironment(t *testing.T) {
	requireElevated(t)
	requireGitHubActions(t, "changes the machine environment")
	hosts := powerShellHosts()
	windowsPowerShell, pwsh := hosts[0], hosts[1]
	requireHost(t, windowsPowerShell)
	requireHost(t, pwsh)
	restoreMachineEnvironmentOnCleanup(t)
	r := scriptRunner{host: windowsPowerShell, runnerKind: constrainedCommand}
	requireConstrainedLanguage(t, r)
	root := filepath.Join(longPath(t, t.TempDir()), "FromPwshEnv")
	_, orig := rawMachineEnvironment(t)
	seed := strings.TrimRight(orig.value, ";") + `;%SystemRoot%\FromPwshTest`
	setMachineEnvironmentValue(t, "Path", seed, registry.EXPAND_SZ)
	runInstallScriptFromPwsh(t, pwsh, r, root)
	checkCanonicalRoot(t, root)
	gotRoot, path := rawMachineEnvironment(t)
	wantRoot := registryValue{value: root, kind: registry.SZ, exists: true}
	if diff := cmp.Diff(wantRoot, gotRoot, cmp.AllowUnexported(registryValue{})); diff != "" {
		t.Errorf("install.ps1(-GooGetRoot %q): machine GooGetRoot mismatch (-want +got):\n%s", root, diff)
	}
	wantPath := registryValue{value: seed + ";" + root, kind: registry.EXPAND_SZ, exists: true}
	if diff := cmp.Diff(wantPath, path, cmp.AllowUnexported(registryValue{})); diff != "" {
		t.Errorf("install.ps1(-GooGetRoot %q): machine Path mismatch (-want +got):\n%s", root, diff)
	}
}

// TestInstallScriptThroughExec runs install.ps1 the way googet does. Unlike
// the other tests it runs in FullLanguage: only a system-wide policy, which
// the tests do not set, runs this launch in ConstrainedLanguage.
func TestInstallScriptThroughExec(t *testing.T) {
	requireElevated(t)
	dir := t.TempDir()
	root := filepath.Join(dir, "GooGet")
	var out bytes.Buffer
	if err := goolib.Exec(installScriptPath(t), []string{"-GooGetRoot", root, "-SkipEnvironment"}, nil, &out); err != nil {
		t.Fatalf("goolib.Exec(install.ps1) on a new root failed: %v\n%s", err, out.String())
	}
	checkCanonicalRoot(t, root)

	junction := filepath.Join(dir, "junction")
	makeJunction(t, junction, root)
	for _, tc := range []struct{ root, wantErr string }{
		{junction, "not a regular directory"},
		{`C:\`, "volume root"},
		{filepath.Join(dir, "GooGet."), "invalid segments"},
	} {
		out.Reset()
		if err := goolib.Exec(installScriptPath(t), []string{"-GooGetRoot", tc.root, "-SkipEnvironment"}, nil, &out); err == nil {
			t.Errorf("goolib.Exec(install.ps1) on %s succeeded, want failure\n%s", tc.root, out.String())
		} else {
			checkOutputContains(t, tc.root, out.String(), tc.wantErr)
		}
	}
	checkCanonicalRoot(t, root)
}

func TestInstallScriptReadBackDetectsDifferences(t *testing.T) {
	requireElevated(t)
	cases := []struct {
		name, owner, dacl string
		// want is a substring of the reported problem, or empty for none.
		want string
	}{
		{name: "Canonical", owner: "BA", dacl: canonicalRootDACL},
		{name: "CanonicalOwnerAsSID", owner: "S-1-5-32-544", dacl: canonicalRootDACL},
		{name: "UsersOwner", owner: "BU", dacl: canonicalRootDACL, want: "owner is BU"},
		{name: "SystemOwner", owner: "SY", dacl: canonicalRootDACL},
		{name: "TrustedInstallerOwner", owner: "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464", dacl: canonicalRootDACL},
		{name: "DomainAccountOwner", owner: "S-1-5-21-1-2-3-500", dacl: canonicalRootDACL, want: "owner is S-1-5-21-1-2-3-500"},
		{name: "NotProtected", owner: "BA", dacl: "D:(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1200a9;;;BU)", want: "not protected"},
		// Get-Acl omits a NULL DACL from its SDDL form.
		{name: "NullDACL", owner: "BA", dacl: "D:NO_ACCESS_CONTROL", want: "DACL is missing"},
		{name: "ExtraReadEntry", owner: "BA", dacl: canonicalRootDACL + "(A;OICI;0x1200a9;;;WD)"},
		{name: "ExtraInheritOnlyGenericRead", owner: "BA", dacl: canonicalRootDACL + "(A;OICIIO;GRGX;;;WD)"},
		{name: "ExtraTrustedInstallerFullControl", owner: "BA", dacl: canonicalRootDACL + "(A;OICI;FA;;;S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464)"},
		{name: "ExtraWriteEntry", owner: "BA", dacl: canonicalRootDACL + "(A;OICI;0x1301bf;;;AU)", want: "entry for AU allows more than reading: (A;OICI;0x1301bf;;;AU)"},
		// Windows splits non-inherit-only GR on a directory into FR and an
		// inherit-only GR entry, both of which count as read-only.
		{name: "ExtraGenericRead", owner: "BA", dacl: canonicalRootDACL + "(A;OICI;GR;;;WD)"},
		{name: "ExtraInheritOnlyGenericWrite", owner: "BA", dacl: canonicalRootDACL + "(A;OICIIO;GW;;;WD)", want: "entry for WD allows more than reading"},
		{name: "ExtraCreatorOwner", owner: "BA", dacl: canonicalRootDACL + "(A;OICIIO;0x1200a9;;;CO)", want: "entry for CO does not belong on the root"},
		{name: "UsersModify", owner: "BA", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1301bf;;;BU)", want: "entry for BU allows more than reading: (A;OICI;0x1301bf;;;BU)"},
		{name: "UsersNotObjectInherit", owner: "BA", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;CI;0x1200a9;;;BU)", want: "entry (A;OICI;0x1200a9;;;BU) is missing"},
		{name: "UsersInheritOnly", owner: "BA", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICIIO;0x1200a9;;;BU)", want: "entry (A;OICI;0x1200a9;;;BU) is missing"},
		{name: "UsersDeny", owner: "BA", dacl: canonicalRootDACL + "(D;OICI;0x1200a9;;;BU)", want: "entry is not an allow entry: (D;OICI;0x1200a9;;;BU)"},
		{name: "EveryoneInsteadOfUsers", owner: "BA", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1200a9;;;WD)", want: "entry (A;OICI;0x1200a9;;;BU) is missing"},
	}
	forEachRunner(t, []runnerKind{constrainedCommand, fullCommand}, func(t *testing.T, r scriptRunner) {
		exprs := make([]string, len(cases))
		dirs := make([]string, len(cases))
		for i, tc := range cases {
			dirs[i] = filepath.Join(t.TempDir(), tc.name)
			if err := os.Mkdir(dirs[i], 0755); err != nil {
				t.Fatal(err)
			}
			resetSecurityOnCleanup(t, dirs[i])
			setSecurity(t, dirs[i], tc.owner, tc.dacl)
			exprs[i] = "Get-GooGetSddlProblem (Get-GooGetRootSddl " + psQuote(dirs[i]) + ")"
		}
		got := evalEach(t, r, nil, exprs)
		for i, tc := range cases {
			if tc.want == "" && got[i] != "" || !strings.Contains(got[i], tc.want) {
				t.Errorf("Get-GooGetSddlProblem(%s) = %q, want %q (descriptor %s)", tc.name, got[i], tc.want, ownerAndDACL(t, dirs[i]))
			}
		}
	})
}

func TestInstallScriptSteadyStateMakesNoChanges(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BA", canonicalRootDACL)
		// The owner of the files this process creates depends on its token,
		// so it is set.
		entries := makeEntries(t, root, []entryFixture{
			{path: `googet.exe`, owner: "BA"},
			{path: `repos\`, owner: "BA"},
			{path: `repos\repo.repo`, owner: "SY"},
			{path: `cache\`, owner: "BA"},
			{path: `cache\pkg.goo`, owner: "BA", dacl: "D:(A;;0x1200a9;;;WD)"},
		})
		checkCanonicalRoot(t, root)
		paths := append([]string{root}, entries...)
		type state struct {
			sddl  string
			times [2]int64
		}
		snapshot := func() map[string]state {
			m := map[string]state{}
			for _, p := range paths {
				m[p] = state{sddl: ownerAndDACL(t, p), times: fileTimes(t, p)}
			}
			return m
		}
		before := snapshot()

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: paths})
		if err != nil {
			t.Fatalf("Set-GooGetRootPermissions failed: %v\n%s", err, out)
		}
		if len(steps) != 0 {
			t.Errorf("Set-GooGetRootPermissions on a canonical root made %d permission changes, want none", len(steps))
		}
		out, err = runInstallScript(t, r, root)
		if err != nil {
			t.Fatalf("install.ps1 failed: %v\n%s", err, out)
		}
		if strings.Contains(out, "Setting permissions") {
			t.Errorf("install.ps1 changed the permissions of a canonical root:\n%s", out)
		}
		after := snapshot()
		if diff := cmp.Diff(before, after, cmp.AllowUnexported(state{})); diff != "" {
			t.Errorf("security descriptors or times changed (-before +after):\n%s", diff)
		}

		// Control: icacls.exe granting an entry that is already present still
		// updates the change time, so the comparison above detects writes.
		icacls := filepath.Join(os.Getenv("SystemRoot"), "System32", "icacls.exe")
		if out, err := exec.Command(icacls, root, "/grant:r", usersArg+":(OI)(CI)RX", "/L", "/Q").CombinedOutput(); err != nil {
			t.Fatalf("icacls: %v\n%s", err, out)
		}
		if fileTimes(t, root) == after[root].times {
			t.Errorf("precondition: an icacls.exe write did not change the times of %s", root)
		}
	})
}

func TestInstallScriptRepairNeverWidensAccess(t *testing.T) {
	requireElevated(t)
	fixtures := []struct {
		name, parent string
		// owner and dacl are set on the root unless owner is empty.
		owner, dacl string
		// stagingParent, if not empty, is the DACL of a directory that the
		// root is created in and then moved out of into its parent, so that
		// its inherited entries are those of the staging directory.
		stagingParent string
		// kept are the extra entries that the repair keeps.
		kept []string
	}{
		{name: "UntrustedUsersOwner", owner: "BU", dacl: "D:P(A;OICI;FA;;;BU)(A;OICI;FA;;;BA)"},
		{name: "ExplicitUsersModify", owner: "BA", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1301bf;;;BU)"},
		{name: "LeftoverCanonicalTrusteeEntries", owner: "BA", dacl: canonicalRootDACL + "(A;CI;0x1301bf;;;BU)(A;OICIIO;FA;;;BU)(A;CI;FA;;;SY)"},
		{name: "ExtraTrustees", owner: "BA", dacl: canonicalRootDACL + "(A;OICI;0x1200a9;;;WD)(A;OICI;0x1301bf;;;AU)(A;OICI;FA;;;NS)", kept: []string{"(A;OICI;0x1200a9;;;WD)"}},
		// The inherited read-only entry becomes explicit.
		{name: "InheritedReadOnlyEntry", parent: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1200a9;;;BU)(A;OICI;FR;;;WD)(A;CI;0x116;;;BU)", kept: []string{"(A;OICI;FR;;;WD)"}},
		{name: "DenyAdministratorsWrite", owner: "BA", dacl: "D:P(D;OICI;0x2;;;BA)" + strings.Join(canonicalRootACEs, "")},
		{name: "DenyUsersWrite", owner: "BA", dacl: "D:P(D;OICI;0x116;;;BU)(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;FA;;;BU)"},
		{name: "DenyEveryoneWrite", owner: "BU", dacl: "D:P(D;OICI;0x2;;;WD)(A;OICI;FA;;;BA)(A;OICI;FA;;;BU)"},
		{name: "DenyEveryoneWriteWithEveryoneFullControl", owner: "BA", dacl: "D:P(D;OICI;0x116;;;WD)" + strings.Join(canonicalRootACEs, "") + "(A;OICI;FA;;;WD)"},
		{name: "InheritedFromUsersWritableParent", parent: usersWritableParent},
		{name: "UnprotectedUsersModifyUnderUsersWritableParent", parent: usersWritableParent, owner: "BU", dacl: "D:(A;OICI;0x1301bf;;;BU)"},
		{name: "ProtectedUsersModifyUnderUsersWritableParent", parent: usersWritableParent, owner: "BA", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1301bf;;;BU)"},
		// The inherited entries of the moved root are narrower than those
		// its new parent would give it.
		{name: "StaleInheritedEntriesUnderUsersWritableParent", parent: usersWritableParent, stagingParent: canonicalRootDACL},
	}
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, f := range fixtures {
			t.Run(f.name, func(t *testing.T) {
				parent := t.TempDir()
				if f.parent != "" {
					parent = filepath.Join(parent, "ProgramData")
					if err := os.Mkdir(parent, 0755); err != nil {
						t.Fatal(err)
					}
					resetSecurityOnCleanup(t, parent)
					setSecurity(t, parent, "BA", f.parent)
				}
				root := filepath.Join(parent, "GooGet")
				created := root
				if f.stagingParent != "" {
					staging := filepath.Join(t.TempDir(), "Staging")
					if err := os.Mkdir(staging, 0755); err != nil {
						t.Fatal(err)
					}
					resetSecurityOnCleanup(t, staging)
					setSecurity(t, staging, "BA", f.stagingParent)
					created = filepath.Join(staging, "GooGet")
				}
				if err := os.MkdirAll(filepath.Join(created, "repos"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(created, "googet.exe"), nil, 0644); err != nil {
					t.Fatal(err)
				}
				if created != root {
					if err := os.Rename(created, root); err != nil {
						t.Fatal(err)
					}
				}
				repos := filepath.Join(root, "repos")
				googetExe := filepath.Join(root, "googet.exe")
				resetSecurityOnCleanup(t, root)
				if f.owner != "" {
					setSecurity(t, root, f.owner, f.dacl)
				}
				paths := []string{root, repos, googetExe}
				before := map[string]string{}
				for _, p := range paths {
					before[p] = ownerAndDACL(t, p)
					t.Logf("before: %s: %s", p, before[p])
				}

				out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: paths, recordAsserts: true})
				if err != nil {
					t.Fatalf("Set-GooGetRootPermissions failed: %v\n%s", err, out)
				}
				checkRepairSequence(t, root, steps, f.kept...)
				checkIcaclsArguments(t, root, steps)
				checkRootLockedAfterDeny(t, root, steps)
				checkNarrowingOnly(t, root, before[root], canonicalRootACEs, steps)
				checkNarrowingOnly(t, repos, before[repos], inheritedRootACEs("OICIID"), steps)
				checkNarrowingOnly(t, googetExe, before[googetExe], inheritedRootACEs("ID"), steps)
				checkCanonicalRoot(t, root, f.kept...)
				checkACLDirectoriesRemoved(t, steps)
			})
		}
	})
}

func TestInstallScriptStopsAtFailedIcaclsStep(t *testing.T) {
	requireElevated(t)
	grants := strings.Join(append([]string{"/inheritance:r", "/grant:r"}, canonicalGrants...), " ")
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range []struct {
			name string
			// fail selects the failing icacls.exe call; see replayOptions.
			fail string
			// wantStep is the arguments of the failing call after the target,
			// as a regular expression.
			wantStep string
			// wantACLDirectory is whether an ACL directory is set up before
			// the failing call.
			wantACLDirectory bool
			// targetsACLDirectory is whether the failing call changes the ACL
			// directory, which the error then names instead of the root.
			targetsACLDirectory bool
			// wantKept is whether the deny entry that install.ps1 adds is
			// kept, because the root already denies Everyone.
			wantKept bool
		}{
			// The Everyone deny entry must stay while the Everyone allow
			// entry does.
			{name: "Root", fail: "/inheritance:r", wantStep: regexp.QuoteMeta(grants)},
			{name: "RootDeny", fail: "/deny", wantStep: regexp.QuoteMeta("/deny " + rootDenyArgument), wantKept: true},
			{name: "ACLDirectoryLock", fail: aclDirectoryPrefix + "[0-9]+ /inheritance:r", wantStep: regexp.QuoteMeta(strings.Join(aclDirectoryLockArgs, " ")), wantACLDirectory: true, targetsACLDirectory: true, wantKept: true},
			{name: "Restore", fail: "/restore", wantStep: `/restore .*\\acl\.txt`, wantACLDirectory: true, wantKept: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := newRoot(t, "BA", "D:P(D;OICI;0x116;;;WD)"+strings.Join(canonicalRootACEs, "")+"(A;OICI;FA;;;WD)")
				before := ownerAndDACL(t, root)
				env := guardMachineEnvironment(t)

				out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: []string{root}, fail: tc.fail, recordAsserts: true, setEnvironment: env.mayUpdate})

				wantPath := regexp.QuoteMeta(root)
				if tc.targetsACLDirectory {
					wantPath = regexp.QuoteMeta(filepath.Join(os.Getenv("ProgramFiles"), aclDirectoryPrefix)) + `[0-9]+`
				}
				wantMessage := regexp.MustCompile(`Permissions on ` + wantPath + ` were not applied: icacls ` + tc.wantStep + ` exited with code 5`)
				if err == nil {
					t.Errorf("Set-GooGetRootPermissions succeeded although icacls.exe failed\n%s", out)
				} else if !wantMessage.MatchString(strings.Join(strings.Fields(out), " ")) {
					t.Errorf("install.ps1 output on %s does not match %q:\n%s", root, wantMessage, out)
				} else {
					checkNoLanguageError(t, out)
				}
				if kept := strings.Contains(strings.Join(strings.Fields(out), " "), "Kept the deny entry for Everyone on "+root); kept != tc.wantKept {
					t.Errorf("output reports that the deny entry was kept: %v, want %v\n%s", kept, tc.wantKept, out)
				}
				failed := slices.IndexFunc(steps, func(s permissionStep) bool { return s.Exit != 0 })
				if failed < 0 || steps[failed].Exit != 5 || !regexp.MustCompile(`^`+tc.wantStep+` /L /Q$`).MatchString(strings.Join(steps[failed].Args[1:], " ")) {
					t.Fatalf("the first failing step is not the icacls.exe call %q", tc.wantStep)
				}
				// Only the cleanup of the ACL directory may follow.
				for i, s := range steps[failed+1:] {
					if len(s.Args) == 0 || !isACLDirectory(s.Args[0]) {
						t.Errorf("step %d (%s %q) ran after icacls.exe failed", failed+i+2, s.Label, s.Args)
					}
				}
				checkIcaclsArguments(t, root, steps)
				checkNarrowingOnly(t, root, before, canonicalRootACEs, steps)
				if tc.wantACLDirectory {
					checkACLDirectoriesRemoved(t, steps)
				} else if paths := aclDirectories(steps); len(paths) != 0 {
					t.Errorf("ACL directories %q were set up after icacls.exe failed", paths)
				}
				env.unchanged(t)
			})
		}
	})
}

func TestInstallScriptRefusesEntriesAddedBeforeLock(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := filepath.Join(t.TempDir(), "GooGet")
		planted := filepath.Join(root, "planted.txt")
		env := guardMachineEnvironment(t)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: []string{root}, plant: planted, setEnvironment: env.mayUpdate})

		if err == nil {
			t.Errorf("Set-GooGetRootPermissions succeeded on a new root with an added entry, want failure\n%s", out)
		} else {
			checkOutputContains(t, root, out, "entries were added to it before its permissions were set")
			checkNoLanguageError(t, out)
		}
		if _, err := os.Stat(planted); err != nil {
			t.Errorf("precondition: %v", err)
		}
		checkIcaclsArguments(t, root, steps)
		env.unchanged(t)
	})
}

func TestInstallScriptReportsFailedReadBack(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BU", canonicalRootDACL+"(A;OICI;0x1301bf;;;AU)")
		env := guardMachineEnvironment(t)

		// An entry added after every icacls.exe call makes the final check
		// fail.
		out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: []string{root}, addACE: "(A;;FA;;;WD)", recordAsserts: true, setEnvironment: env.mayUpdate})

		if err == nil {
			t.Errorf("Set-GooGetRootPermissions succeeded although the final check fails\n%s", out)
		} else {
			checkOutputContains(t, root, out, "were not applied (entry for WD allows more than reading: (A;;FA;;;WD))")
			checkNoLanguageError(t, out)
		}
		if !slices.ContainsFunc(steps, isRestore) {
			t.Errorf("icacls /restore did not run")
		}
		checkACLDirectoriesRemoved(t, steps)
		env.unchanged(t)
	})
}

func TestInstallScriptRechecksAfterReadBack(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		if err := os.Mkdir(target, 0755); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(dir, "GooGet")
		if err := os.Mkdir(root, 0755); err != nil {
			t.Fatal(err)
		}
		googetExe := filepath.Join(root, "googet.exe")
		if err := os.WriteFile(googetExe, nil, 0644); err != nil {
			t.Fatal(err)
		}
		resetSecurityOnCleanup(t, root)
		setSecurity(t, root, "BA", canonicalRootDACL)
		t.Cleanup(func() {
			if err := os.Remove(googetExe); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("removing %s: %v", googetExe, err)
			}
		})
		env := guardMachineEnvironment(t)

		// googet.exe is replaced with a junction after the descriptor of the
		// canonical root is read.
		swap := fmt.Sprintf("Remove-Item -LiteralPath %s -Force; $null = New-Item -ItemType Junction -Path %s -Value %s",
			psQuote(googetExe), psQuote(googetExe), psQuote(target))
		out, steps, err := replayRootPermissions(t, r, root, replayOptions{afterFirstRead: swap, setEnvironment: env.mayUpdate})

		if !isReparsePoint(t, googetExe) {
			t.Fatalf("precondition: %s was not replaced with a junction:\n%s", googetExe, out)
		}
		if err == nil {
			t.Errorf("Set-GooGetRootPermissions succeeded after googet.exe was replaced with a junction, want failure\n%s", out)
		} else {
			checkOutputContains(t, root, out, "not a regular file")
			checkNoLanguageError(t, out)
		}
		if len(steps) != 0 {
			t.Errorf("Set-GooGetRootPermissions on a canonical root made %d permission changes, want none", len(steps))
		}
		env.unchanged(t)
	})
}

// deletedAccountSID creates a local account, deletes it and returns its SID,
// which then maps to no account.
func deletedAccountSID(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("googet%d", os.Getpid())
	// net user asks for confirmation if the password is longer than 14
	// characters.
	password := fmt.Sprintf("Gg-%08x!", uint32(time.Now().UnixNano()))
	if out, err := exec.Command("net.exe", "user", name, password, "/add").CombinedOutput(); err != nil {
		t.Fatalf("net user %s /add: %v\n%s", name, err, out)
	}
	sid, _, _, lookupErr := windows.LookupSID("", name)
	if out, err := exec.Command("net.exe", "user", name, "/delete").CombinedOutput(); err != nil {
		t.Fatalf("net user %s /delete: %v\n%s", name, err, out)
	}
	if lookupErr != nil {
		t.Fatalf("LookupSID(%s): %v", name, lookupErr)
	}
	return sid.String()
}

// checkMachineEnvironmentSet checks that the machine GooGetRoot is root and
// that the machine Path contains root once.
func checkMachineEnvironmentSet(t *testing.T, root string) {
	t.Helper()
	googetRoot, path := rawMachineEnvironment(t)
	if googetRoot.value != root {
		t.Errorf("machine GooGetRoot = %q, want %q", googetRoot.value, root)
	}
	if n := strings.Count(";"+path.value+";", ";"+root+";"); n != 1 {
		t.Errorf("machine Path = %q, want it to contain %q once", path.value, root)
	}
}

func TestInstallScriptRepairsUnresolvableSID(t *testing.T) {
	requireElevated(t)
	requireGitHubActions(t, "creates and deletes a local account")
	deleted := deletedAccountSID(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range []struct{ name, sid string }{
			{name: "DeletedLocalAccount", sid: deleted},
			{name: "UnknownDomain", sid: "S-1-5-21-1-2-3-1001"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := filepath.Join(longPath(t, t.TempDir()), "GooGet")
				if err := os.Mkdir(root, 0755); err != nil {
					t.Fatal(err)
				}
				resetSecurityOnCleanup(t, root)
				setSecurity(t, root, "BA", canonicalRootDACL+"(A;OICI;FA;;;"+tc.sid+")")
				if sddl := ownerAndDACL(t, root); !strings.Contains(sddl, ";;;"+tc.sid+")") {
					t.Fatalf("precondition: %s has no entry for %s", sddl, tc.sid)
				}
				restoreMachineEnvironmentOnCleanup(t)
				directoriesBefore := programFilesACLDirectories(t)

				if out, err := r.invoke(t, nil, installScriptPath(t), "-GooGetRoot", root); err != nil {
					t.Fatalf("install.ps1 failed: %v\n%s", err, out)
				}
				checkCanonicalRoot(t, root)
				checkNoNewACLDirectories(t, directoriesBefore)
				checkMachineEnvironmentSet(t, root)
			})
		}
	})
}

func TestInstallScriptRepairsDomainRelativeAlias(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		// SDDL names these accounts with aliases that are relative to the
		// account domain of the machine.
		for _, tc := range []struct{ name, alias string }{
			{name: "LocalAdministrator", alias: "LA"},
			{name: "LocalGuest", alias: "LG"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := filepath.Join(longPath(t, t.TempDir()), "GooGet")
				if err := os.Mkdir(root, 0755); err != nil {
					t.Fatal(err)
				}
				resetSecurityOnCleanup(t, root)
				setSecurity(t, root, "BA", canonicalRootDACL+"(A;OICI;FA;;;"+tc.alias+")")
				if sddl := ownerAndDACL(t, root); !strings.Contains(sddl, ";;;"+tc.alias+")") {
					t.Fatalf("precondition: %s has no entry for %s", sddl, tc.alias)
				}
				envArgs, env := environmentArgs(t)
				args := append([]string{"-GooGetRoot", root}, envArgs...)
				directoriesBefore := programFilesACLDirectories(t)

				if out, err := r.invoke(t, nil, installScriptPath(t), args...); err != nil {
					t.Fatalf("install.ps1 failed: %v\n%s", err, out)
				}
				checkCanonicalRoot(t, root)
				checkNoNewACLDirectories(t, directoriesBefore)
				env.installedFor(t, root)
			})
		}
	})
}

// TestInstallScriptRemovesACLDirectory checks that the ACL directory in
// Program Files is removed whether the repair succeeds or fails, and that the
// repair fails if the directory cannot be removed.
func TestInstallScriptRemovesACLDirectory(t *testing.T) {
	requireElevated(t)
	tampered := strings.Join([]string{"GooGet", canonicalRootDACL + "(A;OICI;FA;;;WD)"}, "', '")
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range []struct {
			name string
			o    replayOptions
			// wantErr is a substring of the error, or empty for success.
			wantErr string
			// wantLeft is whether the ACL directory is left behind.
			wantLeft bool
			// owner and dacl are those of the root before the run, by
			// default BA and the canonical entries plus one for Everyone.
			owner, dacl string
			// wantACEs, if not nil, are the entries of the root after the
			// run.
			wantACEs []string
			// wantNoRestore is whether icacls /restore must not run.
			wantNoRestore bool
		}{
			{name: "Success"},
			{name: "FailedRestore", o: replayOptions{fail: "/restore"}, wantErr: "were not applied: icacls /restore"},
			// The file is checked after it is written.
			{name: "FileChangedBeforeRead", o: replayOptions{afterACLFileWrite: "Microsoft.PowerShell.Management\\Set-Content -LiteralPath $LiteralPath -Value @('" + tampered + "') -Encoding Unicode"}, wantErr: "unexpected content in"},
			// Only Administrators and SYSTEM can change the file after the
			// check. Such a change is written to the root, which then grants
			// more than before, and reported by the final check.
			{name: "FileChangedAfterRead", owner: "BU", o: replayOptions{afterACLFileRead: "Microsoft.PowerShell.Management\\Set-Content -LiteralPath $LiteralPath -Value @('" + tampered + "') -Encoding Unicode"}, wantErr: "were not applied (entry for WD allows more than reading: (A;OICI;FA;;;WD))", wantACEs: append(slices.Clone(canonicalRootACEs), "(A;OICI;FA;;;WD)")},
			// break unwinds without running catch blocks, as a stopped
			// pipeline does, but runs finally blocks.
			{name: "BreakUnwinding", o: replayOptions{afterACLFileRead: "break", stopsPipeline: true}, wantErr: "INTERRUPTED"},
			{name: "ACLDirectoryChanged", o: replayOptions{afterACLDirectoryLock: "& (Join-Path $env:SystemRoot 'System32\\icacls.exe') $path /grant '*S-1-1-0:(OI)(CI)F' /L /Q | Out-Host"}, wantErr: "(DACL has 3 entries)"},
			{name: "EntryAddedToACLDirectory", o: replayOptions{afterACLFileRead: "$null = New-Item -ItemType File -Path (Join-Path (Split-Path -Parent $LiteralPath) 'planted.txt')"}, wantErr: "Refusing to remove", wantLeft: true},
			// An entry added after the lock and before the file is written is
			// refused before icacls /restore runs.
			{name: "EntryAddedBeforeACLFileWrite", o: replayOptions{afterACLDirectoryLock: "$null = New-Item -ItemType File -Path (Join-Path $path 'planted.txt')"}, wantErr: "Refusing to use", wantLeft: true, wantNoRestore: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				owner, dacl := tc.owner, tc.dacl
				if owner == "" {
					owner = "BA"
				}
				if dacl == "" {
					dacl = canonicalRootDACL + "(A;OICI;FA;;;WD)"
				}
				root := newRoot(t, owner, dacl)
				env := guardMachineEnvironment(t)

				o := tc.o
				o.snapshot = []string{root}
				o.recordAsserts = true
				o.setEnvironment = env.mayUpdate
				out, steps, err := replayRootPermissions(t, r, root, o)
				paths := aclDirectories(steps)

				checkIcaclsArguments(t, root, steps)
				if tc.wantNoRestore && slices.ContainsFunc(steps, isRestore) {
					t.Errorf("icacls /restore ran")
				}
				if tc.wantACEs != nil {
					_, _, aces, err := parseOwnerAndDACL(ownerAndDACL(t, root))
					if err != nil {
						t.Fatal(err)
					}
					if diff := cmp.Diff(slices.Sorted(slices.Values(tc.wantACEs)), slices.Sorted(slices.Values(aces))); diff != "" {
						t.Errorf("DACL entries of %s mismatch (-want +got):\n%s", root, diff)
					}
				}
				if tc.wantErr == "" {
					if err != nil {
						t.Fatalf("Set-GooGetRootPermissions failed: %v\n%s", err, out)
					}
					checkCanonicalRoot(t, root)
					env.installedFor(t, root)
				} else {
					if err == nil {
						t.Errorf("Set-GooGetRootPermissions succeeded, want failure\n%s", out)
					} else {
						checkOutputContains(t, root, out, tc.wantErr)
						checkNoLanguageError(t, out)
					}
					env.unchanged(t)
				}
				checkEmptyDir(t, root)
				if !tc.wantLeft {
					checkACLDirectoriesRemoved(t, steps)
					return
				}
				if len(paths) != 1 {
					t.Fatalf("ACL directories %q, want one", paths)
				}
				if _, err := os.Stat(filepath.Join(paths[0], "planted.txt")); err != nil {
					t.Errorf("the entry added to the ACL directory is gone: %v", err)
				}
			})
		}
	})
}

// TestInstallScriptRechecksRootBeforeRestore replaces the root with a
// junction after the file for icacls /restore is read back and checks that
// icacls /restore does not run. A file added to the ACL directory makes its
// removal fail too, which must not hide the first error.
func TestInstallScriptRechecksRootBeforeRestore(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		if err := os.Mkdir(target, 0755); err != nil {
			t.Fatal(err)
		}
		root := newRootIn(t, dir, "BA", canonicalRootDACL+"(A;OICI;FA;;;WD)")
		moved := filepath.Join(dir, "moved")
		resetSecurityOnCleanup(t, moved)
		t.Cleanup(func() {
			if isReparsePoint(t, root) {
				if err := os.Remove(root); err != nil {
					t.Errorf("removing junction %s: %v", root, err)
				}
			}
		})
		targetBefore := ownerAndDACL(t, target)
		env := guardMachineEnvironment(t)

		swap := fmt.Sprintf("$null = New-Item -ItemType File -Path (Join-Path (Split-Path -Parent $LiteralPath) 'planted.txt'); Rename-Item -LiteralPath %s -NewName %s; $null = New-Item -ItemType Junction -Path %s -Value %s",
			psQuote(root), psQuote(filepath.Base(moved)), psQuote(root), psQuote(target))
		out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: []string{target}, afterACLFileRead: swap, recordAsserts: true, setEnvironment: env.mayUpdate})
		paths := aclDirectories(steps)

		if !isReparsePoint(t, root) {
			t.Fatalf("precondition: %s was not replaced with a junction:\n%s", root, out)
		}
		if len(paths) != 1 {
			t.Fatalf("precondition: ACL directories %q, want one:\n%s", paths, out)
		}
		if _, err := os.Stat(filepath.Join(paths[0], "planted.txt")); err != nil {
			t.Fatalf("precondition: no file was added to the ACL directory: %v\n%s", err, out)
		}
		if err == nil {
			t.Errorf("Set-GooGetRootPermissions succeeded after the root was replaced with a junction, want failure\n%s", out)
		} else {
			checkOutputContains(t, root, out, "Refusing to use "+root+" because it is not a regular directory")
			checkOutputContains(t, root, out, "Could not remove "+paths[0])
			checkNoLanguageError(t, out)
		}
		if slices.ContainsFunc(steps, isRestore) {
			t.Errorf("icacls /restore ran after %s was replaced with a junction", root)
		}
		if after := ownerAndDACL(t, target); after != targetBefore {
			t.Errorf("security descriptor of junction target changed:\nbefore: %s\nafter:  %s", targetBefore, after)
		}
		env.unchanged(t)
	})
}

// usersWritableParent is like the default DACL of ProgramData, which lets
// users create files and folders in its subfolders.
const usersWritableParent = "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICIIO;FA;;;CO)(A;OICI;0x1200a9;;;BU)(A;CI;0x116;;;BU)"

// TestInstallScriptDenyBlocksRootSwap has a user who is not an
// administrator, but whom the root lets delete it, try to replace the root
// with a junction right before icacls /restore writes it.
func TestInstallScriptDenyBlocksRootSwap(t *testing.T) {
	requireElevated(t)
	tok, err := filteredToken()
	if err != nil {
		t.Fatal(err)
	}
	defer tok.Close()
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		parent := filepath.Join(t.TempDir(), "ProgramData")
		if err := os.Mkdir(parent, 0755); err != nil {
			t.Fatal(err)
		}
		resetSecurityOnCleanup(t, parent)
		setSecurity(t, parent, "BA", usersWritableParent)
		root := newRootIn(t, parent, "BA", canonicalRootDACL+"(A;OICI;FA;;;WD)")
		moved := filepath.Join(parent, "moved")
		resetSecurityOnCleanup(t, moved)
		t.Cleanup(func() {
			if isReparsePoint(t, root) {
				if err := os.Remove(root); err != nil {
					t.Errorf("removing junction %s: %v", root, err)
				}
			}
		})
		target := filepath.Join(t.TempDir(), "target")
		if err := os.Mkdir(target, 0755); err != nil {
			t.Fatal(err)
		}
		targetBefore := ownerAndDACL(t, target)
		before := ownerAndDACL(t, root)
		if granted, err := accessGranted(tok, before, windows.DELETE); err != nil || !granted {
			t.Fatalf("precondition: a user who is not an administrator cannot delete %s (%s): %v", root, before, err)
		}
		env := guardMachineEnvironment(t)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: []string{root}, swapBeforeRestore: moved, swapTarget: target, setEnvironment: env.mayUpdate})

		swaps := slices.DeleteFunc(slices.Clone(steps), func(s permissionStep) bool { return s.Label != "Swap" })
		if len(swaps) != 1 {
			t.Fatalf("got %d swap attempts, want 1:\n%s", len(swaps), out)
		}
		switch swaps[0].Exit {
		case 0:
			t.Errorf("a user who is not an administrator replaced %s with a junction before icacls /restore", root)
		case 1:
		default:
			t.Errorf("swap attempt exited with %d, want 1 (access denied)", swaps[0].Exit)
		}
		if after := ownerAndDACL(t, target); after != targetBefore {
			t.Errorf("security descriptor of junction target changed:\nbefore: %s\nafter:  %s", targetBefore, after)
		}
		if isReparsePoint(t, root) {
			t.Fatalf("%s was replaced with a junction:\n%s", root, out)
		}
		if err != nil {
			t.Fatalf("Set-GooGetRootPermissions failed: %v\n%s", err, out)
		}
		checkCanonicalRoot(t, root)
		checkRootLockedAfterDeny(t, root, steps)
		env.installedFor(t, root)
	})
}

// securityInfo returns the parts of the security descriptor of path selected
// by info in SDDL form, with SeSecurityPrivilege enabled so that the SACL can
// be read.
func securityInfo(t *testing.T, path string, info windows.SECURITY_INFORMATION) string {
	t.Helper()
	var sddl string
	withPrivilege(t, "SeSecurityPrivilege", func() {
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, info)
		if err != nil {
			t.Fatalf("GetNamedSecurityInfo(%q, %#x): %v", path, info, err)
		}
		sddl = sd.String()
	})
	return sddl
}

// parseSACL returns the protection flag and the entries of the SACL in sddl,
// a SACL in SDDL form.
func parseSACL(sddl string) (protected bool, aces []string) {
	rest, _ := strings.CutPrefix(sddl, "S:")
	flags, entries, _ := strings.Cut(rest, "(")
	if entries != "" {
		for _, e := range strings.SplitAfter("("+entries, ")") {
			if e != "" {
				aces = append(aces, e)
			}
		}
	}
	return strings.Contains(flags, "P"), aces
}

// setSACL sets the SACL of path from sddl, a SACL in SDDL form, as protected
// if sddl starts with S:P.
func setSACL(t *testing.T, path, sddl string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	sacl, _, err := sd.SACL()
	if err != nil {
		t.Fatal(err)
	}
	info := windows.SECURITY_INFORMATION(windows.SACL_SECURITY_INFORMATION | windows.UNPROTECTED_SACL_SECURITY_INFORMATION)
	if strings.HasPrefix(sddl, "S:P") {
		info = windows.SACL_SECURITY_INFORMATION | windows.PROTECTED_SACL_SECURITY_INFORMATION
	}
	withPrivilege(t, "SeSecurityPrivilege", func() {
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, info, nil, nil, nil, sacl); err != nil {
			t.Fatalf("setting SACL %s on %s: %v", sddl, path, err)
		}
	})
}

// setGroup sets the primary group of path to the SID or alias group.
func setGroup(t *testing.T, path, group string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString("G:" + group)
	if err != nil {
		t.Fatal(err)
	}
	sid, _, err := sd.Group()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.GROUP_SECURITY_INFORMATION, nil, sid, nil, nil); err != nil {
		t.Fatalf("setting group %s on %s: %v", group, path, err)
	}
}

func TestInstallScriptKeepsSACL(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range []struct {
			name, sacl string
			// parentSACL is the SACL of the parent of the root, set before
			// the root is created.
			parentSACL string
		}{
			{name: "AuditEntry", sacl: "S:(AU;SAFA;FA;;;WD)"},
			{name: "ProtectedAuditEntries", sacl: "S:P(AU;FA;0x116;;;BU)(AU;SA;SD;;;WD)"},
			{name: "InheritedAuditEntry", parentSACL: "S:(AU;OICISA;FA;;;WD)"},
			{name: "NoSACL"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				parent := filepath.Join(t.TempDir(), "Parent")
				if err := os.Mkdir(parent, 0755); err != nil {
					t.Fatal(err)
				}
				if tc.parentSACL != "" {
					setSACL(t, parent, tc.parentSACL)
				}
				root := newRootIn(t, parent, "BU", canonicalRootDACL)
				if tc.sacl != "" {
					setSACL(t, root, tc.sacl)
				}
				// The group differs from that of a directory that this
				// process creates.
				setGroup(t, root, "SY")
				saclBefore := securityInfo(t, root, windows.SACL_SECURITY_INFORMATION)
				groupBefore := securityInfo(t, root, windows.GROUP_SECURITY_INFORMATION)
				t.Logf("before: %s %s", groupBefore, saclBefore)
				if groupBefore != "G:SY" {
					t.Fatalf("precondition: group of %s is %s, want G:SY", root, groupBefore)
				}
				protectedBefore, acesBefore := parseSACL(saclBefore)
				if (tc.sacl != "" || tc.parentSACL != "") && len(acesBefore) == 0 {
					t.Fatalf("precondition: %s has no SACL entries: %s", root, saclBefore)
				}

				if out, err := runInstallScript(t, r, root); err != nil {
					t.Fatalf("install.ps1 failed: %v\n%s", err, out)
				}

				checkCanonicalRoot(t, root)
				saclAfter := securityInfo(t, root, windows.SACL_SECURITY_INFORMATION)
				groupAfter := securityInfo(t, root, windows.GROUP_SECURITY_INFORMATION)
				t.Logf("after: %s %s", groupAfter, saclAfter)
				protectedAfter, acesAfter := parseSACL(saclAfter)
				if saclAfter != saclBefore || protectedAfter != protectedBefore || !slices.Equal(acesAfter, acesBefore) {
					t.Errorf("SACL of %s changed:\nbefore: %s\nafter:  %s", root, saclBefore, saclAfter)
				}
				if groupAfter != groupBefore {
					t.Errorf("primary group of %s changed from %s to %s", root, groupBefore, groupAfter)
				}
			})
		}
	})
}

func TestIcaclsStepsDoNotFollowJunction(t *testing.T) {
	requireElevated(t)
	icacls := filepath.Join(os.Getenv("SystemRoot"), "System32", "icacls.exe")
	// aclFile is a file for icacls /restore that sets the canonical DACL on
	// link, written as install.ps1 writes it.
	aclFile := filepath.Join(t.TempDir(), "acl.txt")
	if err := os.WriteFile(aclFile, encodeACLFile("link", "D:PAI"+strings.Join(canonicalRootACEs, "")), 0644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"/setowner", administratorsArg},
		{"/deny", rootDenyArgument},
		append([]string{"/inheritance:r", "/grant:r"}, canonicalGrants...),
		{"/grant:r", usersArg + ":(OI)(CI)RX"},
		{"/restore", aclFile},
		rootDenyRemoveArgs,
	} {
		t.Run(strings.TrimPrefix(args[0], "/"), func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "target")
			if err := os.Mkdir(target, 0755); err != nil {
				t.Fatal(err)
			}
			resetSecurityOnCleanup(t, target)
			setSecurity(t, target, "BU", "D:P(D;OICI;0x2;;;BU)(D;OICI;0x4;;;WD)(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;FA;;;WD)(A;OICI;FA;;;BU)")
			link := filepath.Join(dir, "link")
			makeJunction(t, link, target)
			before := ownerAndDACL(t, target)

			// icacls /restore takes the directory that holds the entries
			// that the file names.
			path := link
			if args[0] == "/restore" {
				path = dir
			}
			if out, err := exec.Command(icacls, append(append([]string{path}, args...), "/L", "/Q")...).CombinedOutput(); err != nil {
				t.Fatalf("icacls %s %q /L /Q: %v\n%s", path, args, err, out)
			}

			if after := ownerAndDACL(t, target); after != before {
				t.Errorf("icacls %q /L changed the junction target:\nbefore: %s\nafter:  %s", args, before, after)
			}
			if args[0] != "/restore" {
				return
			}
			own := ownerAndDACLNoFollow(t, link)
			_, flags, aces, err := parseOwnerAndDACL(own)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(flags, "P") || !slices.Equal(slices.Sorted(slices.Values(aces)), slices.Sorted(slices.Values(canonicalRootACEs))) {
				t.Errorf("after icacls /restore /L, the junction itself has %s, want the protected canonical DACL", own)
			}
		})
	}
}

// ownerAndDACLNoFollow returns the owner and DACL of path itself in SDDL form,
// without following a reparse point.
func ownerAndDACLNoFollow(t *testing.T, path string) string {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.READ_CONTROL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		t.Fatalf("CreateFile(%q): %v", path, err)
	}
	defer windows.CloseHandle(h)
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetSecurityInfo(%q): %v", path, err)
	}
	return sd.String()
}

// ownerAndDACLWithBackupPrivilege returns the owner and DACL of path in SDDL
// form using SeBackupPrivilege so descriptors that deny READ_CONTROL to
// Administrators can still be inspected.
func ownerAndDACLWithBackupPrivilege(t *testing.T, path string) string {
	t.Helper()
	var sddl string
	withPrivilege(t, "SeBackupPrivilege", func() {
		sddl = ownerAndDACLNoFollow(t, path)
	})
	return sddl
}

// readFileWithBackupPrivilege returns the bytes of path using
// SeBackupPrivilege so files whose DACL denies FILE_READ_DATA to
// Administrators can still be verified.
func readFileWithBackupPrivilege(t *testing.T, path string) string {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	withPrivilege(t, "SeBackupPrivilege", func() {
		h, err := windows.CreateFile(p, windows.FILE_READ_DATA, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
			windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err != nil {
			t.Fatalf("CreateFile(%q): %v", path, err)
		}
		defer windows.CloseHandle(h)
		buf := make([]byte, 4096)
		for {
			var n uint32
			if err := windows.ReadFile(h, buf, &n, nil); err != nil {
				t.Fatalf("ReadFile(%q): %v", path, err)
			}
			if n == 0 {
				break
			}
			out.Write(buf[:n])
		}
	})
	return out.String()
}

func TestInstallScriptRepairsRootUnderDriveRoot(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root, err := os.MkdirTemp(os.Getenv("SystemDrive")+`\`, "GooGetTest")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.RemoveAll(root); err != nil {
				t.Errorf("removing %s: %v", root, err)
			}
		})
		resetSecurityOnCleanup(t, root)
		setSecurity(t, root, "BU", canonicalRootDACL+"(A;OICI;FA;;;WD)")
		if parent := filepath.Dir(root); len(parent) != 3 {
			t.Fatalf("precondition: parent of %s is %s, want a drive root", root, parent)
		}

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: []string{root}, recordAsserts: true})
		if err != nil {
			t.Fatalf("Set-GooGetRootPermissions failed: %v\n%s", err, out)
		}
		checkRepairSequence(t, root, steps)
		checkIcaclsArguments(t, root, steps)
		checkCanonicalRoot(t, root)
		checkACLDirectoriesRemoved(t, steps)
	})
}

// TestInstallScriptCleansUpWhenStopped stops the pipeline that runs
// Set-GooGetRootPermissions, as Ctrl+C does, after the file for icacls
// /restore is written, and checks that the ACL directory is removed. The
// script runs in a runspace of a FullLanguage session in ConstrainedLanguage.
func TestInstallScriptCleansUpWhenStopped(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, []runnerKind{fullCommand}, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BU", canonicalRootDACL+"(A;OICI;FA;;;WD)")
		marker := filepath.Join(t.TempDir(), "marker.txt")
		inner := strings.Join([]string{
			"param($script, $root, $marker)",
			"$ExecutionContext.SessionState.LanguageMode = 'ConstrainedLanguage'",
			". $script",
			"function Set-Content { param($LiteralPath, $Value, $Encoding) " +
				"if ($ExecutionContext.SessionState.LanguageMode -ne 'ConstrainedLanguage') { throw 'not in ConstrainedLanguage' }; " +
				"Microsoft.PowerShell.Management\\Set-Content -LiteralPath $LiteralPath -Value $Value -Encoding $Encoding; " +
				"if " + psIsACLDirectoryPath("$LiteralPath") + " { " +
				"Microsoft.PowerShell.Management\\Set-Content -LiteralPath $marker -Value (Split-Path -Parent $LiteralPath); Start-Sleep -Seconds 120 } }",
			"Set-GooGetRootPermissions (Resolve-GooGetRootPath $root)",
		}, "\n")
		body := "$inner = @'\n" + inner + "\n'@\n" + strings.Join([]string{
			"$ps = [PowerShell]::Create()",
			"$null = $ps.AddScript($inner).AddArgument(" + psQuote(installScriptPath(t)) + ").AddArgument(" + psQuote(root) + ").AddArgument(" + psQuote(marker) + ")",
			"$handle = $ps.BeginInvoke()",
			"$deadline = (Get-Date).AddSeconds(120)",
			"while ((-not (Test-Path -LiteralPath " + psQuote(marker) + ")) -and ((Get-Date) -lt $deadline) -and (-not $handle.IsCompleted)) { Start-Sleep -Milliseconds 100 }",
			"$ps.Stop()",
			"Write-Output ('STATE ' + $ps.InvocationStateInfo.State)",
			"foreach ($i in $ps.Streams.Information) { Write-Output ('INFO ' + $i) }",
			"foreach ($e in $ps.Streams.Error) { Write-Output ('ERROR ' + $e) }",
		}, "; ")
		out, err := r.run(t, nil, body)
		t.Logf("stopped run: %v\n%s", err, out)
		data, readErr := os.ReadFile(marker)
		if readErr != nil {
			t.Fatalf("precondition: the file for icacls /restore was not written: %v\n%s", readErr, out)
		}
		directory := strings.TrimSpace(strings.TrimPrefix(string(data), "\ufeff"))
		t.Cleanup(func() {
			if err := os.RemoveAll(directory); err != nil {
				t.Errorf("removing %s: %v", directory, err)
			}
		})
		if !isACLDirectory(directory) {
			t.Fatalf("precondition: %q is not an ACL directory", directory)
		}
		if !strings.Contains(out, "STATE Stopped") {
			t.Errorf("the pipeline was not stopped:\n%s", out)
		}
		if _, err := os.Lstat(directory); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("ACL directory %s was left behind after the pipeline was stopped (Lstat: %v)", directory, err)
		}
		if denies := everyoneDenyACEs(t, ownerAndDACL(t, root)); len(denies) != 0 {
			t.Errorf("deny entries for Everyone left on %s after the pipeline was stopped: %q", root, denies)
		}
	})
}

// runAsLocalSystem runs body in r as LocalSystem through a scheduled task and
// returns its output and an error if it exits with a non-zero code. The task
// passes the command with -EncodedCommand to avoid quoting it for cmd.exe.
func runAsLocalSystem(t *testing.T, r scriptRunner, body string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	if strings.ContainsAny(dir, " %") {
		t.Fatalf("temporary directory %q cannot be used in a scheduled task", dir)
	}
	args := r.commandArgs(body)
	var encoded []byte
	for _, u := range utf16.Encode([]rune(args[len(args)-1])) {
		encoded = binary.LittleEndian.AppendUint16(encoded, u)
	}
	args = append(args[:len(args)-2:len(args)-2], "-EncodedCommand", base64.StdEncoding.EncodeToString(encoded))
	outFile := filepath.Join(dir, "out.txt")
	codeFile := filepath.Join(dir, "code.txt")
	task := filepath.Join(dir, "task.cmd")
	script := fmt.Sprintf("@echo off\r\n\"%s\" %s > \"%s\" 2>&1\r\necho %%ERRORLEVEL%% > \"%s.tmp\"\r\nmove /y \"%s.tmp\" \"%s\" > nul\r\n",
		r.host.exe, strings.Join(args, " "), outFile, codeFile, codeFile, codeFile)
	if err := os.WriteFile(task, []byte(script), 0644); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("GooGetInstallScriptTest-%d-%s", os.Getpid(), r.host.name)
	schtasks := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("schtasks.exe", args...).CombinedOutput(); err != nil {
			t.Fatalf("schtasks %q: %v\n%s", args, err, out)
		}
	}
	schtasks("/Create", "/TN", name, "/TR", task, "/SC", "ONCE", "/ST", "23:59", "/RU", "SYSTEM", "/RL", "HIGHEST", "/F")
	t.Cleanup(func() {
		if out, err := exec.Command("schtasks.exe", "/Delete", "/TN", name, "/F").CombinedOutput(); err != nil {
			t.Errorf("deleting scheduled task %s: %v\n%s", name, err, out)
		}
	})
	schtasks("/Run", "/TN", name)
	deadline := time.Now().Add(3 * time.Minute)
	for {
		code, err := os.ReadFile(codeFile)
		if err == nil {
			out, err := os.ReadFile(outFile)
			if err != nil {
				t.Fatal(err)
			}
			if c := strings.TrimSpace(string(code)); c != "0" {
				return string(out), fmt.Errorf("exit code %s", c)
			}
			return string(out), nil
		}
		if time.Now().After(deadline) {
			t.Fatalf("scheduled task %s did not finish", name)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func TestInstallScriptRunsAsLocalSystem(t *testing.T) {
	requireElevated(t)
	requireGitHubActions(t, "creates a scheduled task")
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := filepath.Join(t.TempDir(), "GooGet")
		rawOut, err := runAsLocalSystem(t, r, "whoami.exe /user /fo csv /nh; "+psInvocation(installScriptPath(t), []string{"-GooGetRoot", root, "-SkipEnvironment"}))
		t.Logf("install.ps1 as LocalSystem: %v\n%s", err, rawOut)
		out, mode := splitLanguageMode(rawOut)
		if mode != r.mode {
			t.Fatalf("language mode after install.ps1 = %q, want %q", mode, r.mode)
		}
		if !strings.Contains(out, `"S-1-5-18"`) {
			t.Fatalf("precondition: install.ps1 did not run as LocalSystem:\n%s", out)
		}
		if err != nil {
			t.Fatalf("install.ps1 as LocalSystem failed: %v", err)
		}
		checkCanonicalRoot(t, root)
		checkEmptyDir(t, root)
	})
}

// everyoneDenyACEs returns the deny entries for Everyone in the DACL of the
// owner and DACL sddl.
func everyoneDenyACEs(t *testing.T, sddl string) []string {
	t.Helper()
	_, _, aces, err := parseOwnerAndDACL(sddl)
	if err != nil {
		t.Fatal(err)
	}
	var denies []string
	for _, ace := range aces {
		if kind, trustee := aceTypeAndTrustee(ace); kind == "D" && (trustee == "WD" || trustee == "S-1-1-0") {
			denies = append(denies, ace)
		}
	}
	return denies
}

// isDenyRemoval reports whether s is the icacls.exe call that removes the
// deny entries for Everyone from root.
func isDenyRemoval(root string, s permissionStep) bool {
	return s.Label == "icacls" && len(s.Args) == 5 && s.Args[0] == root && slices.Equal(s.Args[1:3], rootDenyRemoveArgs)
}

// failureInjectionMutants returns, for each statement of the try body that
// denyGuardScript checks, a copy of install.ps1 that throws "INJECTED FAILURE
// <n>" right before that statement, where n counts from 1. r must be a
// FullLanguage runner.
func failureInjectionMutants(t *testing.T, r scriptRunner) []string {
	t.Helper()
	script := installScriptPath(t)
	src, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	// The parser reports offsets in characters, which are bytes in ASCII.
	for i, b := range src {
		if b >= 0x80 {
			t.Fatalf("install.ps1 has a byte that is not ASCII at offset %d", i)
		}
	}
	violations, points := denyGuard(t, r, script)
	if len(violations) != 0 || len(points) == 0 {
		t.Fatalf("deny guard on install.ps1: violations %q, %d points", violations, len(points))
	}
	dir := t.TempDir()
	var mutants []string
	for i, p := range points {
		if p <= 0 || p >= len(src) {
			t.Fatalf("injection point %d is outside install.ps1", p)
		}
		mutant := filepath.Join(dir, fmt.Sprintf("install%d.ps1", i+1))
		code := string(src[:p]) + fmt.Sprintf("throw 'INJECTED FAILURE %d'; ", i+1) + string(src[p:])
		if err := os.WriteFile(mutant, []byte(code), 0644); err != nil {
			t.Fatal(err)
		}
		mutants = append(mutants, mutant)
	}
	return mutants
}

// TestInstallScriptRemovesDenyAfterFailure fails the repair of a root at
// each statement after the deny entry is added, and at each icacls.exe call
// after it, and checks that the deny entry is removed and the original error
// is reported. The statements come from the parsed install.ps1.
func TestInstallScriptRemovesDenyAfterFailure(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		type failure struct {
			name string
			o    replayOptions
			// wantErr is a regular expression for the reported error.
			wantErr string
		}
		check := func(t *testing.T, f failure) {
			root := newRoot(t, "BU", "D:P(A;OICI;FA;;;BU)(A;OICI;FA;;;BA)")
			before := ownerAndDACL(t, root)
			directoriesBefore := programFilesACLDirectories(t)
			env := guardMachineEnvironment(t)

			o := f.o
			o.snapshot = []string{root}
			o.setEnvironment = env.mayUpdate
			out, steps, err := replayRootPermissions(t, r, root, o)

			if err == nil {
				t.Errorf("Set-GooGetRootPermissions succeeded, want failure\n%s", out)
			} else if !regexp.MustCompile(f.wantErr).MatchString(strings.Join(strings.Fields(out), " ")) {
				t.Errorf("output does not match %q:\n%s", f.wantErr, out)
			} else {
				checkNoLanguageError(t, out)
			}
			if strings.Contains(out, "Could not remove the deny entry") || strings.Contains(out, "Kept the deny entry") {
				t.Errorf("the deny entry was not removed:\n%s", out)
			}
			if denies := everyoneDenyACEs(t, ownerAndDACL(t, root)); len(denies) != 0 {
				t.Errorf("deny entries for Everyone left on %s: %q", root, denies)
			}
			if n := len(steps); n == 0 || !isDenyRemoval(root, steps[n-1]) || steps[n-1].Exit != 0 {
				t.Errorf("the last step does not remove the deny entry from %s", root)
			}
			checkIcaclsArguments(t, root, steps)
			checkNarrowingOnly(t, root, before, canonicalRootACEs, steps)
			checkNoNewACLDirectories(t, directoriesBefore)
			env.unchanged(t)
		}
		for _, f := range []failure{
			{name: "Deny", o: replayOptions{fail: "/deny"}, wantErr: `were not applied: icacls /deny`},
			{name: "ACLDirectoryLock", o: replayOptions{fail: aclDirectoryPrefix + "[0-9]+ /inheritance:r"}, wantErr: `were not applied: icacls /inheritance:r`},
			{name: "Restore", o: replayOptions{fail: "/restore"}, wantErr: `were not applied: icacls /restore`},
		} {
			t.Run(f.name, func(t *testing.T) { check(t, f) })
		}
		// Only the injected failures need a FullLanguage runner, to parse
		// install.ps1, so only they skip where it can't run.
		t.Run("Statements", func(t *testing.T) {
			parser := scriptRunner{host: r.host, runnerKind: fullCommand}
			requireFullLanguage(t, parser)
			for i, m := range failureInjectionMutants(t, parser) {
				f := failure{name: fmt.Sprintf("Statement%d", i+1), o: replayOptions{script: m}, wantErr: fmt.Sprintf("INJECTED FAILURE %d", i+1)}
				t.Run(f.name, func(t *testing.T) { check(t, f) })
			}
		})
	})
}

// TestInstallScriptDenyCleanupEdgeCases covers a root that already denies
// Everyone, where icacls would remove that entry too, and a failed removal.
func TestInstallScriptDenyCleanupEdgeCases(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		t.Run("EveryoneDeniedBefore", func(t *testing.T) {
			root := newRoot(t, "BA", "D:P(D;OICI;0x116;;;WD)"+strings.Join(canonicalRootACEs, "")+"(A;OICI;FA;;;WD)")
			before := ownerAndDACL(t, root)
			beforeDenies := everyoneDenyACEs(t, before)
			if len(beforeDenies) != 1 {
				t.Fatalf("precondition: deny entries for Everyone on %s before = %q, want 1", root, beforeDenies)
			}
			env := guardMachineEnvironment(t)

			out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: []string{root}, fail: "/restore", setEnvironment: env.mayUpdate})

			if err == nil {
				t.Errorf("Set-GooGetRootPermissions succeeded, want failure\n%s", out)
			} else {
				checkOutputContains(t, root, out, "were not applied: icacls /restore")
				checkOutputContains(t, root, out, "Kept the deny entry for Everyone on "+root)
				checkNoLanguageError(t, out)
			}
			if slices.ContainsFunc(steps, func(s permissionStep) bool { return isDenyRemoval(root, s) }) {
				t.Errorf("icacls removed the deny entries for Everyone from %s", root)
			}
			after := ownerAndDACL(t, root)
			if denies := everyoneDenyACEs(t, after); !slices.Contains(denies, beforeDenies[0]) || len(denies) != 2 {
				t.Errorf("deny entries for Everyone on %s = %q, want %q and the one install.ps1 added: %s", root, denies, beforeDenies[0], after)
			}
			checkNarrowingOnly(t, root, before, canonicalRootACEs, steps)
			env.unchanged(t)
		})
		t.Run("RemovalFails", func(t *testing.T) {
			root := newRoot(t, "BU", "D:P(A;OICI;FA;;;BU)(A;OICI;FA;;;BA)")
			env := guardMachineEnvironment(t)

			out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: []string{root}, fail: "/restore|/remove:d", setEnvironment: env.mayUpdate})

			if err == nil {
				t.Errorf("Set-GooGetRootPermissions succeeded, want failure\n%s", out)
			} else {
				// The error that stopped the repair is reported last.
				normalized := strings.Join(strings.Fields(out), " ")
				removal := strings.Index(normalized, "Could not remove the deny entry for Everyone from "+root)
				restore := strings.LastIndex(normalized, "were not applied: icacls /restore")
				if removal < 0 || restore < removal {
					t.Errorf("output does not report the failed removal and then the failed restore:\n%s", out)
				}
				checkNoLanguageError(t, out)
			}
			if !slices.ContainsFunc(steps, func(s permissionStep) bool { return isDenyRemoval(root, s) && s.Exit == 5 }) {
				t.Errorf("no failed removal of the deny entry was recorded")
			}
			env.unchanged(t)
		})
	})
}

// entryFixture is an entry in a test root and its owner and DACL.
type entryFixture struct {
	// path is relative to the root. A trailing backslash makes a directory.
	path, owner, dacl string
	// attrs, if non-zero, sets Win32 file attributes before applying security.
	attrs uint32
	// content is written when creating a file entry.
	content string
}

// makeEntries creates entries in root in order and sets their attributes,
// owner and, if set, DACL. It returns their paths.
func makeEntries(t *testing.T, root string, entries []entryFixture) []string {
	t.Helper()
	var paths []string
	for _, e := range entries {
		p := filepath.Join(root, strings.TrimSuffix(e.path, `\`))
		var err error
		if strings.HasSuffix(e.path, `\`) {
			err = os.Mkdir(p, 0755)
		} else {
			err = os.WriteFile(p, []byte(e.content), 0644)
		}
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	// Descriptors are set after all entries exist, deepest first, so that
	// setting one does not change the inherited entries of another. Attributes
	// are applied before security so LIFO cleanup restores FILE_WRITE_ATTRIBUTES
	// before clearing attributes.
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].attrs != 0 {
			setFileAttrs(t, paths[i], entries[i].attrs)
		}
		resetSecurityOnCleanup(t, paths[i])
		setSecurity(t, paths[i], entries[i].owner, entries[i].dacl)
	}
	return paths
}

func TestInstallScriptRepairsEntries(t *testing.T) {
	requireElevated(t)
	type entryAction int
	const (
		entryUnchanged entryAction = iota
		entryRepairInPlace
		entryReplaced
		entryRemoved
	)
	type repairEntryCase struct {
		entryFixture
		action                  entryAction
		repairOwner, repairDACL bool
	}
	entries := []repairEntryCase{
		{entryFixture: entryFixture{path: `googet.db`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "db-content"}, action: entryReplaced},
		{entryFixture: entryFixture{path: `googet.conf`, owner: "SY", content: "conf-content"}, action: entryUnchanged},
		{entryFixture: entryFixture{path: `googet.exe.googet-bak12345`, owner: "BU", dacl: "D:P(A;;0x1301bf;;;BU)(A;;FA;;;BA)", content: "bak-content"}, action: entryRepairInPlace, repairOwner: true, repairDACL: true},
		{entryFixture: entryFixture{path: `repos\`, owner: "BU"}, action: entryRepairInPlace, repairOwner: true},
		{entryFixture: entryFixture{path: `repos\a.repo`, owner: "BU", content: "repo-a"}, action: entryReplaced},
		{entryFixture: entryFixture{path: `repos\b.repo`, owner: "BA", dacl: "D:(A;;0x1200a9;;;WD)(A;;FR;;;AU)", content: "repo-b"}, action: entryUnchanged},
		// Explicit read-only entries already inherited from the parent (BU)
		// must not trigger a removed-entry warning, while entries not inherited
		// from the parent (WD read and AU modify) must warn with the entry
		// reset wording.
		{entryFixture: entryFixture{path: `repos\explicitread.repo`, owner: "BA", dacl: "D:P(A;;FA;;;BA)(A;;FA;;;SY)(A;;0x1200a9;;;BU)(A;;0x1200a9;;;WD)(A;;0x1301bf;;;AU)", content: "repo-explicit"}, action: entryReplaced},
		{entryFixture: entryFixture{path: `repos\deep\`, owner: "BA"}, action: entryUnchanged},
		{entryFixture: entryFixture{path: `repos\deep\c.repo`, owner: "BU", dacl: "D:(A;;FA;;;BU)", content: "deep-c"}, action: entryUnchanged},
		{entryFixture: entryFixture{path: `cache\`, owner: "BA"}, action: entryUnchanged},
		// Untrusted regular files in cache are deleted without in-place icacls.
		{entryFixture: entryFixture{path: `cache\otherowner.goo`, owner: "S-1-5-21-1-2-3-1001", dacl: "D:P(A;;0x1a00a9;;;BA)(A;;FA;;;S-1-5-21-1-2-3-1001)", content: "other"}, action: entryRemoved},
		{entryFixture: entryFixture{path: `cache\write.goo`, owner: "BA", dacl: "D:(A;;0x1301bf;;;BU)", content: "write"}, action: entryRemoved},
		// The owner is not in the token of this process and Administrators has
		// read and WRITE_OWNER (0x1a00a9) without WRITE_DAC, so icacls
		// /setowner must grant implicit WRITE_DAC before /reset can succeed.
		{entryFixture: entryFixture{path: `cache\otherownerdir\`, owner: "S-1-5-21-1-2-3-1001", dacl: "D:P(A;OICI;0x1a00a9;;;BA)(A;OICI;FA;;;S-1-5-21-1-2-3-1001)"}, action: entryRepairInPlace, repairOwner: true, repairDACL: true},
		// The owner is trusted (SYSTEM), but the protected DACL omits
		// WRITE_DAC for Administrators (0x1a00a9 has READ_CONTROL and
		// WRITE_OWNER only), so icacls /setowner must still run before /reset.
		{entryFixture: entryFixture{path: `cache\systemownerdir\`, owner: "SY", dacl: "D:P(A;OICI;0x1a00a9;;;BA)(A;OICI;0x1301bf;;;BU)(A;OICI;FA;;;SY)"}, action: entryRepairInPlace, repairDACL: true},
		{entryFixture: entryFixture{path: `cache\inheritonly\`, owner: "BA", dacl: "D:(A;OICIIO;FA;;;BU)"}, action: entryRepairInPlace, repairDACL: true},
		{entryFixture: entryFixture{path: `cache\creator\`, owner: "BA", dacl: "D:(A;OICIIO;FA;;;CO)"}, action: entryUnchanged},
		// Depth-2 subdirectories are never descended, even when named like a
		// checked root subdirectory.
		{entryFixture: entryFixture{path: `cache\cache\`, owner: "BA"}, action: entryUnchanged},
		{entryFixture: entryFixture{path: `cache\cache\d.goo`, owner: "BU", dacl: "D:(A;;FA;;;BU)", content: "deep-d"}, action: entryUnchanged},
	}
	fixtures := make([]entryFixture, len(entries))
	for i, e := range entries {
		fixtures[i] = e.entryFixture
	}
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BA", canonicalRootDACL)
		paths := makeEntries(t, root, fixtures)
		before := map[string]string{}
		var snapshotPaths []string
		for i, e := range entries {
			before[paths[i]] = ownerAndDACL(t, paths[i])
			if e.action != entryReplaced && e.action != entryRemoved {
				snapshotPaths = append(snapshotPaths, paths[i])
			}
		}

		// Confirm that icacls /reset alone fails with exit code 5 on the
		// SYSTEM-owned directory that lacks WRITE_DAC for Administrators.
		icaclsExe := filepath.Join(os.Getenv("SystemRoot"), "System32", "icacls.exe")
		sysPath := filepath.Join(root, "cache", "systemownerdir")
		if preOut, preErr := exec.Command(icaclsExe, sysPath, "/reset", "/L", "/Q").CombinedOutput(); preErr == nil {
			t.Fatalf("precondition: icacls /reset succeeded on %s without /setowner:\n%s", sysPath, preOut)
		} else {
			var exitErr *exec.ExitError
			if !errors.As(preErr, &exitErr) || exitErr.ExitCode() != 5 {
				t.Fatalf("precondition: icacls /reset on %s failed with %v, want exit code 5:\n%s", sysPath, preErr, preOut)
			}
		}
		if afterPre := ownerAndDACL(t, sysPath); afterPre != before[sysPath] {
			t.Fatalf("precondition: failed icacls /reset changed %s from %s to %s", sysPath, before[sysPath], afterPre)
		}

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: snapshotPaths})
		if err != nil {
			t.Fatalf("Set-GooGetRootPermissions failed: %v\n%s", err, out)
		}
		checkNoLanguageError(t, out)
		checkIcaclsArguments(t, root, steps)

		// In-place repaired entries (directories and root self-upgrade backups)
		// get /setowner whenever their owner or DACL needs repair, followed by
		// /reset for a DACL repair, with root entries before repos and cache.
		// Replaced files and removed cache files never receive in-place icacls
		// on their original path (isolated staging files *.googet-tmp-* may
		// receive /setowner or /reset under non-BA default-owner tokens).
		got := map[string][]string{}
		var order []string
		for _, s := range steps {
			if s.Label != "icacls" || len(s.Args) < 4 {
				t.Errorf("unexpected step %s %q", s.Label, s.Args)
				continue
			}
			p := s.Args[0]
			if strings.Contains(filepath.Base(p), ".googet-tmp-") {
				continue
			}
			if len(got[p]) == 0 {
				order = append(order, p)
			}
			got[p] = append(got[p], s.Args[1])
		}
		want := map[string][]string{}
		for i, e := range entries {
			if e.action != entryRepairInPlace {
				continue
			}
			if e.repairOwner || e.repairDACL {
				want[paths[i]] = append(want[paths[i]], "/setowner")
			}
			if e.repairDACL {
				want[paths[i]] = append(want[paths[i]], "/reset")
			}
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("Set-GooGetRootPermissions(%q) in-place repair steps mismatch (-want +got):\n%s", root, diff)
		}
		for i := 1; i < len(order); i++ {
			if filepath.Dir(order[i-1]) != root && filepath.Dir(order[i]) == root {
				t.Errorf("%s was repaired after %s", order[i], order[i-1])
			}
		}

		for i, e := range entries {
			p := paths[i]
			switch e.action {
			case entryRemoved:
				if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("Lstat(%s) = %v, want not exist (untrusted cache file deleted)", p, statErr)
				}
				checkOutputContains(t, p, out, "Removing untrusted cache file "+p+" (")
			case entryUnchanged:
				if after := ownerAndDACL(t, p); after != before[p] {
					t.Errorf("security descriptor of %s changed:\nbefore: %s\nafter:  %s", p, before[p], after)
				}
				if !strings.HasSuffix(e.path, `\`) {
					if data, readErr := os.ReadFile(p); readErr != nil || string(data) != e.content {
						t.Errorf("ReadFile(%s) = (%q, %v), want (%q, nil)", p, string(data), readErr, e.content)
					}
				}
			case entryReplaced:
				checkOutputContains(t, p, out, "Replacing untrusted file "+p+" (")
				if data, readErr := os.ReadFile(p); readErr != nil || string(data) != e.content {
					t.Errorf("ReadFile(%s) after replace = (%q, %v), want (%q, nil)", p, string(data), readErr, e.content)
				}
				if err := verifyInheritedFileSDDL(ownerAndDACL(t, p)); err != nil {
					t.Errorf("verifyInheritedFileSDDL(%s): %v", p, err)
				}
			case entryRepairInPlace:
				checkOutputContains(t, p, out, "Setting permissions on "+p+" (")
				if !strings.HasSuffix(e.path, `\`) {
					if data, readErr := os.ReadFile(p); readErr != nil || string(data) != e.content {
						t.Errorf("ReadFile(%s) after in-place repair = (%q, %v), want (%q, nil)", p, string(data), readErr, e.content)
					}
				}
				after := ownerAndDACL(t, p)
				owner, flags, aces, err := parseOwnerAndDACL(after)
				if err != nil {
					t.Fatal(err)
				}
				// icacls /reset /L keeps OI and CI on the inherited entries it
				// copies onto a file.
				wantInherited := [][]string{inheritedRootACEs("ID")}
				if strings.HasSuffix(e.path, `\`) {
					wantInherited = [][]string{inheritedRootACEs("OICIID")}
				} else if e.repairDACL {
					wantInherited = append(wantInherited, inheritedRootACEs("OICIID"))
				}
				slices.Sort(aces)
				if owner != "BA" || strings.Contains(flags, "P") || !slices.ContainsFunc(wantInherited, func(w []string) bool {
					return slices.Equal(aces, slices.Sorted(slices.Values(w)))
				}) {
					t.Errorf("%s is %s after the repair, want owner BA and only the entries it inherits, %q", p, after, wantInherited)
				}
				checkNarrowingOnly(t, p, before[p], slices.Concat(wantInherited...), steps)
			}
		}
		const entryResetReason = "Explicit entries are replaced with permissions inherited from the parent directory."
		checkOutputContains(t, root, out, "Warning: removing the access entry (A;;FA;;;BU) for BU from "+filepath.Join(root, "googet.db")+". "+entryResetReason)
		checkOutputContains(t, root, out, "Warning: removing the access entry (A;OICI;FA;;;S-1-5-21-1-2-3-1001) for S-1-5-21-1-2-3-1001 from "+filepath.Join(root, "cache", "otherownerdir")+". "+entryResetReason)
		checkOutputContains(t, root, out, "Warning: removing the access entry (A;OICI;0x1301bf;;;BU) for BU from "+sysPath+". "+entryResetReason)
		explicitReadPath := filepath.Join(root, "repos", "explicitread.repo")
		checkOutputContains(t, root, out, "Warning: removing the access entry (A;;0x1200a9;;;WD) for WD from "+explicitReadPath+". "+entryResetReason)
		checkOutputContains(t, root, out, "Warning: removing the access entry (A;;0x1301bf;;;AU) for AU from "+explicitReadPath+". "+entryResetReason)
		if strings.Contains(out, "Warning: removing the access entry (A;;0x1200a9;;;BU) for BU from "+explicitReadPath) {
			t.Errorf("install.ps1 warned about an explicit entry that replacement re-inherits from the parent:\n%s", out)
		}
		if strings.Contains(out, "Only read access is kept") {
			t.Errorf("entry reset printed the root-only warning wording:\n%s", out)
		}

		// No temporary or moved-aside repair artifacts remain.
		for _, dir := range []string{root, filepath.Join(root, "repos"), filepath.Join(root, "cache")} {
			dirEntries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, de := range dirEntries {
				if strings.Contains(de.Name(), ".googet-tmp-") || strings.Contains(de.Name(), ".googet-repair-") {
					t.Errorf("leftover repair artifact %s in %s", de.Name(), dir)
				}
			}
		}

		// A second run finds nothing to repair.
		out, steps, err = replayRootPermissions(t, r, root, replayOptions{snapshot: snapshotPaths})
		if err != nil {
			t.Fatalf("second Set-GooGetRootPermissions failed: %v\n%s", err, out)
		}
		if len(steps) != 0 {
			t.Errorf("second Set-GooGetRootPermissions made %d permission changes, want none", len(steps))
		}
	})
}

// TestInstallScriptUnreadableCacheFileDeleted checks that untrusted cache
// files whose security descriptor cannot be read or denies READ_CONTROL are
// deleted without running icacls.
func TestInstallScriptUnreadableCacheFileDeleted(t *testing.T) {
	requireElevated(t)
	cases := []struct {
		name            string
		rel             string
		dacl            string
		content         string
		failFirstGetACL bool
		wantLog         string
	}{
		{
			name:            "GetACLFails",
			rel:             `cache\unreadable.goo`,
			dacl:            "D:P(A;;0x1a00a9;;;BA)(A;;FA;;;S-1-5-21-1-2-3-1001)",
			content:         "cached",
			failFirstGetACL: true,
			wantLog:         "cannot read permissions: Access is denied",
		},
		{
			// Elevated Get-Acl can still read the owner when READ_CONTROL is
			// denied to Administrators (whereas icacls /setowner exits 5), so
			// cache deletion succeeds without calling icacls.
			name:    "DeniedReadControl",
			rel:     `cache\locked.goo`,
			dacl:    "D:P(D;;RC;;;BA)(A;;FA;;;BA)",
			wantLog: "owner is S-1-5-21-1-2-3-1001",
		},
	}
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := newRoot(t, "BA", canonicalRootDACL)
				paths := makeEntries(t, root, []entryFixture{
					{path: `cache\`, owner: "BA"},
					{path: tc.rel, owner: "S-1-5-21-1-2-3-1001", dacl: tc.dacl, content: tc.content},
				})
				p := paths[1]
				var opts replayOptions
				if tc.failFirstGetACL {
					opts.failFirstGetAcl = p
				}

				out, steps, err := replayRootPermissions(t, r, root, opts)
				if err != nil {
					t.Fatalf("Set-GooGetRootPermissions(%q) failed for %s: %v\n%s", root, p, err, out)
				}
				checkNoLanguageError(t, out)
				checkOutputContains(t, p, out, "Removing untrusted cache file "+p+" ("+tc.wantLog)
				if len(steps) != 0 {
					t.Errorf("Set-GooGetRootPermissions(%q) steps for %s = %v, want none", root, p, steps)
				}
				if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("Lstat(%s) = %v, want not exist", p, statErr)
				}
			})
		}
	})
}

// TestInstallScriptGetACLFailsReposFileReplaced checks that a readable repos
// file whose descriptor cannot be read is replaced by copy without running
// in-place icacls on the original path.
func TestInstallScriptGetACLFailsReposFileReplaced(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BA", canonicalRootDACL)
		paths := makeEntries(t, root, []entryFixture{
			{path: `repos\`, owner: "BA"},
			{path: `repos\unreadable.repo`, owner: "S-1-5-21-1-2-3-1001", dacl: "D:P(A;;0x1a00a9;;;BA)(A;;FA;;;S-1-5-21-1-2-3-1001)", content: "repo-data"},
		})
		p := paths[1]

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{
			failFirstGetAcl: p,
		})
		if err != nil {
			t.Fatalf("Set-GooGetRootPermissions(%q) failed for %s: %v\n%s", root, p, err, out)
		}
		checkNoLanguageError(t, out)
		checkIcaclsArguments(t, root, steps)
		checkOutputContains(t, p, out, "Replacing untrusted file "+p+" (cannot read permissions: Access is denied)")
		for _, s := range steps {
			if len(s.Args) > 0 && s.Args[0] == p {
				t.Errorf("icacls ran in place on %s: %v", p, s)
			}
		}
		if data, readErr := os.ReadFile(p); readErr != nil || string(data) != "repo-data" {
			t.Errorf("ReadFile(%s) = (%q, %v), want (%q, nil)", p, string(data), readErr, "repo-data")
		}
		if err := verifyInheritedFileSDDL(ownerAndDACL(t, p)); err != nil {
			t.Errorf("verifyInheritedFileSDDL(%s): %v", p, err)
		}
	})
}

// TestInstallScriptUnreadableReposFileDataFailsClosed checks that a repos file
// denying READ_CONTROL and FILE_READ_DATA to Administrators fails closed when
// icacls /setowner on the moved-aside copy is denied, restores the untouched
// original at its live path without running icacls on the live path, and
// leaves no repair artifacts behind.
func TestInstallScriptUnreadableReposFileDataFailsClosed(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		// Use the long path so movedPath matches the expanded path reported by
		// PowerShell errors when TEMP contains an 8.3 short segment.
		root := newRootIn(t, longPath(t, t.TempDir()), "BA", canonicalRootDACL)
		reposDir := filepath.Join(root, "repos")
		resetDirEntriesOnCleanup(t, reposDir)
		// Deny READ_CONTROL (0x20000) and FILE_READ_DATA (0x1) while still
		// permitting FILE_READ_ATTRIBUTES so fsutil succeeds, Rename-Item
		// moves the file aside, Copy-Item fails, icacls /setowner on the
		// moved-aside path exits 5, and rollback restores the original.
		paths := makeEntries(t, root, []entryFixture{
			{path: `repos\`, owner: "BA"},
			{path: `repos\locked.repo`, owner: "S-1-5-21-1-2-3-1001", dacl: "D:P(D;;0x20001;;;BA)(A;;FA;;;BA)", content: "secret"},
		})
		p := paths[1]
		before := ownerAndDACLWithBackupPrivilege(t, p)
		env := guardMachineEnvironment(t)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
		if err == nil {
			t.Fatalf("Set-GooGetRootPermissions succeeded on unreadable %s, want failure\n%s", p, out)
		}
		checkNoLanguageError(t, out)
		checkIcaclsArguments(t, root, steps)
		if len(steps) != 1 || steps[0].Label != "icacls" || len(steps[0].Args) < 2 || steps[0].Args[1] != "/setowner" || steps[0].Exit != 5 {
			t.Fatalf("Set-GooGetRootPermissions(%q) steps for %s = %v, want one failed /setowner step with exit 5", root, p, steps)
		}
		movedPath := steps[0].Args[0]
		if !isRepairSibling(movedPath, reposDir, "locked.repo.googet-repair-") {
			t.Errorf("failed /setowner targeted %s, want a locked.repo.googet-repair-* sibling in %s", movedPath, reposDir)
		}
		if _, statErr := os.Lstat(p); statErr != nil {
			t.Errorf("Lstat(%s) = %v, want original restored after failed /setowner", p, statErr)
		}
		if data := readFileWithBackupPrivilege(t, p); data != "secret" {
			t.Errorf("readFileWithBackupPrivilege(%s) = %q, want %q", p, data, "secret")
		}
		if after := ownerAndDACLWithBackupPrivilege(t, p); after != before {
			t.Errorf("untrusted ACL of restored %s changed:\nbefore: %s\nafter:  %s", p, before, after)
		}
		if tmpFiles, repairFiles := repairArtifacts(t, reposDir); len(tmpFiles) != 0 || len(repairFiles) != 0 {
			t.Errorf("leftover repair artifacts in %s = (tmp=%q, repair=%q), want none", reposDir, tmpFiles, repairFiles)
		}
		checkOutputContains(t, p, out, "Could not copy "+movedPath)
		checkOutputContains(t, p, out, "Permissions on "+movedPath+" were not applied: icacls /setowner "+administratorsArg+" exited with code 5.")
		env.unchanged(t)
	})
}

// TestInstallScriptReposFileNormalizedAndReplaced checks that untrusted repos
// files that need Reset-GooGetIsolatedFile during copy retry (FILE_READ_DATA
// denied with READ_CONTROL allowed) or post-promotion deletion (ReadOnly+Hidden
// with FILE_WRITE_ATTRIBUTES denied) are replaced by copy with identical
// content, a trusted inherited DACL, no leftover artifacts, and a no-op second
// run.
func TestInstallScriptReposFileNormalizedAndReplaced(t *testing.T) {
	requireElevated(t)
	const rh = windows.FILE_ATTRIBUTE_READONLY | windows.FILE_ATTRIBUTE_HIDDEN
	cases := []struct {
		name          string
		base          string
		owner         string
		dacl          string
		attrs         uint32
		content       string
		wantCopyRetry bool
	}{
		{
			name:          "UnreadableDataCopyRetry",
			base:          "a.repo",
			owner:         "S-1-5-21-1-2-3-1001",
			dacl:          "D:P(D;;0x1;;;BA)(A;;FA;;;BA)",
			content:       "repo-secret",
			wantCopyRetry: true,
		},
		{
			name:          "ProtectedDenyWriteAttributesDeleteRetry",
			base:          "protected.repo",
			owner:         "BU",
			dacl:          "D:P(D;;0x100;;;BA)(A;;FA;;;BA)",
			attrs:         rh,
			content:       "repo-protected",
			wantCopyRetry: false,
		},
	}
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := newRoot(t, "BA", canonicalRootDACL)
				reposDir := filepath.Join(root, "repos")
				resetDirEntriesOnCleanup(t, reposDir)
				paths := makeEntries(t, root, []entryFixture{
					{path: `repos\`, owner: "BA"},
					{path: `repos\` + tc.base, owner: tc.owner, dacl: tc.dacl, attrs: tc.attrs, content: tc.content},
				})
				p := paths[1]

				out, steps, err := replayRootPermissions(t, r, root, replayOptions{})
				if err != nil {
					t.Fatalf("Set-GooGetRootPermissions(%q) failed for %s: %v\n%s", root, p, err, out)
				}
				checkNoLanguageError(t, out)
				checkIcaclsArguments(t, root, steps)
				if _, stepErr := verifyIsolatedResetSteps(steps, p, tc.base+".googet-repair-"); stepErr != nil {
					t.Error(stepErr)
				}
				if tc.wantCopyRetry {
					checkOutputContains(t, p, out, "Could not copy ")
				} else if strings.Contains(out, "Could not copy ") {
					t.Errorf("unexpected copy retry on readable protected file %s:\n%s", p, out)
				}
				if data, readErr := os.ReadFile(p); readErr != nil || string(data) != tc.content {
					t.Errorf("ReadFile(%s) = (%q, %v), want (%q, nil)", p, string(data), readErr, tc.content)
				}
				if sddlErr := verifyInheritedFileSDDL(ownerAndDACL(t, p)); sddlErr != nil {
					t.Errorf("verifyInheritedFileSDDL(%s): %v", p, sddlErr)
				}
				if tmpFiles, repairFiles := repairArtifacts(t, reposDir); len(tmpFiles) != 0 || len(repairFiles) != 0 {
					t.Errorf("leftover repair artifacts in %s = (tmp=%q, repair=%q), want none", reposDir, tmpFiles, repairFiles)
				}
				if out2, steps2, err2 := replayRootPermissions(t, r, root, replayOptions{}); err2 != nil {
					t.Errorf("second Set-GooGetRootPermissions(%q) failed: %v\n%s", root, err2, out2)
				} else if len(steps2) != 0 {
					t.Errorf("second Set-GooGetRootPermissions(%q) ran steps %v, want none", root, steps2)
				}
			})
		}
	})
}

// TestInstallScriptOpenHandleSharingViolationRestoresWithoutIcacls checks that
// when a readable untrusted repos file is held open with FILE_SHARE_DELETE only
// (no FILE_SHARE_READ), Copy-Item fails with a sharing violation rather than
// PermissionDenied, so install.ps1 does not reset its permissions and restores
// the original untouched at the live path.
func TestInstallScriptOpenHandleSharingViolationRestoresWithoutIcacls(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRootIn(t, longPath(t, t.TempDir()), "BA", canonicalRootDACL)
		reposDir := filepath.Join(root, "repos")
		resetDirEntriesOnCleanup(t, reposDir)
		paths := makeEntries(t, root, []entryFixture{
			{path: `repos\`, owner: "BA"},
			{path: `repos\a.repo`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "original"},
		})
		p := paths[1]
		before := ownerAndDACLWithBackupPrivilege(t, p)
		_ = openFileHandle(t, p, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_DELETE)
		env := guardMachineEnvironment(t)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
		if err == nil {
			t.Fatalf("Set-GooGetRootPermissions succeeded with unshared-read handle on %s, want failure\n%s", p, out)
		}
		checkNoLanguageError(t, out)
		if len(steps) != 0 {
			t.Errorf("steps = %v, want none on non-permission copy failure", steps)
		}
		if strings.Contains(out, "Could not copy ") {
			t.Errorf("unexpected permission-reset retry on sharing violation:\n%s", out)
		}
		if after := ownerAndDACLWithBackupPrivilege(t, p); after != before {
			t.Errorf("untrusted ACL of restored %s changed:\nbefore: %s\nafter:  %s", p, before, after)
		}
		if tmpFiles, repairFiles := repairArtifacts(t, reposDir); len(tmpFiles) != 0 || len(repairFiles) != 0 {
			t.Errorf("leftover repair artifacts in %s = (tmp=%q, repair=%q), want none", reposDir, tmpFiles, repairFiles)
		}
		env.unchanged(t)
	})
}

// TestInstallScriptOpenHandleBlocksCopyAfterNormalizeNoRollback checks that
// when an untrusted repos file both denies FILE_READ_DATA to Administrators and
// is held open with FILE_SHARE_DELETE only (no FILE_SHARE_READ), the first copy
// fails with PermissionDenied, normalization succeeds, the retry fails with a
// sharing violation, and the normalized moved-aside file is left orphaned so a
// follow-up run fails closed both while the live path is missing and if the
// live path is later recreated with different contents.
func TestInstallScriptOpenHandleBlocksCopyAfterNormalizeNoRollback(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRootIn(t, longPath(t, t.TempDir()), "BA", canonicalRootDACL)
		reposDir := filepath.Join(root, "repos")
		resetDirEntriesOnCleanup(t, reposDir)
		paths := makeEntries(t, root, []entryFixture{
			{path: `repos\`, owner: "BA"},
			{path: `repos\a.repo`, owner: "S-1-5-21-1-2-3-1001", dacl: "D:P(A;;FA;;;BA)", content: "original"},
		})
		p := paths[1]
		ch := openFileHandle(t, p, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_DELETE)
		setSecurity(t, p, "S-1-5-21-1-2-3-1001", "D:P(D;;0x1;;;BA)(A;;FA;;;BA)")
		env := guardMachineEnvironment(t)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
		if err == nil {
			t.Fatalf("Set-GooGetRootPermissions succeeded with unshared-read handle on %s, want failure\n%s", p, out)
		}
		checkNoLanguageError(t, out)
		checkIcaclsArguments(t, root, steps)
		if len(steps) != 2 {
			t.Fatalf("steps = %v, want only /setowner and /reset on the moved-aside file\n%s", steps, out)
		}
		movedPath, stepErr := verifyIsolatedResetSteps(steps, p, "a.repo.googet-repair-")
		if stepErr != nil {
			t.Fatal(stepErr)
		}
		if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("Lstat(%s) = %v, want absent (normalized $old must not be rolled back)", p, statErr)
		}
		tmpFiles, repairFiles := repairArtifacts(t, reposDir)
		if len(tmpFiles) != 0 || len(repairFiles) != 1 || !strings.EqualFold(filepath.Join(reposDir, repairFiles[0]), movedPath) {
			t.Errorf("repairArtifacts(%s) = (tmp=%q, repair=%q), want only %s", reposDir, tmpFiles, repairFiles, filepath.Base(movedPath))
		}
		checkOutputContains(t, p, out, "Left "+movedPath+" in place because its permissions were reset during the failed repair.")
		env.unchanged(t)

		// A follow-up run must fail closed on the orphaned repair file rather
		// than accepting a normalized file at the live path.
		out2, steps2, err2 := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
		if err2 == nil {
			t.Fatalf("follow-up Set-GooGetRootPermissions succeeded with orphaned %s, want failure\n%s", movedPath, out2)
		}
		checkNoLanguageError(t, out2)
		if len(steps2) != 0 {
			t.Errorf("follow-up steps = %v, want none", steps2)
		}
		checkOutputContains(t, movedPath, out2, "orphaned repair file "+movedPath+" exists without "+p)
		env.unchanged(t)

		// Even if the live path is later recreated with different contents,
		// install.ps1 must refuse to delete the moved-aside original.
		if err := ch.close(); err != nil {
			t.Fatalf("CloseHandle(%s): %v", p, err)
		}
		makeEntries(t, root, []entryFixture{
			{path: `repos\a.repo`, owner: "BA", content: "recreated"},
		})
		out3, steps3, err3 := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
		if err3 == nil {
			t.Fatalf("follow-up Set-GooGetRootPermissions succeeded after recreating %s with different content, want failure\n%s", p, out3)
		}
		checkNoLanguageError(t, out3)
		if len(steps3) != 0 {
			t.Errorf("recreated-live steps = %v, want none", steps3)
		}
		checkOutputContains(t, movedPath, out3, "contents differ from "+p)
		if data, readErr := os.ReadFile(movedPath); readErr != nil || string(data) != "original" {
			t.Errorf("ReadFile(%s) = (%q, %v), want (%q, nil)", movedPath, string(data), readErr, "original")
		}
		if data, readErr := os.ReadFile(p); readErr != nil || string(data) != "recreated" {
			t.Errorf("ReadFile(%s) = (%q, %v), want (%q, nil)", p, string(data), readErr, "recreated")
		}
		env.unchanged(t)
	})
}

// TestInstallScriptHiddenSystemReposFileRollbackPreservesAttributes checks
// that rolling back a Hidden+System repos file after a copy and /setowner
// failure uses -Force and preserves its attributes, content and descriptor.
func TestInstallScriptHiddenSystemReposFileRollbackPreservesAttributes(t *testing.T) {
	requireElevated(t)
	const hs = windows.FILE_ATTRIBUTE_HIDDEN | windows.FILE_ATTRIBUTE_SYSTEM
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRootIn(t, longPath(t, t.TempDir()), "BA", canonicalRootDACL)
		reposDir := filepath.Join(root, "repos")
		resetDirEntriesOnCleanup(t, reposDir)
		paths := makeEntries(t, root, []entryFixture{
			{path: `repos\`, owner: "BA"},
			{path: `repos\hs.repo`, owner: "S-1-5-21-1-2-3-1001", dacl: "D:P(D;;0x20001;;;BA)(A;;FA;;;BA)", attrs: hs, content: "hidden-system-secret"},
		})
		p := paths[1]
		before := ownerAndDACLWithBackupPrivilege(t, p)
		env := guardMachineEnvironment(t)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
		if err == nil {
			t.Fatalf("Set-GooGetRootPermissions succeeded on unreadable Hidden+System %s, want failure\n%s", p, out)
		}
		checkNoLanguageError(t, out)
		checkIcaclsArguments(t, root, steps)
		if len(steps) != 1 || steps[0].Label != "icacls" || len(steps[0].Args) < 2 || steps[0].Args[1] != "/setowner" || steps[0].Exit != 5 || !isRepairSibling(steps[0].Args[0], reposDir, "hs.repo.googet-repair-") {
			t.Fatalf("steps = %v, want one failed /setowner step on an hs.repo.googet-repair-* sibling in %s", steps, reposDir)
		}
		p16, err := windows.UTF16PtrFromString(p)
		if err != nil {
			t.Fatal(err)
		}
		attrs, attrErr := windows.GetFileAttributes(p16)
		if attrErr != nil {
			t.Fatalf("GetFileAttributes(%s) = %v, want original restored", p, attrErr)
		}
		if attrs&hs != hs {
			t.Errorf("GetFileAttributes(%s) = %#x, want Hidden|System (%#x) preserved", p, attrs, hs)
		}
		if data := readFileWithBackupPrivilege(t, p); data != "hidden-system-secret" {
			t.Errorf("readFileWithBackupPrivilege(%s) = %q, want %q", p, data, "hidden-system-secret")
		}
		if after := ownerAndDACLWithBackupPrivilege(t, p); after != before {
			t.Errorf("untrusted ACL of restored %s changed:\nbefore: %s\nafter:  %s", p, before, after)
		}
		if tmpFiles, repairFiles := repairArtifacts(t, reposDir); len(tmpFiles) != 0 || len(repairFiles) != 0 {
			t.Errorf("leftover repair artifacts in %s = (tmp=%q, repair=%q), want none", reposDir, tmpFiles, repairFiles)
		}
		env.unchanged(t)
	})
}

// TestInstallScriptProtectedCacheFileFailsClosedWithoutIcacls checks that a
// ReadOnly+Hidden untrusted cache file whose delete fails (due to a
// FILE_WRITE_ATTRIBUTES deny or an open handle without FILE_SHARE_DELETE, even
// if its name resembles a repair artifact) fails closed without running icacls
// so its descriptor stays untrusted.
func TestInstallScriptProtectedCacheFileFailsClosedWithoutIcacls(t *testing.T) {
	requireElevated(t)
	const rh = windows.FILE_ATTRIBUTE_READONLY | windows.FILE_ATTRIBUTE_HIDDEN
	cases := []struct {
		name               string
		rel                string
		denyWriteAttribute bool
	}{
		{name: "DenyWriteAttributes", rel: `cache\protected.goo`, denyWriteAttribute: true},
		{name: "OpenHandleRegularName", rel: `cache\pkg.goo`},
		{name: "OpenHandleSpoofedArtifactName", rel: `cache\pkg.goo.googet-repair-11`},
	}
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := newRoot(t, "BA", canonicalRootDACL)
				cacheDir := filepath.Join(root, "cache")
				resetDirEntriesOnCleanup(t, cacheDir)
				fixture := entryFixture{path: tc.rel, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "cached"}
				if tc.denyWriteAttribute {
					fixture.dacl = "D:P(D;;0x100;;;BA)(A;;FA;;;BA)"
					fixture.attrs = rh
				}
				paths := makeEntries(t, root, []entryFixture{
					{path: `cache\`, owner: "BA"},
					fixture,
				})
				p := paths[1]
				if !tc.denyWriteAttribute {
					// Open the writable handle before setting ReadOnly.
					ch := openFileHandle(t, p, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
					setFileAttrs(t, p, rh)
					// Ensure the handle closes before attribute/security cleanup.
					t.Cleanup(func() {
						if err := ch.close(); err != nil {
							t.Errorf("CloseHandle(%q): %v", p, err)
						}
					})
				}
				before := ownerAndDACL(t, p)
				env := guardMachineEnvironment(t)

				out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
				if err == nil {
					t.Fatalf("Set-GooGetRootPermissions succeeded on protected cache file %s, want failure\n%s", p, out)
				}
				checkOutputContains(t, p, out, "Removing untrusted cache file "+p)
				checkNoLanguageError(t, out)
				if len(steps) != 0 {
					t.Errorf("steps for protected live cache file %s = %v, want none", p, steps)
				}
				if _, statErr := os.Lstat(p); statErr != nil {
					t.Errorf("Lstat(%s) = %v, want live cache file left intact on failed delete", p, statErr)
				}
				if after := ownerAndDACL(t, p); after != before {
					t.Errorf("untrusted ACL of live cache file %s changed:\nbefore: %s\nafter:  %s", p, before, after)
				}
				env.unchanged(t)
			})
		}
	})
}

// TestInstallScriptDeniedAllReposFileFailsClosed checks that a repos file
// denying all access to Administrators fails closed before moving or modifying
// the file.
func TestInstallScriptDeniedAllReposFileFailsClosed(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BA", canonicalRootDACL)
		paths := makeEntries(t, root, []entryFixture{
			{path: `repos\`, owner: "BA"},
			{path: `repos\deniedall.repo`, owner: "S-1-5-21-1-2-3-1001", dacl: "D:P(D;;FA;;;BA)(A;;FA;;;S-1-5-21-1-2-3-1001)", content: "secret"},
		})
		p := paths[1]
		before := ownerAndDACLWithBackupPrivilege(t, p)
		env := guardMachineEnvironment(t)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
		if err == nil {
			t.Fatalf("Set-GooGetRootPermissions succeeded on denied-all %s, want failure\n%s", p, out)
		}
		checkOutputContains(t, p, out, "hard links cannot be listed")
		checkNoLanguageError(t, out)
		if len(steps) != 0 {
			t.Errorf("Set-GooGetRootPermissions(%q) steps for %s = %v, want none", root, p, steps)
		}
		if _, statErr := os.Lstat(p); statErr != nil {
			t.Errorf("Lstat(%s) = %v, want denied-all file left in place", p, statErr)
		}
		if after := ownerAndDACLWithBackupPrivilege(t, p); after != before {
			t.Errorf("untrusted ACL of %s changed:\nbefore: %s\nafter:  %s", p, before, after)
		}
		env.unchanged(t)
	})
}

// TestInstallScriptUnreadableDirectoryRepairedInPlace checks that a directory
// whose descriptor cannot be read is repaired in place via /setowner and /reset
// when Administrators has WRITE_OWNER.
func TestInstallScriptUnreadableDirectoryRepairedInPlace(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BA", canonicalRootDACL)
		paths := makeEntries(t, root, []entryFixture{
			{path: `cache\`, owner: "BA"},
			{path: `cache\unreadabledir\`, owner: "S-1-5-21-1-2-3-1001", dacl: "D:P(A;OICI;0x1a00a9;;;BA)(A;OICI;FA;;;S-1-5-21-1-2-3-1001)"},
		})
		p := paths[1]
		before := ownerAndDACL(t, p)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{
			snapshot:        []string{p},
			failFirstGetAcl: p,
		})
		if err != nil {
			t.Fatalf("Set-GooGetRootPermissions(%q) failed for %s: %v\n%s", root, p, err, out)
		}
		checkNoLanguageError(t, out)
		checkIcaclsArguments(t, root, steps)
		checkOutputContains(t, p, out, "Setting permissions on "+p+" (cannot read permissions: Access is denied)")
		if len(steps) != 2 || steps[0].Args[0] != p || steps[0].Args[1] != "/setowner" || steps[1].Args[0] != p || steps[1].Args[1] != "/reset" {
			t.Errorf("Set-GooGetRootPermissions(%q) steps for %s = %v, want /setowner then /reset", root, p, steps)
		}
		after := ownerAndDACL(t, p)
		owner, flags, aces, err := parseOwnerAndDACL(after)
		if err != nil {
			t.Fatal(err)
		}
		wantInherited := inheritedRootACEs("OICIID")
		slices.Sort(aces)
		if owner != "BA" || strings.Contains(flags, "P") || !slices.Equal(aces, slices.Sorted(slices.Values(wantInherited))) {
			t.Errorf("%s is %s after the repair, want owner BA and only the entries it inherits, %q", p, after, wantInherited)
		}
		checkNarrowingOnly(t, p, before, wantInherited, steps)
	})
}

// TestInstallScriptUnreadableDirectoryRefusedWithoutWriteOwner checks that an
// untrusted directory fails closed when icacls /setowner is denied.
func TestInstallScriptUnreadableDirectoryRefusedWithoutWriteOwner(t *testing.T) {
	requireElevated(t)
	cases := []struct {
		name, dacl string
	}{
		{name: "AdministratorsWithoutWriteOwner", dacl: "D:P(A;OICI;0x1200a9;;;BA)(A;OICI;FA;;;S-1-5-21-1-2-3-1001)"},
		{name: "AdministratorsDeniedReadControl", dacl: "D:P(D;OICI;RC;;;BA)(A;OICI;FA;;;BA)"},
	}
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := newRoot(t, "BA", canonicalRootDACL)
				paths := makeEntries(t, root, []entryFixture{
					{path: `cache\`, owner: "BA"},
					{path: `cache\lockeddir\`, owner: "S-1-5-21-1-2-3-1001", dacl: tc.dacl},
				})
				p := paths[1]
				env := guardMachineEnvironment(t)

				out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
				if err == nil {
					t.Fatalf("Set-GooGetRootPermissions(%q) succeeded for %s (dacl=%q), want failure\n%s", root, p, tc.dacl, out)
				}
				checkOutputContains(t, p, out, "were not applied: icacls /setowner "+administratorsArg+" exited with code 5")
				checkNoLanguageError(t, out)
				if len(steps) != 1 || steps[0].Args[0] != p || steps[0].Args[1] != "/setowner" || steps[0].Exit != 5 {
					t.Errorf("steps = %v, want one failed /setowner step on %s with exit 5", steps, p)
				}
				env.unchanged(t)
			})
		}
	})
}

// TestInstallScriptRepairsRootOwnerOnly checks that a root whose DACL is
// trusted gets only a new owner, which keeps the entries the trust rule
// allows.
func TestInstallScriptRepairsRootOwnerOnly(t *testing.T) {
	requireElevated(t)
	extra := []string{"(A;OICI;FR;;;WD)", "(A;OICI;FA;;;S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464)"}
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BU", canonicalRootDACL+strings.Join(extra, ""))
		before := ownerAndDACL(t, root)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: []string{root}})
		if err != nil {
			t.Fatalf("Set-GooGetRootPermissions failed: %v\n%s", err, out)
		}
		if len(steps) != 1 || !slices.Equal(steps[0].Args, []string{root, "/setowner", administratorsArg, "/L", "/Q"}) {
			t.Errorf("steps = %v, want only icacls %s /setowner %s /L /Q", steps, root, administratorsArg)
		}
		checkOutputContains(t, root, out, "Setting the owner of "+root+" (owner is BU)")
		checkCanonicalRoot(t, root, extra...)
		checkNarrowingOnly(t, root, before, canonicalRootACEs, steps)
	})
}

// TestInstallScriptKeepsTrustedRoot checks that roots that the trust rule
// accepts are left unchanged.
func TestInstallScriptKeepsTrustedRoot(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range []struct{ name, owner, dacl string }{
			{name: "SystemOwner", owner: "SY", dacl: canonicalRootDACL},
			{name: "TrustedInstallerOwner", owner: "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464", dacl: canonicalRootDACL},
			{name: "ReadOnlyExtraEntries", owner: "BA", dacl: canonicalRootDACL + "(A;OICI;FR;;;S-1-5-21-1-2-3-500)(A;OICI;0x1200a9;;;WD)(A;OICIIO;GRGX;;;AU)"},
			{name: "TrustedExtraEntries", owner: "BA", dacl: canonicalRootDACL + "(A;CI;FA;;;SY)(A;OICI;FA;;;S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464)"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := newRoot(t, tc.owner, tc.dacl)
				before := ownerAndDACL(t, root)
				out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: []string{root}})
				if err != nil {
					t.Fatalf("Set-GooGetRootPermissions failed: %v\n%s", err, out)
				}
				if len(steps) != 0 {
					t.Errorf("Set-GooGetRootPermissions on a trusted root made %d permission changes, want none", len(steps))
				}
				if after := ownerAndDACL(t, root); after != before {
					t.Errorf("security descriptor of %s changed:\nbefore: %s\nafter:  %s", root, before, after)
				}
			})
		}
	})
}

// TestInstallScriptRepairKeepsReadOnlyEntries checks that a repair keeps the
// extra entries that give at most read access, such as those of backup or
// monitoring software, and warns about the entries it removes.
func TestInstallScriptRepairKeepsReadOnlyEntries(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		kept := []string{"(A;OICI;FR;;;S-1-5-21-1-2-3-500)", "(A;OICI;0x1200a9;;;WD)"}
		root := newRoot(t, "BA", canonicalRootDACL+strings.Join(kept, "")+"(A;OICI;0x1301bf;;;AU)")
		if out, err := runInstallScript(t, r, root); err != nil {
			t.Fatalf("install.ps1 failed: %v\n%s", err, out)
		} else {
			checkOutputContains(t, root, out, "Warning: removing the access entry (A;OICI;0x1301bf;;;AU) for AU from "+root)
			if strings.Contains(out, "Warning: removing the access entry (A;OICI;FR;") || strings.Contains(out, "Warning: removing the access entry (A;OICI;0x1200a9;;;WD)") {
				t.Errorf("install.ps1 warned about an entry that it keeps:\n%s", out)
			}
		}
		checkCanonicalRoot(t, root, kept...)
	})
}

// splitOwnerAndDACL returns the owner and the DACL ("D:...") of sddl, which
// may also have a group.
func splitOwnerAndDACL(t *testing.T, sddl string) (string, string) {
	t.Helper()
	m := regexp.MustCompile(`^O:([A-Z]{2}|S(?:-[0-9]+)+)(?:G:(?:[A-Z]{2}|S(?:-[0-9]+)+))?(D:.*)$`).FindStringSubmatch(sddl)
	if m == nil {
		t.Fatalf("cannot split %q", sddl)
	}
	return m[1], m[2]
}

// storableAsIs reports whether Windows stores the DACL of sddl as written. It
// recomputes inherited entries, and maps generic rights in entries that are
// not inherit-only, when a descriptor is set.
func storableAsIs(sddl string) bool {
	_, dacl, _ := strings.Cut(sddl, "D:")
	dacl, _, _ = strings.Cut(dacl, "S:")
	for _, e := range strings.SplitAfter(dacl, ")") {
		_, body, ok := strings.Cut(e, "(")
		if !ok {
			continue
		}
		fields := strings.Split(strings.TrimSuffix(body, ")"), ";")
		if len(fields) < 3 {
			continue
		}
		flags := regexp.MustCompile(`..`).FindAllString(fields[1], -1)
		if slices.Contains(flags, "ID") || !slices.Contains(flags, "IO") && regexp.MustCompile(`^(..)*G[ARWX]`).MatchString(fields[2]) {
			return false
		}
	}
	return true
}

// TestInstallScriptTrustTableOnDisk sets the descriptor of each row of
// trustCasesFile with kind dir or file on a new directory or file, reads it
// back the way install.ps1 does and checks the verdict. Rows that Windows
// would not store as written are left out; TestInstallScriptTrustTable
// covers them.
func TestInstallScriptTrustTableOnDisk(t *testing.T) {
	requireElevated(t)
	type row struct {
		c    trustCase
		path string
	}
	var rows []row
	dir := t.TempDir()
	for i, c := range readTrustCases(t) {
		if (c.kind != "dir" && c.kind != "file") || !storableAsIs(c.sddl) {
			continue
		}
		p := filepath.Join(dir, fmt.Sprintf("row%d", i))
		var err error
		if c.kind == "dir" {
			err = os.Mkdir(p, 0755)
		} else {
			err = os.WriteFile(p, nil, 0644)
		}
		if err != nil {
			t.Fatal(err)
		}
		resetSecurityOnCleanup(t, p)
		owner, dacl := splitOwnerAndDACL(t, c.sddl)
		setSecurity(t, p, owner, dacl)
		rows = append(rows, row{c: c, path: p})
	}
	if len(rows) < 20 {
		t.Fatalf("only %d rows can be set on disk", len(rows))
	}
	var cases []evalCase
	for _, rw := range rows {
		cases = append(cases, evalCase{
			name: rw.c.String(),
			expr: fmt.Sprintf("Get-TestTrustVerdict %s %s (Get-GooGetRootSddl %s)", psQuote(rw.c.scope), psQuote(rw.c.kind), psQuote(rw.path)),
			want: rw.c.verdict,
		})
	}
	checkEvalCasesWithSetup(t, []string{trustVerdictAdapter}, cases)
}

func TestInstallScriptRefusesLinkedEntries(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range []struct {
			name    string
			wantErr string
			// setup creates the fixture under dir, with root, a canonical
			// root, and returns the paths whose security descriptors must
			// not change.
			setup func(t *testing.T, dir, root string) []string
		}{
			{
				name:    "ReposJunction",
				wantErr: `repos because it is not a regular file or directory`,
				setup: func(t *testing.T, dir, root string) []string {
					target := newRoot(t, "BU", "D:P(A;OICI;FA;;;BU)(A;OICI;FA;;;BA)")
					makeJunction(t, filepath.Join(root, "repos"), target)
					return []string{target}
				},
			},
			{
				name:    "CacheEntryJunction",
				wantErr: `pkg because it is not a regular file or directory`,
				setup: func(t *testing.T, dir, root string) []string {
					target := newRoot(t, "BU", "D:P(A;OICI;FA;;;BU)(A;OICI;FA;;;BA)")
					makeEntries(t, root, []entryFixture{{path: `cache\`, owner: "BA"}})
					makeJunction(t, filepath.Join(root, "cache", "pkg"), target)
					return []string{target}
				},
			},
			{
				name:    "RootEntrySymlink",
				wantErr: `googet.conf because it is not a regular file or directory`,
				setup: func(t *testing.T, dir, root string) []string {
					target := filepath.Join(dir, "target.conf")
					if err := os.WriteFile(target, nil, 0644); err != nil {
						t.Fatal(err)
					}
					resetSecurityOnCleanup(t, target)
					setSecurity(t, target, "BU", "D:P(A;;FA;;;BU)(A;;FA;;;BA)")
					makeSymlink(t, filepath.Join(root, "googet.conf"), target)
					return []string{target}
				},
			},
			{
				name:    "HardLink",
				wantErr: `x.repo because it has 2 hard links`,
				setup: func(t *testing.T, dir, root string) []string {
					target := filepath.Join(dir, "target.repo")
					if err := os.WriteFile(target, nil, 0644); err != nil {
						t.Fatal(err)
					}
					resetSecurityOnCleanup(t, target)
					setSecurity(t, target, "BU", "D:P(A;;FA;;;BU)(A;;FA;;;BA)")
					makeEntries(t, root, []entryFixture{{path: `repos\`, owner: "BA"}})
					link := filepath.Join(root, "repos", "x.repo")
					if err := os.Link(target, link); err != nil {
						t.Fatal(err)
					}
					return []string{target}
				},
			},
			{
				name:    "TrustedHardLink",
				wantErr: `y.goo because it has 2 hard links`,
				setup: func(t *testing.T, dir, root string) []string {
					makeEntries(t, root, []entryFixture{{path: `cache\`, owner: "BA"}, {path: `cache\y.goo`, owner: "BA"}})
					if err := os.Link(filepath.Join(root, "cache", "y.goo"), filepath.Join(dir, "y.goo")); err != nil {
						t.Fatal(err)
					}
					return []string{filepath.Join(dir, "y.goo")}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				root := newRootIn(t, dir, "BA", canonicalRootDACL)
				unchanged := append(tc.setup(t, dir, root), root)
				before := map[string]string{}
				for _, p := range unchanged {
					before[p] = ownerAndDACL(t, p)
				}
				env := guardMachineEnvironment(t)

				out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})

				if err == nil {
					t.Errorf("Set-GooGetRootPermissions succeeded, want failure\n%s", out)
				} else {
					checkOutputContains(t, root, out, tc.wantErr)
					checkNoLanguageError(t, out)
				}
				if len(steps) != 0 {
					t.Errorf("Set-GooGetRootPermissions made %d permission changes, want none", len(steps))
				}
				for _, p := range unchanged {
					if after := ownerAndDACL(t, p); after != before[p] {
						t.Errorf("security descriptor of %s changed:\nbefore: %s\nafter:  %s", p, before[p], after)
					}
				}
				env.unchanged(t)
			})
		}
	})
}

// TestInstallScriptRechecksEntries adds an entry for Everyone to the entry
// that install.ps1 repairs, right after the repair step, and checks that the
// check after the repair fails.
func TestInstallScriptRechecksEntries(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BA", canonicalRootDACL)
		paths := makeEntries(t, root, []entryFixture{{path: `cache\`, owner: "BA"}, {path: `cache\x\`, owner: "BU"}})
		env := guardMachineEnvironment(t)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: paths, addACE: "(A;OICI;FA;;;WD)", setEnvironment: env.mayUpdate})

		if err == nil {
			t.Errorf("Set-GooGetRootPermissions succeeded although an entry is not trusted after the repair\n%s", out)
		} else {
			checkOutputContains(t, root, out, "Permissions on "+paths[1]+" were not applied (entry for WD allows more than reading")
			checkNoLanguageError(t, out)
		}
		// The directory entry only needs a new owner.
		if len(steps) != 1 || steps[0].Args[1] != "/setowner" {
			t.Errorf("steps = %v, want only the /setowner step", steps)
		}
		env.unchanged(t)
	})
}

func TestInstallScriptAssertResolvedPath(t *testing.T) {
	requireElevated(t)
	dir := longPath(t, t.TempDir())
	for _, d := range []string{"x", "GooGet"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(dir, "GooGet")
	var cases []evalCase
	for _, tc := range []struct{ name, path, want string }{
		{name: "Resolved", path: root, want: "OK"},
		{name: "ShortName", path: shortPath(t, root), want: "OK"},
		{name: "VolumeRoot", path: os.Getenv("SystemDrive") + `\`, want: "ERROR: Refusing to use volume root"},
		{name: "DotDot", path: dir + `\x\..\GooGet`, want: "ERROR: resolves to " + root},
	} {
		cases = append(cases, evalCase{name: tc.name, expr: fmt.Sprintf("& { Assert-ResolvedPath %s; 'OK' }", psQuote(tc.path)), want: tc.want})
	}
	checkEvalCases(t, cases)
}

// TestInstallScriptIgnoresSystemEnvOverrides checks that install.ps1 resolves
// icacls.exe, fsutil.exe and the ACL staging parent from HKLM rather than
// $env:SystemRoot and $env:ProgramFiles.
func TestInstallScriptIgnoresSystemEnvOverrides(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BU", "D:P(A;OICI;FA;;;BU)(A;OICI;FA;;;BA)")
		paths := makeEntries(t, root, []entryFixture{
			{path: `repos\`, owner: "BA"},
			{path: `repos\untrusted.repo`, owner: "BU", dacl: "D:P(A;;0x1301bf;;;BU)(A;;FA;;;BA)", content: "repo-data"},
			{path: `cache\`, owner: "BA"},
			{path: `cache\untrusted.goo`, owner: "BU", dacl: "D:P(A;;0x1301bf;;;BU)(A;;FA;;;BA)", content: "cache-data"},
		})
		fakeDir := t.TempDir()
		beforeACLDirs := programFilesACLDirectories(t)
		env := guardMachineEnvironment(t)

		body := fmt.Sprintf("$env:SystemRoot = %s; $env:ProgramFiles = %s; %s",
			psQuote(fakeDir), psQuote(fakeDir),
			psInvocation(installScriptPath(t), []string{"-GooGetRoot", root, "-SkipEnvironment"}))
		out, err := r.run(t, nil, body)
		if err != nil {
			t.Fatalf("install.ps1 failed with overridden SystemRoot/ProgramFiles: %v\n%s", err, out)
		}
		checkNoLanguageError(t, out)
		checkCanonicalRoot(t, root)
		if data, readErr := os.ReadFile(paths[1]); readErr != nil || string(data) != "repo-data" {
			t.Errorf("ReadFile(%s) = (%q, %v), want (%q, nil)", paths[1], string(data), readErr, "repo-data")
		}
		if err := verifyInheritedFileSDDL(ownerAndDACL(t, paths[1])); err != nil {
			t.Errorf("verifyInheritedFileSDDL(%s): %v", paths[1], err)
		}
		if _, statErr := os.Lstat(paths[3]); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("Lstat(%s) = %v, want not exist (untrusted cache file deleted)", paths[3], statErr)
		}
		checkEmptyDir(t, fakeDir)
		checkNoNewACLDirectories(t, beforeACLDirs)
		env.unchanged(t)
	})
}

// closableHandle wraps a Win32 file handle so tests can close it explicitly
// and also rely on t.Cleanup without closing the handle twice.
type closableHandle struct {
	h      windows.Handle
	closed bool
}

func (c *closableHandle) close() error {
	if c.closed {
		return nil
	}
	c.closed = true
	return windows.CloseHandle(c.h)
}

// openFileHandle opens path with the requested Win32 desired access and share
// mode, registering t.Cleanup to close it.
func openFileHandle(t *testing.T, path string, access, shareMode uint32) *closableHandle {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, access, shareMode, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("CreateFile(%q, access=%#x, share=%#x): %v", path, access, shareMode, err)
	}
	ch := &closableHandle{h: h}
	t.Cleanup(func() {
		if err := ch.close(); err != nil {
			t.Errorf("CloseHandle(%q): %v", path, err)
		}
	})
	return ch
}

// setFileAttrs sets the Win32 file attributes of path and restores
// FILE_ATTRIBUTE_NORMAL during cleanup if path still exists.
func setFileAttrs(t *testing.T, path string, attrs uint32) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetFileAttributes(p, attrs); err != nil {
		t.Fatalf("SetFileAttributes(%q, %#x): %v", path, attrs, err)
	}
	t.Cleanup(func() {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return
		}
		if err := windows.SetFileAttributes(p, windows.FILE_ATTRIBUTE_NORMAL); err != nil {
			t.Errorf("restoring attributes on %q: %v", path, err)
		}
	})
}

// TestInstallScriptRefusesAncestorReparsePoints checks that install.ps1
// rejects junctions, directory symlinks and dangling links in any ancestor
// directory of GooGetRoot before creating directories or changing ACLs.
func TestInstallScriptRefusesAncestorReparsePoints(t *testing.T) {
	requireElevated(t)
	cases := []struct {
		name            string
		dirs            []string
		untrustedRootIn string
		dirSymlink      bool
		linkName        string
		linkTarget      string
		rootRel         string
		unchanged       []string
		mustNotExist    []string
	}{
		{
			name:         "JunctionBeforeNewItem",
			dirs:         []string{"target"},
			linkName:     "parent",
			linkTarget:   "target",
			rootRel:      filepath.Join("parent", "GooGet"),
			unchanged:    []string{"target"},
			mustNotExist: []string{filepath.Join("target", "GooGet")},
		},
		{
			name:            "JunctionExistingRoot",
			dirs:            []string{"target"},
			untrustedRootIn: "target",
			linkName:        "parent",
			linkTarget:      "target",
			rootRel:         filepath.Join("parent", "GooGet"),
			unchanged:       []string{"target", filepath.Join("target", "GooGet")},
		},
		{
			name:         "DirSymlinkBeforeNewItem",
			dirs:         []string{"target"},
			dirSymlink:   true,
			linkName:     "parent",
			linkTarget:   "target",
			rootRel:      filepath.Join("parent", "GooGet"),
			unchanged:    []string{"target"},
			mustNotExist: []string{filepath.Join("target", "GooGet")},
		},
		{
			name:         "MultiLevelGrandparentJunction",
			dirs:         []string{filepath.Join("target", "mid")},
			linkName:     "grand",
			linkTarget:   "target",
			rootRel:      filepath.Join("grand", "mid", "GooGet"),
			unchanged:    []string{"target", filepath.Join("target", "mid")},
			mustNotExist: []string{filepath.Join("target", "mid", "GooGet")},
		},
		{
			name:         "DanglingAncestorJunction",
			linkName:     "parent",
			linkTarget:   "missing",
			rootRel:      filepath.Join("parent", "sub", "GooGet"),
			mustNotExist: []string{"missing"},
		},
		{
			name:         "DanglingAncestorDirSymlink",
			dirSymlink:   true,
			linkName:     "parent",
			linkTarget:   "missing",
			rootRel:      filepath.Join("parent", "GooGet"),
			mustNotExist: []string{"missing"},
		},
	}
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				for _, d := range tc.dirs {
					if err := os.MkdirAll(filepath.Join(dir, d), 0755); err != nil {
						t.Fatal(err)
					}
				}
				if tc.untrustedRootIn != "" {
					newRootIn(t, filepath.Join(dir, tc.untrustedRootIn), "BU", "D:P(A;OICI;FA;;;BU)(A;OICI;FA;;;BA)")
				}
				linkPath := filepath.Join(dir, tc.linkName)
				targetPath := filepath.Join(dir, tc.linkTarget)
				if tc.dirSymlink {
					makeDirSymlink(t, linkPath, targetPath)
				} else {
					makeJunction(t, linkPath, targetPath)
				}
				root := filepath.Join(dir, tc.rootRel)
				before := map[string]string{}
				for _, rel := range tc.unchanged {
					p := filepath.Join(dir, rel)
					before[p] = ownerAndDACL(t, p)
				}
				env := guardMachineEnvironment(t)

				out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
				if err == nil {
					t.Errorf("Set-GooGetRootPermissions(%q) succeeded, want failure\n%s", root, out)
				} else {
					checkOutputContains(t, root, out, "is not a regular directory")
					checkNoLanguageError(t, out)
				}
				if len(steps) != 0 {
					t.Errorf("Set-GooGetRootPermissions(%q) ran %d icacls steps, want none", root, len(steps))
				}
				for _, rel := range tc.unchanged {
					p := filepath.Join(dir, rel)
					if after := ownerAndDACL(t, p); after != before[p] {
						t.Errorf("security descriptor of %s changed:\nbefore: %s\nafter:  %s", p, before[p], after)
					}
				}
				for _, rel := range tc.mustNotExist {
					p := filepath.Join(dir, rel)
					if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
						t.Errorf("Lstat(%s) = %v, want not exist", p, statErr)
					}
				}
				env.unchanged(t)
			})
		}
	})
}

// TestInstallScriptRefusesFileAncestor checks that install.ps1 rejects a
// regular file in an ancestor path component before running icacls.
func TestInstallScriptRefusesFileAncestor(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		dir := t.TempDir()
		parent := filepath.Join(dir, "parent")
		if err := os.WriteFile(parent, []byte("file"), 0644); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(parent, "GooGet")
		before := ownerAndDACL(t, parent)
		env := guardMachineEnvironment(t)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
		if err == nil {
			t.Errorf("Set-GooGetRootPermissions(%q) succeeded, want failure\n%s", root, out)
		} else {
			checkOutputContains(t, root, out, "is not a regular directory")
			checkNoLanguageError(t, out)
		}
		if len(steps) != 0 {
			t.Errorf("Set-GooGetRootPermissions(%q) ran %d icacls steps, want none", root, len(steps))
		}
		if after := ownerAndDACL(t, parent); after != before {
			t.Errorf("security descriptor of %s changed:\nbefore: %s\nafter:  %s", parent, before, after)
		}
		env.unchanged(t)
	})
}

// TestInstallScriptRechecksAncestorsBeforeRestoreAndDenyCleanup swaps the
// parent of root with a junction immediately before icacls /restore and checks
// that both Set-GooGetRootDacl and Remove-GooGetRootDeny refuse to traverse
// the swapped ancestor, leaving the junction target's Everyone deny ACE intact.
func TestInstallScriptRechecksAncestorsBeforeRestoreAndDenyCleanup(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		dir := t.TempDir()
		parent := filepath.Join(dir, "parent")
		if err := os.Mkdir(parent, 0755); err != nil {
			t.Fatal(err)
		}
		movedParent := filepath.Join(dir, "moved")
		resetSecurityOnCleanup(t, movedParent)
		resetSecurityOnCleanup(t, filepath.Join(movedParent, "GooGet"))
		root := newRootIn(t, parent, "BA", canonicalRootDACL+"(A;OICI;FA;;;WD)")

		target := filepath.Join(dir, "target")
		if err := os.Mkdir(target, 0755); err != nil {
			t.Fatal(err)
		}
		targetRoot := newRootIn(t, target, "BA", "D:P(D;OICI;0x116;;;WD)"+strings.Join(canonicalRootACEs, ""))
		// Register junction removal last so LIFO cleanup removes the ancestor
		// junction before root's resetSecurityOnCleanup runs.
		t.Cleanup(func() {
			if _, err := os.Lstat(parent); err == nil && isReparsePoint(t, parent) {
				if err := os.Remove(parent); err != nil {
					t.Errorf("removing ancestor junction %s: %v", parent, err)
				}
			}
		})
		targetBefore := ownerAndDACL(t, target)
		targetRootBefore := ownerAndDACL(t, targetRoot)
		if denies := everyoneDenyACEs(t, targetRootBefore); len(denies) != 1 {
			t.Fatalf("precondition: Everyone deny ACEs on %s = %q, want 1", targetRoot, denies)
		}
		env := guardMachineEnvironment(t)

		swap := fmt.Sprintf("Rename-Item -LiteralPath %s -NewName %s; $null = New-Item -ItemType Junction -Path %s -Value %s",
			psQuote(parent), psQuote(filepath.Base(movedParent)), psQuote(parent), psQuote(target))
		out, steps, err := replayRootPermissions(t, r, root, replayOptions{
			afterACLFileRead: swap,
			recordAsserts:    true,
			setEnvironment:   env.mayUpdate,
		})

		if !isReparsePoint(t, parent) {
			t.Fatalf("precondition: %s was not replaced with a junction:\n%s", parent, out)
		}
		if err == nil {
			t.Errorf("Set-GooGetRootPermissions succeeded after ancestor swap, want failure\n%s", out)
		} else {
			checkOutputContains(t, root, out, "Refusing to use "+root+" because parent directory "+parent+" is not a regular directory")
			checkOutputContains(t, root, out, "Could not remove the deny entry for Everyone from "+root)
			checkNoLanguageError(t, out)
		}
		if slices.ContainsFunc(steps, isRestore) {
			t.Errorf("icacls /restore ran after ancestor %s was replaced with a junction", parent)
		}
		if slices.ContainsFunc(steps, func(s permissionStep) bool { return isDenyRemoval(root, s) }) {
			t.Errorf("icacls /remove:d ran after ancestor %s was replaced with a junction", parent)
		}
		if after := ownerAndDACL(t, target); after != targetBefore {
			t.Errorf("security descriptor of %s changed:\nbefore: %s\nafter:  %s", target, targetBefore, after)
		}
		if after := ownerAndDACL(t, targetRoot); after != targetRootBefore {
			t.Errorf("security descriptor of %s changed (Everyone deny ACE stripped?):\nbefore: %s\nafter:  %s", targetRoot, targetRootBefore, after)
		}
		checkACLDirectoriesRemoved(t, steps)
		env.unchanged(t)
	})
}

// TestInstallScriptUnusualPathsWithUntrustedEntries checks that ancestor
// validation and untrusted-file replacement and deletion succeed under paths
// containing brackets, dollar signs, apostrophes, spaces and 8.3 short names.
func TestInstallScriptUnusualPathsWithUntrustedEntries(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		dir := longPath(t, t.TempDir())
		longParent := filepath.Join(dir, "LongDirectoryName")
		if err := os.Mkdir(longParent, 0755); err != nil {
			t.Fatal(err)
		}
		shortParent := shortPath(t, longParent)

		for _, tc := range []struct {
			name     string
			rootArg  string
			wantRoot string
		}{
			{name: "Brackets", rootArg: filepath.Join(dir, `Goo [1] Get`), wantRoot: filepath.Join(dir, `Goo [1] Get`)},
			{name: "Dollar", rootArg: filepath.Join(dir, `Goo$Get`), wantRoot: filepath.Join(dir, `Goo$Get`)},
			{name: "Apostrophe", rootArg: filepath.Join(dir, `Goo'Get`), wantRoot: filepath.Join(dir, `Goo'Get`)},
			{name: "ShortNameAncestor", rootArg: shortParent + `\GooGet`, wantRoot: filepath.Join(longParent, "GooGet")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if err := os.Mkdir(tc.wantRoot, 0755); err != nil {
					t.Fatal(err)
				}
				resetSecurityOnCleanup(t, tc.wantRoot)
				setSecurity(t, tc.wantRoot, "BA", canonicalRootDACL)
				paths := makeEntries(t, tc.wantRoot, []entryFixture{
					{path: `googet [1].db`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "db-special"},
					{path: `repos\`, owner: "BA"},
					{path: `repos\pkg [1].repo`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "repo-special"},
					{path: `cache\`, owner: "BA"},
					{path: `cache\item [1].goo`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "cache-special"},
				})

				out, err := runInstallScript(t, r, tc.rootArg)
				if err != nil {
					t.Fatalf("install.ps1(%q) failed: %v\n%s", tc.rootArg, err, out)
				}
				checkNoLanguageError(t, out)
				checkCanonicalRoot(t, tc.wantRoot)
				for _, want := range []struct {
					path, content string
				}{
					{path: paths[0], content: "db-special"},
					{path: paths[2], content: "repo-special"},
				} {
					if data, readErr := os.ReadFile(want.path); readErr != nil || string(data) != want.content {
						t.Errorf("ReadFile(%s) = (%q, %v), want (%q, nil)", want.path, string(data), readErr, want.content)
					}
					if err := verifyInheritedFileSDDL(ownerAndDACL(t, want.path)); err != nil {
						t.Errorf("verifyInheritedFileSDDL(%s): %v", want.path, err)
					}
				}
				if _, statErr := os.Lstat(paths[4]); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("Lstat(%s) = %v, want not exist", paths[4], statErr)
				}
			})
		}
	})
}

// TestInstallScriptOpenWriteHandleWithoutShareDelete verifies with real Win32
// handles that an open writable handle without FILE_SHARE_DELETE on a
// replace-by-copy file causes install.ps1 to fail closed while preserving the
// untrusted ACL, and that a rerun replaces it cleanly once the handle closes.
func TestInstallScriptOpenWriteHandleWithoutShareDelete(t *testing.T) {
	requireElevated(t)
	cases := []struct {
		name    string
		parent  string
		rel     string
		content string
	}{
		{name: "googet.db", rel: `googet.db`, content: "initial"},
		{name: "repos_a.repo", parent: `repos\`, rel: `repos\a.repo`, content: "initial"},
	}
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := newRoot(t, "BA", canonicalRootDACL)
				var fixtures []entryFixture
				if tc.parent != "" {
					fixtures = append(fixtures, entryFixture{path: tc.parent, owner: "BA"})
				}
				fixtures = append(fixtures, entryFixture{
					path:    tc.rel,
					owner:   "BU",
					dacl:    "D:P(A;;FA;;;BU)(A;;FA;;;BA)",
					content: tc.content,
				})
				paths := makeEntries(t, root, fixtures)
				p := paths[len(paths)-1]
				before := ownerAndDACL(t, p)

				ch := openFileHandle(t, p, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
				env := guardMachineEnvironment(t)

				out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
				if err == nil {
					t.Fatalf("Set-GooGetRootPermissions succeeded with open non-share-delete handle on %s\n%s", p, out)
				}
				checkNoLanguageError(t, out)
				if len(steps) != 0 {
					t.Errorf("Set-GooGetRootPermissions(%q) steps for %s = %v, want none", root, p, steps)
				}
				if after := ownerAndDACL(t, p); after != before {
					t.Errorf("untrusted ACL of %s was modified while handle was open:\nbefore: %s\nafter:  %s", p, before, after)
				}
				env.unchanged(t)

				if err := ch.close(); err != nil {
					t.Fatalf("closing handle on %s: %v", p, err)
				}
				if out, err := runInstallScript(t, r, root); err != nil {
					t.Fatalf("install.ps1 after handle close failed: %v\n%s", err, out)
				}
				if data, readErr := os.ReadFile(p); readErr != nil || string(data) != tc.content {
					t.Errorf("ReadFile(%s) after handle close = (%q, %v), want (%q, nil)", p, string(data), readErr, tc.content)
				}
				if err := verifyInheritedFileSDDL(ownerAndDACL(t, p)); err != nil {
					t.Errorf("verifyInheritedFileSDDL(%s): %v", p, err)
				}
			})
		}
	})
}

// TestInstallScriptOpenWriteHandleCacheWithoutShareDelete checks that an open
// writable handle without FILE_SHARE_DELETE on an untrusted cache file blocks
// deletion without modifying its ACL, and that the file is deleted once closed.
func TestInstallScriptOpenWriteHandleCacheWithoutShareDelete(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BA", canonicalRootDACL)
		paths := makeEntries(t, root, []entryFixture{
			{path: `cache\`, owner: "BA"},
			{path: `cache\pkg.goo`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "cached"},
		})
		p := paths[1]
		before := ownerAndDACL(t, p)

		ch := openFileHandle(t, p, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
		env := guardMachineEnvironment(t)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
		if err == nil {
			t.Fatalf("Set-GooGetRootPermissions succeeded with open non-share-delete handle on %s\n%s", p, out)
		}
		checkNoLanguageError(t, out)
		if len(steps) != 0 {
			t.Errorf("Set-GooGetRootPermissions(%q) steps for %s = %v, want none", root, p, steps)
		}
		if after := ownerAndDACL(t, p); after != before {
			t.Errorf("untrusted ACL of %s was modified while handle was open:\nbefore: %s\nafter:  %s", p, before, after)
		}
		env.unchanged(t)

		if err := ch.close(); err != nil {
			t.Fatalf("closing handle on %s: %v", p, err)
		}
		if out, err := runInstallScript(t, r, root); err != nil {
			t.Fatalf("install.ps1 after handle close failed: %v\n%s", err, out)
		}
		if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("Lstat(%s) after handle close = %v, want not exist", p, statErr)
		}
	})
}

// repairArtifacts returns leftover .googet-tmp-* and .googet-repair-* entry
// names in dir.
func repairArtifacts(t *testing.T, dir string) (tmp, repair []string) {
	t.Helper()
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("os.ReadDir(%q) failed: %v", dir, err)
	}
	for _, de := range dirEntries {
		if strings.Contains(de.Name(), ".googet-tmp-") {
			tmp = append(tmp, de.Name())
		}
		if strings.Contains(de.Name(), ".googet-repair-") {
			repair = append(repair, de.Name())
		}
	}
	return tmp, repair
}

// TestInstallScriptOpenWriteHandleWithShareDelete verifies with real Win32
// handles that an open writable handle with FILE_SHARE_DELETE is severed from
// replaced files: writes through the handle never modify the promoted file,
// in-place icacls never runs on the original path, and the directory is clean
// either immediately (under NTFS POSIX delete semantics) or after the handle
// closes (under legacy DELETE_PENDING semantics).
func TestInstallScriptOpenWriteHandleWithShareDelete(t *testing.T) {
	requireElevated(t)
	cases := []struct {
		name    string
		parent  string
		rel     string
		content string
	}{
		{name: "googet.db", rel: `googet.db`, content: "trusted-initial"},
		{name: "repos_a.repo", parent: `repos\`, rel: `repos\a.repo`, content: "trusted-initial"},
	}
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := newRoot(t, "BA", canonicalRootDACL)
				var fixtures []entryFixture
				if tc.parent != "" {
					fixtures = append(fixtures, entryFixture{path: tc.parent, owner: "BA"})
				}
				fixtures = append(fixtures, entryFixture{
					path:    tc.rel,
					owner:   "BU",
					dacl:    "D:P(A;;FA;;;BU)(A;;FA;;;BA)",
					content: tc.content,
				})
				paths := makeEntries(t, root, fixtures)
				p := paths[len(paths)-1]

				ch := openFileHandle(t, p, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE)
				env := guardMachineEnvironment(t)

				out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
				checkNoLanguageError(t, out)
				checkOutputContains(t, p, out, "Replacing untrusted file "+p+" (")
				for _, s := range steps {
					if len(s.Args) > 0 && s.Args[0] == p {
						t.Errorf("Set-GooGetRootPermissions(%q) ran in-place icacls on %s: %v", root, p, s)
					}
				}
				dir := filepath.Dir(p)
				if err == nil {
					// On NTFS with POSIX delete semantics, the moved-aside old
					// file is unlinked immediately while the open handle stays
					// attached to the anonymous file.
					if tmpFiles, repairFiles := repairArtifacts(t, dir); len(tmpFiles) != 0 || len(repairFiles) != 0 {
						t.Errorf("Set-GooGetRootPermissions(%q) left repair artifacts in %s = (tmp=%q, repair=%q), want none", root, dir, tmpFiles, repairFiles)
					}
					env.installedFor(t, root)
				} else {
					t.Logf("Set-GooGetRootPermissions(%q) failed while handle open: %v\n%s", root, err, out)
					tmpFiles, repairFiles := repairArtifacts(t, dir)
					if len(tmpFiles) != 0 {
						t.Errorf("Set-GooGetRootPermissions(%q) left .googet-tmp-* files in %s = %q, want none", root, dir, tmpFiles)
					}
					if len(repairFiles) != 1 || !strings.HasPrefix(strings.ToLower(repairFiles[0]), strings.ToLower(filepath.Base(p)+".googet-repair-")) {
						t.Fatalf("Set-GooGetRootPermissions(%q) failed with repair artifacts %q (err: %v), want single DELETE_PENDING %s.googet-repair-* entry\n%s", root, repairFiles, err, filepath.Base(p), out)
					}
					movedPath := filepath.Join(dir, repairFiles[0])
					wantRefuse := "Refusing to use " + movedPath
					wantPerms := "Permissions on " + movedPath
					normalized := strings.Join(strings.Fields(out), " ")
					if !strings.Contains(normalized, wantRefuse) && !strings.Contains(normalized, wantPerms) {
						t.Errorf("Set-GooGetRootPermissions(%q) output =\n%s\nwant substring %q or %q", root, out, wantRefuse, wantPerms)
					}
					env.unchanged(t)
				}

				// Writes through the pre-existing handle must target the
				// moved-aside old file and never modify the replaced file at p.
				if _, seekErr := windows.SetFilePointer(ch.h, 0, nil, windows.FILE_BEGIN); seekErr != nil {
					t.Fatalf("SetFilePointer(%s): %v", p, seekErr)
				}
				var written uint32
				if writeErr := windows.WriteFile(ch.h, []byte("attacker-tampered"), &written, nil); writeErr != nil {
					t.Fatalf("WriteFile(%s) via pre-existing handle: %v", p, writeErr)
				}
				if data, readErr := os.ReadFile(p); readErr != nil || string(data) != tc.content {
					t.Errorf("ReadFile(%s) after write via old handle = (%q, %v), want (%q, nil)", p, string(data), readErr, tc.content)
				}
				if sddlErr := verifyInheritedFileSDDL(ownerAndDACL(t, p)); sddlErr != nil {
					t.Errorf("verifyInheritedFileSDDL(%s): %v", p, sddlErr)
				}

				if closeErr := ch.close(); closeErr != nil {
					t.Fatalf("closing handle on %s: %v", p, closeErr)
				}
				// Under both POSIX delete and legacy DELETE_PENDING semantics,
				// the moved-aside old file must already be gone once ch closes.
				if tmpFiles, repairFiles := repairArtifacts(t, dir); len(tmpFiles) != 0 || len(repairFiles) != 0 {
					t.Errorf("after closing handle on %s, repair artifacts in %s = (tmp=%q, repair=%q), want none", p, dir, tmpFiles, repairFiles)
				}
				if rerunOut, rerunErr := runInstallScript(t, r, root); rerunErr != nil {
					t.Fatalf("install.ps1 after handle close failed: %v\n%s", rerunErr, rerunOut)
				}
				if data, readErr := os.ReadFile(p); readErr != nil || string(data) != tc.content {
					t.Errorf("ReadFile(%s) after rerun = (%q, %v), want (%q, nil)", p, string(data), readErr, tc.content)
				}
				if sddlErr := verifyInheritedFileSDDL(ownerAndDACL(t, p)); sddlErr != nil {
					t.Errorf("verifyInheritedFileSDDL(%s) after rerun: %v", p, sddlErr)
				}
			})
		}
	})
}

// TestInstallScriptOpenWriteHandleCacheWithShareDelete checks that an untrusted
// cache file held open with FILE_SHARE_DELETE is removed without running
// icacls, either unlinking immediately (under NTFS POSIX delete semantics) or
// failing closed while DELETE_PENDING until the handle closes.
func TestInstallScriptOpenWriteHandleCacheWithShareDelete(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BA", canonicalRootDACL)
		paths := makeEntries(t, root, []entryFixture{
			{path: `cache\`, owner: "BA"},
			{path: `cache\pkg.goo`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "cached"},
		})
		p := paths[1]

		ch := openFileHandle(t, p, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE)
		env := guardMachineEnvironment(t)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
		checkNoLanguageError(t, out)
		checkOutputContains(t, p, out, "Removing untrusted cache file "+p+" (")
		if len(steps) != 0 {
			t.Errorf("Set-GooGetRootPermissions(%q) steps for %s = %v, want none", root, p, steps)
		}
		if err == nil {
			if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("Lstat(%s) after Set-GooGetRootPermissions(%q) succeeded = %v, want not exist", p, root, statErr)
			}
			env.installedFor(t, root)
		} else {
			t.Logf("Set-GooGetRootPermissions(%q) failed while handle open: %v\n%s", root, err, out)
			dirEntries, readErr := os.ReadDir(filepath.Dir(p))
			if readErr != nil {
				t.Fatalf("os.ReadDir(%q) failed: %v", filepath.Dir(p), readErr)
			}
			var entryNames []string
			for _, de := range dirEntries {
				entryNames = append(entryNames, de.Name())
			}
			if !slices.ContainsFunc(entryNames, func(name string) bool { return strings.EqualFold(name, filepath.Base(p)) }) {
				t.Fatalf("Set-GooGetRootPermissions(%q) failed with entries %q in %s (err: %v), want DELETE_PENDING entry %q\n%s", root, entryNames, filepath.Dir(p), err, filepath.Base(p), out)
			}
			wantRefuse := "Refusing to use " + p
			wantPerms := "Permissions on " + p
			normalized := strings.Join(strings.Fields(out), " ")
			if !strings.Contains(normalized, wantRefuse) && !strings.Contains(normalized, wantPerms) {
				t.Errorf("Set-GooGetRootPermissions(%q) output =\n%s\nwant substring %q or %q", root, out, wantRefuse, wantPerms)
			}
			env.unchanged(t)
		}

		// Writes through the pre-existing handle target the unlinked or
		// DELETE_PENDING file and must not recreate the deleted cache entry.
		if _, seekErr := windows.SetFilePointer(ch.h, 0, nil, windows.FILE_BEGIN); seekErr != nil {
			t.Fatalf("SetFilePointer(%s): %v", p, seekErr)
		}
		var written uint32
		if writeErr := windows.WriteFile(ch.h, []byte("attacker-tampered"), &written, nil); writeErr != nil {
			t.Fatalf("WriteFile(%s) via pre-existing handle: %v", p, writeErr)
		}
		if err == nil {
			if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("Lstat(%s) after write via unlinked handle = %v, want not exist", p, statErr)
			}
		}

		if closeErr := ch.close(); closeErr != nil {
			t.Fatalf("closing handle on %s: %v", p, closeErr)
		}
		// Under both POSIX delete and legacy DELETE_PENDING semantics, p must
		// already be gone once ch closes (before rerunning install.ps1).
		if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("Lstat(%s) after closing handle (before rerun) = %v, want not exist", p, statErr)
		}
		if rerunOut, rerunErr := runInstallScript(t, r, root); rerunErr != nil {
			t.Fatalf("install.ps1 after handle close failed: %v\n%s", rerunErr, rerunOut)
		}
		if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("Lstat(%s) after rerun = %v, want not exist", p, statErr)
		}
	})
}

// TestInstallScriptHiddenSystemReadOnlyEntries checks that Hidden, System and
// ReadOnly untrusted regular files are replaced cleanly in root and repos
// (preserving contents) and deleted cleanly in cache.
func TestInstallScriptHiddenSystemReadOnlyEntries(t *testing.T) {
	requireElevated(t)
	const hsr = windows.FILE_ATTRIBUTE_HIDDEN | windows.FILE_ATTRIBUTE_SYSTEM | windows.FILE_ATTRIBUTE_READONLY
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BA", canonicalRootDACL)
		paths := makeEntries(t, root, []entryFixture{
			{path: `hidden.db`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "root-hsr"},
			{path: `repos\`, owner: "BA"},
			{path: `repos\hidden.repo`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "repos-hsr"},
			{path: `cache\`, owner: "BA"},
			{path: `cache\hidden.goo`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "cache-hsr"},
		})
		for _, idx := range []int{0, 2, 4} {
			setFileAttrs(t, paths[idx], hsr)
		}

		out, err := runInstallScript(t, r, root)
		if err != nil {
			t.Fatalf("install.ps1 failed on Hidden/System/ReadOnly entries: %v\n%s", err, out)
		}
		checkNoLanguageError(t, out)
		for _, want := range []struct{ path, content string }{
			{path: paths[0], content: "root-hsr"},
			{path: paths[2], content: "repos-hsr"},
		} {
			if data, readErr := os.ReadFile(want.path); readErr != nil || string(data) != want.content {
				t.Errorf("ReadFile(%s) = (%q, %v), want (%q, nil)", want.path, string(data), readErr, want.content)
			}
			if err := verifyInheritedFileSDDL(ownerAndDACL(t, want.path)); err != nil {
				t.Errorf("verifyInheritedFileSDDL(%s): %v", want.path, err)
			}
		}
		if _, statErr := os.Lstat(paths[4]); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("Lstat(%s) = %v, want not exist", paths[4], statErr)
		}
	})
}

// TestInstallScriptCreatorOwnerReposRepairsUntrustedTmpInIsolation checks that
// a staging file created with an untrusted ACE right after Copy-Item (as when
// CREATOR OWNER expands under a non-BA token owner) is repaired in isolation
// before promotion.
func TestInstallScriptCreatorOwnerReposRepairsUntrustedTmpInIsolation(t *testing.T) {
	requireElevated(t)
	icaclsExe := filepath.Join(os.Getenv("SystemRoot"), "System32", "icacls.exe")
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BA", canonicalRootDACL)
		paths := makeEntries(t, root, []entryFixture{
			{path: `repos\`, owner: "BA", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICIIO;FA;;;CO)(A;OICI;0x1200a9;;;BU)"},
			{path: `repos\a.repo`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "repo-co"},
		})
		p := paths[1]

		body := fmt.Sprintf(
			". %s; "+
				"function Copy-Item { param($LiteralPath, $Destination, [switch]$Force, $ErrorAction) "+
				"Microsoft.PowerShell.Management\\Copy-Item -LiteralPath $LiteralPath -Destination $Destination -Force:$Force -ErrorAction $ErrorAction; "+
				"$global:LASTEXITCODE = 0; & %s $Destination /grant '*S-1-1-0:F' /L /Q | Out-Host; "+
				"if ($LASTEXITCODE -ne 0) { throw \"grant failed: $LASTEXITCODE\" }; "+
				"Write-Host 'COPY_HOOK_RAN' }; "+
				"Set-GooGetRootPermissions %s",
			psQuote(installScriptPath(t)), psQuote(icaclsExe), psQuote(root))
		out, err := r.run(t, nil, body)
		if err != nil {
			t.Fatalf("Set-GooGetRootPermissions failed when $tmp needed isolated repair: %v\n%s", err, out)
		}
		checkNoLanguageError(t, out)
		checkOutputContains(t, p, out, "COPY_HOOK_RAN")
		checkOutputContains(t, p, out, "Replacing untrusted file "+p+" (")
		if data, readErr := os.ReadFile(p); readErr != nil || string(data) != "repo-co" {
			t.Errorf("ReadFile(%s) = (%q, %v), want (%q, nil)", p, string(data), readErr, "repo-co")
		}
		after := ownerAndDACL(t, p)
		owner, flags, aces, err := parseOwnerAndDACL(after)
		if err != nil {
			t.Fatal(err)
		}
		if owner != "BA" || strings.Contains(flags, "P") {
			t.Errorf("%s = %s, want owner BA and unprotected DACL", p, after)
		}
		for _, ace := range aces {
			if _, trustee := aceTypeAndTrustee(ace); trustee == "WD" {
				t.Errorf("%s still grants Everyone access after isolated $tmp repair: %s", p, after)
			}
		}
		if out2, steps2, err2 := replayRootPermissions(t, r, root, replayOptions{}); err2 != nil {
			t.Errorf("second Set-GooGetRootPermissions(%q) rejected repaired %s (%s): %v\n%s", root, p, after, err2, out2)
		} else if len(steps2) != 0 {
			t.Errorf("second Set-GooGetRootPermissions(%q) ran %d icacls steps on repaired %s (%s), want none", root, len(steps2), p, after)
		}
	})
}

// TestInstallScriptUntrustedTmpFailsClosedBeforePromotion checks that if a
// staging file remains untrusted after isolated repair, install.ps1 fails
// closed without promoting it, removes the staging file, and restores the
// untouched moved-aside original in finally.
func TestInstallScriptUntrustedTmpFailsClosedBeforePromotion(t *testing.T) {
	requireElevated(t)
	icaclsExe := filepath.Join(os.Getenv("SystemRoot"), "System32", "icacls.exe")
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BA", canonicalRootDACL)
		reposDir := filepath.Join(root, "repos")
		paths := makeEntries(t, root, []entryFixture{
			{path: `repos\`, owner: "BA"},
			{path: `repos\a.repo`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "repo-untrusted-tmp"},
		})
		p := paths[1]
		before := ownerAndDACL(t, p)

		// Normalize $tmp's owner to Administrators and replace its DACL with
		// Administrators + Everyone full control while stubbing
		// Invoke-GooGetIcacls as a no-op so the WD DACL failure path is
		// exercised deterministically on all Windows token configurations.
		body := fmt.Sprintf(
			". %s; "+
				"function Copy-Item { param($LiteralPath, $Destination, [switch]$Force, $ErrorAction) "+
				"Microsoft.PowerShell.Management\\Copy-Item -LiteralPath $LiteralPath -Destination $Destination -Force:$Force -ErrorAction $ErrorAction; "+
				"$global:LASTEXITCODE = 0; & %s $Destination /setowner '*S-1-5-32-544' /L /Q | Out-Host; "+
				"if ($LASTEXITCODE -ne 0) { throw \"setowner failed: $LASTEXITCODE\" }; "+
				"$global:LASTEXITCODE = 0; & %s $Destination /inheritance:r /grant:r '*S-1-5-32-544:F' '*S-1-1-0:F' /L /Q | Out-Host; "+
				"if ($LASTEXITCODE -ne 0) { throw \"grant failed: $LASTEXITCODE\" } }; "+
				"function Invoke-GooGetIcacls { param([string]$path, [string[]]$arguments, [string]$target = $path) }; "+
				"try { Set-GooGetRootPermissions %s } catch { Write-Host $_.Exception.Message; $global:LASTEXITCODE = 1 }",
			psQuote(installScriptPath(t)), psQuote(icaclsExe), psQuote(icaclsExe), psQuote(root))
		out, err := r.run(t, nil, body)
		if err == nil {
			t.Fatalf("Set-GooGetRootPermissions succeeded with untrusted $tmp, want failure\n%s", out)
		}
		checkOutputContains(t, p, out, "were not applied (entry for WD allows more than reading")
		checkNoLanguageError(t, out)
		if data, readErr := os.ReadFile(p); readErr != nil || string(data) != "repo-untrusted-tmp" {
			t.Errorf("ReadFile(%s) = (%q, %v), want original restored (%q, nil)", p, string(data), readErr, "repo-untrusted-tmp")
		}
		if after := ownerAndDACL(t, p); after != before {
			t.Errorf("ACL of restored %s changed ($tmp must not be promoted):\nbefore: %s\nafter:  %s", p, before, after)
		}
		if tmpFiles, repairFiles := repairArtifacts(t, reposDir); len(tmpFiles) != 0 || len(repairFiles) != 0 {
			t.Errorf("leftover repair artifacts in %s = (tmp=%q, repair=%q), want none", reposDir, tmpFiles, repairFiles)
		}
	})
}

// TestInstallScriptRootSelfUpgradeBackupRepairedInPlace checks that an active
// self-upgrade backup executable in root (googet.exe.googet-bak<digits>) is
// repaired in place even when held open without FILE_SHARE_DELETE.
func TestInstallScriptRootSelfUpgradeBackupRepairedInPlace(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BA", canonicalRootDACL)
		paths := makeEntries(t, root, []entryFixture{
			{path: `googet.exe.googet-bak12345`, owner: "BU", dacl: "D:P(A;;0x1301bf;;;BU)(A;;FA;;;BA)", content: "backup-exe"},
		})
		p := paths[0]
		before := ownerAndDACL(t, p)
		// Hold open without FILE_SHARE_DELETE, matching a mapped running
		// executable image during self-upgrade.
		_ = openFileHandle(t, p, windows.GENERIC_READ, windows.FILE_SHARE_READ)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: []string{p}})
		if err != nil {
			t.Fatalf("Set-GooGetRootPermissions failed on open root backup %s: %v\n%s", p, err, out)
		}
		checkNoLanguageError(t, out)
		checkIcaclsArguments(t, root, steps)
		if len(steps) != 2 || steps[0].Args[0] != p || steps[0].Args[1] != "/setowner" || steps[1].Args[0] != p || steps[1].Args[1] != "/reset" {
			t.Errorf("Set-GooGetRootPermissions(%q) steps for %s = %v, want /setowner then /reset in place", root, p, steps)
		}
		if data, readErr := os.ReadFile(p); readErr != nil || string(data) != "backup-exe" {
			t.Errorf("ReadFile(%s) = (%q, %v), want (%q, nil)", p, string(data), readErr, "backup-exe")
		}
		if err := verifyInheritedFileSDDL(ownerAndDACL(t, p)); err != nil {
			t.Errorf("verifyInheritedFileSDDL(%s): %v", p, err)
		}
		checkNarrowingOnly(t, p, before, slices.Concat(inheritedRootACEs("ID"), inheritedRootACEs("OICIID")), steps)
	})
}

// TestInstallScriptReposBakFileReplacedAndBlockedWhenLocked checks that a
// .googet-bak<digits> file outside the root (under repos\) still uses
// replace-by-copy and fails closed when held open without FILE_SHARE_DELETE.
func TestInstallScriptReposBakFileReplacedAndBlockedWhenLocked(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BA", canonicalRootDACL)
		paths := makeEntries(t, root, []entryFixture{
			{path: `repos\`, owner: "BA"},
			{path: `repos\foo.googet-bak12345`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "not-root-bak"},
		})
		p := paths[1]
		before := ownerAndDACL(t, p)
		_ = openFileHandle(t, p, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
		env := guardMachineEnvironment(t)

		out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
		if err == nil {
			t.Fatalf("Set-GooGetRootPermissions succeeded on locked %s, want failure\n%s", p, out)
		}
		checkNoLanguageError(t, out)
		if len(steps) != 0 {
			t.Errorf("Set-GooGetRootPermissions(%q) steps for %s = %v, want none", root, p, steps)
		}
		if after := ownerAndDACL(t, p); after != before {
			t.Errorf("untrusted ACL of %s changed:\nbefore: %s\nafter:  %s", p, before, after)
		}
		env.unchanged(t)
	})
}

// TestInstallScriptStaleRepairArtifactsCleanedUp checks that leftover staging
// files (*.googet-tmp-*) and moved-aside files (*.googet-repair-*) whose
// contents match a live regular base file are deleted cleanly without altering
// the live file.
func TestInstallScriptStaleRepairArtifactsCleanedUp(t *testing.T) {
	requireElevated(t)
	const hsr = windows.FILE_ATTRIBUTE_HIDDEN | windows.FILE_ATTRIBUTE_SYSTEM | windows.FILE_ATTRIBUTE_READONLY
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := newRoot(t, "BA", canonicalRootDACL)
		paths := makeEntries(t, root, []entryFixture{
			{path: `repos\`, owner: "BA"},
			{path: `repos\a.repo`, owner: "BA", content: "live-repo"},
			{path: `repos\a.repo.googet-tmp-111`, owner: "BA", content: "partial"},
			{path: `repos\a.repo.googet-repair-222`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "live-repo"},
			{path: `repos\b.repo`, owner: "BA", content: "protected-repo"},
			{path: `repos\b.repo.googet-repair-333`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", attrs: hsr, content: "protected-repo"},
			{path: `repos\c.repo`, owner: "BA", content: ""},
			{path: `repos\c.repo.googet-repair-444`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: ""},
			{path: `repos\my repo [1].repo`, owner: "BA", content: "space-bracket"},
			{path: `repos\my repo [1].repo.googet-repair-555`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "space-bracket"},
			{path: `repos\e,;=1[2].repo`, owner: "BA", content: "unquoted-punct"},
			{path: `repos\e,;=1[2].repo.googet-repair-666`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "unquoted-punct"},
			{path: "repos\\caf\u00e9.repo", owner: "BA", content: "non-ascii"},
			{path: "repos\\caf\u00e9.repo.googet-repair-777", owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "non-ascii"},
		})

		out, err := runInstallScript(t, r, root)
		if err != nil {
			t.Fatalf("install.ps1 failed cleaning stale repair artifacts: %v\n%s", err, out)
		}
		checkNoLanguageError(t, out)
		for _, want := range []struct {
			path string
			data string
		}{
			{paths[1], "live-repo"},
			{paths[4], "protected-repo"},
			{paths[6], ""},
			{paths[8], "space-bracket"},
			{paths[10], "unquoted-punct"},
			{paths[12], "non-ascii"},
		} {
			if data, readErr := os.ReadFile(want.path); readErr != nil || string(data) != want.data {
				t.Errorf("ReadFile(%s) = (%q, %v), want (%q, nil)", want.path, string(data), readErr, want.data)
			}
		}
		for _, stale := range []string{paths[2], paths[3], paths[5], paths[7], paths[9], paths[11], paths[13]} {
			if _, statErr := os.Lstat(stale); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("Lstat(%s) = %v, want not exist", stale, statErr)
			}
		}
	})
}

// TestInstallScriptOrphanedRepairArtifactsRefused checks that orphaned,
// differing-content, and unreadable same-length *.googet-repair-* files fail
// closed without running icacls or deleting the file.
func TestInstallScriptOrphanedRepairArtifactsRefused(t *testing.T) {
	requireElevated(t)
	cases := []struct {
		name     string
		fixtures []entryFixture
		denyRead bool
		wantData string
		wantMsg  func(orphan, live string) string
	}{
		{
			name: "MissingBase",
			fixtures: []entryFixture{
				{path: `repos\`, owner: "BA"},
				{path: `repos\a.repo.googet-repair-333`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "orphan"},
			},
			wantData: "orphan",
			wantMsg:  func(_, live string) string { return "exists without " + live },
		},
		{
			name: "DirectoryBase",
			fixtures: []entryFixture{
				{path: `repos\`, owner: "BA"},
				{path: `repos\a.repo\`, owner: "BA"},
				{path: `repos\a.repo.googet-repair-444`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "orphan-dir"},
			},
			wantData: "orphan-dir",
			wantMsg:  func(_, live string) string { return "exists without " + live },
		},
		{
			name: "SameLengthDifferentContent",
			fixtures: []entryFixture{
				{path: `repos\`, owner: "BA"},
				{path: `repos\a.repo`, owner: "BA", content: "live-123"},
				{path: `repos\a.repo.googet-repair-555`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "old!-123"},
			},
			wantData: "old!-123",
			wantMsg:  func(_, live string) string { return "contents differ from " + live },
		},
		{
			name: "UnreadableSameLength",
			fixtures: []entryFixture{
				{path: `repos\`, owner: "BA"},
				{path: `repos\a.repo`, owner: "BA", content: "live-123"},
				{path: `repos\a.repo.googet-repair-666`, owner: "BU", dacl: "D:P(A;;FA;;;BU)(A;;FA;;;BA)", content: "live-123"},
			},
			denyRead: true,
			wantData: "live-123",
			wantMsg: func(orphan, live string) string {
				return "Could not compare " + orphan + " and " + live + ": fc.exe exited with code 2."
			},
		},
	}
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := newRoot(t, "BA", canonicalRootDACL)
				if tc.denyRead {
					resetDirEntriesOnCleanup(t, filepath.Join(root, "repos"))
				}
				paths := makeEntries(t, root, tc.fixtures)
				orphan := paths[len(paths)-1]
				if tc.denyRead {
					setSecurity(t, orphan, "BU", "D:P(D;;0x1;;;BA)(A;;FA;;;BU)(A;;FA;;;BA)")
				}
				env := guardMachineEnvironment(t)

				out, steps, err := replayRootPermissions(t, r, root, replayOptions{setEnvironment: env.mayUpdate})
				if err == nil {
					t.Fatalf("Set-GooGetRootPermissions succeeded with orphaned %s, want failure\n%s", orphan, out)
				}
				live := filepath.Join(root, "repos", "a.repo")
				checkOutputContains(t, orphan, out, tc.wantMsg(orphan, live))
				checkNoLanguageError(t, out)
				if len(steps) != 0 {
					t.Errorf("Set-GooGetRootPermissions(%q) steps for %s = %v, want none", root, orphan, steps)
				}
				if tc.denyRead {
					setSecurity(t, orphan, "BA", "D:P(A;;FA;;;BA)")
				}
				if data, readErr := os.ReadFile(orphan); readErr != nil || string(data) != tc.wantData {
					t.Errorf("ReadFile(%s) = (%q, %v), want (%q, nil)", orphan, string(data), readErr, tc.wantData)
				}
				env.unchanged(t)
			})
		}
	})
}
