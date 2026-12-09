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

package goolib

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type joinWithinCase struct {
	name    string
	want    string
	wantErr bool
}

func checkJoinWithin(t *testing.T, dir string, cases []joinWithinCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := JoinWithin(dir, tc.name)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("JoinWithin(%q, %q) = %q, want error", dir, tc.name, got)
				}
				if !strings.Contains(err.Error(), "path traversal") {
					t.Errorf("JoinWithin(%q, %q) error = %v, want a path traversal error", dir, tc.name, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("JoinWithin(%q, %q) error: %v", dir, tc.name, err)
			}
			if got != tc.want {
				t.Errorf("JoinWithin(%q, %q) = %q, want %q", dir, tc.name, got, tc.want)
			}
		})
	}
}

func TestJoinWithin(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pkg")
	checkJoinWithin(t, dir, []joinWithinCase{
		{name: "file", want: filepath.Join(dir, "file")},
		{name: "a/b/file", want: filepath.Join(dir, "a", "b", "file")},
		{name: "a/../file", want: filepath.Join(dir, "file")},
		{name: ".", want: dir},
		{name: "./", want: dir},
		{name: "..pkg", want: filepath.Join(dir, "..pkg")},
		// Absolute names are resolved under dir, as filepath.Join does.
		{name: "/file", want: filepath.Join(dir, "file")},
		// Leaving and re-entering dir lexically lands back inside it.
		{name: "../pkg/file", want: filepath.Join(dir, "file")},
		{name: "..", wantErr: true},
		{name: "../file", wantErr: true},
		{name: "a/../../file", wantErr: true},
		{name: "../../pkg/file", wantErr: true},
		// A sibling directory sharing dir's name as a prefix is outside dir.
		{name: "../pkg-evil/file", wantErr: true},
	})
}

func TestJoinWithinNonWindowsNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("colons and device names are ordinary file names only outside Windows")
	}
	dir := filepath.Join(t.TempDir(), "pkg")
	checkJoinWithin(t, dir, []joinWithinCase{
		{name: "file:stream", want: filepath.Join(dir, "file:stream")},
		{name: "NUL", want: filepath.Join(dir, "NUL")},
	})
}

func TestJoinWithinWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("backslash is a path separator only on Windows")
	}
	dir := filepath.Join(t.TempDir(), "pkg")
	checkJoinWithin(t, dir, []joinWithinCase{
		{name: `a\file`, want: filepath.Join(dir, "a", "file")},
		{name: `..\file`, wantErr: true},
		{name: `a\..\..\file`, wantErr: true},
		{name: `..\pkg-evil\file`, wantErr: true},
		// A UNC prefix in a later element is not special to filepath.Join, so
		// it stays under dir as ordinary path elements.
		{name: `\\server\share\file`, want: dir + `\server\share\file`},
		// A colon in an element would name a drive or an alternate data
		// stream rather than a file under dir.
		{name: `C:\file`, wantErr: true},
		{name: `C:foo`, wantErr: true},
		{name: `file:stream`, wantErr: true},
		{name: `a\file::$DATA`, wantErr: true},
		// Reserved device names open a device rather than a file under dir.
		{name: `NUL`, wantErr: true},
		{name: `a\con`, wantErr: true},
		{name: `COM1`, wantErr: true},
		{name: `CONIN$`, wantErr: true},
		// Only the cleaned path is checked, so an element that ".." cancels
		// doesn't matter.
		{name: `NUL\..\file`, want: filepath.Join(dir, "file")},
		{name: `a:b\..\file`, want: filepath.Join(dir, "file")},
	})
}

func TestJoinWithinDriveRelativeDir(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("drive-relative paths exist only on Windows")
	}
	// filepath.Join("C:", `\foo`) is the drive root C:\foo, but the check
	// resolves "C:" to the current directory on C:, so the result must stay
	// relative to that directory.
	got, err := JoinWithin("C:", `\foo`)
	if err != nil {
		t.Fatal(err)
	}
	if want := "C:foo"; got != want {
		t.Errorf("JoinWithin(%q, %q) = %q, want %q", "C:", `\foo`, got, want)
	}
}

func TestJoinWithinRelativeDir(t *testing.T) {
	checkJoinWithin(t, "pkg", []joinWithinCase{
		{name: "a/file", want: filepath.Join("pkg", "a", "file")},
		{name: "../pkg2/file", wantErr: true},
	})
}

func TestJoinWithinEmptyDir(t *testing.T) {
	if got, err := JoinWithin("", "/x"); err == nil {
		t.Errorf("JoinWithin(%q, %q) = %q, want error", "", "/x", got)
	}
}
