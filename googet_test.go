/*
Copyright 2016 Google Inc. All Rights Reserved.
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
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/googet/v3/cli"
	"github.com/google/googet/v3/client"
	"github.com/google/googet/v3/googetdb"
	"github.com/google/googet/v3/goolib"
	"github.com/google/googet/v3/repo"
	"github.com/google/googet/v3/settings"
	"github.com/google/googet/v3/system"
	"github.com/google/googet/v3/testutil"
	"github.com/google/logger"
	"github.com/google/subcommands"
)

// writeLogs creates each named file under dir with its name as content, so
// tests can tell after rotation which file ended up where. The live log is
// padded to exactly live bytes.
func writeLogs(t *testing.T, dir string, live int64, names ...string) {
	t.Helper()
	for _, n := range names {
		content := []byte(n)
		if n == "googet.log" {
			if live < int64(len(content)) {
				t.Fatalf("live log size %d is shorter than its name", live)
			}
			content = append(content, make([]byte, live-int64(len(content)))...)
		}
		if err := os.WriteFile(filepath.Join(dir, n), content, 0644); err != nil {
			t.Fatalf("writing %s: %v", n, err)
		}
	}
}

// logState maps each file in dir to the name it was created with, as written
// by writeLogs.
func logState(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	got := map[string]string{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("reading %s: %v", e.Name(), err)
		}
		got[e.Name()] = strings.TrimRight(string(b), "\x00")
	}
	return got
}

// checkLiveLog fails the test unless the live log in dir still holds all
// size bytes it was written with.
func checkLiveLog(t *testing.T, dir string, size int64) {
	t.Helper()
	fi, err := os.Stat(filepath.Join(dir, "googet.log"))
	if err != nil {
		t.Fatalf("live log: %v", err)
	}
	if fi.Size() != size {
		t.Errorf("live log size = %d, want %d", fi.Size(), size)
	}
}

// spyRotate wraps rotateRename for the rest of the test. It records every
// call and fails the ones fail selects. fail gets the base names of the
// source and destination.
func spyRotate(t *testing.T, fail func(src, dst string) bool) *[]string {
	t.Helper()
	oldRename := rotateRename
	t.Cleanup(func() { rotateRename = oldRename })
	var calls []string
	rotateRename = func(src, dst string) error {
		calls = append(calls, filepath.Base(src)+" -> "+filepath.Base(dst))
		if fail != nil && fail(filepath.Base(src), filepath.Base(dst)) {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: errors.New("file is locked")}
		}
		return oldRename(src, dst)
	}
	return &calls
}

// cantMove returns a fail function for spyRotate under which name can't be
// moved but can be replaced, as for a file held open on POSIX.
func cantMove(name string) func(src, dst string) bool {
	return func(src, dst string) bool { return src == name }
}

// lockedOnWindows returns a fail function for spyRotate that models a file
// locked on Windows: it can't be moved or replaced by a rename.
func lockedOnWindows(name string) func(src, dst string) bool {
	return func(src, dst string) bool { return src == name || dst == name }
}

func TestRotatedLogName(t *testing.T) {
	for n, want := range map[int]string{0: "g.log.old", 1: "g.log.old", 2: "g.log.old.2", 5: "g.log.old.5"} {
		if got := rotatedLogName("g.log", n); got != want {
			t.Errorf("rotatedLogName(g.log, %d) = %q, want %q", n, got, want)
		}
	}
}

func TestRotatedLogPattern(t *testing.T) {
	const name = "googet.log"
	pattern := rotatedLogPattern(name)
	if pattern != "googet.log.old*" {
		t.Errorf("rotatedLogPattern(%q) = %q, want %q", name, pattern, "googet.log.old*")
	}
	// Generations beyond logKeep, such as those left after logKeep is
	// lowered, are rotated logs too.
	for gen := 1; gen <= logKeep+1; gen++ {
		gn := rotatedLogName(name, gen)
		if ok, err := filepath.Match(pattern, gn); err != nil || !ok {
			t.Errorf("filepath.Match(%q, %q) = %v, %v, want true, nil", pattern, gn, ok, err)
		}
	}
	if ok, err := filepath.Match(pattern, name); err != nil || ok {
		t.Errorf("filepath.Match(%q, %q) = %v, %v, want false, nil", pattern, name, ok, err)
	}
}

func TestRotateLog(t *testing.T) {
	const maxSize = 1024
	for _, tc := range []struct {
		desc      string
		live      int64
		files     []string
		want      map[string]string // File name to original name.
		wantCalls int
	}{
		{
			desc:  "one byte below the cap",
			live:  maxSize - 1,
			files: []string{"googet.log", "googet.log.old"},
			want:  map[string]string{"googet.log": "googet.log", "googet.log.old": "googet.log.old"},
		},
		{
			desc:      "at the cap with no old logs",
			live:      maxSize,
			files:     []string{"googet.log"},
			want:      map[string]string{"googet.log.old": "googet.log"},
			wantCalls: 1,
		},
		{
			// A legacy .old written by an older googet becomes generation 2.
			desc:      "legacy old log only",
			live:      maxSize,
			files:     []string{"googet.log", "googet.log.old"},
			want:      map[string]string{"googet.log.old": "googet.log", "googet.log.old.2": "googet.log.old"},
			wantCalls: 2,
		},
		{
			// Only when every slot is full is the oldest generation
			// replaced.
			desc:  "all slots full",
			live:  maxSize,
			files: []string{"googet.log", "googet.log.old", "googet.log.old.2", "googet.log.old.3"},
			want: map[string]string{
				"googet.log.old":   "googet.log",
				"googet.log.old.2": "googet.log.old",
				"googet.log.old.3": "googet.log.old.2",
			},
			wantCalls: 3,
		},
		{
			desc:  "gap at the oldest slot",
			live:  maxSize,
			files: []string{"googet.log", "googet.log.old", "googet.log.old.2"},
			want: map[string]string{
				"googet.log.old":   "googet.log",
				"googet.log.old.2": "googet.log.old",
				"googet.log.old.3": "googet.log.old.2",
			},
			wantCalls: 3,
		},
		{
			// The gap is filled and the generations above it stay.
			desc:  "gap at a middle slot",
			live:  maxSize,
			files: []string{"googet.log", "googet.log.old", "googet.log.old.3"},
			want: map[string]string{
				"googet.log.old":   "googet.log",
				"googet.log.old.2": "googet.log.old",
				"googet.log.old.3": "googet.log.old.3",
			},
			wantCalls: 2,
		},
		{
			// Generations beyond keep, such as after keep is lowered, are
			// left alone rather than counted.
			desc:  "generation beyond keep",
			live:  maxSize,
			files: []string{"googet.log", "googet.log.old", "googet.log.old.4"},
			want: map[string]string{
				"googet.log.old":   "googet.log",
				"googet.log.old.2": "googet.log.old",
				"googet.log.old.4": "googet.log.old.4",
			},
			wantCalls: 2,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			calls := spyRotate(t, nil)
			dir := t.TempDir()
			writeLogs(t, dir, tc.live, tc.files...)
			if err := rotateLog(filepath.Join(dir, "googet.log"), maxSize, 3); err != nil {
				t.Errorf("rotateLog() = %v, want nil", err)
			}
			if got := logState(t, dir); !maps.Equal(got, tc.want) {
				t.Errorf("after rotateLog() files = %v, want %v", got, tc.want)
			}
			if len(*calls) != tc.wantCalls {
				t.Errorf("rotateLog() made renames %q, want %d", *calls, tc.wantCalls)
			}
		})
	}

	t.Run("hole at .3 with five slots keeps .4 and .5", func(t *testing.T) {
		calls := spyRotate(t, nil)
		dir := t.TempDir()
		writeLogs(t, dir, maxSize, "googet.log", "googet.log.old", "googet.log.old.2", "googet.log.old.4", "googet.log.old.5")
		if err := rotateLog(filepath.Join(dir, "googet.log"), maxSize, logKeep); err != nil {
			t.Errorf("rotateLog() = %v, want nil", err)
		}
		want := map[string]string{
			"googet.log.old":   "googet.log",
			"googet.log.old.2": "googet.log.old",
			"googet.log.old.3": "googet.log.old.2",
			"googet.log.old.4": "googet.log.old.4",
			"googet.log.old.5": "googet.log.old.5",
		}
		if got := logState(t, dir); !maps.Equal(got, want) {
			t.Errorf("after rotateLog() files = %v, want %v", got, want)
		}
		if len(*calls) != 3 {
			t.Errorf("rotateLog() made renames %q, want 3", *calls)
		}
	})

	t.Run("missing live log does nothing", func(t *testing.T) {
		calls := spyRotate(t, nil)
		dir := t.TempDir()
		if err := rotateLog(filepath.Join(dir, "googet.log"), maxSize, logKeep); err != nil {
			t.Errorf("rotateLog() = %v, want nil", err)
		}
		if len(*calls) != 0 {
			t.Errorf("rotateLog() made renames %q, want none", *calls)
		}
	})

	t.Run("keep below one clamps to one", func(t *testing.T) {
		calls := spyRotate(t, nil)
		dir := t.TempDir()
		writeLogs(t, dir, maxSize, "googet.log", "googet.log.old")
		if err := rotateLog(filepath.Join(dir, "googet.log"), maxSize, 0); err != nil {
			t.Errorf("rotateLog() = %v, want nil", err)
		}
		want := map[string]string{"googet.log.old": "googet.log"}
		if got := logState(t, dir); !maps.Equal(got, want) {
			t.Errorf("after rotateLog() files = %v, want %v", got, want)
		}
		if len(*calls) != 1 {
			t.Errorf("rotateLog() made renames %q, want 1", *calls)
		}
	})
}

// TestRotateLogBestEffort checks that a file that can't be moved stops
// rotation with a warning, never an error that stops googet, and that no
// generation that hasn't moved is overwritten.
func TestRotateLogBestEffort(t *testing.T) {
	const maxSize = 1024
	full := []string{"googet.log", "googet.log.old", "googet.log.old.2", "googet.log.old.3"}
	unchanged := map[string]string{
		"googet.log":       "googet.log",
		"googet.log.old":   "googet.log.old",
		"googet.log.old.2": "googet.log.old.2",
		"googet.log.old.3": "googet.log.old.3",
	}
	for _, tc := range []struct {
		desc  string
		files []string
		fail  func(src, dst string) bool
		want  map[string]string
	}{
		{
			// The oldest generation isn't replaced, since .old.2 can't move
			// onto it.
			desc:  "middle generation can't be moved",
			files: full,
			fail:  cantMove("googet.log.old.2"),
			want:  unchanged,
		},
		{
			desc:  "middle generation locked on Windows",
			files: full,
			fail:  lockedOnWindows("googet.log.old.2"),
			want:  unchanged,
		},
		{
			desc:  "middle generation locked with a gap at the oldest slot",
			files: full[:3],
			fail:  lockedOnWindows("googet.log.old.2"),
			want: map[string]string{
				"googet.log":       "googet.log",
				"googet.log.old":   "googet.log.old",
				"googet.log.old.2": "googet.log.old.2",
			},
		},
		{
			desc:  "oldest generation locked on Windows",
			files: full,
			fail:  lockedOnWindows("googet.log.old.3"),
			want:  unchanged,
		},
		{
			// Every slot was full, so the oldest generation went as .old.2
			// moved onto it. .old stays, so the live log isn't rotated.
			desc:  "newest generation can't be moved",
			files: full,
			fail:  cantMove("googet.log.old"),
			want: map[string]string{
				"googet.log":       "googet.log",
				"googet.log.old":   "googet.log.old",
				"googet.log.old.3": "googet.log.old.2",
			},
		},
		{
			desc:  "live log locked",
			files: full,
			fail:  lockedOnWindows("googet.log"),
			want: map[string]string{
				"googet.log":       "googet.log",
				"googet.log.old.2": "googet.log.old",
				"googet.log.old.3": "googet.log.old.2",
			},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			spyRotate(t, tc.fail)
			dir := t.TempDir()
			writeLogs(t, dir, maxSize, tc.files...)
			if err := rotateLog(filepath.Join(dir, "googet.log"), maxSize, 3); err == nil {
				t.Error("rotateLog() = nil, want a warning")
			}
			if got := logState(t, dir); !maps.Equal(got, tc.want) {
				t.Errorf("after rotateLog() files = %v, want %v", got, tc.want)
			}
			checkLiveLog(t, dir, maxSize)
		})
	}

	t.Run("oldest generation is a non-empty directory", func(t *testing.T) {
		dir := t.TempDir()
		writeLogs(t, dir, maxSize, full[:3]...)
		if err := os.MkdirAll(filepath.Join(dir, "googet.log.old.3", "x"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := rotateLog(filepath.Join(dir, "googet.log"), maxSize, 3); err == nil {
			t.Error("rotateLog() = nil, want a warning")
		}
		for _, n := range full[:3] {
			b, err := os.ReadFile(filepath.Join(dir, n))
			if err != nil {
				t.Fatalf("after rotateLog(): %v", err)
			}
			if got := strings.TrimRight(string(b), "\x00"); got != n {
				t.Errorf("after rotateLog() %s holds %q, want %q", n, got, n)
			}
		}
		checkLiveLog(t, dir, maxSize)
	})
}

// TestRotateLogLockedGenerationKeepsHistory runs rotation repeatedly while
// one generation stays locked, as by a log shipper on Windows. The first run
// replaces the oldest generation, since every slot is full, and stops at the
// locked one. Later runs find the gap above it and change nothing, so no more
// history is lost.
func TestRotateLogLockedGenerationKeepsHistory(t *testing.T) {
	const maxSize = 1024
	spyRotate(t, lockedOnWindows("googet.log.old.2"))
	dir := t.TempDir()
	files := []string{"googet.log"}
	for gen := 1; gen <= logKeep; gen++ {
		files = append(files, filepath.Base(rotatedLogName("googet.log", gen)))
	}
	writeLogs(t, dir, maxSize, files...)
	want := map[string]string{
		"googet.log":       "googet.log",
		"googet.log.old":   "googet.log.old",
		"googet.log.old.2": "googet.log.old.2",
		"googet.log.old.4": "googet.log.old.3",
		"googet.log.old.5": "googet.log.old.4",
	}
	for run := 1; run <= logKeep; run++ {
		t.Run(fmt.Sprintf("run %d", run), func(t *testing.T) {
			if err := rotateLog(filepath.Join(dir, "googet.log"), maxSize, logKeep); err == nil {
				t.Error("rotateLog() = nil, want a warning for the locked generation")
			}
			if got := logState(t, dir); !maps.Equal(got, want) {
				t.Errorf("after rotateLog() files = %v, want %v", got, want)
			}
			checkLiveLog(t, dir, maxSize)
		})
	}
}

func TestWantProgress(t *testing.T) {
	for _, tc := range []struct {
		desc                            string
		conf, flagSet, flagVal, verbose bool
		want                            bool
	}{
		{desc: "defaults", conf: true, want: true},
		{desc: "config off", conf: false, want: false},
		{desc: "flag off overrides config on", conf: true, flagSet: true, flagVal: false, want: false},
		{desc: "flag on overrides config off", conf: false, flagSet: true, flagVal: true, want: true},
		{desc: "unset flag value is ignored", conf: false, flagSet: false, flagVal: true, want: false},
		{desc: "verbose disables", conf: true, verbose: true, want: false},
		{desc: "verbose beats explicit flag on", conf: true, flagSet: true, flagVal: true, verbose: true, want: false},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			if got := wantProgress(tc.conf, tc.flagSet, tc.flagVal, tc.verbose); got != tc.want {
				t.Errorf("wantProgress(conf=%v, flagSet=%v, flagVal=%v, verbose=%v) = %v, want %v",
					tc.conf, tc.flagSet, tc.flagVal, tc.verbose, got, tc.want)
			}
		})
	}
}

func TestRunUnelevatedCreatesNoRoot(t *testing.T) {
	for _, tc := range []struct {
		desc string
		args []string
	}{
		{desc: "listrepos", args: []string{"listrepos"}},
		{desc: "installed", args: []string{"installed"}},
		{desc: "remove dry run", args: []string{"remove", "-dry_run", "foo"}},
		{desc: "install", args: []string{"install", "foo"}},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "googet")
			args := append([]string{"-root", root, "-system_log=false", "-noconfirm"}, tc.args...)
			code, out := runGooget(t, false, args...)
			if code != 1 {
				t.Errorf("unelevated googet %q exit code = %d, want 1; output:\n%s", tc.args, code, out)
			}
			if !strings.Contains(out, "doesn't exist, run googet elevated first") {
				t.Errorf("unelevated googet %q output = %q, want the hint to run googet elevated first", tc.args, out)
			}
			if _, err := os.Lstat(root); !os.IsNotExist(err) {
				t.Errorf("unelevated googet %q left the root %q behind (Lstat error: %v); output:\n%s", tc.args, root, err, out)
			}
		})
	}
}

func TestRunUnelevatedWithEmptyRoot(t *testing.T) {
	for _, tc := range []struct {
		desc     string
		args     []string
		wantCode int
	}{
		// Unelevated runs need googet.db, which an unelevated run must not
		// create, so both commands take the privileged path and fail the admin
		// check.
		{desc: "installed", args: []string{"installed"}, wantCode: 1},
		{desc: "listrepos", args: []string{"listrepos"}, wantCode: 1},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			root := t.TempDir()
			args := append([]string{"-root", root, "-system_log=false"}, tc.args...)
			code, out := runGooget(t, false, args...)
			if code != tc.wantCode {
				t.Errorf("unelevated googet %q with an empty root exit code = %d, want %d; output:\n%s", tc.args, code, tc.wantCode, out)
			}
			entries, err := os.ReadDir(root)
			if err != nil {
				t.Fatalf("reading root: %v", err)
			}
			if len(entries) != 0 {
				t.Errorf("unelevated googet %q created %v in the root, want nothing", tc.args, entries)
			}
		})
	}
}

// skipUnlessElevatedOnWindows skips the test on Windows unless the process
// is elevated, because the root is created with an owner and ACL that need
// an elevated process. GitHub Actions runners are elevated, so there the test
// runs and fails if it isn't.
func skipUnlessElevatedOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" && system.IsAdmin() != nil && os.Getenv("GITHUB_ACTIONS") == "" {
		t.Skip("needs an elevated process on Windows")
	}
}

func TestRunElevatedCreatesRoot(t *testing.T) {
	skipUnlessElevatedOnWindows(t)
	root := filepath.Join(t.TempDir(), "googet")
	code, out := runGooget(t, true, "-root", root, "-system_log=false", "-noconfirm", "listrepos")
	if code != 0 {
		t.Fatalf("elevated googet listrepos exit code = %d, want 0; output:\n%s", code, out)
	}
	for _, p := range []struct {
		path string
		dir  bool
	}{
		{root, true},
		{filepath.Join(root, "cache"), true},
		{filepath.Join(root, "repos"), true},
		{filepath.Join(root, "googet.db"), false},
	} {
		fi, err := os.Stat(p.path)
		if err != nil {
			t.Errorf("elevated googet listrepos didn't create %q: %v", p.path, err)
			continue
		}
		if fi.IsDir() != p.dir {
			t.Errorf("%q IsDir() = %v, want %v", p.path, fi.IsDir(), p.dir)
		}
	}
	// On Unix the root is created with mode 0774 before the lock, not with
	// the 0755 that obtainLock uses for the lock file's directory. The umask
	// can only clear bits, so "others" never get execute permission.
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(root)
		if err != nil {
			t.Fatalf("Stat(%q): %v", root, err)
		}
		if perm := fi.Mode().Perm(); perm&0o001 != 0 || perm&^0o774 != 0 {
			t.Errorf("root %q mode = %v, want at most 0774", root, perm)
		}
	}
}

// TestRunUnreadableSettings checks that a googet.conf that can't be read, or a
// root that isn't a directory, makes googet exit 1 with an error instead of
// panicking, on both the privileged path and the listrepos bypass.
func TestRunUnreadableSettings(t *testing.T) {
	const settingsErr = "Unable to initialize settings"
	for _, tc := range []struct {
		desc     string
		admin    bool
		extraEnv []string
		setup    func(t *testing.T) string
		wantOut  string
	}{
		{
			desc:     "conf is a directory, elevated",
			admin:    true,
			extraEnv: []string{childPrepareModeEnv + "=created", childCheckModeEnv + "=ok"},
			setup:    confDirRoot,
			wantOut:  settingsErr,
		},
		{desc: "conf is a directory, unelevated listrepos", admin: false, setup: confDirRootWithDB, wantOut: settingsErr},
		// A root that isn't a directory doesn't count as an existing root,
		// so it fails before googet.conf is read.
		{desc: "root is a file, elevated", admin: true, setup: fileRoot, wantOut: "Unable to prepare the googet root"},
		{desc: "root is a file, unelevated", admin: false, setup: fileRoot, wantOut: "doesn't exist, run googet elevated first"},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			if tc.admin && len(tc.extraEnv) == 0 {
				skipUnlessElevatedOnWindows(t)
			}
			root := tc.setup(t)
			code, out := runGoogetEnv(t, tc.admin, tc.extraEnv, "-root", root, "-system_log=false", "-noconfirm", "listrepos")
			if code != 1 {
				t.Errorf("googet listrepos exit code = %d, want 1; output:\n%s", code, out)
			}
			if !strings.Contains(out, tc.wantOut) {
				t.Errorf("googet listrepos output = %q, want it to contain %q", out, tc.wantOut)
			}
			if strings.Contains(out, "panic") {
				t.Errorf("googet listrepos panicked; output:\n%s", out)
			}
		})
	}
}

// confDirRoot returns an existing root whose googet.conf is a directory.
func confDirRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "googet.conf"), 0755); err != nil {
		t.Fatal(err)
	}
	return root
}

// confDirRootWithDB is confDirRoot with an empty googet.db, so that
// unelevated runs can use it.
func confDirRootWithDB(t *testing.T) string {
	t.Helper()
	root := confDirRoot(t)
	createTestDB(t, root)
	return root
}

// fileRoot returns a root path that is a regular file.
func fileRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "googet")
	if err := os.WriteFile(root, []byte("not a directory"), 0644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestRunWithoutRoot(t *testing.T) {
	for _, tc := range []struct {
		desc    string
		args    []string
		wantOut string
	}{
		{desc: "version", args: []string{"-version"}, wantOut: "GooGet version:"},
		{desc: "help", args: []string{"help"}, wantOut: "Subcommands"},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "googet")
			for _, args := range [][]string{tc.args, append([]string{"-root", root}, tc.args...)} {
				code, out := runGooget(t, false, args...)
				if code != 0 {
					t.Errorf("googet %q exit code = %d, want 0; output:\n%s", args, code, out)
				}
				if !strings.Contains(out, tc.wantOut) {
					t.Errorf("googet %q output = %q, want it to contain %q", args, out, tc.wantOut)
				}
			}
			if _, err := os.Lstat(root); !os.IsNotExist(err) {
				t.Errorf("googet %q created the root %q (Lstat error: %v)", tc.args, root, err)
			}
		})
	}
}

func TestRunPrepareRootOrder(t *testing.T) {
	root := filepath.Join(t.TempDir(), "googet")
	res := runGoogetSplitEnv(t, true, []string{
		childPrepareModeEnv + "=created",
	}, "-root", root, "-system_log=false", "-noconfirm", "listrepos")
	if res.code != 0 {
		t.Fatalf("elevated googet listrepos exit code = %d, want 0; output:\n%s", res.code, res.output())
	}
	want := []string{
		"isAdmin",
		"setDefaultOwner",
		"prepareRoot:repos,cache",
		"checkEntries:pre-lock",
		"loadConf",
		"obtainLock",
		"checkEntries:post-lock",
		"rotateLog",
		"createDB",
		"mkdirAll:cache",
		"mkdirAll:repos",
		"execute",
	}
	if diff := cmp.Diff(want, res.trace); diff != "" {
		t.Errorf("call order mismatch (-want +got):\n%s", diff)
	}
}

func TestRunPrepareRootFailureStopsBeforeLock(t *testing.T) {
	root := filepath.Join(t.TempDir(), "googet")
	res := runGoogetSplitEnv(t, true, []string{
		childPrepareModeEnv + "=fail",
	}, "-root", root, "-system_log=false", "-noconfirm", "listrepos")
	if res.code != 1 {
		t.Errorf("exit code = %d, want 1; output:\n%s", res.code, res.output())
	}
	if !strings.Contains(res.output(), "injected prepareRoot failure") {
		t.Errorf("output = %q, want it to contain the prepareRoot error", res.output())
	}
	want := []string{"isAdmin", "setDefaultOwner", "prepareRoot:repos,cache"}
	if diff := cmp.Diff(want, res.trace); diff != "" {
		t.Errorf("call order mismatch (-want +got):\n%s", diff)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Errorf("root %q exists after prepareRoot failure (Lstat error: %v)", root, err)
	}
}

func TestRunDefaultOwner(t *testing.T) {
	t.Run("failure stops before the root is created", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "googet")
		res := runGoogetSplitEnv(t, true, []string{
			childOwnerModeEnv + "=fail",
		}, "-root", root, "-system_log=false", "-noconfirm", "listrepos")
		if res.code != 1 {
			t.Errorf("exit code = %d, want 1; output:\n%s", res.code, res.output())
		}
		if !strings.Contains(res.output(), "Unable to set the default owner: injected default owner failure") {
			t.Errorf("output = %q, want it to contain the labeled setDefaultOwner error", res.output())
		}
		if diff := cmp.Diff([]string{"isAdmin", "setDefaultOwner"}, res.trace); diff != "" {
			t.Errorf("call order mismatch (-want +got):\n%s", diff)
		}
		if _, err := os.Lstat(root); !os.IsNotExist(err) {
			t.Errorf("root %q exists after a setDefaultOwner failure (Lstat error: %v)", root, err)
		}
	})

	t.Run("warning reaches googet.log", func(t *testing.T) {
		skipUnlessElevatedOnWindows(t)
		root := filepath.Join(t.TempDir(), "googet")
		code, out := runGoogetEnv(t, true, []string{
			childOwnerModeEnv + "=warn",
		}, "-root", root, "-system_log=false", "-noconfirm", "listrepos")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; output:\n%s", code, out)
		}
		logBytes, err := os.ReadFile(filepath.Join(root, "googet.log"))
		if err != nil {
			t.Fatalf("reading googet.log: %v", err)
		}
		if !strings.Contains(string(logBytes), "injected default owner warning") {
			t.Errorf("googet.log missing the default owner warning; got:\n%s", logBytes)
		}
	})
}

func TestRunUnelevatedSkipsPrepareRoot(t *testing.T) {
	t.Run("listrepos with existing root", func(t *testing.T) {
		root := t.TempDir()
		createTestDB(t, root)
		res := runGoogetSplit(t, false, "-root", root, "-system_log=false", "listrepos")
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0; output:\n%s", res.code, res.output())
		}
		if diff := cmp.Diff([]string{"loadConf", "execute"}, res.trace); diff != "" {
			t.Errorf("trace mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("installed with existing root and db", func(t *testing.T) {
		root := t.TempDir()
		db, err := googetdb.NewDB(filepath.Join(root, "googet.db"))
		if err != nil {
			t.Fatalf("creating test db: %v", err)
		}
		db.Close()
		res := runGoogetSplit(t, false, "-root", root, "-system_log=false", "installed", "-format=json")
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0; output:\n%s", res.code, res.output())
		}
		if diff := cmp.Diff([]string{"loadConf", "execute"}, res.trace); diff != "" {
			t.Errorf("trace mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("install with missing root", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "googet")
		res := runGoogetSplit(t, false, "-root", root, "-system_log=false", "install", "foo")
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1; output:\n%s", res.code, res.output())
		}
		if diff := cmp.Diff([]string{"isAdmin"}, res.trace); diff != "" {
			t.Errorf("trace mismatch (-want +got):\n%s", diff)
		}
		if _, err := os.Lstat(root); !os.IsNotExist(err) {
			t.Errorf("missing root %q was created (Lstat error: %v)", root, err)
		}
	})
}

func TestRunLogsPrepareRootReportToLogFile(t *testing.T) {
	t.Run("repaired root and warning logged to googet.log", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "googet")
		code, out := runGoogetEnv(t, true, []string{
			childPrepareModeEnv + "=repaired",
		}, "-root", root, "-system_log=false", "-noconfirm", "listrepos")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; output:\n%s", code, out)
		}
		logBytes, err := os.ReadFile(filepath.Join(root, "googet.log"))
		if err != nil {
			t.Fatalf("reading googet.log: %v", err)
		}
		logText := string(logBytes)
		if !strings.Contains(logText, "Reset the permissions of the googet root") || !strings.Contains(logText, "replaced the access list") {
			t.Errorf("googet.log missing repair summary; got:\n%s", logText)
		}
		if !strings.Contains(logText, "parent directory warning") {
			t.Errorf("googet.log missing parent warning; got:\n%s", logText)
		}
	})

	t.Run("created root logs warnings but no repair", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "googet")
		code, out := runGoogetEnv(t, true, []string{
			childPrepareModeEnv + "=created",
		}, "-root", root, "-system_log=false", "-noconfirm", "listrepos")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; output:\n%s", code, out)
		}
		logBytes, err := os.ReadFile(filepath.Join(root, "googet.log"))
		if err != nil {
			t.Fatalf("reading googet.log: %v", err)
		}
		if strings.Contains(string(logBytes), "Reset the permissions of the googet root") {
			t.Errorf("googet.log unexpectedly logged a repair warning for a newly created root:\n%s", logBytes)
		}
		if !strings.Contains(string(logBytes), "parent directory warning") {
			t.Errorf("googet.log missing the parent warning for a newly created root; got:\n%s", logBytes)
		}
	})
}

func TestRootSubdirsMatchSettings(t *testing.T) {
	orig := settings.RootDir
	t.Cleanup(func() { settings.RootDir = orig })
	settings.RootDir = filepath.Join(t.TempDir(), "googet")
	want := []string{filepath.Base(settings.RepoDir()), filepath.Base(settings.CacheDir())}
	if diff := cmp.Diff(want, rootSubdirs()); diff != "" {
		t.Errorf("rootSubdirs() mismatch (-want +got):\n%s", diff)
	}
}

func TestEntryPolicyFromSettings(t *testing.T) {
	orig := settings.RootDir
	t.Cleanup(func() { settings.RootDir = orig })
	settings.RootDir = filepath.Join(t.TempDir(), "googet")

	logName := filepath.Base(settings.LogFile())
	want := system.EntryPolicy(system.RootEntryNames{
		Lock:              filepath.Base(settings.LockFile()),
		Log:               logName,
		RotatedLogPattern: rotatedLogPattern(logName),
		Conf:              filepath.Base(settings.ConfFile()),
		DB:                filepath.Base(settings.DBFile()),
		State:             filepath.Base(settings.StateFile()),
		ReposDir:          filepath.Base(settings.RepoDir()),
		CacheDir:          filepath.Base(settings.CacheDir()),
	})
	got := entryPolicy()
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("entryPolicy() mismatch (-want +got):\n%s", diff)
	}
	pre := system.EntryRulesForPhase(got, system.EntryPreLock)
	post := system.EntryRulesForPhase(got, system.EntryPostLock)
	if len(pre)+len(post) != len(got) {
		t.Errorf("pre (%d) + post (%d) != total (%d)", len(pre), len(post), len(got))
	}
	if phase := rulePhase(pre); phase != "pre-lock" {
		t.Errorf("rulePhase(pre) = %q, want %q", phase, "pre-lock")
	}
	if phase := rulePhase(post); phase != "post-lock" {
		t.Errorf("rulePhase(post) = %q, want %q", phase, "post-lock")
	}
	names := []string{logName}
	for gen := 1; gen <= logKeep+1; gen++ {
		names = append(names, rotatedLogName(logName, gen))
	}
	for _, name := range names {
		matched := false
		for _, r := range pre {
			if r.Dir != "" {
				continue
			}
			ok, err := filepath.Match(strings.ToLower(r.Pattern), strings.ToLower(name))
			if err != nil {
				t.Fatalf("filepath.Match(%q, %q): %v", r.Pattern, name, err)
			}
			if ok {
				if r.Action != system.EntryRemove {
					t.Errorf("%q matched pre-lock rule %+v, want EntryRemove", name, r)
				}
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("%q matched no pre-lock rule in %+v", name, pre)
		}
	}
}

func TestRunPrepareRootBeforeSettingsInit(t *testing.T) {
	t.Run("prepareRoot failure skips googet.conf", func(t *testing.T) {
		root := t.TempDir()
		// A directory at googet.conf makes ReadFile fail with a non-NotExist
		// error, which settings.Initialize reports if it runs before
		// prepareRoot.
		if err := os.Mkdir(filepath.Join(root, "googet.conf"), 0755); err != nil {
			t.Fatal(err)
		}
		code, out := runGoogetEnv(t, true, []string{
			childPrepareModeEnv + "=fail",
		}, "-root", root, "-system_log=false", "-noconfirm", "installed")
		if code != 1 {
			t.Errorf("exit code = %d, want 1; output:\n%s", code, out)
		}
		if !strings.Contains(out, "injected prepareRoot failure") {
			t.Errorf("output = %q, want prepareRoot error", out)
		}
		if strings.Contains(out, "panic") || strings.Contains(out, "Unable to initialize settings") {
			t.Errorf("output unexpectedly read googet.conf before prepareRoot:\n%s", out)
		}
	})

	t.Run("prepareRoot repairs root before loadConf reads googet.conf", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "googet.conf"), 0755); err != nil {
			t.Fatal(err)
		}
		code, out := runGoogetEnv(t, true, []string{
			childPrepareModeEnv + "=repair_conf",
			childCheckModeEnv + "=ok",
		}, "-root", root, "-system_log=false", "-noconfirm", "installed", "-format=json")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; output:\n%s", code, out)
		}
		if strings.Contains(out, "panic") || strings.Contains(out, "Unable to initialize settings") {
			t.Errorf("output unexpectedly reported conf error:\n%s", out)
		}
	})
}

// TestRunRejectsMisplacedFlags checks that a flag after a package name, or a
// positional argument for a command that takes none, is a usage error that
// run() reports before the admin check, before it creates the root and
// before it runs the command.
func TestRunRejectsMisplacedFlags(t *testing.T) {
	const hint = `put flags before package names, or put "--" before all package names`
	for _, tc := range []struct {
		args    []string
		wantOut []string
	}{
		{args: []string{"install", "pkg", "-dry_run"}, wantOut: []string{`"-dry_run" after "pkg"`, hint}},
		{args: []string{"install", "-dry_run", "pkg", "-reinstall"}, wantOut: []string{`"-reinstall" after "pkg"`}},
		{args: []string{"remove", "pkg", "-dry_run"}, wantOut: []string{`"-dry_run" after "pkg"`}},
		{args: []string{"update", "foo", "-dry_run"}, wantOut: []string{`update takes no arguments, got "foo"`}},
		{args: []string{"clean", "foo", "-all"}, wantOut: []string{`clean takes no arguments, got "foo"`}},
		{args: []string{"check", "foo"}, wantOut: []string{`check takes no arguments, got "foo"`}},
		{args: []string{"listrepos", "x"}, wantOut: []string{`listrepos takes no arguments, got "x"`}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "googet")
			args := append([]string{"-root", root, "-noconfirm", "-system_log=false"}, tc.args...)
			// The run is elevated, so only the argument check can stop it
			// before the root is created.
			res := runGoogetSplit(t, true, args...)
			if res.code != 2 {
				t.Errorf("googet %q exit code = %d, want 2; output:\n%s", tc.args, res.code, res.output())
			}
			for _, want := range tc.wantOut {
				if !strings.Contains(res.output(), want) {
					t.Errorf("googet %q output = %q, want it to contain %q", tc.args, res.output(), want)
				}
			}
			if len(res.trace) != 0 {
				t.Errorf("googet %q trace = %v, want no run() steps", tc.args, res.trace)
			}
			if _, err := os.Lstat(root); !os.IsNotExist(err) {
				t.Errorf("googet %q created the root %q (Lstat error: %v), want it untouched", tc.args, root, err)
			}
		})
	}
}

func TestRunCallOrder(t *testing.T) {
	for _, tc := range []struct {
		desc     string
		admin    bool
		root     func(t *testing.T) string
		args     []string
		elevated bool
		wantCode int
		want     []string
	}{
		{
			desc:     "privileged path loads googet.conf after the checks",
			admin:    true,
			root:     func(t *testing.T) string { return filepath.Join(t.TempDir(), "googet") },
			args:     []string{"listrepos"},
			elevated: true,
			wantCode: 0,
			want: []string{
				"isAdmin",
				"setDefaultOwner",
				"prepareRoot:repos,cache",
				"checkEntries:pre-lock",
				"loadConf",
				"obtainLock",
				"checkEntries:post-lock",
				"rotateLog",
				"createDB",
				"mkdirAll:cache",
				"mkdirAll:repos",
				"execute",
			},
		},
		{
			desc: "listrepos without the admin check loads googet.conf first",
			root: func(t *testing.T) string {
				root := t.TempDir()
				createTestDB(t, root)
				return root
			},
			args:     []string{"listrepos"},
			wantCode: 0,
			want:     []string{"loadConf", "execute"},
		},
		{
			desc: "installed without the admin check loads googet.conf first",
			root: func(t *testing.T) string {
				root := t.TempDir()
				createTestDB(t, root)
				return root
			},
			args:     []string{"installed", "-format=json"},
			wantCode: 0,
			want:     []string{"loadConf", "execute"},
		},
		{
			desc:  "elevated installed uses lock-free read-only path",
			admin: true,
			root: func(t *testing.T) string {
				root := t.TempDir()
				createTestDB(t, root)
				return root
			},
			args:     []string{"installed", "-format=json"},
			wantCode: 0,
			want:     []string{"loadConf", "execute"},
		},
		{
			desc:     "failed admin check doesn't load googet.conf",
			root:     func(t *testing.T) string { return t.TempDir() },
			args:     []string{"install", "foo"},
			wantCode: 1,
			want:     []string{"isAdmin"},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			if tc.elevated {
				skipUnlessElevatedOnWindows(t)
			}
			args := append([]string{"-root", tc.root(t), "-system_log=false", "-noconfirm"}, tc.args...)
			res := runGoogetSplit(t, tc.admin, args...)
			if res.code != tc.wantCode {
				t.Errorf("googet %q exit code = %d, want %d; output:\n%s", tc.args, res.code, tc.wantCode, res.output())
			}
			if diff := cmp.Diff(tc.want, res.trace); diff != "" {
				t.Errorf("googet %q calls mismatch (-want +got):\n%s\noutput:\n%s", tc.args, diff, res.output())
			}
		})
	}
}

func TestRunQuarantinesUntrustedConfAndRepo(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("googet checks the files in its root only on Windows")
	}
	if system.IsAdmin() != nil {
		if os.Getenv("GITHUB_ACTIONS") != "" {
			t.Fatal("this test needs an elevated process")
		}
		t.Skip("this test needs an elevated process")
	}
	root := filepath.Join(t.TempDir(), "googet")
	args := []string{"-root", root, "-system_log=false", "-noconfirm", "clean"}
	if code, out := runGooget(t, true, args...); code != 0 {
		t.Fatalf("googet clean on a new root exit code = %d, want 0; output:\n%s", code, out)
	}
	conf := filepath.Join(root, "googet.conf")
	repos := filepath.Join(root, "repos")
	repoFile := filepath.Join(repos, "x.repo")
	for p, data := range map[string]string{conf: "lockfilemaxage: 1h\n", repoFile: "- name: x\n  url: https://example.com/x\n"} {
		if err := os.WriteFile(p, []byte(data), 0666); err != nil {
			t.Fatal(err)
		}
		// icacls enables the restore privilege to set another owner.
		if out, err := exec.Command("icacls", p, "/setowner", "*S-1-5-32-545").CombinedOutput(); err != nil {
			t.Fatalf("icacls %q /setowner: %v\n%s", p, err, out)
		}
	}
	if rfs, err := repo.ConfigFiles(repos); err != nil || len(rfs) != 1 {
		t.Fatalf("precondition: repo.ConfigFiles(%q) = %v, %v; want x.repo", repos, rfs, err)
	}

	res := runGoogetSplit(t, true, args...)
	if res.code != 1 {
		t.Errorf("googet clean with untrusted files exit code = %d, want 1; output:\n%s", res.code, res.output())
	}
	out := res.output()
	calls := res.trace
	for _, forbidden := range []string{"loadConf", "createDB", "mkdirAll:cache", "mkdirAll:repos", "execute"} {
		for _, got := range calls {
			if got == forbidden {
				t.Errorf("googet clean with untrusted conf called %q, want it skipped; calls: %q", forbidden, calls)
			}
		}
	}
	for _, p := range []string{conf, repoFile} {
		if !strings.Contains(out, p) {
			t.Errorf("googet clean output doesn't mention %q:\n%s", p, out)
		}
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%q still exists (Lstat error: %v)", p, err)
		}
		if m, _ := filepath.Glob(p + ".untrusted-*"); len(m) != 1 {
			t.Errorf("renamed copies of %q = %q, want one", p, m)
		}
	}
	if rfs, err := repo.ConfigFiles(repos); err != nil || len(rfs) != 0 {
		t.Errorf("repo.ConfigFiles(%q) = %v, %v; want no repo files", repos, rfs, err)
	}
	if log, err := os.ReadFile(filepath.Join(root, "googet.log")); err != nil || !strings.Contains(string(log), conf) {
		t.Errorf("googet.log = %q, %v; want it to mention %q", log, err, conf)
	}

	if code, out := runGooget(t, true, args...); code != 0 {
		t.Errorf("googet clean after the files were renamed exit code = %d, want 0; output:\n%s", code, out)
	}
}

func recordedLockAge(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), lockAgePrefix); ok {
			return v
		}
	}
	return ""
}

func TestRunConfQuarantineSkipsLoadConfAndLogsFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "googet")
	if err := os.MkdirAll(root, 0774); err != nil {
		t.Fatal(err)
	}
	// Leave a googet.conf with a custom lockfilemaxage in place; because
	// checkEntries reports a pre-lock failure, LoadConf must not be called.
	if err := os.WriteFile(filepath.Join(root, "googet.conf"), []byte("lockfilemaxage: 1m\n"), 0666); err != nil {
		t.Fatal(err)
	}
	res := runGoogetSplitEnv(t, true, []string{
		childPrepareModeEnv + "=created",
		childCheckModeEnv + "=lock-fail",
		childRecordLockAgeEnv + "=1",
	}, "-root", root, "-system_log=false", "-noconfirm", "clean")
	out := res.output()
	if res.code != 1 {
		t.Errorf("exit code = %d, want 1; output:\n%s", res.code, out)
	}
	wantCalls := []string{
		"isAdmin",
		"setDefaultOwner",
		"prepareRoot:repos,cache",
		"checkEntries:pre-lock",
		"obtainLock",
		"checkEntries:post-lock",
		"rotateLog",
	}
	if diff := cmp.Diff(wantCalls, res.trace); diff != "" {
		t.Errorf("call order mismatch (-want +got):\n%s\noutput:\n%s", diff, out)
	}
	if got := recordedLockAge(out); got != (24 * time.Hour).String() {
		t.Errorf("obtainLock maxAge = %q, want default %q when conf failed check", got, (24 * time.Hour).String())
	}
	logBytes, err := os.ReadFile(filepath.Join(root, "googet.log"))
	if err != nil {
		t.Fatalf("reading googet.log: %v", err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "Removed or renamed entries in the googet root") {
		t.Errorf("googet.log missing change warning; got:\n%s", logText)
	}
	if !strings.Contains(logText, "googet.conf.untrusted-1") {
		t.Errorf("googet.log missing quarantine failure; got:\n%s", logText)
	}
	if _, err := os.Lstat(filepath.Join(root, "googet.db")); !os.IsNotExist(err) {
		t.Errorf("googet.db was created after pre-lock entry check failure (Lstat error: %v)", err)
	}
}

func TestRunHonorsLockFileMaxAgeFromTrustedConf(t *testing.T) {
	root := filepath.Join(t.TempDir(), "googet")
	if err := os.MkdirAll(root, 0774); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "googet.conf"), []byte("lockfilemaxage: 42m\n"), 0666); err != nil {
		t.Fatal(err)
	}
	code, out := runGoogetEnv(t, true, []string{
		childPrepareModeEnv + "=created",
		childCheckModeEnv + "=ok",
		childRecordLockAgeEnv + "=1",
	}, "-root", root, "-system_log=false", "-noconfirm", "clean")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; output:\n%s", code, out)
	}
	if got := recordedLockAge(out); got != (42 * time.Minute).String() {
		t.Errorf("obtainLock maxAge = %q, want %q from googet.conf", got, (42 * time.Minute).String())
	}
}

func TestRunPostLockFailureAndCheckErrorsStopEarly(t *testing.T) {
	for _, tc := range []struct {
		desc        string
		prepareMode string
		mode        string
		wantCalls   []string
		wantLog     string
		wantOut     string
	}{
		{
			desc:        "post-lock failure logs error and exits before createDB",
			prepareMode: "created",
			mode:        "post-fail",
			wantCalls: []string{
				"isAdmin",
				"setDefaultOwner",
				"prepareRoot:repos,cache",
				"checkEntries:pre-lock",
				"loadConf",
				"obtainLock",
				"checkEntries:post-lock",
				"rotateLog",
			},
			wantLog: "has an untrusted owner",
		},
		{
			desc:        "pre-lock check error stops before loadConf and obtainLock and still logs root repair",
			prepareMode: "repaired",
			mode:        "lock-err",
			wantCalls: []string{
				"isAdmin",
				"setDefaultOwner",
				"prepareRoot:repos,cache",
				"checkEntries:pre-lock",
			},
			wantOut: "Reset the permissions of the googet root",
		},
		{
			desc:        "post-lock check error stops before rotateLog and createDB and still logs root repair",
			prepareMode: "repaired",
			mode:        "post-err",
			wantCalls: []string{
				"isAdmin",
				"setDefaultOwner",
				"prepareRoot:repos,cache",
				"checkEntries:pre-lock",
				"loadConf",
				"obtainLock",
				"checkEntries:post-lock",
			},
			wantOut: "Reset the permissions of the googet root",
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "googet")
			res := runGoogetSplitEnv(t, true, []string{
				childPrepareModeEnv + "=" + tc.prepareMode,
				childCheckModeEnv + "=" + tc.mode,
			}, "-root", root, "-system_log=false", "-noconfirm", "listrepos")
			out := res.output()
			if res.code != 1 {
				t.Errorf("exit code = %d, want 1; output:\n%s", res.code, out)
			}
			if diff := cmp.Diff(tc.wantCalls, res.trace); diff != "" {
				t.Errorf("call order mismatch (-want +got):\n%s\noutput:\n%s", diff, out)
			}
			if tc.wantLog != "" {
				logBytes, err := os.ReadFile(filepath.Join(root, "googet.log"))
				if err != nil {
					t.Fatalf("reading googet.log: %v", err)
				}
				if !strings.Contains(string(logBytes), tc.wantLog) {
					t.Errorf("googet.log = %q, want it to contain %q", logBytes, tc.wantLog)
				}
			}
			if tc.wantOut != "" && !strings.Contains(out, tc.wantOut) {
				t.Errorf("output = %q, want it to contain %q", out, tc.wantOut)
			}
			if _, err := os.Lstat(filepath.Join(root, "googet.db")); !os.IsNotExist(err) {
				t.Errorf("googet.db was created despite %s (Lstat error: %v)", tc.mode, err)
			}
		})
	}
}

// fixtureRoot returns a googet root whose database has package A and package
// B, which depends on A.
func fixtureRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	db, err := googetdb.NewDB(filepath.Join(root, "googet.db"))
	if err != nil {
		t.Fatalf("googetdb.NewDB: %v", err)
	}
	state := client.GooGetState{
		{PackageSpec: &goolib.PkgSpec{Name: "A", Arch: "noarch", Version: "1.0.0@1"}},
		{PackageSpec: &goolib.PkgSpec{Name: "B", Arch: "noarch", Version: "1.0.0@1", PkgDependencies: map[string]string{"A": "1.0.0@1"}}},
	}
	if err := db.WriteStateToDB(state); err != nil {
		db.Close()
		t.Fatalf("db.WriteStateToDB: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}
	// Backdate the database so that any later write moves its mtime forward,
	// whatever the filesystem's timestamp granularity.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(root, "googet.db"), old, old); err != nil {
		t.Fatalf("os.Chtimes: %v", err)
	}
	return root
}

// rootSnapshot records the googet root's file names and the database's
// bytes and modification time.
type rootSnapshot struct {
	names   []string
	db      []byte
	dbMtime time.Time
}

func snapshotRoot(t *testing.T, root string) rootSnapshot {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var s rootSnapshot
	for _, e := range entries {
		s.names = append(s.names, e.Name())
	}
	dbFile := filepath.Join(root, "googet.db")
	if s.db, err = os.ReadFile(dbFile); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	s.dbMtime = fi.ModTime()
	return s
}

// installed reports whether package name is in the database under root.
func installed(t *testing.T, root, name string) bool {
	t.Helper()
	db, err := googetdb.NewDB(filepath.Join(root, "googet.db"))
	if err != nil {
		t.Fatalf("googetdb.NewDB: %v", err)
	}
	defer db.Close()
	ps, err := db.FetchPkg(goolib.PackageInfo{Name: name, Arch: "noarch"})
	if err != nil {
		t.Fatalf("db.FetchPkg: %v", err)
	}
	return ps.PackageSpec != nil
}

// TestClassifyCommands pins each registered command's unelevated policy:
// which of its flags make cli.Classify return UnelevatedRun. How Classify
// parses flags is tested in package cli.
func TestClassifyCommands(t *testing.T) {
	for _, tc := range []struct {
		args string
		want cli.Class
	}{
		{"installed", cli.UnelevatedRun},
		{"installed -info A", cli.UnelevatedRun},
		{"listrepos", cli.UnelevatedRun},
		{"remove -dry_run pkg", cli.UnelevatedRun},
		{"remove pkg", cli.Privileged},
		{"available", cli.UnelevatedRun},
		{"available -info pkg", cli.UnelevatedRun},
		{"latest pkg", cli.UnelevatedRun},
		{"latest -compare -json pkg", cli.UnelevatedRun},
		{"update -dry_run", cli.UnelevatedRun},
		{"update", cli.Privileged},
		{"install -dry_run pkg", cli.UnelevatedRun},
		{"install -dry_run -db_only pkg", cli.UnelevatedRun},
		{"install pkg", cli.Privileged},
		{"install -dry_run -reinstall pkg", cli.Privileged},
		{"install -reinstall -dry_run pkg", cli.Privileged},
		{"install -dry_run -redownload pkg", cli.Privileged},
		{"install -dry_run -reinstall=false pkg", cli.UnelevatedRun},
		{"download pkg", cli.Privileged},
		{"download -download_dir x pkg", cli.Privileged},
		{"check", cli.Privileged},
		{"check -dry_run", cli.Privileged},
		{"verify pkg", cli.Privileged},
		{"verify -skip_files pkg", cli.Privileged},
		{"clean", cli.Privileged},
		{"clean -all", cli.Privileged},
		{"addrepo -dry_run name https://example.com/repo", cli.UnelevatedRun},
		{"addrepo -dry_run -priority 1500 -file x.repo name https://example.com/repo", cli.UnelevatedRun},
		{"addrepo name https://example.com/repo", cli.Privileged},
		{"rmrepo -dry_run name", cli.UnelevatedRun},
		{"rmrepo name", cli.Privileged},
	} {
		t.Run(tc.args, func(t *testing.T) {
			if got, _, _ := cli.Classify(subcommands.DefaultCommander, strings.Fields(tc.args)); got != tc.want {
				t.Errorf("Classify(%q) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

// TestAllowUnelevatedAllowlist pins the sets of registered commands that
// implement cli.AllowUnelevated and cli.LockFree, so adding one is a visible,
// reviewed change.
func TestAllowUnelevatedAllowlist(t *testing.T) {
	wantAllow := []string{"addrepo", "available", "install", "installed", "latest", "listrepos", "remove", "rmrepo", "update"}
	wantLockFree := []string{"installed", "listrepos"}
	var gotAllow, gotLockFree []string
	subcommands.DefaultCommander.VisitCommands(func(_ *subcommands.CommandGroup, c subcommands.Command) {
		if _, ok := c.(cli.AllowUnelevated); ok {
			gotAllow = append(gotAllow, c.Name())
		}
		if _, ok := c.(cli.LockFree); ok {
			gotLockFree = append(gotLockFree, c.Name())
		}
	})
	slices.Sort(gotAllow)
	slices.Sort(gotLockFree)
	if !slices.Equal(gotAllow, wantAllow) {
		t.Errorf("commands implementing cli.AllowUnelevated = %q, want %q", gotAllow, wantAllow)
	}
	if !slices.Equal(gotLockFree, wantLockFree) {
		t.Errorf("commands implementing cli.LockFree = %q, want %q", gotLockFree, wantLockFree)
	}
}

// TestRunUsageOnly checks that runs that can only print usage or a parse
// error exit with a usage error before the root check, the admin check and
// the lock, with or without a googet root.
func TestRunUsageOnly(t *testing.T) {
	for _, tc := range [][]string{
		{"install", "-h"},
		{"install", "-help"},
		{"install", "-bogus"},
		{"remove", "-dry_run=maybe", "A"},
		{"nosuchcmd"},
		{"REMOVE", "-dry_run", "A"},
	} {
		t.Run(strings.Join(tc, " "), func(t *testing.T) {
			check := func(t *testing.T, res runResult) {
				t.Helper()
				if res.code != int(subcommands.ExitUsageError) {
					t.Errorf("googet %q exit code = %d, want %d; output:\n%s", tc, res.code, subcommands.ExitUsageError, res.output())
				}
				if len(res.trace) != 0 {
					t.Errorf("googet %q called run() steps %v, want none", tc, res.trace)
				}
				if res.stderr == "" {
					t.Errorf("googet %q printed nothing on stderr, want usage or a parse error", tc)
				}
			}
			t.Run("no root", func(t *testing.T) {
				check(t, runGoogetSplit(t, false, tc...))
			})
			t.Run("missing root", func(t *testing.T) {
				root := filepath.Join(t.TempDir(), "googet")
				check(t, runGoogetSplit(t, false, append([]string{"-root", root}, tc...)...))
				if _, err := os.Lstat(root); !os.IsNotExist(err) {
					t.Errorf("googet %q created the root %q (Lstat error: %v)", tc, root, err)
				}
			})
			t.Run("existing root", func(t *testing.T) {
				root := fixtureRoot(t)
				before := snapshotRoot(t, root)
				check(t, runGoogetSplit(t, false, append([]string{"-root", root}, tc...)...))
				after := snapshotRoot(t, root)
				if !slices.Equal(after.names, before.names) {
					t.Errorf("root files changed from %q to %q", before.names, after.names)
				}
				if !bytes.Equal(after.db, before.db) || !after.dbMtime.Equal(before.dbMtime) {
					t.Error("googet.db changed, want its bytes and mtime unchanged")
				}
			})
		})
	}
}

// TestRunRemoveDryRunUnprivileged checks that remove -dry_run runs without
// the lock when the admin check fails, and leaves the googet root untouched.
func TestRunRemoveDryRunUnprivileged(t *testing.T) {
	root := fixtureRoot(t)
	before := snapshotRoot(t, root)

	res := runGoogetSplit(t, false, "-root", root, "remove", "-dry_run", "A")

	if res.code != 0 {
		t.Errorf("googet remove -dry_run A exited %d, want 0; stderr:\n%s", res.code, res.stderr)
	}
	if !strings.Contains(res.stdout, "B.noarch") || !strings.Contains(res.stdout, "Dry run") {
		t.Errorf("googet remove -dry_run A printed %q, want the dry-run list naming B", res.stdout)
	}
	// Without -verbose, the logger set up for this path prints nothing.
	if res.stderr != "" {
		t.Errorf("googet remove -dry_run A wrote %q to stderr, want nothing without -verbose", res.stderr)
	}
	if diff := cmp.Diff([]string{"isAdmin", "loadConf", "execute"}, res.trace); diff != "" {
		t.Errorf("run() steps mismatch (-want +got), want only the failed admin check and unelevated run:\n%s", diff)
	}
	after := snapshotRoot(t, root)
	if !slices.Equal(after.names, before.names) {
		t.Errorf("root files changed from %q to %q; want no log, lock, journal, cache or repo files", before.names, after.names)
	}
	if !bytes.Equal(after.db, before.db) || !after.dbMtime.Equal(before.dbMtime) {
		t.Error("googet.db changed, want its bytes and mtime unchanged")
	}
}

// TestRunRemoveUnprivileged checks that a remove that isn't a dry run still
// goes through the admin check and stops when it fails.
func TestRunRemoveUnprivileged(t *testing.T) {
	root := fixtureRoot(t)

	res := runGoogetSplit(t, false, "-root", root, "remove", "A")

	if res.code != 1 {
		t.Errorf("googet remove A exited %d, want 1; stderr:\n%s", res.code, res.stderr)
	}
	if diff := cmp.Diff([]string{"isAdmin"}, res.trace); diff != "" {
		t.Errorf("run() steps mismatch (-want +got), want only the failed admin check:\n%s", diff)
	}
	if !installed(t, root, "A") {
		t.Error("package A was removed, want it still installed")
	}
}

// TestRunRemovePrivileged checks that run() marks the context as privileged
// once the admin check and the lock succeed, so remove still removes.
func TestRunRemovePrivileged(t *testing.T) {
	skipUnlessElevatedOnWindows(t)
	root := fixtureRoot(t)

	res := runGoogetSplit(t, true, "-root", root, "-noconfirm", "-system_log=false", "remove", "-db_only", "B")

	if res.code != 0 {
		t.Errorf("googet remove -db_only B with privileges exited %d, want 0; stderr:\n%s", res.code, res.stderr)
	}
	want := []string{
		"isAdmin",
		"setDefaultOwner",
		"prepareRoot:repos,cache",
		"checkEntries:pre-lock",
		"loadConf",
		"obtainLock",
		"checkEntries:post-lock",
		"rotateLog",
		"createDB",
		"mkdirAll:cache",
		"mkdirAll:repos",
		"execute",
	}
	if diff := cmp.Diff(want, res.trace); diff != "" {
		t.Errorf("run() steps mismatch (-want +got):\n%s", diff)
	}
	if installed(t, root, "B") {
		t.Error("package B is still installed, want it removed")
	}
}

// logCapture collects what the logger writes, for in-process tests.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// take returns what was logged since the last call and clears it.
func (c *logCapture) take() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.buf.String()
	c.buf.Reset()
	return s
}

var (
	capturedLogsOnce sync.Once
	capturedLogs     = &logCapture{}
)

// captureLogs makes the default logger write to capturedLogs. The logger
// keeps the first Init, so this works only if nothing in this test process
// initialized it before.
func captureLogs() *logCapture {
	capturedLogsOnce.Do(func() { logger.Init("GooGet", false, false, capturedLogs) })
	capturedLogs.take()
	return capturedLogs
}

// registeredCommand returns the command registered under name, as
// subcommands.Commander.Execute finds it.
func registeredCommand(t *testing.T, name string) subcommands.Command {
	t.Helper()
	var cmd subcommands.Command
	subcommands.DefaultCommander.VisitCommands(func(_ *subcommands.CommandGroup, c subcommands.Command) {
		if cmd == nil && c.Name() == name {
			cmd = c
		}
	})
	if cmd == nil {
		t.Fatalf("command %q isn't registered", name)
	}
	return cmd
}

// captureOutput runs f with os.Stdout and os.Stderr redirected to a
// temporary file, and returns what f wrote to them.
func captureOutput(t *testing.T, f func()) string {
	t.Helper()
	tmp, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = tmp, tmp
	f()
	os.Stdout, os.Stderr = oldOut, oldErr
	b, err := os.ReadFile(tmp.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestExecuteRefusesUnelevatedFirst runs registered commands' Execute
// without the privileged marker, with flags that their AllowUnelevated
// doesn't allow or, for a command that doesn't implement it, any flags,
// against a root that has no database, cache or repos. Each must print
// exactly one line, its refusal, before it opens the database, builds
// sources or fetches anything, and create nothing.
func TestExecuteRefusesUnelevatedFirst(t *testing.T) {
	logs := captureLogs()
	for _, args := range [][]string{
		{"install", "-dry_run", "-reinstall", "pkg"},
		{"install", "-dry_run", "-redownload", "-reinstall", "pkg"},
		{"install", "pkg"},
		{"update"},
		{"update", "-dry_run=false"},
		{"download", "pkg"},
		{"remove", "pkg"},
		{"check"},
		{"clean", "-all"},
		{"verify", "pkg"},
		{"addrepo", "name", "https://example.com/repo"},
		{"rmrepo", "name"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			root := t.TempDir()
			if err := settings.Initialize(root, false); err != nil {
				t.Fatalf("settings.Initialize: %v", err)
			}
			cmd := registeredCommand(t, args[0])
			fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
			cmd.SetFlags(fs)
			if err := fs.Parse(args[1:]); err != nil {
				t.Fatalf("parsing %q: %v", args, err)
			}
			var got subcommands.ExitStatus
			printed := captureOutput(t, func() { got = cmd.Execute(context.Background(), fs) })
			if got != subcommands.ExitFailure {
				t.Errorf("unprivileged Execute(%q) = %v, want %v", args, got, subcommands.ExitFailure)
			}
			// The logger writes to logs and to the stderr it saw at Init,
			// which captureOutput doesn't capture, so nothing is counted
			// twice.
			out := strings.TrimSpace(logs.take() + printed)
			if lines := strings.Split(out, "\n"); len(lines) != 1 || !strings.Contains(out, "requires administrator privileges") {
				t.Errorf("unprivileged Execute(%q) printed %q, want exactly one line, the refusal", args, out)
			}
			if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
				t.Errorf("unprivileged Execute(%q) left %v in the root (error %v), want nothing", args, entries, err)
			}
		})
	}
}

// readOnlyRoot returns fixtureRoot's root with a googet.conf that allows HTTP
// repos, a repos folder naming a repo served by a test server, and a stale
// cache entry for that repo. The repo
// has A 2.0.0@1, an update for the installed A, and C 1.0.0@1. Everything
// under the root is backdated, so any write moves an mtime.
func readOnlyRoot(t *testing.T) string {
	t.Helper()
	specs := []goolib.RepoSpec{
		{Source: "A.noarch.2.0.0@1.goo", PackageSpec: &goolib.PkgSpec{Name: "A", Arch: "noarch", Version: "2.0.0@1"}},
		{Source: "C.noarch.1.0.0@1.goo", PackageSpec: &goolib.PkgSpec{Name: "C", Arch: "noarch", Version: "1.0.0@1"}},
	}
	j, err := json.Marshal(specs)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/index" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(j)
	}))
	t.Cleanup(srv.Close)

	root := fixtureRoot(t)
	for _, d := range []string{"repos", "cache"} {
		if err := os.Mkdir(filepath.Join(root, d), 0774); err != nil {
			t.Fatal(err)
		}
	}
	cacheBase := filepath.Join("cache", fmt.Sprintf("%x", sha256.Sum256([]byte(srv.URL))))
	files := map[string]string{
		"googet.conf":                       "allowunsafeurl: true\n",
		filepath.Join("repos", "test.repo"): fmt.Sprintf("- name: test\n  url: %s\n", srv.URL),
		cacheBase + ".rs":                   "[]",
		cacheBase + ".url":                  srv.URL,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0664); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, p := range append(slices.Collect(maps.Keys(files)), "repos", "cache", ".") {
		if err := os.Chtimes(filepath.Join(root, p), old, old); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// TestRunUnelevatedReadsLeaveRootUnchanged runs the read-only commands
// unelevated, with a failing admin check, against a root with a stale repo
// index cache. Each must succeed without taking the lock, write no
// googet.log and leave every name, byte and mtime under the root unchanged.
// Only the cli.LockFree commands skip the admin check too.
func TestRunUnelevatedReadsLeaveRootUnchanged(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		wantOut  string
		lockFree bool
	}{
		{args: []string{"available"}, wantOut: "C.noarch"},
		{args: []string{"latest", "A"}, wantOut: "2.0.0@1"},
		{args: []string{"latest", "-compare", "A"}, wantOut: "2.0.0@1"},
		{args: []string{"update", "-dry_run"}, wantOut: "Dry run"},
		{args: []string{"install", "-dry_run", "C"}, wantOut: "C.noarch"},
		{args: []string{"installed"}, wantOut: "A.noarch", lockFree: true},
		{args: []string{"listrepos"}, wantOut: "test", lockFree: true},
		{args: []string{"addrepo", "-dry_run", "new", "https://example.com/new"}, wantOut: "Dry run: Would add repo"},
		{args: []string{"rmrepo", "-dry_run", "test"}, wantOut: "Dry run: Would remove repo"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			root := readOnlyRoot(t)
			before := testutil.TreeSnapshot(t, root)
			res := runGoogetSplit(t, false, append([]string{"-root", root, "-noconfirm"}, tc.args...)...)
			if res.code != 0 {
				t.Errorf("unelevated googet %q exit code = %d, want 0; output:\n%s", tc.args, res.code, res.output())
			}
			if !strings.Contains(res.stdout, tc.wantOut) {
				t.Errorf("unelevated googet %q printed %q, want it to contain %q", tc.args, res.stdout, tc.wantOut)
			}
			wantSteps := []string{"isAdmin", "loadConf", "execute"}
			if tc.lockFree {
				wantSteps = []string{"loadConf", "execute"}
			}
			if diff := cmp.Diff(wantSteps, res.trace); diff != "" {
				t.Errorf("unelevated googet %q run() steps mismatch (-want +got):\n%s", tc.args, diff)
			}
			if diff := cmp.Diff(before, testutil.TreeSnapshot(t, root)); diff != "" {
				t.Errorf("unelevated googet %q changed the root (-before +after):\n%s", tc.args, diff)
			}
		})
	}
}

// TestRunUnelevatedWritesStayPrivileged checks that commands and flags that
// write or run package code still go through the admin check unelevated, and
// that the failed check leaves the root unchanged.
func TestRunUnelevatedWritesStayPrivileged(t *testing.T) {
	const dryRunHint = "use -dry_run to preview"
	for _, tc := range []struct {
		args []string
		// wantHint is whether the failed admin check says to use -dry_run,
		// which only helps when a dry run of the same command line runs
		// unelevated.
		wantHint bool
	}{
		{args: []string{"update"}, wantHint: true},
		{args: []string{"install", "C"}, wantHint: true},
		{args: []string{"install", "-dry_run", "-reinstall", "A"}},
		{args: []string{"install", "-dry_run", "-redownload", "-reinstall", "A"}},
		{args: []string{"install", "-reinstall", "A"}},
		{args: []string{"remove", "A"}, wantHint: true},
		{args: []string{"download", "C"}},
		{args: []string{"check"}},
		{args: []string{"check", "-dry_run"}},
		{args: []string{"verify", "A"}},
		{args: []string{"clean"}},
		{args: []string{"addrepo", "new", "https://example.com/new"}, wantHint: true},
		{args: []string{"rmrepo", "test"}, wantHint: true},
	} {
		args := tc.args
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			root := readOnlyRoot(t)
			before := testutil.TreeSnapshot(t, root)
			res := runGoogetSplit(t, false, append([]string{"-root", root, "-noconfirm"}, args...)...)
			if res.code != 1 {
				t.Errorf("unelevated googet %q exit code = %d, want 1; output:\n%s", args, res.code, res.output())
			}
			if diff := cmp.Diff([]string{"isAdmin"}, res.trace); diff != "" {
				t.Errorf("unelevated googet %q run() steps mismatch (-want +got), want only the failed admin check:\n%s", args, diff)
			}
			if gotHint := strings.Contains(res.stderr, dryRunHint); gotHint != tc.wantHint {
				t.Errorf("unelevated googet %q printed %q; says %q: %v, want %v", args, res.stderr, dryRunHint, gotHint, tc.wantHint)
			}
			if diff := cmp.Diff(before, testutil.TreeSnapshot(t, root)); diff != "" {
				t.Errorf("unelevated googet %q changed the root (-before +after):\n%s", args, diff)
			}
		})
	}
}

// TestRunElevatedAllowUnelevated checks elevated runs of commands that may
// run unelevated, against a root with a stale repo index cache. A
// cli.LockFree command still runs without the admin check, the lock and
// googet.log. Any other command takes the privileged path: the admin check
// passes, it takes the lock, writes googet.log and, if it reads the index,
// refreshes the stale cache.
func TestRunElevatedAllowUnelevated(t *testing.T) {
	privilegedSteps := []string{
		"isAdmin",
		"setDefaultOwner",
		"prepareRoot:repos,cache",
		"checkEntries:pre-lock",
		"loadConf",
		"obtainLock",
		"checkEntries:post-lock",
		"rotateLog",
		"createDB",
		"mkdirAll:cache",
		"mkdirAll:repos",
		"execute",
	}
	for _, tc := range []struct {
		args        []string
		wantOut     string
		privileged  bool
		wantRefresh bool
	}{
		{args: []string{"remove", "-dry_run", "A"}, wantOut: "Dry run", privileged: true},
		{args: []string{"latest", "A"}, wantOut: "2.0.0@1", privileged: true, wantRefresh: true},
		{args: []string{"update", "-dry_run"}, wantOut: "Dry run", privileged: true, wantRefresh: true},
		{args: []string{"available"}, wantOut: "C.noarch", privileged: true, wantRefresh: true},
		{args: []string{"install", "-dry_run", "C"}, wantOut: "C.noarch", privileged: true, wantRefresh: true},
		{args: []string{"installed"}, wantOut: "A.noarch"},
		{args: []string{"listrepos"}, wantOut: "test"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			if tc.privileged {
				skipUnlessElevatedOnWindows(t)
			}
			root := readOnlyRoot(t)
			res := runGoogetSplit(t, true, append([]string{"-root", root, "-noconfirm", "-system_log=false"}, tc.args...)...)
			if res.code != 0 {
				t.Errorf("elevated googet %q exit code = %d, want 0; output:\n%s", tc.args, res.code, res.output())
			}
			if !strings.Contains(res.stdout, tc.wantOut) {
				t.Errorf("elevated googet %q printed %q, want it to contain %q", tc.args, res.stdout, tc.wantOut)
			}
			wantSteps := []string{"loadConf", "execute"}
			if tc.privileged {
				wantSteps = privilegedSteps
			}
			if diff := cmp.Diff(wantSteps, res.trace); diff != "" {
				t.Errorf("elevated googet %q run() steps mismatch (-want +got):\n%s", tc.args, diff)
			}
			_, err := os.Stat(filepath.Join(root, "googet.log"))
			if gotLog := err == nil; gotLog != tc.privileged {
				t.Errorf("elevated googet %q wrote googet.log: %v (Stat error: %v), want %v", tc.args, gotLog, err, tc.privileged)
			}
			caches, err := filepath.Glob(filepath.Join(root, "cache", "*.rs"))
			if err != nil || len(caches) != 1 {
				t.Fatalf("cache files = %q (error %v), want one", caches, err)
			}
			b, err := os.ReadFile(caches[0])
			if err != nil {
				t.Fatal(err)
			}
			if refreshed := string(b) != "[]"; refreshed != tc.wantRefresh {
				t.Errorf("elevated googet %q left the cache holding %q; refreshed: %v, want %v", tc.args, b, refreshed, tc.wantRefresh)
			}
		})
	}
}

// createTestDB creates an empty googet.db in root, which unelevated runs
// need.
func createTestDB(t *testing.T, root string) {
	t.Helper()
	db, err := googetdb.NewDB(filepath.Join(root, "googet.db"))
	if err != nil {
		t.Fatalf("creating test db: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("closing test db: %v", err)
	}
}

// makeHotJournal leaves root's googet.db as a writer that stopped in the
// middle of a transaction would: googet.db-journal holds the original pages
// and googet.db already holds some changed ones.
func makeHotJournal(t *testing.T, root string) {
	t.Helper()
	dbFile := filepath.Join(root, "googet.db")
	work := filepath.Join(t.TempDir(), "googet.db")
	b, err := os.ReadFile(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(work, b, 0644); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", work+"?_journal_mode=TRUNCATE")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// A tiny page cache makes SQLite write changed pages to the database
	// before the commit, after it has saved the original pages in the
	// journal.
	for _, q := range []string{"PRAGMA cache_size=1", "BEGIN IMMEDIATE", "CREATE TABLE fill (x BLOB)"} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for i := 0; i < 200; i++ {
		if _, err := conn.ExecContext(ctx, "INSERT INTO fill VALUES (randomblob(4096))"); err != nil {
			t.Fatal(err)
		}
	}
	for _, suffix := range []string{"", "-journal"} {
		b, err := os.ReadFile(work + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if len(b) == 0 {
			t.Fatalf("precondition: %s%s is empty in the middle of the transaction", work, suffix)
		}
		if err := os.WriteFile(dbFile+suffix, b, 0644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
}

// TestRunHotJournal checks installed, which always opens the database
// read-only, against a database with a journal left by an interrupted write.
// Elevated or not, it fails with the hint to run a command that takes the
// lock, and leaves the database and the journal as they were. An elevated
// update -dry_run then takes the lock, rolls the journal back and succeeds,
// and installed works again.
func TestRunHotJournal(t *testing.T) {
	for _, admin := range []bool{false, true} {
		t.Run(fmt.Sprintf("admin=%v", admin), func(t *testing.T) {
			root := readOnlyRoot(t)
			makeHotJournal(t, root)
			before := testutil.TreeSnapshot(t, root)
			args := []string{"-root", root, "-noconfirm", "-system_log=false"}
			res := runGoogetSplit(t, admin, append(args, "installed")...)
			if res.code == 0 {
				t.Errorf("googet installed with a hot journal exit code = 0, want an error; output:\n%s", res.output())
			}
			if !strings.Contains(res.output(), "googet update -dry_run") || !strings.Contains(res.output(), "lock") {
				t.Errorf("googet installed with a hot journal printed %q, want the hint to run a command that takes the lock", res.output())
			}
			if diff := cmp.Diff([]string{"loadConf", "execute"}, res.trace); diff != "" {
				t.Errorf("googet installed run() steps mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(before, testutil.TreeSnapshot(t, root)); diff != "" {
				t.Errorf("googet installed changed the root (-before +after):\n%s", diff)
			}
			if !admin {
				return
			}
			skipUnlessElevatedOnWindows(t)
			if res := runGoogetSplit(t, true, append(args, "update", "-dry_run")...); res.code != 0 {
				t.Fatalf("elevated googet update -dry_run exit code = %d, want 0; output:\n%s", res.code, res.output())
			}
			if res := runGoogetSplit(t, true, append(args, "installed")...); res.code != 0 || !strings.Contains(res.stdout, "A.noarch") {
				t.Errorf("googet installed after the rollback = %d, %q; want 0 and A.noarch", res.code, res.output())
			}
		})
	}
}

// TestDryRunAllowsUnelevated checks that dryRunAllowsUnelevated handles all
// flag spellings and positional arguments after "--".
func TestDryRunAllowsUnelevated(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{args: []string{"update"}, want: true},
		{args: []string{"install", "C"}, want: true},
		{args: []string{"install", "--", "-dry_run"}, want: true},
		{args: []string{"remove", "--", "-dry_run"}, want: true},
		{args: []string{"install", "-dry_run", "C"}, want: false},
		{args: []string{"install", "--dry_run", "C"}, want: false},
		{args: []string{"install", "-dry_run=true", "C"}, want: false},
		{args: []string{"install", "-reinstall", "A"}, want: false},
		{args: []string{"install", "-dry_run", "-reinstall", "A"}, want: false},
		{args: []string{"addrepo", "new", "https://example.com/new"}, want: true},
		{args: []string{"rmrepo", "test"}, want: true},
		{args: []string{"installed"}, want: false},
		{args: []string{"nosuchcmd"}, want: false},
		{args: nil, want: false},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			if got := dryRunAllowsUnelevated(subcommands.DefaultCommander, tc.args); got != tc.want {
				t.Errorf("dryRunAllowsUnelevated(%q) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

// TestRunUnelevatedMissingDB checks that when the googet root exists without
// googet.db, unelevated runs report the missing database instead of printing
// a -dry_run hint that would also fail.
func TestRunUnelevatedMissingDB(t *testing.T) {
	const dryRunHint = "use -dry_run to preview"
	for _, args := range [][]string{
		{"update"},
		{"update", "-dry_run"},
		{"install", "C"},
		{"install", "-dry_run", "C"},
		{"addrepo", "new", "https://example.com/new"},
		{"addrepo", "-dry_run", "new", "https://example.com/new"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			root := t.TempDir()
			before := testutil.TreeSnapshot(t, root)
			res := runGoogetSplit(t, false, append([]string{"-root", root, "-noconfirm"}, args...)...)
			if res.code != 1 {
				t.Errorf("unelevated googet %q exit code = %d, want 1; output:\n%s", args, res.code, res.output())
			}
			if diff := cmp.Diff([]string{"isAdmin"}, res.trace); diff != "" {
				t.Errorf("unelevated googet %q run() steps mismatch (-want +got), want only the failed admin check:\n%s", args, diff)
			}
			if !strings.Contains(res.stderr, "googet database") || !strings.Contains(res.stderr, "doesn't exist, run googet elevated first") {
				t.Errorf("unelevated googet %q stderr = %q, want missing database hint", args, res.stderr)
			}
			if strings.Contains(res.stderr, dryRunHint) {
				t.Errorf("unelevated googet %q stderr = %q, must not suggest %q when googet.db is missing", args, res.stderr, dryRunHint)
			}
			if diff := cmp.Diff(before, testutil.TreeSnapshot(t, root)); diff != "" {
				t.Errorf("unelevated googet %q changed the root (-before +after):\n%s", args, diff)
			}
		})
	}
}

func TestRunUntrustedStateFailsBeforeCreateDB(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("googet checks the files in its root only on Windows")
	}
	if system.IsAdmin() != nil {
		if os.Getenv("GITHUB_ACTIONS") != "" {
			t.Fatal("this test needs an elevated process")
		}
		t.Skip("this test needs an elevated process")
	}
	for _, name := range []string{"googet.state", "googet.state.bak"} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "googet")
			if _, err := system.PrepareRoot(root, []string{"repos", "cache"}); err != nil {
				t.Fatalf("PrepareRoot(%q): %v", root, err)
			}
			stateFile := filepath.Join(root, name)
			if err := os.WriteFile(stateFile, []byte("[]"), 0666); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("icacls", stateFile, "/setowner", "*S-1-5-32-545").CombinedOutput(); err != nil {
				t.Fatalf("icacls %q /setowner: %v\n%s", stateFile, err, out)
			}
			res := runGoogetSplit(t, true, "-root", root, "-system_log=false", "-noconfirm", "clean")
			if res.code != 1 {
				t.Errorf("exit code = %d, want 1; output:\n%s", res.code, res.output())
			}
			calls := res.trace
			for _, forbidden := range []string{"createDB", "mkdirAll:cache", "mkdirAll:repos", "execute"} {
				for _, got := range calls {
					if got == forbidden {
						t.Errorf("run with untrusted %s called %q, want it skipped; calls: %q", name, forbidden, calls)
					}
				}
			}
			if _, err := os.Lstat(filepath.Join(root, "googet.db")); !os.IsNotExist(err) {
				t.Errorf("googet.db was created from untrusted %s (Lstat error: %v)", name, err)
			}
			if got, err := os.ReadFile(stateFile); err != nil || string(got) != "[]" {
				t.Errorf("%s = %q, %v; want it left untouched", name, got, err)
			}
		})
	}
}
