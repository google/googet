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
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/googet/v3/goolib"
)

// versionLine matches the line that .github/workflows/release.yml reads the
// version from with
// sed -n 's/^{{\$version := "\(.*\)" -}}$/\1/p' googet.goospec | head -n 1.
var versionLine = regexp.MustCompile(`^\{\{\$version := "(.*)" -\}\}$`)

// releaseVersion matches the versions release.yml accepts.
var releaseVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?@[0-9]+$`)

// goospecVersions returns the version of every line of googet.goospec that
// matches versionLine.
func goospecVersions(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile("googet.goospec")
	if err != nil {
		t.Fatal(err)
	}
	var vs []string
	for _, line := range strings.Split(string(b), "\n") {
		if m := versionLine.FindStringSubmatch(strings.TrimSuffix(line, "\r")); m != nil {
			vs = append(vs, m[1])
		}
	}
	return vs
}

// TestGooSpecArch renders googet.goospec the way goopack does and checks that
// the arch variable selects the package architecture and the GOARCH that
// googet.exe is built for.
func TestGooSpecArch(t *testing.T) {
	vs := goospecVersions(t)
	if len(vs) == 0 {
		t.Fatal("googet.goospec has no version line in the format release.yml reads")
	}
	goospecVersion := vs[0]
	for _, tc := range []struct {
		name       string
		vars       map[string]string
		wantArch   string
		wantGOARCH string
	}{
		{name: "default", vars: nil, wantArch: "x86_64", wantGOARCH: "amd64"},
		{name: "empty", vars: map[string]string{"arch": ""}, wantArch: "x86_64", wantGOARCH: "amd64"},
		{name: "x86_64", vars: map[string]string{"arch": "x86_64"}, wantArch: "x86_64", wantGOARCH: "amd64"},
		{name: "arm64", vars: map[string]string{"arch": "arm64"}, wantArch: "arm64", wantGOARCH: "arm64"},
		// x86_32 is a valid googet architecture, but googet.exe is not built
		// for it: GOARCH=unsupported makes the build step fail.
		{name: "x86_32", vars: map[string]string{"arch": "x86_32"}, wantArch: "x86_32", wantGOARCH: "unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gs, err := goolib.ReadGooSpec("googet.goospec", tc.vars)
			if err != nil {
				t.Fatalf("ReadGooSpec(googet.goospec, %v): %v", tc.vars, err)
			}
			ps := gs.PackageSpec
			if ps.Arch != tc.wantArch {
				t.Errorf("Arch = %q, want %q", ps.Arch, tc.wantArch)
			}
			if ps.Version != goospecVersion {
				t.Errorf("Version = %q, want %q", ps.Version, goospecVersion)
			}
			if ps.Install.Path != "install.ps1" {
				t.Errorf("Install.Path = %q, want %q", ps.Install.Path, "install.ps1")
			}
			for _, b := range []struct {
				name, cmd string
				args      []string
				want      []string
			}{
				{
					name: "linux",
					cmd:  gs.Build.Linux,
					args: gs.Build.LinuxArgs,
					want: []string{
						"GOOS=windows GOARCH=" + tc.wantGOARCH + " ",
						"-X main.version=" + goospecVersion,
						"-o googet.exe",
					},
				},
				{
					name: "windows",
					cmd:  gs.Build.Windows,
					args: gs.Build.WindowsArgs,
					want: []string{
						"set GOOS=windows&& set GOARCH=" + tc.wantGOARCH + "&& ",
						"-X=main.version=" + goospecVersion,
						"-o googet.exe",
					},
				},
			} {
				if b.cmd == "" {
					t.Errorf("%s build command is empty", b.name)
				}
				if len(b.args) != 2 {
					t.Errorf("%s build args = %q, want a flag and a command line", b.name, b.args)
					continue
				}
				for _, w := range b.want {
					if !strings.Contains(b.args[1], w) {
						t.Errorf("%s build command %q does not contain %q", b.name, b.args[1], w)
					}
				}
				if n := strings.Count(b.args[1], "GOARCH="); n != 1 {
					t.Errorf("%s build command %q sets GOARCH %d times, want 1", b.name, b.args[1], n)
				}
			}
		})
	}
}

// TestGooSpecInvalidArch checks that an arch googet does not know is rejected
// when the spec is read, before any build step runs.
func TestGooSpecInvalidArch(t *testing.T) {
	// amd64 is a GOARCH, not a googet architecture.
	for _, arch := range []string{"amd64", "mips"} {
		if gs, err := goolib.ReadGooSpec("googet.goospec", map[string]string{"arch": arch}); err == nil {
			t.Errorf("ReadGooSpec(googet.goospec, arch=%q) = Arch %q, want an error", arch, gs.PackageSpec.Arch)
		}
	}
}

// TestGooSpecVersionLine checks that googet.goospec has exactly one line in
// the format release.yml reads, with a version release.yml accepts and that the
// rendered spec uses.
func TestGooSpecVersionLine(t *testing.T) {
	vs := goospecVersions(t)
	if len(vs) != 1 {
		t.Fatalf("version lines matching release.yml's sed pattern = %q, want exactly one", vs)
	}
	if !releaseVersion.MatchString(vs[0]) {
		t.Errorf("version %q does not match %s, which release.yml requires", vs[0], releaseVersion)
	}
	gs, err := goolib.ReadGooSpec("googet.goospec", nil)
	if err != nil {
		t.Fatal(err)
	}
	if gs.PackageSpec.Version != vs[0] {
		t.Errorf("rendered Version = %q, want %q from the version line", gs.PackageSpec.Version, vs[0])
	}
}

// These are the patterns release.yml uses to read the release notes. They are
// both sed/awk regular expressions and valid Go regular expressions.
const (
	// releaseNotesStart and releaseNotesEnd match the first and last lines of
	// the releaseNotes array.
	releaseNotesStart = `^  "releaseNotes": \[$`
	releaseNotesEnd   = `^  \],$`
	// releaseNotesContinuation matches an entry that continues the one before.
	releaseNotesContinuation = `^[[:space:]]`
)

// releaseNotesCommands are the commands in release.yml that read the release
// notes and check that they are for the release version. The test below
// mirrors them, so it fails if release.yml no longer contains them literally.
var releaseNotesCommands = []string{
	`sed -n '/` + releaseNotesStart + `/,/` + releaseNotesEnd + `/p' googet.goospec | sed '$ s/,$//'`,
	`jq -r '.releaseNotes[]'`,
	`awk 'NR == 1 || (!done && /` + releaseNotesContinuation + `/) { print; next } { done = 1 }'`,
	`first=${notes%%$'\n'*}`,
	`if [[ $first != "$version"[[:space:]]* ]]; then`,
}

// releaseWorkflowPath is the release workflow, relative to the package
// directory that go test runs in.
const releaseWorkflowPath = ".github/workflows/release.yml"

// skipMissingReleaseWorkflow reports whether a failed read of
// releaseWorkflowPath should skip the test: only when the file is missing
// under Bazel or Blaze, which set TEST_SRCDIR (testSrcDir) and may leave
// dot-directories out of the package. go test never sets TEST_SRCDIR, so a
// missing workflow still fails there, as does any other read error.
func skipMissingReleaseWorkflow(err error, testSrcDir string) bool {
	return testSrcDir != "" && errors.Is(err, fs.ErrNotExist)
}

// TestGooSpecReleaseNotes checks that release.yml still contains
// releaseNotesCommands, then reads the release notes from googet.goospec the
// way those commands do and checks that the entries match the rendered spec,
// that the first entry is for the version in the version line, and that the
// entries after it are either indented or for an older version.
func TestGooSpecReleaseNotes(t *testing.T) {
	wf, err := os.ReadFile(releaseWorkflowPath)
	if skipMissingReleaseWorkflow(err, os.Getenv("TEST_SRCDIR")) {
		t.Skipf("%s is not in this Bazel/Blaze sandbox: %v", releaseWorkflowPath, err)
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range releaseNotesCommands {
		if !strings.Contains(string(wf), c) {
			t.Errorf("release.yml does not contain %s; update releaseNotesCommands and this test to match it", c)
		}
	}

	b, err := os.ReadFile("googet.goospec")
	if err != nil {
		t.Fatal(err)
	}
	start := regexp.MustCompile(releaseNotesStart)
	end := regexp.MustCompile(releaseNotesEnd)
	var block []string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if block == nil && !start.MatchString(line) {
			continue
		}
		block = append(block, line)
		if len(block) > 1 && end.MatchString(line) {
			break
		}
	}
	if len(block) < 2 || !end.MatchString(block[len(block)-1]) {
		t.Fatal("googet.goospec has no releaseNotes block that release.yml can read")
	}
	block[len(block)-1] = strings.TrimSuffix(block[len(block)-1], ",")
	var raw struct{ ReleaseNotes []string }
	if err := json.Unmarshal([]byte("{"+strings.Join(block, "\n")+"}"), &raw); err != nil {
		t.Fatalf("parsing the releaseNotes block: %v", err)
	}
	gs, err := goolib.ReadGooSpec("googet.goospec", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(raw.ReleaseNotes, gs.PackageSpec.ReleaseNotes) {
		t.Errorf("releaseNotes block = %q, want the rendered %q", raw.ReleaseNotes, gs.PackageSpec.ReleaseNotes)
	}
	if len(raw.ReleaseNotes) == 0 {
		t.Fatal("googet.goospec has no release notes")
	}

	vs := goospecVersions(t)
	if len(vs) == 0 {
		t.Fatal("googet.goospec has no version line in the format release.yml reads")
	}
	version, _, _ := strings.Cut(vs[0], "@")
	if !regexp.MustCompile(`^` + regexp.QuoteMeta(version) + `[[:space:]]`).MatchString(raw.ReleaseNotes[0]) {
		t.Errorf("first releaseNotes entry %q does not start with version %s and whitespace, which release.yml requires", raw.ReleaseNotes[0], version)
	}
	continuation := regexp.MustCompile(releaseNotesContinuation)
	notes := raw.ReleaseNotes[:1]
	for _, n := range raw.ReleaseNotes[1:] {
		if !continuation.MatchString(n) {
			break
		}
		notes = append(notes, n)
	}
	// An entry for this release that is not indented would end the notes
	// early and be left out of them, so the next entry must be for an older
	// version.
	if len(notes) < len(raw.ReleaseNotes) {
		next := raw.ReleaseNotes[len(notes)]
		if !regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+`).MatchString(next) || strings.HasPrefix(next, version) {
			t.Errorf("releaseNotes entry %q after the %d entries for %s is neither indented nor for an older version", next, len(notes), version)
		}
	}
}

func TestSkipMissingReleaseWorkflow(t *testing.T) {
	_, notExist := os.ReadFile("no-such-dir/release.yml")
	if !errors.Is(notExist, fs.ErrNotExist) {
		t.Fatalf("os.ReadFile of a missing file returned %v, want an error wrapping fs.ErrNotExist", notExist)
	}
	for _, tc := range []struct {
		name       string
		err        error
		testSrcDir string
		want       bool
	}{
		{name: "read succeeded under Bazel", err: nil, testSrcDir: "/srcdir", want: false},
		{name: "missing under go test", err: notExist, testSrcDir: "", want: false},
		{name: "missing under Bazel", err: notExist, testSrcDir: "/srcdir", want: true},
		{name: "permission denied under Bazel", err: &fs.PathError{Op: "open", Path: releaseWorkflowPath, Err: fs.ErrPermission}, testSrcDir: "/srcdir", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := skipMissingReleaseWorkflow(tc.err, tc.testSrcDir); got != tc.want {
				t.Errorf("skipMissingReleaseWorkflow(%v, %q) = %v, want %v", tc.err, tc.testSrcDir, got, tc.want)
			}
		})
	}
}
