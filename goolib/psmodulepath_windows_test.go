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
	"slices"
	"testing"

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
