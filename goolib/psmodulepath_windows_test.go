//go:build windows

/*
Copyright 2026 Google LLC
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

package goolib

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func TestPowerShellCommandRebuildsPSModulePath(t *testing.T) {
	leakedPath := `C:\Program Files\PowerShell\7\Modules`
	leakedEntry := modulePathVar + "=" + leakedPath
	machinePath := `C:\Windows\System32\WindowsPowerShell\v1.0\Modules;C:\ProgramData\Custom\Modules`
	wantEntry := modulePathVar + "=" + machinePath
	args := []string{"-NoProfile", "-Command", "Write-Output ok"}

	t.Setenv(modulePathVar, leakedPath)
	stubRegistryModulePath(t, machinePath, nil)

	cmd := PowerShellCommand(args...)
	if !slices.Contains(cmd.Env, wantEntry) {
		t.Errorf("PowerShellCommand(%q) Env = %q, want entry %q", args, cmd.Env, wantEntry)
	}
	if slices.Contains(cmd.Env, leakedEntry) {
		t.Errorf("PowerShellCommand(%q) Env retained leaked entry %q", args, leakedEntry)
	}
}

func TestPowerShellCommandInheritsEnv(t *testing.T) {
	readErr := errors.New("access denied")
	args := []string{"-NoProfile"}

	tests := []struct {
		name       string
		machine    string
		machineErr error
	}{
		{
			name:       "machine_key_missing",
			machineErr: registry.ErrNotExist,
		},
		{
			name:       "machine_key_error",
			machineErr: readErr,
		},
		{
			name:    "machine_empty",
			machine: " ; ",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(modulePathVar, `C:\Program Files\PowerShell\7\Modules`)
			stubRegistryModulePath(t, tc.machine, tc.machineErr)

			cmd := PowerShellCommand(args...)
			if cmd.Env != nil {
				t.Errorf("PowerShellCommand(%q) Env = %q, want nil", args, cmd.Env)
			}
		})
	}
}

func TestPowerShellCommandUsesSystemDirectory(t *testing.T) {
	sysDir, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatalf("windows.GetSystemDirectory() failed: %v", err)
	}
	fakeDir := t.TempDir()
	fakeExe := filepath.Join(fakeDir, "powershell.exe")
	if err := os.WriteFile(fakeExe, nil, 0700); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", fakeExe, err)
	}
	t.Setenv("PATH", fakeDir+";"+os.Getenv("PATH"))
	t.Setenv("SystemRoot", fakeDir)
	stubRegistryModulePath(t, `C:\Windows\System32\WindowsPowerShell\v1.0\Modules`, nil)

	args := []string{"-NoProfile"}
	want := filepath.Join(sysDir, "WindowsPowerShell", "v1.0", "powershell.exe")
	cmd := PowerShellCommand(args...)
	if cmd.Path != want {
		t.Errorf("PowerShellCommand(%q) Path = %q, want %q", args, cmd.Path, want)
	}
}

func TestPowerShellCommandSystemDirectoryError(t *testing.T) {
	fakeDir := t.TempDir()
	fakeExe := filepath.Join(fakeDir, "powershell.exe")
	if err := os.WriteFile(fakeExe, nil, 0700); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", fakeExe, err)
	}
	t.Setenv("PATH", fakeDir+";"+os.Getenv("PATH"))

	wantErr := errors.New("lookup failed")
	fail := func() (string, error) {
		return "", wantErr
	}
	args := []string{"-NoProfile"}
	cmd := powerShellCommand(fail, args...)
	if cmd.Path != "" {
		t.Errorf("powerShellCommand(fail, %q) Path = %q, want %q", args, cmd.Path, "")
	}
	if !errors.Is(cmd.Err, wantErr) {
		t.Errorf("powerShellCommand(fail, %q) Err = %v, want %v", args, cmd.Err, wantErr)
	}
	var out syncBuffer
	if err := Run(cmd, nil, &out); !errors.Is(err, wantErr) {
		t.Errorf("Run(powerShellCommand(fail, %q)) = %v, want %v", args, err, wantErr)
	}
	if cmd.Process != nil {
		t.Errorf("Run(powerShellCommand(fail, %q)) started process %d, want nil", args, cmd.Process.Pid)
	}
}

func TestExecStripsLeakedPSModulePath(t *testing.T) {
	psPath, err := powerShellPath(windows.GetSystemDirectory)
	if err != nil {
		t.Skipf("powershell not available: %v", err)
	}
	if _, err := exec.LookPath(psPath); err != nil {
		t.Skipf("powershell not available: %v", err)
	}
	rawMachine, err := readRegistryModulePath(registry.LOCAL_MACHINE, machineEnvKey)
	if err != nil {
		t.Skipf("machine %s unavailable: %v", modulePathVar, err)
	}
	machine := normalizePSModulePath(rawMachine)
	if machine == "" {
		t.Skipf("machine %s is empty", modulePathVar)
	}

	dir := t.TempDir()
	if strings.ContainsAny(dir, " '&();$`") {
		// Exec passes the script path to powershell -Command unquoted.
		t.Skipf("temp dir %q contains PowerShell metacharacters", dir)
	}
	leakedDir := filepath.Join(dir, "pwsh7", "Modules")
	if err := os.MkdirAll(leakedDir, 0700); err != nil {
		t.Fatalf("os.MkdirAll(%q) failed: %v", leakedDir, err)
	}
	script := filepath.Join(dir, "print_psmodulepath.ps1")
	if err := os.WriteFile(script, []byte("Write-Output $env:PSModulePath\n"), 0600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", script, err)
	}
	// Run writes stdout and stderr to the writer from separate goroutines, so
	// the shared writer must be safe for concurrent use. Capture stdout
	// separately so any stderr output cannot merge into a PSModulePath entry.
	var out syncBuffer
	var execErr error
	t.Setenv(modulePathVar, leakedDir+";"+machine)
	stdout, stderr := captureStdio(t, func() {
		execErr = Exec(script, nil, nil, &out)
	})
	if execErr != nil {
		t.Fatalf("Exec(%q) failed: %v (stderr: %q)", script, execErr, stderr)
	}

	got := strings.TrimSpace(stdout)
	entries := strings.Split(got, ";")
	hasEntry := func(want string) bool {
		return slices.ContainsFunc(entries, func(s string) bool {
			return strings.EqualFold(strings.TrimSpace(s), want)
		})
	}
	if hasEntry(leakedDir) {
		t.Errorf("Exec(%q) PSModulePath = %q, want leaked entry %q removed", script, got, leakedDir)
	}
	for _, want := range strings.Split(machine, ";") {
		if !hasEntry(want) {
			t.Errorf("Exec(%q) PSModulePath = %q, want machine entry %q preserved", script, got, want)
		}
	}
}

func TestReadRegistryModulePath(t *testing.T) {
	tests := []struct {
		name   string
		expand bool
		raw    string
		want   string
	}{
		{
			name: "reg_sz_literal",
			raw:  `C:\ModA;%GOOGET_TEST_MOD_DIR%`,
			want: `C:\ModA;%GOOGET_TEST_MOD_DIR%`,
		},
		{
			name:   "reg_expand_sz_strips_self_reference",
			expand: true,
			raw:    `%PSModulePath%;%GOOGET_TEST_MOD_DIR%\Modules`,
			want:   `;C:\Custom\Modules`,
		},
		{
			name:   "reg_expand_sz_lowercase_self_reference",
			expand: true,
			raw:    `%psmodulepath%`,
			want:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(modulePathVar, `C:\Program Files\PowerShell\7\Modules`)
			t.Setenv("GOOGET_TEST_MOD_DIR", `C:\Custom`)
			subkey := createTestRegistryKey(t, tc.raw, tc.expand)

			got, err := readRegistryModulePath(registry.CURRENT_USER, subkey)
			if err != nil {
				t.Fatalf("readRegistryModulePath(CURRENT_USER, %q) returned error %v, want nil", subkey, err)
			}
			if got != tc.want {
				t.Errorf("readRegistryModulePath(CURRENT_USER, %q) = %q, want %q", subkey, got, tc.want)
			}
		})
	}
}

func TestReadRegistryModulePathMissingKey(t *testing.T) {
	subkey := fmt.Sprintf(`Software\GooGetTest_%d`, rand.Uint64())
	got, err := readRegistryModulePath(registry.CURRENT_USER, subkey)
	if !errors.Is(err, registry.ErrNotExist) {
		t.Errorf("readRegistryModulePath(CURRENT_USER, %q) = (%q, %v), want error %v", subkey, got, err, registry.ErrNotExist)
	}
}

func TestReadRegistryModulePathMissingValue(t *testing.T) {
	subkey := createEmptyTestRegistryKey(t)
	got, err := readRegistryModulePath(registry.CURRENT_USER, subkey)
	if !errors.Is(err, registry.ErrNotExist) {
		t.Errorf("readRegistryModulePath(CURRENT_USER, %q) = (%q, %v), want error %v", subkey, got, err, registry.ErrNotExist)
	}
}

func stubRegistryModulePath(t *testing.T, machine string, machineErr error) {
	t.Helper()
	orig := readModulePath
	readModulePath = func(root registry.Key, subkey string) (string, error) {
		if root == registry.LOCAL_MACHINE && subkey == machineEnvKey {
			return machine, machineErr
		}
		return "", errors.New("unexpected registry lookup")
	}
	t.Cleanup(func() {
		readModulePath = orig
	})
}

func createEmptyTestRegistryKey(t *testing.T) string {
	t.Helper()
	subkey := fmt.Sprintf(`Software\GooGetTest_%d`, rand.Uint64())
	k, _, err := registry.CreateKey(registry.CURRENT_USER, subkey, registry.SET_VALUE)
	if err != nil {
		t.Fatalf("registry.CreateKey(CURRENT_USER, %q) failed: %v", subkey, err)
	}
	t.Cleanup(func() {
		_ = registry.DeleteKey(registry.CURRENT_USER, subkey)
	})
	if err := k.Close(); err != nil {
		t.Fatalf("closing %q failed: %v", subkey, err)
	}
	return subkey
}

func createTestRegistryKey(t *testing.T, value string, expand bool) string {
	t.Helper()
	subkey := createEmptyTestRegistryKey(t)
	k, err := registry.OpenKey(registry.CURRENT_USER, subkey, registry.SET_VALUE)
	if err != nil {
		t.Fatalf("registry.OpenKey(CURRENT_USER, %q) failed: %v", subkey, err)
	}
	if expand {
		err = k.SetExpandStringValue(modulePathVar, value)
	} else {
		err = k.SetStringValue(modulePathVar, value)
	}
	if err != nil {
		k.Close()
		t.Fatalf("setting %q under %q failed: %v", modulePathVar, subkey, err)
	}
	if err := k.Close(); err != nil {
		t.Fatalf("closing %q failed: %v", subkey, err)
	}
	return subkey
}
