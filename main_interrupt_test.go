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
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/google/googet/v3/goolib"
)

// writeInterruptGoo writes a package whose install script sends SIGTERM to
// its parent, googet, and then hangs, and returns its path.
func writeInterruptGoo(t *testing.T, dir string) string {
	t.Helper()
	ps := goolib.PkgSpec{Name: "interrupt", Arch: "noarch", Version: "1.0.0", Install: goolib.ExecFile{Path: "install.sh"}}
	spec, err := json.Marshal(ps)
	if err != nil {
		t.Fatal(err)
	}
	script := []byte("#!/bin/sh\nkill -TERM $PPID\nsleep 10\n")
	path := filepath.Join(dir, ps.String()+".goo")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for _, e := range []struct {
		name string
		mode int64
		body []byte
	}{
		{"install.sh", 0755, script},
		{ps.Name + ".pkgspec", 0644, spec},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: e.mode, Size: int64(len(e.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []interface{ Close() error }{tw, gw, f} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// TestMainInterruptedReraises runs googet's main in a subprocess to install a
// package whose installer signals googet, and checks that googet finishes its
// cleanup (removing the lock file) and then dies from the signal.
func TestMainInterruptedReraises(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses a Linux install script and Unix signal forwarding")
	}
	const rootEnv, gooEnv = "GOOGET_INTERRUPT_ROOT", "GOOGET_INTERRUPT_GOO"
	if root := os.Getenv(rootEnv); root != "" {
		os.Args = []string{"googet", "-root=" + root, "-noconfirm", "-system_log=false", "install", os.Getenv(gooEnv)}
		main()
		return
	}

	root := t.TempDir()
	goo := writeInterruptGoo(t, t.TempDir())
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainInterruptedReraises$")
	cmd.Env = append(os.Environ(), rootEnv+"="+root, gooEnv+"="+goo, "GORACE=atexit_sleep_ms=0")
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("googet helper Wait() = %v, want *exec.ExitError\noutput:\n%s", err, out)
	}
	if ws := ee.Sys().(syscall.WaitStatus); !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Fatalf("googet helper exit status = %v, want killed by SIGTERM\noutput:\n%s", ee, out)
	}
	if _, err := os.Stat(filepath.Join(root, "googet.lock")); !os.IsNotExist(err) {
		t.Errorf("googet.lock still exists after the interrupted run (stat err = %v), want it removed before the signal is raised again", err)
	}
}
