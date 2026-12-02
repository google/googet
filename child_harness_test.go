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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/googet/v2/system"
)

// Environment variables that runGooget sets for the child process.
const (
	// runChildEnv, when set to "1", makes the test binary run googet's run()
	// with its arguments instead of the tests. run() registers flags on
	// flag.CommandLine and commands on subcommands.DefaultCommander, so each
	// run needs a fresh process.
	runChildEnv = "GOOGET_TEST_RUN_CHILD"
	// childAdminEnv, when set to "1", makes the child's admin check pass.
	// Otherwise the child behaves as an unelevated process.
	childAdminEnv = "GOOGET_TEST_CHILD_ADMIN"
	// childTraceEnv is a file path where the child appends one line per hook
	// call ("isAdmin", "prepareRoot", "obtainLock").
	childTraceEnv = "GOOGET_TEST_CHILD_TRACE"
	// childPrepareModeEnv overrides prepareRoot in the child process:
	// "fail" returns an error, "repaired" creates the root and returns a
	// repair report with a warning, "repair_conf" replaces an unreadable
	// googet.conf entry with a valid file, and "created" creates the root and
	// returns Created with a warning.
	childPrepareModeEnv = "GOOGET_TEST_CHILD_PREPARE_MODE"
	// childOwnerModeEnv overrides setDefaultOwner in the child process:
	// "fail" returns an error and "warn" returns a warning. Otherwise it
	// succeeds without changing the process token.
	childOwnerModeEnv = "GOOGET_TEST_CHILD_OWNER_MODE"
)

func TestMain(m *testing.M) {
	if os.Getenv(runChildEnv) == "1" {
		os.Exit(runChild())
	}
	os.Exit(m.Run())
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
	setDefaultOwner = func() (string, error) {
		appendTrace("setDefaultOwner")
		switch os.Getenv(childOwnerModeEnv) {
		case "fail":
			return "", errors.New("injected default owner failure")
		case "warn":
			return "injected default owner warning", nil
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
	obtainLock = func(lockFile string, maxAge time.Duration) (func(), error) {
		appendTrace("obtainLock")
		root := filepath.Dir(lockFile)
		if !isDir(root) {
			return nil, fmt.Errorf("googet root %q doesn't exist when taking the lock", root)
		}
		return system.ObtainLock(lockFile, maxAge)
	}
	return run(context.Background())
}

// runGooget runs googet with args in a child process and returns its exit
// code and combined output. The GooGetRoot environment variable is unset, so
// only -root sets the root.
func runGooget(t *testing.T, admin bool, args ...string) (int, string) {
	t.Helper()
	return runGoogetEnv(t, admin, nil, args...)
}

// runGoogetEnv is runGooget with extraEnv added to the child's environment.
func runGoogetEnv(t *testing.T, admin bool, extraEnv []string, args ...string) (int, string) {
	t.Helper()
	cmd := childCommand(admin, extraEnv, args)
	out, err := cmd.CombinedOutput()
	return childExitCode(t, args, err), string(out)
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
	cmd := childCommand(admin, env, args)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := childExitCode(t, args, cmd.Run())
	return runResult{code: code, stdout: stdout.String(), stderr: stderr.String(), trace: readTrace(t, trace)}
}

// childCommand returns the command that runs googet with args in a child
// process. The GooGetRoot environment variable is unset, so only -root sets
// the root.
func childCommand(admin bool, extraEnv, args []string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), strings.ToUpper(envVar)+"=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	// The race detector otherwise sleeps for a second before each exit.
	cmd.Env = append(cmd.Env, runChildEnv+"=1", "GORACE="+strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	if admin {
		cmd.Env = append(cmd.Env, childAdminEnv+"=1")
	}
	cmd.Env = append(cmd.Env, extraEnv...)
	return cmd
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
