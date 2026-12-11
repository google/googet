//go:build windows
// +build windows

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

package oswrap

import (
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32       = windows.NewLazySystemDLL("Kernel32.dll")
	procMoveFileEx = kernel32.NewProc("MoveFileExW")
)

type (
	DWORD   uint32
	LPCTSTR *uint16
)

const MOVEFILE_DELAY_UNTIL_REBOOT = 4

// normPath transforms a windows path into an extended-length path as described in
// https://msdn.microsoft.com/en-us/library/windows/desktop/aa365247(v=vs.85).aspx#maxpath
// A UNC path \\server\share\... becomes \\?\UNC\server\share\..., and paths
// that already start with \\?\ or \\.\ are returned unchanged. The same
// prefixes written with forward slashes (//?/ or //./) are only recognized
// after cleaning, so they are returned cleaned, not wrapped as UNC paths.
func normPath(path string) (string, error) {
	if hasDevicePrefix(path) {
		return path, nil
	}

	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	path = filepath.Clean(path)
	if hasDevicePrefix(path) {
		return path, nil
	}
	if strings.HasPrefix(path, `\\`) {
		return `\\?\UNC\` + path[2:], nil
	}
	return `\\?\` + path, nil
}

// hasDevicePrefix reports whether path starts with \\?\ or \\.\.
func hasDevicePrefix(path string) bool {
	return strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`)
}

// RemoveOnReboot schedules a file for removal on next reboot.
func RemoveOnReboot(name string) error {
	name, err := normPath(name)
	if err != nil {
		return err
	}

	nPtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return fmt.Errorf("error encoding path to UTF16: %v", err)
	}
	ret, _, _ := procMoveFileEx.Call(
		uintptr(unsafe.Pointer(nPtr)),
		uintptr(0),
		MOVEFILE_DELAY_UNTIL_REBOOT)
	if ret == 0 {
		return errors.New("return code of '0' (failure) from MoveFileEx")
	}
	return nil
}

// removeLater schedules name for removal on the next reboot.
func removeLater(name string) error {
	return RemoveOnReboot(name)
}

// IsTransientShareError reports whether err is a sharing error that a reader
// may see while an elevated writer replaces or removes the file:
// ERROR_ACCESS_DENIED (for example, the file is delete pending under legacy
// delete semantics), ERROR_SHARING_VIOLATION or ERROR_DELETE_PENDING. Such an
// error ends once the writer finishes, so callers may retry or skip the file.
func IsTransientShareError(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_DELETE_PENDING)
}

// Open calls os.Open with name normalized
func Open(name string) (*os.File, error) {
	name, err := normPath(name)
	if err != nil {
		return nil, err
	}
	return os.Open(name)
}

// Create calls os.Create with name normalized
func Create(name string) (*os.File, error) {
	name, err := normPath(name)
	if err != nil {
		return nil, err
	}
	return os.Create(name)
}

// OpenFile calls os.OpenFile with name normalized
func OpenFile(name string, flag int, perm os.FileMode) (*os.File, error) {
	name, err := normPath(name)
	if err != nil {
		return nil, err
	}
	return os.OpenFile(name, flag, perm)
}

// Chmod calls os.Chmod with name normalized.
func Chmod(name string, mode os.FileMode) error {
	name, err := normPath(name)
	if err != nil {
		return err
	}
	return os.Chmod(name, mode)
}

// OpenShared opens the existing file name for reading with name normalized.
// Unlike os.Open, which shares only read and write access, it also shares
// delete access (FILE_SHARE_DELETE). An unelevated reader can then never stop
// an elevated writer from renaming or deleting the file while it is open.
//
// Callers must read what they need and close the file straight away. They
// must never hold the handle across network or other long operations: with
// legacy delete semantics, a deleted file stays "delete pending" until every
// handle is closed, and creating a file at that path fails meanwhile.
//
// OpenShared doesn't open directories. A missing file or directory gives an
// error that satisfies errors.Is(err, fs.ErrNotExist) and os.IsNotExist.
func OpenShared(name string) (*os.File, error) {
	p, err := normPath(name)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	p16, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	h, err := windows.CreateFile(p16, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		// err is a syscall.Errno, so ERROR_FILE_NOT_FOUND and
		// ERROR_PATH_NOT_FOUND match fs.ErrNotExist.
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	return os.NewFile(uintptr(h), name), nil
}

func isProtectedPath(path string) (bool, error) {
	if path == "" {
		return false, errors.New("cannot use empty path")
	}
	paths := []string{}
	for _, v := range []string{"SystemDrive", "SystemRoot", "ProgramFiles", "ProgramFiles(x86)"} {
		paths = append(paths, os.Getenv(v))
	}
	paths = append(paths, filepath.Join(os.Getenv("SystemRoot"), "system32"))

	for _, p := range paths {
		if strings.ToLower(filepath.Clean(p)) == strings.ToLower(filepath.Clean(path)) {
			return true, nil
		}
	}
	return false, nil
}

// Remove calls os.Remove with name normalized
func Remove(name string) error {
	if bad, err := isProtectedPath(name); bad || err != nil {
		return fmt.Errorf("path %s appears to be protected", name)
	}
	name, err := normPath(name)
	if err != nil {
		return nil
	}
	return os.Remove(name)
}

// RemoveAll calls os.RemoveAll with name normalized
func RemoveAll(name string) error {
	if bad, err := isProtectedPath(name); bad || err != nil {
		return fmt.Errorf("path %s appears to be protected", name)
	}
	name, err := normPath(name)
	if err != nil {
		return nil
	}
	return os.RemoveAll(name)
}

// Mkdir calls os.Mkdir with name normalized
func Mkdir(name string, mode os.FileMode) error {
	name, err := normPath(name)
	if err != nil {
		return err
	}
	return os.Mkdir(name, mode)
}

// MkdirAll calls os.MkdirAll with name normalized
func MkdirAll(name string, mode os.FileMode) error {
	name, err := normPath(name)
	if err != nil {
		return err
	}

	// os.MkdirAll does not work with extended-length paths if
	// nothing in the path exists.
	if err := mkRootDir(name, mode); err != nil {
		return err
	}

	return os.MkdirAll(name, mode)
}

// Rename calls os.Rename with name normalized
func Rename(oldpath, newpath string) error {
	oldpath, err := normPath(oldpath)
	if err != nil {
		return err
	}
	newpath, err = normPath(newpath)
	if err != nil {
		return err
	}
	return os.Rename(oldpath, newpath)
}

// Lstat calls os.Lstat with name normalized
func Lstat(name string) (os.FileInfo, error) {
	name, err := normPath(name)
	if err != nil {
		return nil, err
	}
	return os.Lstat(name)
}

// Stat calls os.Stat with name normalized
func Stat(name string) (os.FileInfo, error) {
	name, err := normPath(name)
	if err != nil {
		return nil, err
	}
	return os.Stat(name)
}

// ReadDir calls ioutil.ReadDir with name normalized
// Upgrade to os.ReadDir in future. https://golang.org/pkg/io/ioutil/#ReadDir
func ReadDir(root string) ([]os.FileInfo, error) {
	path, err := normPath(root)
	if err != nil {
		return nil, err
	}
	return ioutil.ReadDir(path)
}

// Walk calls filepath.Walk with name normalized, and un-normalizes name before
// calling walkFn
func Walk(root string, walkFn filepath.WalkFunc) error {
	newroot, err := normPath(root)
	if err != nil {
		return err
	}
	return filepath.Walk(newroot, func(path string, info os.FileInfo, err error) error {
		oldpath := root + strings.TrimPrefix(path, newroot)
		return walkFn(oldpath, info, err)
	})
}
