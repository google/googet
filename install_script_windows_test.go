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
	"github.com/google/googet/v2/goolib"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// smokeKinds add a FullLanguage subset, with both ways of starting a script,
// to constrainedKinds.
var smokeKinds = []runnerKind{constrainedCommand, fullCommand, {mode: fullLanguage, file: true}}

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

// aceTypeAndTrustee returns the type and trustee fields of an access control
// entry in SDDL form.
func aceTypeAndTrustee(ace string) (string, string) {
	fields := strings.Split(strings.Trim(ace, "()"), ";")
	if len(fields) < 6 {
		return "", ""
	}
	return fields[0], fields[5]
}

func checkCanonicalRoot(t *testing.T, root string) {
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
	want := slices.Sorted(slices.Values(canonicalRootACEs))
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
	// swapBeforeRestore, if not empty, is the path that a user who is not an
	// administrator tries to move the root to right before icacls /restore
	// writes it, and swapTarget is the target of the junction that then
	// replaces the root. The attempt is recorded as a Swap step whose exit
	// code is 0 if it succeeded and 1 if access was denied.
	swapBeforeRestore, swapTarget string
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
	statements := []string{
		". " + psQuote(installScriptPath(t)),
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
	if o.afterFirstRead != "" {
		statements = append(statements,
			"$global:afterFirstReadDone = $false",
			"function Get-Acl { param($LiteralPath) Microsoft.PowerShell.Security\\Get-Acl -LiteralPath $LiteralPath; "+
				"if (-not $global:afterFirstReadDone) { $global:afterFirstReadDone = $true; "+o.afterFirstRead+" } }")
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
// canonical entries or add the deny entry, naming trustees by SID, sets the
// owner and entries of an ACL directory, or restores a file in an ACL
// directory to the parent of root.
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
		case s.Args[0] != root:
			t.Errorf("step %d: icacls %q, want %s first", i+1, s.Args, root)
		case slices.Equal(args, []string{"/deny", rootDenyArgument}):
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
// repairSequence, and that root, which must be in the snapshot, has the
// canonical owner and DACL after icacls /restore.
func checkRepairSequence(t *testing.T, root string, steps []permissionStep) {
	t.Helper()
	var got []string
	restore := -1
	for i, s := range steps {
		target, option := "", ""
		if len(s.Args) != 0 {
			target = s.Args[0]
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
	if owner != "BA" || !strings.Contains(flags, "P") || !slices.Equal(aces, slices.Sorted(slices.Values(canonicalRootACEs))) {
		t.Errorf("after icacls /restore, %s is %s, want owner BA and the protected canonical DACL", root, written)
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
// BA. An allow entry for a trustee other than BA and SY must be in before or
// canonical. A deny entry in before may only be removed once every such
// allow entry is in canonical.
func checkNarrowingOnly(t *testing.T, path, before string, canonical []string, steps []permissionStep) {
	t.Helper()
	ownerBefore, _, acesBefore, err := parseOwnerAndDACL(before)
	if err != nil {
		t.Fatal(err)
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
			if !slices.Contains(acesBefore, ace) {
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
		}{
			{name: "UsersOwnerInheritedDACL", owner: "BU"},
			{name: "ExplicitUsersWriteEntry", owner: "BU", dacl: "D:(A;OICI;0x1301bf;;;BU)"},
			{name: "ProtectedUsersFullControl", owner: "BU", dacl: "D:P(A;OICI;FA;;;BU)(A;OICI;FA;;;BA)(A;OICI;FA;;;WD)"},
			{name: "OwnerRightsAndCreatorOwner", owner: "BU", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)(A;OICIIO;FA;;;CO)"},
			{name: "NullDACL", owner: "BU", dacl: "D:NO_ACCESS_CONTROL"},
			{name: "AdministratorsReadOnly", owner: "BU", dacl: "D:P(A;;0x1200a9;;;BA)(A;;0x1200a9;;;SY)(A;;FA;;;BU)"},
			{name: "SystemOwnerCanonicalDACL", owner: "SY", dacl: canonicalRootDACL},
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
				checkCanonicalRoot(t, root)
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
			{`\\server\share\...`, "invalid segments"},
			{`\\server\share`, "volume root"},
			{`\\server\share\`, "volume root"},
			{`\\localhost\C$`, "volume root"},
			{`//server/share`, "volume root"},
			{`\\?\UNC\server\share\GooGet`, "must be an absolute path"},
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

func TestInstallScriptLeavesJunctionTargetUnderRootUnchanged(t *testing.T) {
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

		if out, err := runInstallScript(t, r, root); err != nil {
			t.Fatalf("install.ps1 failed: %v\n%s", err, out)
		}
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

func TestInstallScriptWindowsPowerShellFromPwsh(t *testing.T) {
	requireElevated(t)
	hosts := powerShellHosts()
	windowsPowerShell, pwsh := hosts[0], hosts[1]
	requireHost(t, windowsPowerShell)
	requireHost(t, pwsh)
	for _, k := range []runnerKind{constrainedCommand, fullCommand} {
		t.Run(k.String(), func(t *testing.T) {
			r := scriptRunner{host: windowsPowerShell, runnerKind: k}
			if r.mode == constrainedLanguage {
				requireConstrainedLanguage(t, r)
			}
			root := newRoot(t, "BU", "")
			// Windows PowerShell inherits PSModulePath from pwsh, as it does
			// when googet.exe is started from pwsh. Clearing or setting it
			// here would hide the failure this test is for.
			words := []string{"&", psQuote(windowsPowerShell.exe)}
			for _, a := range r.commandArgs(psInvocation(installScriptPath(t), []string{"-GooGetRoot", root, "-SkipEnvironment"})) {
				words = append(words, psQuote(a))
			}
			command := "Write-Output ('PSModulePath: ' + $env:PSModulePath); " + strings.Join(words, " ") + "; exit $LASTEXITCODE"
			rawOut, err := exec.Command(pwsh.exe, "-NoProfile", "-NonInteractive", "-Command", command).CombinedOutput()
			t.Logf("pwsh: %v\n%s", err, rawOut)
			if _, mode := splitLanguageMode(string(rawOut)); mode != r.mode {
				t.Fatalf("language mode of Windows PowerShell after install.ps1 = %q, want %q", mode, r.mode)
			}
			if err != nil {
				t.Fatalf("install.ps1 started from pwsh failed: %v", err)
			}
			checkCanonicalRoot(t, root)
		})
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
		{name: "SystemOwner", owner: "SY", dacl: canonicalRootDACL, want: "owner is SY"},
		{name: "NotProtected", owner: "BA", dacl: "D:(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1200a9;;;BU)", want: "not protected"},
		// Get-Acl omits a NULL DACL from its SDDL form.
		{name: "NullDACL", owner: "BA", dacl: "D:NO_ACCESS_CONTROL", want: "DACL is missing"},
		{name: "ExtraReadEntry", owner: "BA", dacl: canonicalRootDACL + "(A;OICI;0x1200a9;;;WD)", want: "DACL has 4 entries"},
		{name: "UsersModify", owner: "BA", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1301bf;;;BU)", want: "unexpected entry for BU: (A;OICI;0x1301bf;;;BU)"},
		{name: "UsersNotObjectInherit", owner: "BA", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;CI;0x1200a9;;;BU)", want: "unexpected entry for BU: (A;CI;0x1200a9;;;BU)"},
		{name: "UsersInheritOnly", owner: "BA", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICIIO;0x1200a9;;;BU)", want: "unexpected entry for BU: (A;OICIIO;0x1200a9;;;BU)"},
		{name: "UsersDeny", owner: "BA", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(D;OICI;0x1200a9;;;BU)", want: "unexpected entry for BU: (D;OICI;0x1200a9;;;BU)"},
		{name: "EveryoneInsteadOfUsers", owner: "BA", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1200a9;;;WD)", want: "unexpected entry for WD: (A;OICI;0x1200a9;;;WD)"},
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
			exprs[i] = "Get-GooGetRootAclProblem " + psQuote(dirs[i])
		}
		got := evalEach(t, r, exprs)
		for i, tc := range cases {
			if tc.want == "" && got[i] != "" || !strings.Contains(got[i], tc.want) {
				t.Errorf("Get-GooGetRootAclProblem(%s) = %q, want %q (descriptor %s)", tc.name, got[i], tc.want, ownerAndDACL(t, dirs[i]))
			}
		}
	})
}

func TestInstallScriptSteadyStateMakesNoChanges(t *testing.T) {
	requireElevated(t)
	forEachRunner(t, constrainedKinds, func(t *testing.T, r scriptRunner) {
		root := filepath.Join(t.TempDir(), "GooGet")
		repos := filepath.Join(root, "repos")
		if err := os.MkdirAll(repos, 0755); err != nil {
			t.Fatal(err)
		}
		googetExe := filepath.Join(root, "googet.exe")
		reposFile := filepath.Join(repos, "repo.repo")
		for _, f := range []string{googetExe, reposFile} {
			if err := os.WriteFile(f, nil, 0644); err != nil {
				t.Fatal(err)
			}
		}
		resetSecurityOnCleanup(t, root)
		setSecurity(t, root, "BA", canonicalRootDACL)
		checkCanonicalRoot(t, root)
		paths := []string{root, repos, googetExe, reposFile}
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
	}{
		{name: "UntrustedUsersOwner", owner: "BU", dacl: "D:P(A;OICI;FA;;;BU)(A;OICI;FA;;;BA)"},
		{name: "ExplicitUsersModify", owner: "BA", dacl: "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x1301bf;;;BU)"},
		{name: "LeftoverCanonicalTrusteeEntries", owner: "BA", dacl: canonicalRootDACL + "(A;CI;0x1301bf;;;BU)(A;OICIIO;FA;;;BU)(A;CI;FA;;;SY)"},
		// Get-Acl merges the extra entry into the canonical SY entry, so
		// only the raw descriptor shows it.
		{name: "SubsumedCanonicalTrusteeEntry", owner: "BU", dacl: canonicalRootDACL + "(A;CI;FA;;;SY)"},
		{name: "ExtraTrustees", owner: "BA", dacl: canonicalRootDACL + "(A;OICI;0x1200a9;;;WD)(A;OICI;0x1301bf;;;AU)(A;OICI;FA;;;NS)"},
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
				checkRepairSequence(t, root, steps)
				checkIcaclsArguments(t, root, steps)
				checkRootLockedAfterDeny(t, root, steps)
				checkNarrowingOnly(t, root, before[root], canonicalRootACEs, steps)
				checkNarrowingOnly(t, repos, before[repos], inheritedRootACEs("OICIID"), steps)
				checkNarrowingOnly(t, googetExe, before[googetExe], inheritedRootACEs("ID"), steps)
				checkCanonicalRoot(t, root)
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
		}{
			// The Everyone deny entry must stay while the Everyone allow
			// entry does.
			{name: "Root", fail: "/inheritance:r", wantStep: regexp.QuoteMeta(grants)},
			{name: "RootDeny", fail: "/deny", wantStep: regexp.QuoteMeta("/deny " + rootDenyArgument)},
			{name: "ACLDirectoryLock", fail: aclDirectoryPrefix + "[0-9]+ /inheritance:r", wantStep: regexp.QuoteMeta(strings.Join(aclDirectoryLockArgs, " ")), wantACLDirectory: true, targetsACLDirectory: true},
			{name: "Restore", fail: "/restore", wantStep: `/restore .*\\acl\.txt`, wantACLDirectory: true},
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
		root := newRoot(t, "BU", canonicalRootDACL)
		env := guardMachineEnvironment(t)

		// An entry added after every icacls.exe call makes the final check
		// fail.
		out, steps, err := replayRootPermissions(t, r, root, replayOptions{snapshot: []string{root}, addACE: "(A;;FA;;;WD)", recordAsserts: true, setEnvironment: env.mayUpdate})

		if err == nil {
			t.Errorf("Set-GooGetRootPermissions succeeded although the final check fails\n%s", out)
		} else {
			checkOutputContains(t, root, out, "were not applied (DACL has 4 entries)")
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
			{name: "FileChangedAfterRead", owner: "BU", dacl: canonicalRootDACL, o: replayOptions{afterACLFileRead: "Microsoft.PowerShell.Management\\Set-Content -LiteralPath $LiteralPath -Value @('" + tampered + "') -Encoding Unicode"}, wantErr: "were not applied (DACL has 4 entries)", wantACEs: append(slices.Clone(canonicalRootACEs), "(A;OICI;FA;;;WD)")},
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
	} {
		t.Run(strings.TrimPrefix(args[0], "/"), func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "target")
			if err := os.Mkdir(target, 0755); err != nil {
				t.Fatal(err)
			}
			resetSecurityOnCleanup(t, target)
			setSecurity(t, target, "BU", "D:P(D;OICI;0x2;;;BU)(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;FA;;;WD)(A;OICI;FA;;;BU)")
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
