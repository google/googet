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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/googet/v2/client"
	"github.com/google/googet/v2/googetdb"
	"github.com/google/googet/v2/goolib"
	"github.com/google/googet/v2/system"
)

// writeTestGoo creates a gzip-compressed .goo package at path containing
// files and returns its SHA256 checksum.
func writeTestGoo(t *testing.T, path string, files map[string]struct {
	mode int64
	body []byte
}) string {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: f.mode, Size: int64(len(f.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	return goolib.Checksum(bytes.NewReader(buf.Bytes()))
}

// TestRemoveKeptExtractionDirSurvivesRuns verifies that when a package's
// uninstall command fails, googet keeps the extraction directory and its log
// file and prints the log path, that subsequent unrelated lock-free and locked
// googet runs leave the kept directory and log intact, and that googet clean
// removes the extraction directory while keeping the cached package of the
// still-installed package.
func TestRemoveKeptExtractionDirSurvivesRuns(t *testing.T) {
	const argsEnv = "GOOGET_REMOVE_KEEP_ARGS"
	if raw := os.Getenv(argsEnv); raw != "" {
		var args []string
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			t.Fatalf("unmarshaling %s: %v", argsEnv, err)
		}
		os.Args = args
		os.Exit(run(context.Background()))
	}

	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("uninstall script execution is supported on Linux and Windows only")
	}
	if err := system.IsAdmin(); err != nil {
		t.Skipf("skipping locked googet integration test without elevation: %v", err)
	}

	runGooget := func(args ...string) (string, int) {
		t.Helper()
		raw, err := json.Marshal(append([]string{"googet"}, args...))
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestRemoveKeptExtractionDirSurvivesRuns$")
		cmd.Env = append(os.Environ(), argsEnv+"="+string(raw), "GORACE=atexit_sleep_ms=0")
		out, err := cmd.CombinedOutput()
		if err == nil {
			return string(out), 0
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), ee.ExitCode()
		}
		t.Fatalf("running googet %v: %v\noutput:\n%s", args, err, out)
		return "", -1
	}

	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		t.Fatal(err)
	}

	scriptName := "uninstall.sh"
	scriptBody := []byte("#!/bin/sh\necho uninstall failed >&2\nexit 1\n")
	logName := "googet_remove.log"
	if runtime.GOOS == "windows" {
		scriptName = "uninstall.cmd"
		scriptBody = []byte("@echo uninstall failed\r\n@exit /b 1\r\n")
		logName = "uninstall.cmd.log"
	}

	spec := &goolib.PkgSpec{
		Name:      "foo",
		Arch:      "noarch",
		Version:   "1.0.0@1",
		Uninstall: goolib.ExecFile{Path: scriptName},
	}
	specBytes, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	gooPath := filepath.Join(cacheDir, spec.String()+".goo")
	gooSum := writeTestGoo(t, gooPath, map[string]struct {
		mode int64
		body []byte
	}{
		scriptName:             {mode: 0755, body: scriptBody},
		spec.Name + ".pkgspec": {mode: 0644, body: specBytes},
	})

	installedFile := filepath.Join(root, "installed_foo.txt")
	fileData := []byte("installed content\n")
	if err := os.WriteFile(installedFile, fileData, 0644); err != nil {
		t.Fatal(err)
	}
	fileSum := goolib.Checksum(bytes.NewReader(fileData))

	dbPath := filepath.Join(root, "googet.db")
	db, err := googetdb.NewDB(dbPath)
	if err != nil {
		t.Fatalf("googetdb.NewDB: %v", err)
	}
	err = db.AddPkg(client.PackageState{
		PackageSpec:    spec,
		LocalPath:      gooPath,
		Checksum:       gooSum,
		InstalledFiles: map[string]string{installedFile: fileSum},
	})
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("seeding DB: add=%v close=%v", err, closeErr)
	}

	extractDir := filepath.Join(cacheDir, spec.String())
	logPath := filepath.Join(extractDir, logName)

	// Step 1: failed remove keeps the extraction dir, log, installed file and DB entry.
	out, code := runGooget("-root="+root, "-noconfirm", "-system_log=false", "remove", "foo")
	if code == 0 {
		t.Fatalf("googet remove foo exited 0, want non-zero\noutput:\n%s", out)
	}
	if !strings.Contains(out, logPath) {
		t.Errorf("googet remove foo output = %q, want kept log path %q", out, logPath)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("kept uninstall log %q missing after failed remove: %v", logPath, err)
	}
	if _, err := os.Stat(installedFile); err != nil {
		t.Errorf("installed file %q missing after failed remove: %v", installedFile, err)
	}

	// Step 2: lock-free googet installed leaves the kept extraction dir and log intact.
	out, code = runGooget("-root="+root, "-system_log=false", "installed")
	if code != 0 {
		t.Fatalf("googet installed exited %d, want 0\noutput:\n%s", code, out)
	}
	if !strings.Contains(out, "foo") {
		t.Errorf("googet installed output = %q, want package foo still installed", out)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Errorf("kept uninstall log %q missing after googet installed: %v", logPath, err)
	}

	// Step 3: locked googet verify leaves the kept extraction dir and log intact.
	out, code = runGooget("-root="+root, "-system_log=false", "verify", "foo")
	if code != 0 {
		t.Fatalf("googet verify foo exited %d, want 0\noutput:\n%s", code, out)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Errorf("kept uninstall log %q missing after googet verify: %v", logPath, err)
	}

	// Step 4: googet clean removes the kept extraction dir while keeping the cached .goo.
	out, code = runGooget("-root="+root, "-system_log=false", "clean")
	if code != 0 {
		t.Fatalf("googet clean exited %d, want 0\noutput:\n%s", code, out)
	}
	if _, err := os.Stat(extractDir); !os.IsNotExist(err) {
		t.Errorf("extraction dir %q still exists after googet clean (stat err = %v)", extractDir, err)
	}
	if _, err := os.Stat(gooPath); err != nil {
		t.Errorf("cached package %q removed by googet clean while foo is installed: %v", gooPath, err)
	}
}
