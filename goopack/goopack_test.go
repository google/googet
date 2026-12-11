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

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/googet/v3/client"
	"github.com/google/googet/v3/download"
	"github.com/google/googet/v3/goolib"
	"github.com/google/googet/v3/oswrap"
	"github.com/google/googet/v3/testutil"
	"github.com/google/googet/v3/verify"
	"github.com/google/logger"
)

func TestPathMatch(t *testing.T) {
	tests := []struct {
		pattern, path string
		result        bool
	}{
		{"/path**.file", "/path/to.file", true},
		{"/path[a-z]", "/pathb", false},
		{"/path[a-z]", "/path[a-z]", true},
		{"path/*/file", "path/to/file", true},
		{"path/*/file", "path/to/the/file", false},
		{"path/**/file", "path/to/the/file", true},
		{"^$[a(-z])%{}}\\{{\\", "^$[a(-z])%{}}\\{{\\", true},
	}

	for _, test := range tests {
		res, err := pathMatch(test.pattern, test.path)
		if err != nil {
			t.Fatalf("match %q %q: %v", test.pattern, test.path, err)
		}
		if res != test.result {
			t.Fatalf("match %q %q: expected %v got %v", test.pattern, test.path, test.result, res)
		}
	}
}

func TestMergeWalks(t *testing.T) {
	before := []pathWalk{
		{[][]string{{"path", "to", "file"}}, -1},
		// Foo/bar/baz cases cover that the outer and inner loops of the walk
		// elimination need to be travel in opposite directions.
		{[][]string{{"foo", "bar", "*.txt"}}, 2},
		{[][]string{{"foo", "baz", "*"}}, 2},
		// Ensure coverage of element removal from both end and middle.
		{[][]string{{"path", "to", "other", "file"}}, -1},
		{[][]string{{"foo", "*"}}, 1},
	}
	expected := []pathWalk{
		{[][]string{{"path", "to", "file"}}, -1},
		{
			[][]string{
				{"foo", "bar", "*.txt"},
				{"foo", "baz", "*"},
				{"foo", "*"},
			}, 1,
		},
		{[][]string{{"path", "to", "other", "file"}}, -1},
	}
	after := mergeWalks(before)

	if !reflect.DeepEqual(after, expected) {
		t.Fatalf("mergeWalks: \nexp'd  %v \nactual %v", expected, after)
	}
}

func TestMapFiles(t *testing.T) {
	tempDir, err := ioutil.TempDir("", "")
	if err != nil {
		t.Fatalf("error creating temp directory: %v", err)
	}
	defer oswrap.RemoveAll(tempDir)
	wf1 := filepath.FromSlash(path.Join(tempDir, "globme.file"))
	f, err := oswrap.Create(wf1)
	if err != nil {
		t.Fatalf("error creating test file: %v", err)
	}
	f.Close()
	f, err = oswrap.Create(path.Join(tempDir, "notme.file"))
	if err != nil {
		t.Fatalf("error creating test file: %v", err)
	}
	f.Close()
	wd := path.Join(tempDir, "globdir")
	if err := oswrap.Mkdir(wd, 0755); err != nil {
		t.Fatalf("error creating test directory: %v", err)
	}
	wf2 := filepath.FromSlash(path.Join(wd, "globmetoo.file"))
	f, err = oswrap.Create(wf2)
	if err != nil {
		t.Fatalf("error creating test file: %v", err)
	}
	f.Close()
	f, err = oswrap.Create(path.Join(tempDir, "notmeeither.file"))
	if err != nil {
		t.Fatalf("error creating test file: %v", err)
	}
	f.Close()

	ps := []goolib.PkgSources{
		{
			Include: []string{"**"},
			Exclude: []string{"notme*"},
			Target:  "foo",
			Root:    tempDir,
		},
	}
	fm, err := mapFiles(ps)
	if err != nil {
		t.Fatalf("error getting file map: %v", err)
	}
	em := fileMap{"foo": []string{wf1}, strings.Join([]string{"foo", "globdir"}, "/"): []string{wf2}}
	if !reflect.DeepEqual(fm, em) {
		t.Errorf("did not get expected package map: got %v, want %v", fm, em)
	}
}

func TestWriteFiles(t *testing.T) {
	tempDir, err := ioutil.TempDir("", "")
	if err != nil {
		t.Errorf("error creating temp directory: %v", err)
	}
	defer oswrap.RemoveAll(tempDir)
	wf := path.Join(tempDir, "test.pkg")
	f, err := oswrap.Create(wf)
	if err != nil {
		t.Errorf("error creating test package: %v", err)
	}
	f.Close()
	fm := fileMap{"foo": []string{wf}}
	ef := path.Join("foo", path.Base(wf))

	buf := new(bytes.Buffer)
	tw := tar.NewWriter(buf)
	if err := writeFiles(tw, fm); err != nil {
		t.Errorf("error writing files to zip: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Errorf("error closing zip writer: %v", err)
	}
	tr := tar.NewReader(buf)
	hdr, err := tr.Next()
	if err != nil {
		t.Error(err)
	}
	if hdr.Name != ef {
		t.Errorf("zip contains unexpected file: expect %q got %q", ef, f.Name())
	}
}

func TestPopulateVars(t *testing.T) {
	flag.String("var:TestPopulateVars1", "", "")
	flag.String("var:TestPopulateVars2", "", "")
	flag.CommandLine.Parse([]string{"-var:TestPopulateVars1", "value", "-var:TestPopulateVars2=value"})
	want := map[string]string{"TestPopulateVars1": "value", "TestPopulateVars2": "value"}

	got := populateVars()
	if !reflect.DeepEqual(want, got) {
		t.Errorf("want: %q, got: %q", want, got)
	}
}

func TestAddFlags(t *testing.T) {
	firstFlag := "var:first_var"
	secondFlag := "var:second_var"
	value := "value"

	flag.Bool("var:test2", false, "")
	flag.CommandLine.Parse([]string{"-var:test2"})

	args := []string{"-var:test2", "-" + firstFlag, value, fmt.Sprintf("--%s=%s", secondFlag, value), "var:not_a_flag", "also_not_a_flag"}
	before := flag.NFlag()
	addFlags(args)
	flag.CommandLine.Parse(args)
	after := flag.NFlag()

	want := before + 2
	if after != want {
		t.Errorf("number of flags after does not match expectation, want %d, got %d", want, after)
	}

	for _, fn := range []string{firstFlag, secondFlag} {
		got := flag.Lookup(fn).Value.String()
		if got != value {
			t.Errorf("flag %q value %q!=%q", fn, got, value)
		}
	}
}

// packageFixture returns a single-folder fileMap, so that writeFiles emits
// entries in a deterministic order, and a GooSpec for it.
func packageFixture(t *testing.T) (fileMap, *goolib.GooSpec) {
	t.Helper()
	src := t.TempDir()
	f := filepath.Join(src, "payload.bin")
	if err := os.WriteFile(f, bytes.Repeat([]byte("goopack payload "), 4096), 0644); err != nil {
		t.Fatal(err)
	}
	gs := &goolib.GooSpec{PackageSpec: &goolib.PkgSpec{Name: "test", Version: "1.2.3@4", Arch: "noarch"}}
	return fileMap{"bin": []string{f}}, gs
}

// readPackage returns the contents of the package that packageFiles wrote to
// dir for gs.
func readPackage(t *testing.T, gs *goolib.GooSpec, dir string) []byte {
	t.Helper()
	pn := goolib.PackageInfo{Name: gs.PackageSpec.Name, Arch: gs.PackageSpec.Arch, Ver: gs.PackageSpec.Version}.PkgName()
	b, err := os.ReadFile(filepath.Join(dir, pn))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPackageFilesCompression(t *testing.T) {
	for _, tc := range []struct {
		format string
		magic  []byte
	}{
		{goolib.CompressionGzip, []byte{0x1f, 0x8b}},
		{goolib.CompressionZstd, []byte{0x28, 0xb5, 0x2f, 0xfd}},
	} {
		t.Run(tc.format, func(t *testing.T) {
			fm, gs := packageFixture(t)
			dir := t.TempDir()
			if err := packageFiles(fm, gs, dir, tc.format); err != nil {
				t.Fatalf("packageFiles: %v", err)
			}
			b := readPackage(t, gs, dir)
			if !bytes.HasPrefix(b, tc.magic) {
				t.Errorf("package starts with % x, want prefix % x", b[:min(len(b), 4)], tc.magic)
			}
			spec, err := goolib.ExtractPkgSpec(bytes.NewReader(b))
			if err != nil {
				t.Fatalf("ExtractPkgSpec: %v", err)
			}
			if diff := cmp.Diff(gs.PackageSpec, spec); diff != "" {
				t.Errorf("package spec mismatch (-want +got):\n%s", diff)
			}

			rc, err := goolib.NewPackageReader(bytes.NewReader(b))
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()
			var names []string
			tr := tar.NewReader(rc)
			for {
				h, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				names = append(names, h.Name)
			}
			if diff := cmp.Diff([]string{"bin/payload.bin", "test.pkgspec"}, names); diff != "" {
				t.Errorf("package entries mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestPackageFilesDefaultIsPlainGzip checks that, without -compression,
// goopack still writes packages that clients older than zstd support read with
// gzip.NewReader directly.
func TestPackageFilesDefaultIsPlainGzip(t *testing.T) {
	def := flag.Lookup("compression").DefValue
	if def != goolib.CompressionGzip {
		t.Fatalf("-compression default = %q, want %q", def, goolib.CompressionGzip)
	}
	fm, gs := packageFixture(t)
	dir := t.TempDir()
	if err := packageFiles(fm, gs, dir, def); err != nil {
		t.Fatalf("packageFiles: %v", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(readPackage(t, gs, dir)))
	if err != nil {
		t.Fatalf("default package is not gzip: %v", err)
	}
	ps, err := goolib.ReadPackageSpec(zr)
	if err != nil {
		t.Fatalf("ReadPackageSpec: %v", err)
	}
	if diff := cmp.Diff(gs.PackageSpec, ps); diff != "" {
		t.Errorf("package spec mismatch (-want +got):\n%s", diff)
	}
}

func TestPackageFilesInvalidCompression(t *testing.T) {
	fm, gs := packageFixture(t)
	dir := t.TempDir()
	if err := packageFiles(fm, gs, dir, "xz"); err == nil {
		t.Fatal("packageFiles with compression \"xz\" succeeded, want error")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("packageFiles left %d entries in the output dir, want none", len(entries))
	}
}

func TestMainInterruptedReraises(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses Linux build script and Unix signal forwarding")
	}
	const envKey = "GOOPACK_INTERRUPT_SPEC"
	if spec := os.Getenv(envKey); spec != "" {
		os.Args = []string{"goopack", "-output_dir=" + filepath.Dir(spec), spec}
		main()
		return
	}

	for _, tt := range []struct {
		name    string
		script  string
		wantGoo bool
	}{
		{"during build", "#!/bin/sh\nkill -TERM $PPID\nsleep 10\n", false},
		// Signal arrives once Run has reaped the build step while draining
		// stdout, so createPackage succeeds and main's trailing Reraise handles it.
		{"after build exit", "#!/bin/sh\n(while kill -0 $$ 2>/dev/null; do sleep 0.01; done; kill -TERM $PPID; sleep 0.5) &\nexit 0\n", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "build.sh"), []byte(tt.script), 0755); err != nil {
				t.Fatal(err)
			}
			specPath := filepath.Join(dir, "pkg.goospec")
			spec := `{"name":"pkg","version":"1.0.0@1","arch":"noarch","build":{"linux":"build.sh"}}`
			if err := os.WriteFile(specPath, []byte(spec), 0644); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command(os.Args[0], "-test.run=^TestMainInterruptedReraises$")
			cmd.Env = append(os.Environ(), envKey+"="+specPath, "GORACE=atexit_sleep_ms=0")
			out, err := cmd.CombinedOutput()
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("goopack helper Wait() = %v, want *exec.ExitError\noutput:\n%s", err, out)
			}
			ws := ee.Sys().(syscall.WaitStatus)
			if !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
				t.Fatalf("goopack helper exit status = %v, want killed by SIGTERM\noutput:\n%s", ee, out)
			}
			_, serr := os.Stat(filepath.Join(dir, "pkg.noarch.1.0.0@1.goo"))
			if got := serr == nil; got != tt.wantGoo {
				t.Errorf(".goo output exists = %v (stat err = %v), want %v", got, serr, tt.wantGoo)
			}
		})
	}
}

func TestCreatePackageDisablesInactivityWatchdog(t *testing.T) {
	// createPackage turns the watchdog off before it runs any build step.
	dir := t.TempDir()
	orig := goolib.InactivityMode
	t.Cleanup(func() { goolib.InactivityMode = orig })
	goolib.InactivityMode = goolib.InactivityEnforce
	gs := &goolib.GooSpec{PackageSpec: &goolib.PkgSpec{Name: "pkg", Version: "1.0.0@1", Arch: "noarch"}}
	if err := createPackage(gs, dir, dir, goolib.CompressionGzip); err != nil {
		t.Fatalf("createPackage() error = %v", err)
	}
	if got, want := goolib.InactivityMode, goolib.InactivityOff; got != want {
		t.Errorf("goolib.InactivityMode after createPackage() = %q, want %q", got, want)
	}
}

func TestWriteFilesModeNormalization(t *testing.T) {
	tests := []struct {
		name      string
		inputMode os.FileMode
		wantMode  int64
		special   bool
		unixOnly  bool
	}{
		{name: "readonly_0444", inputMode: 0444, wantMode: 0644},
		{name: "readonly_exec_0555", inputMode: 0555, wantMode: 0755, unixOnly: true},
		{name: "owner_readonly_0400", inputMode: 0400, wantMode: 0600, unixOnly: true},
		{name: "owner_readexec_0500", inputMode: 0500, wantMode: 0700, unixOnly: true},
		{name: "group_exec_0750", inputMode: 0750, wantMode: 0750, unixOnly: true},
		{name: "standard_0644", inputMode: 0644, wantMode: 0644, unixOnly: true},
		{name: "setuid_0555_stripped", inputMode: os.ModeSetuid | 0555, wantMode: 0755, special: true, unixOnly: true},
		{name: "setgid_0444_stripped", inputMode: os.ModeSetgid | 0444, wantMode: 0644, special: true, unixOnly: true},
		{name: "sticky_0555_stripped", inputMode: os.ModeSticky | 0555, wantMode: 0755, special: true, unixOnly: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unixOnly && runtime.GOOS == "windows" {
				t.Skip("Unix permission bit combination not supported on Windows")
			}
			dir := t.TempDir()
			f := filepath.Join(dir, "file.bin")
			if err := os.WriteFile(f, []byte("payload"), 0644); err != nil {
				t.Fatalf("os.WriteFile(%q) failed: %v", f, err)
			}
			t.Cleanup(func() { os.Chmod(f, 0644) })
			if err := os.Chmod(f, tc.inputMode); err != nil {
				if tc.special {
					t.Skipf("filesystem does not allow chmod %v: %v", tc.inputMode, err)
				}
				t.Fatalf("os.Chmod(%q, %v) failed: %v", f, tc.inputMode, err)
			}
			if tc.special {
				fi, err := os.Stat(f)
				if err != nil {
					t.Fatalf("os.Stat(%q) failed: %v", f, err)
				}
				if fi.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0 {
					t.Skipf("filesystem stripped special bits from %v (got %v)", tc.inputMode, fi.Mode())
				}
			}

			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			if err := writeFiles(tw, fileMap{"bin": []string{f}}); err != nil {
				t.Fatalf("writeFiles(mode=%v) error = %v", tc.inputMode, err)
			}
			if err := tw.Close(); err != nil {
				t.Fatalf("tar.Writer.Close() error = %v", err)
			}
			tr := tar.NewReader(&buf)
			hdr, err := tr.Next()
			if err != nil {
				t.Fatalf("tar.Reader.Next() error = %v", err)
			}
			if hdr.Typeflag != tar.TypeReg {
				t.Errorf("writeFiles(mode=%v) Typeflag = %q, want %q", tc.inputMode, hdr.Typeflag, tar.TypeReg)
			}
			if hdr.Mode&0600 != 0600 {
				t.Errorf("writeFiles(mode=%v) header Mode = %#o, want owner read+write bits (0600) set", tc.inputMode, hdr.Mode)
			}
			if hdr.Mode&^0777 != 0 {
				t.Errorf("writeFiles(mode=%v) header Mode = %#o, want no bits outside 0777", tc.inputMode, hdr.Mode)
			}
			if runtime.GOOS != "windows" && hdr.Mode != tc.wantMode {
				t.Errorf("writeFiles(mode=%v) header Mode = %#o, want %#o", tc.inputMode, hdr.Mode, tc.wantMode)
			}
		})
	}
}

func TestPackageFilesEmitsRegularWritableHeaders(t *testing.T) {
	src := t.TempDir()
	f := filepath.Join(src, "script.sh")
	if err := os.WriteFile(f, []byte("#!/bin/sh\nexit 0\n"), 0644); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", f, err)
	}
	t.Cleanup(func() { os.Chmod(f, 0644) })
	inMode := os.FileMode(0555)
	if runtime.GOOS == "windows" {
		inMode = 0444
	}
	if err := os.Chmod(f, inMode); err != nil {
		t.Fatalf("os.Chmod(%q, %04o) failed: %v", f, inMode, err)
	}
	gs := &goolib.GooSpec{PackageSpec: &goolib.PkgSpec{Name: "norm", Version: "1.0.0@1", Arch: "noarch"}}
	outDir := t.TempDir()
	if err := packageFiles(fileMap{"scripts": []string{f}}, gs, outDir, goolib.CompressionGzip); err != nil {
		t.Fatalf("packageFiles() error = %v", err)
	}

	b := readPackage(t, gs, outDir)
	rc, err := goolib.NewPackageReader(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("goolib.NewPackageReader() error = %v", err)
	}
	defer rc.Close()

	tr := tar.NewReader(rc)
	gotModes := map[string]int64{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar.Reader.Next() error = %v", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			t.Errorf("entry %q Typeflag = %q, want %q", hdr.Name, hdr.Typeflag, tar.TypeReg)
		}
		if hdr.Mode&0600 != 0600 {
			t.Errorf("entry %q Mode = %#o, want owner read+write bits (0600) set", hdr.Name, hdr.Mode)
		}
		if hdr.Mode&^0777 != 0 {
			t.Errorf("entry %q Mode = %#o, want no special bits outside 0777", hdr.Name, hdr.Mode)
		}
		gotModes[hdr.Name] = hdr.Mode
	}
	if _, ok := gotModes["scripts/script.sh"]; !ok {
		t.Errorf("package entries = %v, want scripts/script.sh", gotModes)
	}
	if _, ok := gotModes["norm.pkgspec"]; !ok {
		t.Errorf("package entries = %v, want norm.pkgspec", gotModes)
	}
	if runtime.GOOS != "windows" {
		if got := gotModes["scripts/script.sh"]; got != 0755 {
			t.Errorf("entry scripts/script.sh Mode = %#o, want %#o", got, int64(0755))
		}
	}
}

// TestGoopackToVerifyCommandEndToEnd exercises the full packaging, download,
// single-file verify extraction, full-package retry extraction, and second
// verification flow using read-only source inputs.
func TestGoopackToVerifyCommandEndToEnd(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skipf("goolib.Exec does not support %s", runtime.GOOS)
	}
	logger.Init("test", false, false, io.Discard)
	origInactivity := goolib.InactivityMode
	t.Cleanup(func() { goolib.InactivityMode = origInactivity })

	scriptName := "verify.sh"
	scriptBody := "#!/bin/sh\n[ -f \"$(dirname \"$0\")/helper.txt\" ]\n"
	scriptInMode := os.FileMode(0555)
	if runtime.GOOS == "windows" {
		scriptName = "verify.cmd"
		scriptBody = "@if exist \"%~dp0helper.txt\" (exit /b 0) else (exit /b 1)\r\n"
		scriptInMode = 0444
	}

	downloader, err := client.NewDownloader("")
	if err != nil {
		t.Fatalf("client.NewDownloader() failed: %v", err)
	}

	for _, format := range goolib.CompressionFormats() {
		t.Run(format, func(t *testing.T) {
			srcDir := t.TempDir()
			scriptSrc := filepath.Join(srcDir, scriptName)
			helperSrc := filepath.Join(srcDir, "helper.txt")
			if err := os.WriteFile(scriptSrc, []byte(scriptBody), 0644); err != nil {
				t.Fatalf("os.WriteFile(%q) failed: %v", scriptSrc, err)
			}
			if err := os.WriteFile(helperSrc, []byte("ok"), 0644); err != nil {
				t.Fatalf("os.WriteFile(%q) failed: %v", helperSrc, err)
			}
			t.Cleanup(func() {
				os.Chmod(scriptSrc, 0644)
				os.Chmod(helperSrc, 0644)
			})
			if err := os.Chmod(scriptSrc, scriptInMode); err != nil {
				t.Fatalf("os.Chmod(%q, %04o) failed: %v", scriptSrc, scriptInMode, err)
			}
			if err := os.Chmod(helperSrc, 0444); err != nil {
				t.Fatalf("os.Chmod(%q, 0444) failed: %v", helperSrc, err)
			}

			gs := &goolib.GooSpec{
				PackageSpec: &goolib.PkgSpec{
					Name:    "e2epkg",
					Version: "1.0.0@1",
					Arch:    "noarch",
					Verify:  goolib.ExecFile{Path: "scripts/" + scriptName},
				},
				Sources: []goolib.PkgSources{
					{
						Include: []string{scriptName, "helper.txt"},
						Target:  "scripts",
						Root:    srcDir,
					},
				},
			}
			outDir := t.TempDir()
			if err := createPackage(gs, srcDir, outDir, format); err != nil {
				t.Fatalf("createPackage(%s) failed: %v", format, err)
			}

			pkgBytes := readPackage(t, gs, outDir)
			checksum := goolib.Checksum(bytes.NewReader(pkgBytes))
			srv, gets := testutil.ServeBytes(t, pkgBytes)

			pkgName := goolib.PackageInfo{Name: gs.PackageSpec.Name, Arch: gs.PackageSpec.Arch, Ver: gs.PackageSpec.Version}.PkgName()
			localPath := filepath.Join(t.TempDir(), "missing-cache", pkgName)
			ps := client.PackageState{
				LocalPath:   localPath,
				DownloadURL: srv.URL + "/" + pkgName,
				Checksum:    checksum,
				PackageSpec: gs.PackageSpec,
			}

			ok, err := verify.Command(t.Context(), ps, downloader)
			if err != nil {
				t.Fatalf("verify.Command(%s) error = %v, want nil", format, err)
			}
			if !ok {
				t.Errorf("verify.Command(%s) = false, want true", format)
			}
			if got := gets.Load(); got != 1 {
				t.Errorf("verify.Command(%s) GET downloads = %d, want 1", format, got)
			}

			extractDir := download.ExtractDir(localPath)
			for _, rel := range []string{filepath.Join("scripts", scriptName), filepath.Join("scripts", "helper.txt")} {
				p := filepath.Join(extractDir, rel)
				fi, err := os.Stat(p)
				if err != nil {
					t.Errorf("os.Stat(%q) after verify.Command failed: %v", p, err)
					continue
				}
				if fi.Mode().Perm()&0600 != 0600 {
					t.Errorf("extracted %q mode = %04o, want owner read+write bits (0600) set", rel, fi.Mode().Perm())
				}
			}
			// Removing localPath verifies no open file handle remains (especially on Windows).
			if err := os.Remove(localPath); err != nil {
				t.Errorf("os.Remove(%q) after verify.Command failed: %v", localPath, err)
			}
		})
	}
}
