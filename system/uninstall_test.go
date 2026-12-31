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

package system

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"testing"

	"github.com/google/googet/v3/client"
	"github.com/google/googet/v3/goolib"
)

func TestUninstallNeedsPackage(t *testing.T) {
	// Only Windows removes an msix package using its install path, so only
	// Windows needs the package for it.
	msixNeedsPackage := runtime.GOOS == "windows"
	for _, tc := range []struct {
		name string
		ps   goolib.PkgSpec
		want bool
	}{
		{"files only", goolib.PkgSpec{}, false},
		{"uninstall script", goolib.PkgSpec{Uninstall: goolib.ExecFile{Path: "uninstall.sh"}}, true},
		{"msix", goolib.PkgSpec{Install: goolib.ExecFile{Path: "app.msix"}}, msixNeedsPackage},
		{"msixbundle", goolib.PkgSpec{Install: goolib.ExecFile{Path: "app.msixbundle"}}, msixNeedsPackage},
		{"msi from registry", goolib.PkgSpec{Install: goolib.ExecFile{Path: "setup.msi"}}, false},
		{"exe from registry", goolib.PkgSpec{Install: goolib.ExecFile{Path: "setup.exe"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := UninstallNeedsPackage(&tc.ps); got != tc.want {
				t.Errorf("UninstallNeedsPackage(%+v) = %v, want %v", tc.ps, got, tc.want)
			}
		})
	}
}

// When UninstallNeedsPackage is false, Uninstall must not run anything from
// dir, so remove can pass it an empty directory. On Windows the msi and exe
// cases look up the registry instead, so this only runs elsewhere.
func TestUninstallWithoutPackageRunsNothing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows looks up an uninstaller in the registry")
	}
	for _, tc := range []struct {
		name string
		ps   goolib.PkgSpec
	}{
		{"files only", goolib.PkgSpec{}},
		{"msix", goolib.PkgSpec{Install: goolib.ExecFile{Path: "app.msix"}}},
		{"msixbundle", goolib.PkgSpec{Install: goolib.ExecFile{Path: "app.msixbundle"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if UninstallNeedsPackage(&tc.ps) {
				t.Fatalf("UninstallNeedsPackage(%+v) = true, want false", tc.ps)
			}
			dir := t.TempDir()
			if err := Uninstall(dir, &client.PackageState{PackageSpec: &tc.ps}); err != nil {
				t.Fatalf("Uninstall: %v", err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Errorf("Uninstall wrote %v in dir, want nothing", entries)
			}
		})
	}
}

func TestUninstallEntryOwner(t *testing.T) {
	tests := []struct {
		name        string
		displayName string
		wantOwner   string
		wantOK      bool
	}{
		{
			name:        "exact_mixed_case",
			displayName: "GooGet - WinSCP",
			wantOwner:   "WinSCP",
			wantOK:      true,
		},
		{
			name:        "exact_lowercase",
			displayName: "GooGet - winscp",
			wantOwner:   "winscp",
			wantOK:      true,
		},
		{
			name:        "prefix_alone",
			displayName: "GooGet - ",
			wantOwner:   "",
			wantOK:      false,
		},
		{
			name:        "whitespace_only_after_prefix",
			displayName: "GooGet -   \t",
			wantOwner:   "",
			wantOK:      false,
		},
		{
			name:        "empty_string",
			displayName: "",
			wantOwner:   "",
			wantOK:      false,
		},
		{
			name:        "no_prefix",
			displayName: "WinSCP",
			wantOwner:   "",
			wantOK:      false,
		},
		{
			name:        "lowercase_prefix",
			displayName: "googet - winscp",
			wantOwner:   "",
			wantOK:      false,
		},
		{
			name:        "uppercase_prefix",
			displayName: "GOOGET - WinSCP",
			wantOwner:   "",
			wantOK:      false,
		},
		{
			name:        "missing_space_after_dash",
			displayName: "GooGet -winscp",
			wantOwner:   "",
			wantOK:      false,
		},
		{
			name:        "extra_space_before_dash",
			displayName: "GooGet  - winscp",
			wantOwner:   "",
			wantOK:      false,
		},
		{
			name:        "leading_space_before_prefix",
			displayName: " GooGet - winscp",
			wantOwner:   "",
			wantOK:      false,
		},
		{
			// Leading and trailing spaces after the prefix are preserved so an
			// entry with extra whitespace does not match the trimmed name.
			name:        "extra_leading_space_after_prefix",
			displayName: "GooGet -  winscp",
			wantOwner:   " winscp",
			wantOK:      true,
		},
		{
			name:        "extra_trailing_space",
			displayName: "GooGet - winscp ",
			wantOwner:   "winscp ",
			wantOK:      true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotOwner, gotOK := uninstallEntryOwner(tc.displayName)
			if gotOwner != tc.wantOwner || gotOK != tc.wantOK {
				t.Errorf("uninstallEntryOwner(%q) = (%q, %v), want (%q, %v)", tc.displayName, gotOwner, gotOK, tc.wantOwner, tc.wantOK)
			}
		})
	}
}

func TestUninstallKeyAction(t *testing.T) {
	accessErr := errors.New("access denied")
	tests := []struct {
		name       string
		pkg        string
		display    string
		readErr    error
		wantAction uninstallEntryAction
		wantOwner  string
		wantReason string
	}{
		{
			name:       "same_owner",
			pkg:        "WinSCP",
			display:    "GooGet - WinSCP",
			wantAction: uninstallActionProceed,
			wantOwner:  "WinSCP",
			wantReason: "",
		},
		{
			name:       "different_case_owner",
			pkg:        "winscp",
			display:    "GooGet - WinSCP",
			wantAction: uninstallActionKeep,
			wantOwner:  "WinSCP",
			wantReason: "",
		},
		{
			name:       "different_case_owner_upper_over_lower",
			pkg:        "WinSCP",
			display:    "GooGet - winscp",
			wantAction: uninstallActionKeep,
			wantOwner:  "winscp",
			wantReason: "",
		},
		{
			name:       "extra_space_owner_kept",
			pkg:        "winscp",
			display:    "GooGet -  winscp",
			wantAction: uninstallActionKeep,
			wantOwner:  " winscp",
			wantReason: "",
		},
		{
			name:       "missing_display_name",
			pkg:        "winscp",
			readErr:    errUninstallValueNotExist,
			wantAction: uninstallActionProceed,
			wantOwner:  "",
			wantReason: "no DisplayName",
		},
		{
			name:       "wrapped_missing_display_name",
			pkg:        "winscp",
			readErr:    fmt.Errorf("query: %w", errUninstallValueNotExist),
			wantAction: uninstallActionProceed,
			wantOwner:  "",
			wantReason: "no DisplayName",
		},
		{
			name:       "non_string_display_name",
			pkg:        "winscp",
			readErr:    errUninstallValueUnexpectedType,
			wantAction: uninstallActionProceed,
			wantOwner:  "",
			wantReason: "non-string DisplayName",
		},
		{
			name:       "wrapped_non_string_display_name",
			pkg:        "winscp",
			readErr:    fmt.Errorf("query: %w", errUninstallValueUnexpectedType),
			wantAction: uninstallActionProceed,
			wantOwner:  "",
			wantReason: "non-string DisplayName",
		},
		{
			name:       "other_read_error",
			pkg:        "winscp",
			readErr:    accessErr,
			wantAction: uninstallActionProceed,
			wantOwner:  "",
			wantReason: "could not read DisplayName (access denied)",
		},
		{
			name:       "foreign_format_display_name",
			pkg:        "winscp",
			display:    "WinSCP 6.7",
			wantAction: uninstallActionProceed,
			wantOwner:  "",
			wantReason: `unrecognized DisplayName "WinSCP 6.7"`,
		},
		{
			name:       "empty_display_name",
			pkg:        "winscp",
			display:    "",
			wantAction: uninstallActionProceed,
			wantOwner:  "",
			wantReason: `unrecognized DisplayName ""`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotAction, gotOwner, gotReason := uninstallKeyAction(tc.pkg, tc.display, tc.readErr)
			if gotAction != tc.wantAction || gotOwner != tc.wantOwner || gotReason != tc.wantReason {
				t.Errorf("uninstallKeyAction(%q, %q, %v) = (action=%v, owner=%q, reason=%q), want (action=%v, owner=%q, reason=%q)",
					tc.pkg, tc.display, tc.readErr, gotAction, gotOwner, gotReason, tc.wantAction, tc.wantOwner, tc.wantReason)
			}
		})
	}
}
