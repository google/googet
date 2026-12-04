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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunLogsRotationWarningAndSucceeds verifies that run() logs a warning and
// still succeeds, without truncating the live log, when log rotation cannot
// replace the oldest generation.
func TestRunLogsRotationWarningAndSucceeds(t *testing.T) {
	root := filepath.Join(t.TempDir(), "googet")
	if err := os.MkdirAll(root, 0774); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(root, "googet.log")
	f, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(logSize); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// Fill generations 1..logKeep-1 and place a non-empty directory at the
	// oldest slot so renaming generation logKeep-1 over it fails on every OS.
	for gen := 1; gen < logKeep; gen++ {
		name := rotatedLogName(logPath, gen)
		if err := os.WriteFile(name, []byte(filepath.Base(name)), 0644); err != nil {
			t.Fatal(err)
		}
	}
	oldest := rotatedLogName(logPath, logKeep)
	if err := os.MkdirAll(filepath.Join(oldest, "blocker"), 0755); err != nil {
		t.Fatal(err)
	}

	code, out := runGoogetEnv(t, true, []string{
		childPrepareModeEnv + "=created",
		childCheckModeEnv + "=ok",
	}, "-root", root, "-system_log=false", "-noconfirm", "clean")
	if code != 0 {
		t.Fatalf("googet clean exit code = %d, want 0 when log rotation fails\noutput:\n%s", code, out)
	}

	fi, err := os.Stat(logPath)
	if err != nil {
		t.Fatalf("live log missing after failed rotation: %v", err)
	}
	if fi.Size() <= logSize {
		t.Fatalf("live log size = %d, want > %d (appended, not truncated)", fi.Size(), logSize)
	}
	// Read only the appended tail past logSize to avoid allocating 25 MiB.
	lf, err := os.Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if _, err := lf.Seek(logSize, 0); err != nil {
		t.Fatal(err)
	}
	tail := make([]byte, fi.Size()-logSize)
	if _, err := lf.Read(tail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(tail), "Log rotation:") {
		t.Errorf("appended googet.log tail = %q, want a Log rotation warning", string(tail))
	}
	// Earlier generations must remain intact.
	for gen := 1; gen < logKeep; gen++ {
		name := rotatedLogName(logPath, gen)
		b, err := os.ReadFile(name)
		if err != nil || string(b) != filepath.Base(name) {
			t.Errorf("%s holds %q (err=%v), want %q", name, string(b), err, filepath.Base(name))
		}
	}
}

// TestRunRotationWarningWithEntryFailure verifies that when log rotation
// cannot replace the oldest generation and a post-lock entry check also fails,
// run() logs the entry failure followed by the rotation warning without
// losing rotated history or truncating the live log, and still exits 1 before
// creating the database.
func TestRunRotationWarningWithEntryFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "googet")
	if err := os.MkdirAll(root, 0774); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(root, "googet.log")
	f, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(logSize); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	for gen := 1; gen < logKeep; gen++ {
		name := rotatedLogName(logPath, gen)
		if err := os.WriteFile(name, []byte(filepath.Base(name)), 0644); err != nil {
			t.Fatal(err)
		}
	}
	oldest := rotatedLogName(logPath, logKeep)
	if err := os.MkdirAll(filepath.Join(oldest, "blocker"), 0755); err != nil {
		t.Fatal(err)
	}

	code, out := runGoogetEnv(t, true, []string{
		childPrepareModeEnv + "=created",
		childCheckModeEnv + "=post-fail",
	}, "-root", root, "-system_log=false", "-noconfirm", "clean")
	if code != 1 {
		t.Errorf("exit code = %d, want 1; output:\n%s", code, out)
	}
	fi, err := os.Stat(logPath)
	if err != nil {
		t.Fatalf("live log missing after failed rotation: %v", err)
	}
	if fi.Size() <= logSize {
		t.Fatalf("live log size = %d, want > %d (appended, not truncated)", fi.Size(), logSize)
	}
	lf, err := os.Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if _, err := lf.Seek(logSize, 0); err != nil {
		t.Fatal(err)
	}
	tailBytes := make([]byte, fi.Size()-logSize)
	if _, err := lf.Read(tailBytes); err != nil {
		t.Fatal(err)
	}
	tail := string(tailBytes)
	entryIdx := strings.Index(tail, "has an untrusted owner")
	rotIdx := strings.Index(tail, "Log rotation:")
	if entryIdx < 0 {
		t.Errorf("appended googet.log tail missing entry-check failure:\n%s", tail)
	}
	if rotIdx < 0 {
		t.Errorf("appended googet.log tail missing Log rotation warning:\n%s", tail)
	}
	if entryIdx >= 0 && rotIdx >= 0 && entryIdx > rotIdx {
		t.Errorf("expected entry-check report before rotation warning in googet.log:\n%s", tail)
	}
	for gen := 1; gen < logKeep; gen++ {
		name := rotatedLogName(logPath, gen)
		b, err := os.ReadFile(name)
		if err != nil || string(b) != filepath.Base(name) {
			t.Errorf("%s holds %q (err=%v), want %q", name, string(b), err, filepath.Base(name))
		}
	}
	if _, err := os.Lstat(filepath.Join(root, "googet.db")); !os.IsNotExist(err) {
		t.Errorf("googet.db was created after entry-check failure (Lstat error: %v)", err)
	}
}
