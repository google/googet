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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"

	"github.com/google/logger"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const machineEnvKey = `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`

var (
	// readModulePath allows tests to stub Windows registry lookups.
	readModulePath = readRegistryModulePath

	psModulePathRef = regexp.MustCompile("(?i)%PSModulePath%")
)

// PowerShellCommand returns an exec.Cmd configured to run Windows PowerShell
// from the system directory with PSModulePath rebuilt from the machine
// registry key. Resolving powershell.exe via the system directory avoids
// relying on PATH or SystemRoot. Rebuilding PSModulePath prevents PowerShell 7
// from leaking incompatible module paths into child Windows PowerShell 5.1
// processes when invoked through an intermediate binary, and avoids loading
// user-scoped modules into elevated package installs. If the system directory
// cannot be resolved, it returns a Cmd with Err set so starting the command
// fails closed without searching PATH; if the machine key is missing, empty, or
// unreadable, the command inherits the current process environment unchanged.
func PowerShellCommand(args ...string) *exec.Cmd {
	return powerShellCommand(windows.GetSystemDirectory, args...)
}

func powerShellCommand(systemDir func() (string, error), args ...string) *exec.Cmd {
	path, err := powerShellPath(systemDir)
	if err != nil {
		return &exec.Cmd{
			Args: append([]string{"powershell.exe"}, args...),
			Err:  err,
		}
	}
	cmd := exec.Command(path, args...)
	machine, err := readModulePath(registry.LOCAL_MACHINE, machineEnvKey)
	if err != nil {
		logger.Warningf("Failed to read machine %s from registry; inheriting process environment: %v", modulePathVar, err)
		return cmd
	}
	env := sanitizePowerShellEnv(os.Environ(), machine)
	if env == nil {
		logger.Warningf("Machine %s in registry is empty; inheriting process environment", modulePathVar)
		return cmd
	}
	cmd.Env = env
	return cmd
}

// powerShellPath returns the full path to Windows PowerShell 5.1 under the
// directory returned by systemDir.
func powerShellPath(systemDir func() (string, error)) (string, error) {
	dir, err := systemDir()
	if err != nil {
		return "", fmt.Errorf("resolving Windows system directory: %w", err)
	}
	return filepath.Join(dir, "WindowsPowerShell", "v1.0", "powershell.exe"), nil
}

// readRegistryModulePath reads PSModulePath from root\subkey, stripping
// self-referential %PSModulePath% tokens before expanding REG_EXPAND_SZ values.
func readRegistryModulePath(root registry.Key, subkey string) (string, error) {
	k, err := registry.OpenKey(root, subkey, registry.QUERY_VALUE)
	if err != nil {
		return "", err
	}
	defer k.Close()

	val, valType, err := k.GetStringValue(modulePathVar)
	if err != nil {
		return "", err
	}
	if valType == registry.EXPAND_SZ {
		// ExpandString reads the current process environment, where PSModulePath
		// still carries leaked PowerShell 7 entries.
		return registry.ExpandString(psModulePathRef.ReplaceAllString(val, ""))
	}
	return val, nil
}
