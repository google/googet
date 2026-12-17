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
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/googet/v3/system"
	"github.com/google/googet/v3/testutil"
)

// childEnvPrefix starts the name of every environment variable below.
const childEnvPrefix = "GOOGET_TEST_"

// Environment variables that configure a child process of the tests. Every
// name starts with childEnvPrefix, so that childEnv can drop inherited ones.
const (
	// runChildEnv, when set to "1", makes the test binary run googet's run()
	// with its arguments instead of the tests. run() registers flags on
	// flag.CommandLine and commands on subcommands.DefaultCommander, so each
	// run needs a fresh process.
	runChildEnv = childEnvPrefix + "RUN_CHILD"
	// childAdminEnv, when set to "1", makes the child's admin check pass.
	// Otherwise the child behaves as an unelevated process.
	childAdminEnv = childEnvPrefix + "CHILD_ADMIN"
	// childTraceEnv is a file path where the child appends one line per step
	// of run() that it calls.
	childTraceEnv = childEnvPrefix + "CHILD_TRACE"
	// childPrepareModeEnv overrides prepareRoot in the child process:
	// "fail" returns an error, "repaired" creates the root and returns a
	// repair report with a warning, "repair_conf" replaces an unreadable
	// googet.conf entry with a valid file, and "created" creates the root and
	// returns Created with a warning.
	childPrepareModeEnv = childEnvPrefix + "CHILD_PREPARE_MODE"
	// childOwnerModeEnv overrides setDefaultOwner in the child process:
	// "fail" returns an error, "warn" returns a warning, and "real" calls
	// system.SetDefaultOwnerAdministrators. Otherwise it succeeds without
	// changing the process token.
	childOwnerModeEnv = childEnvPrefix + "CHILD_OWNER_MODE"
	// childCheckModeEnv overrides checkEntries in the child process: "ok"
	// reports no problems, "lock-fail" reports a quarantined googet.conf on
	// the pre-lock check, "lock-err" returns an error on the pre-lock check,
	// "post-fail" reports an untrusted googet.db on the post-lock check, and
	// "post-err" returns an error on the post-lock check.
	childCheckModeEnv = childEnvPrefix + "CHILD_CHECK_MODE"
	// childRecordLockAgeEnv, when set to "1", makes obtainLock print the
	// maxAge argument prefixed by lockAgePrefix.
	childRecordLockAgeEnv = childEnvPrefix + "CHILD_RECORD_LOCK_AGE"
	lockAgePrefix         = "googet-test-lock-age: "
	// confineEnv, when set, makes the child deny itself every filesystem
	// write outside the directories listed below before it runs googet,
	// where the OS supports that. reexecGuardEnv marks the child after it has
	// confined itself and re-executed.
	confineEnv     = childEnvPrefix + "CONFINE_WRITES"
	reexecGuardEnv = childEnvPrefix + "CONFINE_REEXECED"
	// scratchEnv names the scratch tree that holds an unelevated child's
	// temporary, home and working directories, and rootEnv names the googet
	// root it was given with -root. Writes under both stay allowed (under the
	// root's nearest existing ancestor while the root doesn't exist), and so
	// do writes in the trace file's directory, so that the snapshots of the
	// scratch tree and the root show them, even when googet ignores the error
	// that a denied write would return.
	scratchEnv = childEnvPrefix + "SCRATCH"
	rootEnv    = childEnvPrefix + "ROOT"
	// writeProbeEnv, when set, makes the child write an empty file at the
	// path it holds instead of running googet. The child exits 0 if the write
	// works, probeDeniedCode if it fails with a permission error and 1 if it
	// fails otherwise. TestWriteConfinement uses it.
	writeProbeEnv = childEnvPrefix + "WRITE_PROBE"
)

// Exit codes and messages that a child uses to report its result.
const (
	probeDeniedCode = 3
	// confineFailCode and confineFailPrefix mark a child that couldn't
	// confine its writes.
	confineFailCode   = 125
	confineFailPrefix = "confining writes: "
)

// confineFailed reports whether a child exited because it couldn't confine
// its writes.
func confineFailed(code int, stderr string) bool {
	return code == confineFailCode && strings.Contains(stderr, confineFailPrefix)
}

// TestMain serves all tests in package main. When runChildEnv or
// writeProbeEnv is set, the test binary acts as a child process for
// newChild or TestWriteConfinement instead of running the tests.
func TestMain(m *testing.M) {
	child, probe := os.Getenv(runChildEnv) == "1", os.Getenv(writeProbeEnv)
	if !child && probe == "" {
		os.Exit(m.Run())
	}
	if os.Getenv(confineEnv) != "" && os.Getenv(reexecGuardEnv) == "" {
		var allow []string
		if p := os.Getenv(childTraceEnv); p != "" {
			allow = append(allow, filepath.Dir(p))
		}
		if d := os.Getenv(scratchEnv); d != "" {
			allow = append(allow, d)
		}
		if d := os.Getenv(rootEnv); d != "" {
			// The root may not exist yet. Allow its nearest existing
			// ancestor, normally a test's own temporary directory, so that
			// creating the root shows up too.
			for !isDir(d) && filepath.Dir(d) != d {
				d = filepath.Dir(d)
			}
			// Never allow a whole volume.
			if filepath.Dir(d) != d {
				allow = append(allow, d)
			}
		}
		// A binary built with coverage writes its counters to GOCOVERDIR
		// when it exits.
		if d := os.Getenv("GOCOVERDIR"); d != "" {
			allow = append(allow, d)
		}
		err := confineWritesAndExec(allow, append(os.Environ(), reexecGuardEnv+"=1"))
		fmt.Fprintf(os.Stderr, "%s%v\n", confineFailPrefix, err)
		os.Exit(confineFailCode)
	}
	if probe != "" {
		err := os.WriteFile(probe, nil, 0644)
		switch {
		case err == nil:
			os.Exit(0)
		case errors.Is(err, fs.ErrPermission):
			fmt.Fprintf(os.Stderr, "write probe: %v\n", err)
			os.Exit(probeDeniedCode)
		default:
			fmt.Fprintf(os.Stderr, "write probe: %v\n", err)
			os.Exit(1)
		}
	}
	os.Exit(runChild())
}

func appendTrace(line string) {
	p := os.Getenv(childTraceEnv)
	if p == "" {
		return
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

// rulePhase identifies which checkEntries phase rules belongs to.
func rulePhase(rules []system.EntryRule) string {
	if len(rules) == 0 {
		return "empty"
	}
	phase := rules[0].Phase
	for _, r := range rules[1:] {
		if r.Phase != phase {
			return "mixed"
		}
	}
	switch phase {
	case system.EntryPreLock:
		return "pre-lock"
	case system.EntryPostLock:
		return "post-lock"
	default:
		return "unknown"
	}
}

// runChild runs run() in a child process started by runGooget. isAdmin fails
// unless the parent allowed admin rights. obtainLock fails if the googet root
// doesn't exist yet, because the root must be created, with its own mode,
// before the lock file.
func runChild() int {
	if os.Getenv(childAdminEnv) == "1" {
		isAdmin = func() error {
			appendTrace("isAdmin")
			return nil
		}
	} else {
		isAdmin = func() error {
			appendTrace("isAdmin")
			return errors.New("test process is not elevated")
		}
	}
	origSetDefaultOwner := setDefaultOwner
	setDefaultOwner = func() (string, error) {
		appendTrace("setDefaultOwner")
		switch os.Getenv(childOwnerModeEnv) {
		case "fail":
			return "", errors.New("injected default owner failure")
		case "warn":
			return "injected default owner warning", nil
		case "real":
			return origSetDefaultOwner()
		}
		return "", nil
	}
	prepareRoot = func(root string, subdirs []string) (system.RootReport, error) {
		appendTrace("prepareRoot:" + strings.Join(subdirs, ","))
		switch os.Getenv(childPrepareModeEnv) {
		case "fail":
			return system.RootReport{}, errors.New("injected prepareRoot failure")
		case "repaired":
			if err := os.MkdirAll(root, 0774); err != nil {
				return system.RootReport{}, err
			}
			return system.RootReport{
				DACLReplaced: true,
				Warnings:     []string{"parent directory warning"},
			}, nil
		case "repair_conf":
			if err := os.MkdirAll(root, 0774); err != nil {
				return system.RootReport{}, err
			}
			confPath := filepath.Join(root, "googet.conf")
			if err := os.Remove(confPath); err != nil && !os.IsNotExist(err) {
				return system.RootReport{}, err
			}
			if err := os.WriteFile(confPath, []byte("progress: false\n"), 0644); err != nil {
				return system.RootReport{}, err
			}
			return system.RootReport{DACLReplaced: true}, nil
		case "created":
			if err := os.MkdirAll(root, 0774); err != nil {
				return system.RootReport{}, err
			}
			return system.RootReport{Created: true, Warnings: []string{"parent directory warning"}}, nil
		default:
			return system.PrepareRoot(root, subdirs)
		}
	}
	origCheckEntries := checkEntries
	checkEntries = func(root string, rules []system.EntryRule) (system.EntryReport, error) {
		phase := rulePhase(rules)
		appendTrace("checkEntries:" + phase)
		switch os.Getenv(childCheckModeEnv) {
		case "ok":
			return system.EntryReport{}, nil
		case "lock-fail":
			if phase == "pre-lock" {
				conf := filepath.Join(root, "googet.conf")
				return system.EntryReport{
					Quarantined: map[string]string{conf: conf + ".untrusted-1"},
					Failures:    []string{conf + " was renamed to " + conf + ".untrusted-1"},
				}, nil
			}
		case "lock-err":
			if phase == "pre-lock" {
				return system.EntryReport{}, errors.New("injected pre-lock checkEntries error")
			}
		case "post-fail":
			if phase == "post-lock" {
				db := filepath.Join(root, "googet.db")
				return system.EntryReport{
					Failures: []string{db + " has an untrusted owner"},
				}, nil
			}
			return system.EntryReport{}, nil
		case "post-err":
			if phase == "post-lock" {
				return system.EntryReport{}, errors.New("injected post-lock checkEntries error")
			}
		}
		return origCheckEntries(root, rules)
	}
	origLoadConf := loadConf
	loadConf = func() error {
		appendTrace("loadConf")
		return origLoadConf()
	}
	obtainLock = func(lockFile string, maxAge time.Duration) (func(), error) {
		appendTrace("obtainLock")
		if os.Getenv(childRecordLockAgeEnv) == "1" {
			fmt.Println(lockAgePrefix + maxAge.String())
		}
		root := filepath.Dir(lockFile)
		if !isDir(root) {
			return nil, fmt.Errorf("googet root %q doesn't exist when taking the lock", root)
		}
		return system.ObtainLock(lockFile, maxAge)
	}
	origRotateLogFile := rotateLogFile
	rotateLogFile = func(logPath string, maxSize int64, keep int) error {
		appendTrace("rotateLog")
		return origRotateLogFile(logPath, maxSize, keep)
	}
	origCreateDB := createDB
	createDB = func(dbFile string) error {
		appendTrace("createDB")
		return origCreateDB(dbFile)
	}
	origMkdirAll := mkdirAll
	mkdirAll = func(path string, perm os.FileMode) error {
		appendTrace("mkdirAll:" + filepath.Base(path))
		return origMkdirAll(path, perm)
	}
	origExecuteCommand := executeCommand
	executeCommand = func(ctx context.Context) int {
		appendTrace("execute")
		return origExecuteCommand(ctx)
	}
	return run(context.Background())
}

// runGooget runs googet with args in a child process and returns its exit
// code and combined output. See newChild for what the child may write.
func runGooget(t *testing.T, admin bool, args ...string) (int, string) {
	t.Helper()
	return runGoogetEnv(t, admin, nil, args...)
}

// runGoogetEnv is runGooget with extraEnv ("NAME=value" entries) added to the
// child's environment.
func runGoogetEnv(t *testing.T, admin bool, extraEnv []string, args ...string) (int, string) {
	t.Helper()
	c := newChild(t, admin, extraEnv, args)
	out, err := c.cmd.CombinedOutput()
	code := childExitCode(t, args, err)
	c.finish(t, code, string(out))
	return code, string(out)
}

// runResult is the result of runGoogetSplit or runGoogetSplitEnv.
type runResult struct {
	code           int
	stdout, stderr string
	// trace lists the run() steps that the child called, in order.
	trace []string
}

// output returns everything the child wrote, stdout first.
func (r runResult) output() string {
	return r.stdout + r.stderr
}

// runGoogetSplit runs googet with args in a child process like runGooget,
// but keeps stdout and stderr apart and returns the child's trace.
func runGoogetSplit(t *testing.T, admin bool, args ...string) runResult {
	t.Helper()
	return runGoogetSplitEnv(t, admin, nil, args...)
}

// runGoogetSplitEnv is runGoogetSplit with extraEnv ("NAME=value" entries)
// added to the child's environment.
func runGoogetSplitEnv(t *testing.T, admin bool, extraEnv []string, args ...string) runResult {
	t.Helper()
	trace := filepath.Join(t.TempDir(), "trace.txt")
	env := append(slices.Clone(extraEnv), childTraceEnv+"="+trace)
	c := newChild(t, admin, env, args)
	var stdout, stderr bytes.Buffer
	c.cmd.Stdout, c.cmd.Stderr = &stdout, &stderr
	code := childExitCode(t, args, c.cmd.Run())
	c.finish(t, code, stderr.String())
	return runResult{code: code, stdout: stdout.String(), stderr: stderr.String(), trace: readTrace(t, trace)}
}

// child is a googet child process that newChild set up.
type child struct {
	cmd  *exec.Cmd
	args []string
	// scratch is the scratch tree of an unelevated child and before its
	// snapshot, or empty for an elevated child.
	scratch string
	before  map[string]string
}

// childEnv returns this process's environment with the variables in set
// replaced by their values in set. GooGetRoot, Bazel/Blaze sharding variables,
// and every inherited variable whose name starts with childEnvPrefix are
// dropped unless set has them, so the parent's environment can't change how a
// child runs. Names are compared without regard to case, as Windows does.
func childEnv(set map[string]string) []string {
	skip := map[string]bool{
		strings.ToUpper(envVar): true,
		// Re-exec'd test-binary children (e.g. install_script_test.go) must
		// not inherit the parent's shard assignment or shard status file.
		"TEST_SHARD_INDEX":       true,
		"TEST_TOTAL_SHARDS":      true,
		"TEST_SHARD_STATUS_FILE": true,
	}
	for k := range set {
		skip[strings.ToUpper(k)] = true
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if uk := strings.ToUpper(k); !skip[uk] && !strings.HasPrefix(uk, childEnvPrefix) {
			env = append(env, kv)
		}
	}
	for k, v := range set {
		env = append(env, k+"="+v)
	}
	return env
}

// newChild returns a child process that runs googet with args through
// runChild, with the admin check passing if admin is set, and with extraEnv
// ("NAME=value" entries) added to its environment. The GooGetRoot environment
// variable is unset, so only -root sets the root.
//
// An unelevated child (admin unset) must not write any file outside the
// googet root; callers check the root. newChild points the child's temporary,
// home and application data directories and its working directory into a
// scratch tree, and finish fails the test if that tree changes. Where the
// kernel supports Landlock, the child also denies itself every filesystem
// write outside the trace file's directory, the scratch tree and the root (or
// the root's nearest existing ancestor while the root doesn't exist), so that
// a write anywhere else fails in the child. On Linux without Landlock only
// the snapshot runs, and the test fails instead when CI is set. A denied
// write whose error googet ignores goes unreported, and Landlock doesn't
// cover changes to a file's mode, owner, times or extended attributes.
func newChild(t *testing.T, admin bool, extraEnv, args []string) *child {
	t.Helper()
	env := map[string]string{
		runChildEnv: "1",
		// The race detector otherwise sleeps for a second before each exit.
		"GORACE": strings.TrimSpace(os.Getenv("GORACE") + " atexit_sleep_ms=0"),
	}
	for _, kv := range extraEnv {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	c := &child{cmd: exec.Command(os.Args[0], args...), args: args}
	if admin {
		env[childAdminEnv] = "1"
	} else {
		c.scratch = t.TempDir()
		env[scratchEnv] = c.scratch
		tmp, home, cwd := filepath.Join(c.scratch, "tmp"), filepath.Join(c.scratch, "home"), filepath.Join(c.scratch, "cwd")
		for _, d := range []string{tmp, home, cwd} {
			if err := os.Mkdir(d, 0755); err != nil {
				t.Fatal(err)
			}
		}
		for _, k := range []string{"TMPDIR", "TMP", "TEMP"} {
			env[k] = tmp
		}
		for _, k := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
			env[k] = home
		}
		c.cmd.Dir = cwd
		if root, ok := rootArg(args); ok {
			env[rootEnv] = root
		}
		if writeConfinementSupported() {
			env[confineEnv] = "1"
		} else if runtime.GOOS == "linux" && os.Getenv("CI") != "" {
			t.Fatal("Landlock is not available, so unelevated runs can't be checked for writes outside the googet root")
		}
		c.before = testutil.TreeSnapshot(t, c.scratch)
	}
	c.cmd.Env = childEnv(env)
	return c
}

// finish checks a child that exited with code and wrote stderr: it fails the
// test if the child couldn't confine its writes or, for an unelevated child,
// if the scratch tree changed.
func (c *child) finish(t *testing.T, code int, stderr string) {
	t.Helper()
	if confineFailed(code, stderr) {
		t.Fatalf("googet %q: %s", c.args, stderr)
	}
	if c.scratch != "" {
		if diff := cmp.Diff(c.before, testutil.TreeSnapshot(t, c.scratch)); diff != "" {
			t.Errorf("unelevated googet %q wrote outside the googet root (-before +after):\n%s", c.args, diff)
		}
	}
}

// childExitCode returns the exit code of a child that ended with err.
func childExitCode(t *testing.T, args []string, err error) int {
	t.Helper()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exitErr):
		return exitErr.ExitCode()
	default:
		t.Fatalf("running googet %q: %v", args, err)
		return 0
	}
}

// rootArg returns the value of the global -root flag in args, the last one
// if it is repeated, as the flag package keeps. It handles the forms these
// tests use: one or two leading dashes, the value either after '=' or in the
// next argument, and it stops at "--" or at the first argument that isn't a
// flag. Unlike the flag package, it skips malformed flags such as "---root"
// instead of rejecting them.
func rootArg(args []string) (root string, ok bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || len(a) < 2 || a[0] != '-' {
			break
		}
		name, val, hasVal := strings.Cut(strings.TrimPrefix(a[1:], "-"), "=")
		if name != "root" {
			continue
		}
		if !hasVal {
			if i+1 >= len(args) {
				return "", false
			}
			i++
			val = args[i]
		}
		root, ok = val, true
	}
	return root, ok
}

func TestChildEnvDropsShardVariables(t *testing.T) {
	t.Setenv("TEST_SHARD_INDEX", "1")
	t.Setenv("TEST_TOTAL_SHARDS", "4")
	t.Setenv("TEST_SHARD_STATUS_FILE", filepath.Join(t.TempDir(), "shard-status"))
	t.Setenv("GOOGET_CHILD_ENV_PROBE", "kept")
	if runtime.GOOS != "windows" {
		// Names are case-sensitive outside Windows, so this is a separate
		// variable that childEnv must still drop. On Windows it would just
		// overwrite TEST_SHARD_INDEX.
		t.Setenv("test_shard_index", "2")
	}

	env := childEnv(map[string]string{"TEST_TOTAL_SHARDS": "1"})

	var shardEntries []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(strings.ToUpper(k), "TEST_SHARD_") || strings.EqualFold(k, "TEST_TOTAL_SHARDS") {
			shardEntries = append(shardEntries, kv)
		}
	}
	if want := []string{"TEST_TOTAL_SHARDS=1"}; !slices.Equal(shardEntries, want) {
		t.Errorf("childEnv() shard entries = %q, want %q", shardEntries, want)
	}
	if !slices.Contains(env, "GOOGET_CHILD_ENV_PROBE=kept") {
		t.Errorf("childEnv() dropped GOOGET_CHILD_ENV_PROBE=kept; other variables must be inherited")
	}
}

func TestRootArg(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		want   string
		wantOK bool
	}{
		{[]string{"-root", "r", "installed"}, "r", true},
		{[]string{"--root", "r", "installed"}, "r", true},
		{[]string{"-root=r", "installed"}, "r", true},
		{[]string{"--root=r", "installed"}, "r", true},
		{[]string{"-noconfirm", "-root", "r", "installed"}, "r", true},
		{[]string{"-root", "a", "--root=b", "installed"}, "b", true},
		{[]string{"--root=a", "-root", "b", "installed"}, "b", true},
		{[]string{"-root"}, "", false},
		{[]string{"installed", "-root", "r"}, "", false},
		{[]string{"install", "root"}, "", false},
		{[]string{"install", "root=r"}, "", false},
		{[]string{"--", "-root", "r"}, "", false},
		{[]string{"---root", "r"}, "", false},
	} {
		if got, ok := rootArg(tc.args); got != tc.want || ok != tc.wantOK {
			t.Errorf("rootArg(%q) = %q, %v, want %q, %v", tc.args, got, ok, tc.want, tc.wantOK)
		}
	}
}

// TestWriteConfinement checks that the write confinement newChild uses for
// unelevated runs allows writes only in the trace file's directory and under
// the root, or under the root's nearest existing ancestor while the root
// doesn't exist, and never under a whole volume.
func TestWriteConfinement(t *testing.T) {
	if !writeConfinementSupported() {
		t.Skip("write confinement is not supported on this system")
	}
	traceDir := t.TempDir()
	existingRoot := t.TempDir()
	missingRootParent := t.TempDir()
	missingRoot := filepath.Join(missingRootParent, "googet")
	volumeChildRoot := filepath.Join(string(filepath.Separator), "nonexistent-googet-test", "googet")
	for _, tc := range []struct {
		name      string
		path      string
		root      string
		wantWrite bool
	}{
		{"outside the trace directory", filepath.Join(t.TempDir(), "probe"), "", false},
		{"in the trace directory", filepath.Join(traceDir, "probe"), "", true},
		{"under an existing root", filepath.Join(existingRoot, "probe"), existingRoot, true},
		{"beside an existing root", filepath.Join(filepath.Dir(existingRoot), "probe-beside-root"), existingRoot, false},
		{"beside a missing root", filepath.Join(missingRootParent, "probe"), missingRoot, true},
		{"outside a missing root's parent", filepath.Join(t.TempDir(), "probe"), missingRoot, false},
		{"missing root whose only existing ancestor is the volume", filepath.Join(t.TempDir(), "probe"), volumeChildRoot, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := map[string]string{childTraceEnv: filepath.Join(traceDir, "trace.txt"), confineEnv: "1", writeProbeEnv: tc.path}
			if tc.root != "" {
				set[rootEnv] = tc.root
			}
			cmd := exec.Command(os.Args[0])
			cmd.Env = childEnv(set)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			code := childExitCode(t, []string{"write-probe", tc.path}, cmd.Run())
			if confineFailed(code, stderr.String()) {
				t.Fatalf("child failed to confine writes: %s", stderr.String())
			}
			wantCode := probeDeniedCode
			if tc.wantWrite {
				wantCode = 0
			}
			if code != wantCode {
				t.Errorf("write probe of %q exit code = %d, want %d (0: written, %d: permission denied); stderr: %s", tc.path, code, wantCode, probeDeniedCode, stderr.String())
			}
			_, statErr := os.Stat(tc.path)
			if wrote := statErr == nil; wrote != tc.wantWrite {
				t.Errorf("probe file %q exists: %v (Stat error %v), want %v", tc.path, wrote, statErr, tc.wantWrite)
			}
		})
	}
}

func readTrace(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("reading trace file %q: %v", path, err)
	}
	trimmed := strings.TrimSpace(string(b))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}
