/*
Copyright 2018 Google Inc. All Rights Reserved.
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

package verify

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/googet/v3/client"
	"github.com/google/googet/v3/download"
	"github.com/google/googet/v3/goolib"
	"github.com/google/googet/v3/oswrap"
	"github.com/google/googet/v3/testutil"
	"github.com/google/logger"
)

func TestMain(m *testing.M) {
	// Initialize the logger.
	logger.Init("test", false, false, ioutil.Discard)
	os.Exit(m.Run())
}

func TestFiles(t *testing.T) {
	tempDir, err := ioutil.TempDir("", "")
	if err != nil {
		t.Fatalf("error creating temp directory: %v", err)
	}
	defer oswrap.RemoveAll(tempDir)

	testFile := filepath.Join(tempDir, "test")
	f, err := os.Create(testFile)
	if err != nil {
		t.Fatalf("error creating temp file: %v", err)
	}
	chksm := goolib.Checksum(f)
	if err := f.Close(); err != nil {
		t.Fatalf("error saving temp file: %v", err)
	}

	table := []struct {
		testCase string
		ps       client.PackageState
		verify   bool
	}{
		{"no files at all", client.PackageState{PackageSpec: &goolib.PkgSpec{Name: "foo", Arch: "noarch", Version: "1.0.0@1"}}, true},
		{"no files found", client.PackageState{InstalledFiles: map[string]string{"foo": "bar"}, PackageSpec: &goolib.PkgSpec{Name: "foo", Arch: "noarch", Version: "1.0.0@1"}}, false},
		{"file checksum does not match", client.PackageState{InstalledFiles: map[string]string{testFile: "bar"}, PackageSpec: &goolib.PkgSpec{Name: "foo", Arch: "noarch", Version: "1.0.0@1"}}, false},
		{"file checksum matches", client.PackageState{InstalledFiles: map[string]string{testFile: chksm}, PackageSpec: &goolib.PkgSpec{Name: "foo", Arch: "noarch", Version: "1.0.0@1"}}, true},
		{"should skip folder", client.PackageState{InstalledFiles: map[string]string{tempDir: "", testFile: chksm}, PackageSpec: &goolib.PkgSpec{Name: "foo", Arch: "noarch", Version: "1.0.0@1"}}, true},
	}
	for _, tt := range table {
		verify, err := Files(tt.ps)
		if err != nil {
			t.Errorf("%q: error running verify: %v", tt.testCase, err)
		}
		if verify != tt.verify {
			t.Errorf("%q: unexpected verification result, want: %t, got: %t", tt.testCase, tt.verify, verify)
		}
	}
}

// openHandles returns how many of this process's file descriptors refer to
// path, and false when /proc/self/fd isn't available to count them.
func openHandles(path string) (int, bool) {
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0, false
	}
	n := 0
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
		if err == nil && target == path {
			n++
		}
	}
	return n, true
}

func TestFilesReleasesDirectoryAndFileHandles(t *testing.T) {
	// openHandles compares against /proc/self/fd link targets, which are fully
	// resolved, so resolve symlinks in the temporary directory's path too.
	tempDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tempDir, "dir")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("contents"), 0644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	chksm := goolib.Checksum(f)
	f.Close()

	ps := client.PackageState{
		InstalledFiles: map[string]string{dir: "", file: chksm},
		PackageSpec:    &goolib.PkgSpec{Name: "foo", Arch: "noarch", Version: "1.0.0@1"},
	}
	ok, err := Files(ps)
	if err != nil || !ok {
		t.Fatalf("Files(%v) = %t, %v; want true, nil", ps.InstalledFiles, ok, err)
	}
	for _, p := range []string{dir, file} {
		if n, ok := openHandles(p); ok && n != 0 {
			t.Errorf("%d open handles to %q after Files, want 0", n, p)
		}
	}
	// Windows refuses to remove a file or directory while a handle to it is
	// open.
	for _, p := range []string{file, dir} {
		if err := os.Remove(p); err != nil {
			t.Errorf("os.Remove(%q) after Files: %v", p, err)
		}
	}
}

func TestExtractVerify(t *testing.T) {
	files := []testutil.File{
		{Name: "payload.txt", Mode: 0644, Body: []byte("payload")},
		{Name: "verify.ps1", Mode: 0750, Body: []byte("exit 0")},
	}
	for _, format := range goolib.CompressionFormats() {
		t.Run(format, func(t *testing.T) {
			var pkg bytes.Buffer
			testutil.WritePackage(t, &pkg, format, files)

			dir := filepath.Join(t.TempDir(), "verify")
			if err := extractVerify(bytes.NewReader(pkg.Bytes()), "verify.ps1", dir); err != nil {
				t.Fatalf("extractVerify: %v", err)
			}
			path := filepath.Join(dir, "verify.ps1")
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != "exit 0" {
				t.Errorf("verify file contents = %q, want %q", got, "exit 0")
			}
			// Windows does not keep Unix permission bits.
			if runtime.GOOS != "windows" {
				fi, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if fi.Mode().Perm() != 0750 {
					t.Errorf("verify file mode = %v, want %v", fi.Mode().Perm(), os.FileMode(0750))
				}
			}

			err = extractVerify(bytes.NewReader(pkg.Bytes()), "missing.ps1", t.TempDir())
			want := `verify command "missing.ps1" not found in package`
			if err == nil || err.Error() != want {
				t.Errorf("extractVerify with missing command: error = %v, want %q", err, want)
			}
		})
	}
}

func TestCommandLocalPackage(t *testing.T) {
	// The verify script must be runnable by goolib.Exec on the test OS.
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skipf("goolib.Exec does not support %s", runtime.GOOS)
	}
	script, body := "verify.sh", "#!/bin/sh\nexit 0\n"
	if runtime.GOOS == "windows" {
		script, body = "verify.cmd", "@exit /b 0\r\n"
	}
	downloader, err := client.NewDownloader("")
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range goolib.CompressionFormats() {
		t.Run(format, func(t *testing.T) {
			var pkg bytes.Buffer
			testutil.WritePackage(t, &pkg, format, []testutil.File{
				{Name: script, Mode: 0755, Body: []byte(body)},
			})
			srv, downloads := testutil.ServeBytes(t, pkg.Bytes())
			for _, tc := range []struct {
				name          string
				local         []byte // Contents of the cached package; nil means none.
				wantDownloads int32
			}{
				// A cached package whose checksum matches is verified from the
				// local file.
				{"cache hit", pkg.Bytes(), 0},
				// Otherwise the package is downloaded again.
				{"cache miss", nil, 1},
				{"stale cache", []byte("not the package"), 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					local := filepath.Join(t.TempDir(), "foo.noarch.1.0.0@1.goo")
					if tc.local != nil {
						if err := os.WriteFile(local, tc.local, 0644); err != nil {
							t.Fatal(err)
						}
					}
					ps := client.PackageState{
						LocalPath:   local,
						DownloadURL: srv.URL + "/foo.noarch.1.0.0@1.goo",
						Checksum:    goolib.Checksum(bytes.NewReader(pkg.Bytes())),
						PackageSpec: &goolib.PkgSpec{
							Name:    "foo",
							Arch:    "noarch",
							Version: "1.0.0@1",
							Verify:  goolib.ExecFile{Path: script},
						},
					}
					downloads.Store(0)
					ok, err := Command(context.Background(), ps, downloader)
					if err != nil {
						t.Fatalf("Command: %v", err)
					}
					if !ok {
						t.Error("Command = false, want true")
					}
					if got := downloads.Load(); got != tc.wantDownloads {
						t.Errorf("downloads = %d, want %d", got, tc.wantDownloads)
					}
				})
			}
		})
	}
}

func writeVerifyGoo(t *testing.T, gooPath, script string) goolib.PkgSpec {
	t.Helper()
	ps := goolib.PkgSpec{
		Name:    "foo",
		Arch:    "noarch",
		Version: "1.0.0@1",
		Verify:  goolib.ExecFile{Path: "verify.sh"},
	}
	specJSON, err := json.Marshal(ps)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(gooPath)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for _, entry := range []struct {
		name string
		mode int64
		body []byte
	}{
		{"verify.sh", 0755, []byte(script)},
		{"extra", 0644, []byte("x")},
		{"foo.pkgspec", 0644, specJSON},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: entry.name, Mode: entry.mode, Size: int64(len(entry.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(entry.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gw.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
	return ps
}

func TestCommandInterrupted(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses Linux shell script and Unix signal forwarding")
	}
	const envKey = "GOOGET_VERIFY_INTERRUPT_MODE"
	if mode := os.Getenv(envKey); mode != "" {
		dir := t.TempDir()
		gooPath := filepath.Join(dir, "foo.noarch.1.0.0@1.goo")
		script := "#!/bin/sh\nkill -TERM $PPID\nsleep 10\n"
		switch mode {
		case "retry":
			// Fail the initial single-file run so Command extracts the full
			// package and runs the second system.Verify call.
			script = "#!/bin/sh\n[ -f \"$(dirname \"$0\")/extra\" ] || exit 1\nkill -TERM $PPID\nsleep 10\n"
		case "after-exit":
			// Fail the initial single-file run and signal once Run has reaped
			// the shell while still draining stdout, so Command aborts before
			// extracting the full package.
			script = "#!/bin/sh\n(while kill -0 $$ 2>/dev/null; do sleep 0.01; done; kill -TERM $PPID; sleep 0.5) &\nexit 1\n"
		}
		ps := writeVerifyGoo(t, gooPath, script)

		state := client.PackageState{LocalPath: gooPath, PackageSpec: &ps}
		ok, err := Command(t.Context(), state, nil)
		if ok || !errors.Is(err, goolib.ErrInterrupted) {
			t.Fatalf("Command() = %v, %v, want false, %v", ok, err, goolib.ErrInterrupted)
		}
		if mode != "retry" {
			extractDir := strings.TrimSuffix(gooPath, ".goo")
			if _, serr := os.Stat(filepath.Join(extractDir, "extra")); !os.IsNotExist(serr) {
				t.Fatalf("Command() extracted full package after interrupt (stat err = %v)", serr)
			}
		}
		// Once interrupted, a later Command call must fail fast before pulling
		// a missing local package.
		missing := client.PackageState{LocalPath: filepath.Join(dir, "missing.goo"), PackageSpec: &ps}
		if ok, err := Command(t.Context(), missing, nil); ok || !errors.Is(err, goolib.ErrInterrupted) {
			t.Fatalf("second Command() = %v, %v, want false, %v", ok, err, goolib.ErrInterrupted)
		}
		return
	}

	for _, mode := range []string{"first", "retry", "after-exit"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestCommandInterrupted$")
			cmd.Env = append(os.Environ(), envKey+"="+mode, "GORACE=atexit_sleep_ms=0")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("subprocess (%s) failed: %v\n%s", mode, err, out)
			}
		})
	}
}

func TestCommandTimeout(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses Linux shell script")
	}
	orig := goolib.Timeout
	t.Cleanup(func() { goolib.Timeout = orig })
	goolib.Timeout = 100 * time.Millisecond

	dir := t.TempDir()
	runsFile := filepath.Join(dir, "runs")
	gooPath := filepath.Join(dir, "foo.noarch.1.0.0@1.goo")
	ps := writeVerifyGoo(t, gooPath, fmt.Sprintf("#!/bin/sh\necho x >> %q\nsleep 10\n", runsFile))

	ok, err := Command(t.Context(), client.PackageState{LocalPath: gooPath, PackageSpec: &ps}, nil)
	if ok || err != nil {
		t.Fatalf("Command() = %v, %v, want false, nil", ok, err)
	}
	runs, rerr := os.ReadFile(runsFile)
	if rerr != nil || string(runs) != "x\n" {
		t.Errorf("verify script runs = %q (err %v), want exactly 1 run", runs, rerr)
	}
	extractDir := strings.TrimSuffix(gooPath, ".goo")
	if _, serr := os.Stat(filepath.Join(extractDir, "extra")); !os.IsNotExist(serr) {
		t.Errorf("Command() extracted full package after timeout (stat err = %v)", serr)
	}
}

func TestRetryFromFullPackage(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"exit failure", errors.New("command exited with error code 1"), true},
		{"interrupted", fmt.Errorf("wrap: %w", goolib.ErrInterrupted), false},
		{"timeout", fmt.Errorf("wrap: %w", goolib.ErrTimeout), false},
		{"inactive", fmt.Errorf("wrap: %w", goolib.ErrInactive), false},
		{"dialog", fmt.Errorf("wrap: %w", goolib.ErrDialog), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := retryFromFullPackage(tt.err); got != tt.want {
				t.Errorf("retryFromFullPackage(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// gzipBytes compresses raw bytes with gzip.
func gzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	gw := gzip.NewWriter(&out)
	if _, err := gw.Write(raw); err != nil {
		t.Fatalf("gzip.Writer.Write() failed: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip.Writer.Close() failed: %v", err)
	}
	return out.Bytes()
}

// newTestDownloader returns a client.Downloader for tests.
func newTestDownloader(t *testing.T) *client.Downloader {
	t.Helper()
	d, err := client.NewDownloader("")
	if err != nil {
		t.Fatalf("client.NewDownloader() failed: %v", err)
	}
	return d
}

// newTestPackageState constructs a PackageState for foo.noarch.1.0.0@1.
func newTestPackageState(localPath, downloadURL, checksum, verifyPath string) client.PackageState {
	return client.PackageState{
		LocalPath:   localPath,
		DownloadURL: downloadURL,
		Checksum:    checksum,
		PackageSpec: &goolib.PkgSpec{
			Name:    "foo",
			Arch:    "noarch",
			Version: "1.0.0@1",
			Verify:  goolib.ExecFile{Path: verifyPath},
		},
	}
}

// verifyScriptForOS returns an OS-runnable script filename and body that exits 0.
func verifyScriptForOS() (string, string) {
	if runtime.GOOS == "windows" {
		return "verify.cmd", "@exit /b 0\r\n"
	}
	return "verify.sh", "#!/bin/sh\nexit 0\n"
}

func TestExtractVerifyAllowedAndReadOnlyRetry(t *testing.T) {
	umask := testutil.Umask(t)
	tests := []struct {
		name     string
		mode     int64
		wantUnix os.FileMode
	}{
		{name: "mode_0555", mode: 0555, wantUnix: 0755},
		{name: "mode_0444", mode: 0444, wantUnix: 0644},
		{name: "mode_0000", mode: 0000, wantUnix: 0600},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rawTar := testutil.BuildTar(t, func(t *testing.T, tw *tar.Writer) {
				// Preceding directory and non-matching file entries must be skipped.
				if err := tw.WriteHeader(&tar.Header{Name: "scripts/", Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
					t.Fatalf("WriteHeader(dir) failed: %v", err)
				}
				other := []byte("ignore")
				if err := tw.WriteHeader(&tar.Header{Name: "other.txt", Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(other))}); err != nil {
					t.Fatalf("WriteHeader(other) failed: %v", err)
				}
				if _, err := tw.Write(other); err != nil {
					t.Fatalf("Write(other) failed: %v", err)
				}
				body := []byte("verify script")
				if err := tw.WriteHeader(&tar.Header{Name: "scripts/verify.sh", Typeflag: tar.TypeReg, Mode: tc.mode, Size: int64(len(body))}); err != nil {
					t.Fatalf("WriteHeader(verify) failed: %v", err)
				}
				if _, err := tw.Write(body); err != nil {
					t.Fatalf("Write(verify) failed: %v", err)
				}
			})
			pkgBytes := gzipBytes(t, rawTar)

			dir := filepath.Join(t.TempDir(), "verify")
			if err := extractVerify(bytes.NewReader(pkgBytes), "scripts/verify.sh", dir); err != nil {
				t.Fatalf("initial extractVerify(mode=%04o) error = %v", tc.mode, err)
			}
			extracted := filepath.Join(dir, "scripts", "verify.sh")
			t.Cleanup(func() { os.Chmod(extracted, 0644) })
			fi, err := os.Lstat(extracted)
			if err != nil {
				t.Fatalf("initial os.Lstat(%q) failed: %v", extracted, err)
			}
			if fi.Mode().Perm()&0600 != 0600 {
				t.Errorf("initial extractVerify(mode=%04o) mode = %04o, want owner read+write (0600) set", tc.mode, fi.Mode().Perm())
			}
			if runtime.GOOS != "windows" {
				want := tc.wantUnix &^ umask
				if fi.Mode().Perm() != want {
					t.Errorf("initial extractVerify(mode=%04o) perm = %04o, want %04o", tc.mode, fi.Mode().Perm(), want)
				}
			}

			// Mark extracted file read-only and verify retry extraction recovers cleanly.
			if err := os.Chmod(extracted, 0444); err != nil {
				t.Fatalf("os.Chmod(%q, 0444) failed: %v", extracted, err)
			}
			if err := extractVerify(bytes.NewReader(pkgBytes), "scripts/verify.sh", dir); err != nil {
				t.Fatalf("retry extractVerify(mode=%04o) over read-only file error = %v", tc.mode, err)
			}
			fi, err = os.Lstat(extracted)
			if err != nil {
				t.Fatalf("retry os.Lstat(%q) failed: %v", extracted, err)
			}
			if fi.Mode().Perm()&0600 != 0600 {
				t.Errorf("retry extractVerify(mode=%04o) mode = %04o, want owner read+write (0600) set", tc.mode, fi.Mode().Perm())
			}
			if runtime.GOOS != "windows" {
				want := tc.wantUnix &^ umask
				if fi.Mode().Perm() != want {
					t.Errorf("retry extractVerify(mode=%04o) perm = %04o, want %04o", tc.mode, fi.Mode().Perm(), want)
				}
			}
		})
	}
}

func TestExtractVerifyLegacyTypeRegA(t *testing.T) {
	rawTar := testutil.BuildTar(t, func(t *testing.T, tw *tar.Writer) {
		body := []byte("legacy script")
		if err := tw.WriteHeader(&tar.Header{Name: "scripts/verify.sh", Typeflag: tar.TypeReg, Mode: 0555, Size: int64(len(body))}); err != nil {
			t.Fatalf("WriteHeader() failed: %v", err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("Write() failed: %v", err)
		}
	})
	pkgBytes := gzipBytes(t, testutil.PatchFirstTarTypeflag(t, rawTar, tar.TypeRegA))

	dir := filepath.Join(t.TempDir(), "verify")
	if err := extractVerify(bytes.NewReader(pkgBytes), "scripts/verify.sh", dir); err != nil {
		t.Fatalf("extractVerify(TypeRegA) error = %v", err)
	}
	extracted := filepath.Join(dir, "scripts", "verify.sh")
	got, err := os.ReadFile(extracted)
	if err != nil || string(got) != "legacy script" {
		t.Errorf("extracted scripts/verify.sh = %q, %v; want %q, nil", got, err, "legacy script")
	}
}

// TestExtractVerifySkipsPAXGlobalHeader checks that a PAX global header, even
// one named like the verify command, is skipped rather than refused.
func TestExtractVerifySkipsPAXGlobalHeader(t *testing.T) {
	const body = "script"
	rawTar := testutil.BuildTar(t, func(t *testing.T, tw *tar.Writer) {
		if err := tw.WriteHeader(&tar.Header{Name: "verify.sh", Typeflag: tar.TypeXGlobalHeader, Format: tar.FormatPAX, PAXRecords: map[string]string{"comment": "global"}}); err != nil {
			t.Fatalf("WriteHeader(global) failed: %v", err)
		}
		if err := tw.WriteHeader(&tar.Header{Name: "verify.sh", Typeflag: tar.TypeReg, Mode: 0755, Size: int64(len(body))}); err != nil {
			t.Fatalf("WriteHeader(reg) failed: %v", err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("Write(reg) failed: %v", err)
		}
	})
	dir := filepath.Join(t.TempDir(), "verify")
	if err := extractVerify(bytes.NewReader(gzipBytes(t, rawTar)), "verify.sh", dir); err != nil {
		t.Fatalf("extractVerify() with PAX global header = %v, want nil", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "verify.sh")); err != nil || string(got) != body {
		t.Errorf("extracted verify.sh = %q, %v; want %q, nil", got, err, body)
	}
}

func TestExtractVerifyRefusesExistingSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "outside.txt")
	if err := os.WriteFile(target, []byte("untouched"), 0644); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", target, err)
	}
	extractDir := filepath.Join(dir, "pkg")
	if err := os.MkdirAll(extractDir, 0755); err != nil {
		t.Fatalf("os.MkdirAll(%q) failed: %v", extractDir, err)
	}
	link := filepath.Join(extractDir, "verify.sh")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("os.Symlink unsupported: %v", err)
	}
	pkgBytes := gzipBytes(t, testutil.BuildTar(t, func(t *testing.T, tw *tar.Writer) {
		body := []byte("overwritten")
		if err := tw.WriteHeader(&tar.Header{Name: "verify.sh", Typeflag: tar.TypeReg, Mode: 0755, Size: int64(len(body))}); err != nil {
			t.Fatalf("WriteHeader() failed: %v", err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("Write() failed: %v", err)
		}
	}))

	err := extractVerify(bytes.NewReader(pkgBytes), "verify.sh", extractDir)
	if !errors.Is(err, download.ErrNonRegularFile) {
		t.Fatalf("extractVerify() over symlink = %v, want %v", err, download.ErrNonRegularFile)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "untouched" {
		t.Errorf("symlink target = %q, %v; want %q, nil", got, err, "untouched")
	}
}

func TestExtractVerifyRejectsNonRegular(t *testing.T) {
	tests := []struct {
		name      string
		hdr       tar.Header
		patchFlag byte
	}{
		{
			name: "symlink",
			hdr:  tar.Header{Name: "verify.sh", Typeflag: tar.TypeSymlink, Linkname: "/bin/sh", Mode: 0777},
		},
		{
			name: "hardlink",
			hdr:  tar.Header{Name: "verify.sh", Typeflag: tar.TypeLink, Linkname: "other.sh", Mode: 0755},
		},
		{
			name: "fifo",
			hdr:  tar.Header{Name: "verify.sh", Typeflag: tar.TypeFifo, Mode: 0644},
		},
		{
			name: "directory",
			hdr:  tar.Header{Name: "verify.sh", Typeflag: tar.TypeDir, Mode: 0755},
		},
		{
			name: "char_device",
			hdr:  tar.Header{Name: "verify.sh", Typeflag: tar.TypeChar, Mode: 0600, Devmajor: 1, Devminor: 3},
		},
		{
			name: "block_device",
			hdr:  tar.Header{Name: "verify.sh", Typeflag: tar.TypeBlock, Mode: 0600, Devmajor: 8, Devminor: 0},
		},
		{
			name:      "unknown_typeflag",
			hdr:       tar.Header{Name: "verify.sh", Typeflag: tar.TypeReg, Mode: 0755, Size: 0},
			patchFlag: 'Z',
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rawBytes := testutil.BuildTar(t, func(t *testing.T, tw *tar.Writer) {
				hdr := tc.hdr
				if err := tw.WriteHeader(&hdr); err != nil {
					t.Fatalf("WriteHeader(%s) failed: %v", tc.name, err)
				}
			})
			if tc.patchFlag != 0 {
				rawBytes = testutil.PatchFirstTarTypeflag(t, rawBytes, tc.patchFlag)
			}
			pkgBytes := gzipBytes(t, rawBytes)

			dir := filepath.Join(t.TempDir(), "verify")
			err := extractVerify(bytes.NewReader(pkgBytes), "verify.sh", dir)
			if !errors.Is(err, errCommandNotRegular) || !errors.Is(err, download.ErrUnsupportedTarEntry) {
				t.Fatalf("extractVerify(%s) = %v, want errors wrapping %v and %v", tc.name, err, errCommandNotRegular, download.ErrUnsupportedTarEntry)
			}
			if _, statErr := os.Lstat(filepath.Join(dir, "verify.sh")); !os.IsNotExist(statErr) {
				t.Errorf("extractVerify(%s) created verify.sh (Lstat err = %v)", tc.name, statErr)
			}
		})
	}
}

func TestExtractVerifiedCommandMissingPath(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.goo")
	ps := newTestPackageState(missing, "", "", "verify.sh")
	err := extractVerifiedCommand(ps, t.TempDir())
	if !errors.Is(err, errLocalPackageMissing) || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("extractVerifiedCommand(%q) = %v, want errLocalPackageMissing wrapping os.ErrNotExist", missing, err)
	}
}

func TestExtractVerifiedCommandInvalidPathFailsBeforeOpen(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.goo")
	ps := newTestPackageState(missing, "", "", "../escape.sh")
	err := extractVerifiedCommand(ps, t.TempDir())
	if err == nil || errors.Is(err, errLocalPackageMissing) {
		t.Errorf("extractVerifiedCommand(invalid path on missing file) = %v, want path validation error without errLocalPackageMissing", err)
	}
}

// verifyTestScript is the verify command written by writeTrailingVerifyGoo.
const verifyTestScript = "#!/bin/sh\nexit 0\n"

// writeTrailingVerifyGoo writes a package compressed with format to path,
// holding verify.sh followed by 64 KiB of incompressible data, so the
// compressed file exceeds bufio.NewReader's 4 KiB buffer and extraction must
// drain bytes after the verify entry. It returns the file's checksum.
func writeTrailingVerifyGoo(t *testing.T, path, format string) string {
	t.Helper()
	trailing := make([]byte, 64*1024)
	if _, err := rand.New(rand.NewSource(1)).Read(trailing); err != nil {
		t.Fatalf("generating trailing payload failed: %v", err)
	}
	var buf bytes.Buffer
	testutil.WritePackage(t, &buf, format, []testutil.File{
		{Name: "verify.sh", Mode: 0755, Body: []byte(verifyTestScript)},
		{Name: "payload.bin", Mode: 0644, Body: trailing},
	})
	if buf.Len() <= 4096 {
		t.Fatalf("%s test archive is %d bytes, want > 4096 to exercise the post-extract drain", format, buf.Len())
	}
	if err := os.WriteFile(path, buf.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	return goolib.Checksum(bytes.NewReader(buf.Bytes()))
}

// pointTempDirToMissing points os.TempDir at a non-existent path for the rest
// of the test, proving that extractVerifiedCommand stages next to the
// destination rather than in os.TempDir.
func pointTempDirToMissing(t *testing.T) {
	t.Helper()
	missing := filepath.Join(t.TempDir(), "missing-tmp")
	for _, k := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(k, missing)
	}
}

// checkNoStagingFiles reports any googet-verify-* file left in dir.
func checkNoStagingFiles(t *testing.T, dir string) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(dir, "googet-verify-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("staging files left in %s: %q, want none", dir, left)
	}
}

// TestExtractVerifiedCommandChecksum checks, for each compression format, that
// the verify command is extracted only when the whole package matches
// ps.Checksum, including when incompressible entries follow the verify
// command, when trailing bytes are corrupted and when the file is not an
// archive, and that no staging file is left behind.
func TestExtractVerifiedCommandChecksum(t *testing.T) {
	for _, format := range goolib.CompressionFormats() {
		t.Run(format, func(t *testing.T) {
			srcDir := t.TempDir()
			gooPath := filepath.Join(srcDir, "foo.noarch.1.0.0@1.goo")
			sum := writeTrailingVerifyGoo(t, gooPath, format)
			good, err := os.ReadFile(gooPath)
			if err != nil {
				t.Fatal(err)
			}
			corruptedTail := append([]byte(nil), good...)
			corruptedTail[len(corruptedTail)-1] ^= 0xff
			corruptedTailPath := filepath.Join(srcDir, "tail-corrupt.goo")
			if err := os.WriteFile(corruptedTailPath, corruptedTail, 0644); err != nil {
				t.Fatal(err)
			}
			corruptArchivePath := filepath.Join(srcDir, "corrupt.goo")
			if err := os.WriteFile(corruptArchivePath, []byte("not a valid package archive"), 0644); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name      string
				localPath string
				checksum  string
				wantErr   error
			}{
				{name: "matching", localPath: gooPath, checksum: sum},
				{name: "no_saved_checksum", localPath: gooPath},
				{name: "mismatch", localPath: gooPath, checksum: strings.Repeat("0", len(sum)), wantErr: errChecksumMismatch},
				{name: "trailing_byte_corrupted", localPath: corruptedTailPath, checksum: sum, wantErr: errChecksumMismatch},
				{name: "corrupt_archive_mismatch", localPath: corruptArchivePath, checksum: sum, wantErr: errChecksumMismatch},
			} {
				t.Run(tc.name, func(t *testing.T) {
					pointTempDirToMissing(t)
					dir := t.TempDir()
					ps := newTestPackageState(tc.localPath, "", tc.checksum, "verify.sh")
					err := extractVerifiedCommand(ps, dir)
					checkNoStagingFiles(t, dir)
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("extractVerifiedCommand(%s) = %v, want %v", tc.name, err, tc.wantErr)
					}
					extracted := filepath.Join(dir, "verify.sh")
					if tc.wantErr != nil {
						if _, statErr := os.Lstat(extracted); !os.IsNotExist(statErr) {
							t.Errorf("extractVerifiedCommand(%s) created verify.sh (Lstat err = %v), want NotExist", tc.name, statErr)
						}
						return
					}
					if got, err := os.ReadFile(extracted); err != nil || string(got) != verifyTestScript {
						t.Errorf("extracted verify.sh = %q, %v; want %q, nil", got, err, verifyTestScript)
					}
				})
			}
		})
	}
}

// TestExtractVerifiedCommandMissingEntryNoRetry checks that a package matching
// ps.Checksum but lacking the verify command fails without asking for a
// redownload, extracts nothing and leaves no staging file.
func TestExtractVerifiedCommandMissingEntryNoRetry(t *testing.T) {
	gooPath := filepath.Join(t.TempDir(), "foo.noarch.1.0.0@1.goo")
	sum := writeTrailingVerifyGoo(t, gooPath, goolib.CompressionGzip)
	pointTempDirToMissing(t)
	dir := filepath.Join(t.TempDir(), "extract")
	ps := newTestPackageState(gooPath, "", sum, "missing.sh")
	err := extractVerifiedCommand(ps, dir)
	if err == nil || errors.Is(err, errChecksumMismatch) || errors.Is(err, errLocalPackageMissing) {
		t.Fatalf("extractVerifiedCommand(missing entry) = %v, want a non-retry extraction error", err)
	}
	if want := `verify command "missing.sh" not found in package`; !strings.Contains(err.Error(), want) {
		t.Errorf("extractVerifiedCommand(missing entry) = %v, want error containing %q", err, want)
	}
	if _, statErr := os.Lstat(dir); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("extractVerifiedCommand(missing entry) left extract dir %q (Lstat err = %v), want NotExist", dir, statErr)
	}
}

// TestExtractVerifiedCommandNestedMismatchCleansCreatedDirs checks that
// staging a nested verify command next to the destination removes newly created
// empty directories on checksum mismatch while preserving a pre-existing dir.
func TestExtractVerifiedCommandNestedMismatchCleansCreatedDirs(t *testing.T) {
	gooPath := filepath.Join(t.TempDir(), "nested.noarch.1.0.0@1.goo")
	var buf bytes.Buffer
	testutil.WritePackage(t, &buf, goolib.CompressionGzip, []testutil.File{
		{Name: "scripts/verify.sh", Mode: 0755, Body: []byte(verifyTestScript)},
	})
	if err := os.WriteFile(gooPath, buf.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	badSum := strings.Repeat("0", 64)

	t.Run("removes_newly_created_root_and_sub", func(t *testing.T) {
		pointTempDirToMissing(t)
		dir := filepath.Join(t.TempDir(), "extract")
		ps := newTestPackageState(gooPath, "", badSum, "scripts/verify.sh")
		if err := extractVerifiedCommand(ps, dir); !errors.Is(err, errChecksumMismatch) {
			t.Fatalf("extractVerifiedCommand(mismatch) = %v, want %v", err, errChecksumMismatch)
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Lstat(%q) = %v, want NotExist", dir, err)
		}
	})

	t.Run("preserves_preexisting_root_removes_new_sub", func(t *testing.T) {
		pointTempDirToMissing(t)
		dir := t.TempDir()
		ps := newTestPackageState(gooPath, "", badSum, "scripts/verify.sh")
		if err := extractVerifiedCommand(ps, dir); !errors.Is(err, errChecksumMismatch) {
			t.Fatalf("extractVerifiedCommand(mismatch) = %v, want %v", err, errChecksumMismatch)
		}
		if _, err := os.Lstat(filepath.Join(dir, "scripts")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Lstat(%q) = %v, want NotExist", filepath.Join(dir, "scripts"), err)
		}
		if _, err := os.Lstat(dir); err != nil {
			t.Errorf("pre-existing dir %q Lstat err = %v, want nil", dir, err)
		}
	})

	t.Run("file_blocks_intermediate_dir", func(t *testing.T) {
		pointTempDirToMissing(t)
		dir := t.TempDir()
		blocker := filepath.Join(dir, "file")
		if err := os.WriteFile(blocker, []byte("keep"), 0644); err != nil {
			t.Fatal(err)
		}
		ps := newTestPackageState(gooPath, "", badSum, "file/sub/verify.sh")
		if err := extractVerifiedCommand(ps, dir); err == nil {
			t.Fatal("extractVerifiedCommand(blocked intermediate dir) = nil, want error")
		}
		checkNoStagingFiles(t, dir)
		if got, err := os.ReadFile(blocker); err != nil || string(got) != "keep" {
			t.Errorf("ReadFile(%q) = (%q, %v), want (%q, nil)", blocker, got, err, "keep")
		}
	})
}

// TestExtractVerifiedCommandReadErrorNotChecksumMismatch checks that an OS
// read error on ps.LocalPath (such as opening a directory) is propagated
// directly as *os.PathError without returning errLocalPackageMissing or
// errChecksumMismatch.
func TestExtractVerifiedCommandReadErrorNotChecksumMismatch(t *testing.T) {
	dirPath := t.TempDir()
	ps := newTestPackageState(dirPath, "", strings.Repeat("a", 64), "verify.sh")
	err := extractVerifiedCommand(ps, t.TempDir())
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("extractVerifiedCommand(%q) = %v, want *os.PathError", dirPath, err)
	}
	if errors.Is(err, errLocalPackageMissing) || errors.Is(err, errChecksumMismatch) {
		t.Errorf("extractVerifiedCommand(%q) = %v, want non-retry OS read error", dirPath, err)
	}
}

func TestExtractVerifyInvalidArchive(t *testing.T) {
	if err := extractVerify(strings.NewReader("not compressed"), "verify.sh", t.TempDir()); err == nil {
		t.Error("extractVerify(uncompressed) = nil, want error")
	}
	if err := extractVerify(bytes.NewReader(gzipBytes(t, []byte("truncated tar"))), "verify.sh", t.TempDir()); err == nil {
		t.Error("extractVerify(truncated tar) = nil, want error")
	}
}

func TestExtractVerifyRefusesRootPath(t *testing.T) {
	pkgBytes := gzipBytes(t, testutil.BuildTar(t, func(t *testing.T, tw *tar.Writer) {
		body := []byte("payload")
		if err := tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeReg, Mode: 0755, Size: int64(len(body))}); err != nil {
			t.Fatalf("WriteHeader(.) failed: %v", err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("Write(.) failed: %v", err)
		}
	}))
	tests := []struct {
		name       string
		verifyPath string
	}{
		{name: "dot", verifyPath: "."},
		{name: "dot_slash", verifyPath: "./"},
		{name: "nested_dotdot", verifyPath: "sub/.."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "extract-root")
			if err := extractVerify(bytes.NewReader(pkgBytes), tc.verifyPath, dir); !errors.Is(err, download.ErrNonRegularFile) {
				t.Fatalf("extractVerify(%q) = %v, want %v", tc.verifyPath, err, download.ErrNonRegularFile)
			}
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Errorf("extractVerify(%q) created %q on disk (Lstat err = %v)", tc.verifyPath, dir, err)
			}
		})
	}
}

func TestCommandRedownloadChecksumMismatch(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skipf("goolib.Exec does not support %s", runtime.GOOS)
	}
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "executed")
	scriptName := "verify.sh"
	tamperedScript := fmt.Sprintf("#!/bin/sh\necho ran > %q\nexit 0\n", marker)
	if runtime.GOOS == "windows" {
		scriptName = "verify.cmd"
		tamperedScript = fmt.Sprintf("@echo ran > %q\r\n@exit /b 0\r\n", marker)
	}

	var tamperedPkg bytes.Buffer
	testutil.WritePackage(t, &tamperedPkg, goolib.CompressionGzip, []testutil.File{
		{Name: scriptName, Mode: 0755, Body: []byte(tamperedScript)},
	})
	var expectedPkg bytes.Buffer
	testutil.WritePackage(t, &expectedPkg, goolib.CompressionGzip, []testutil.File{
		{Name: scriptName, Mode: 0755, Body: []byte("trusted payload")},
	})

	srv, gets := testutil.ServeBytes(t, tamperedPkg.Bytes())
	downloader := newTestDownloader(t)

	localPath := filepath.Join(t.TempDir(), "foo.noarch.1.0.0@1.goo")
	ps := newTestPackageState(
		localPath,
		srv.URL+"/foo.noarch.1.0.0@1.goo",
		goolib.Checksum(bytes.NewReader(expectedPkg.Bytes())),
		scriptName,
	)

	ok, err := Command(t.Context(), ps, downloader)
	if ok || err == nil {
		t.Fatalf("Command() with checksum mismatch = (%t, %v), want (false, non-nil error)", ok, err)
	}
	if download.IsPermanent(err) {
		t.Errorf("Command() download.IsPermanent(%v) = true, want false for retryable checksum mismatch", err)
	}
	if got := gets.Load(); got != 3 {
		t.Errorf("Command() GET attempts = %d, want 3", got)
	}
	if _, statErr := os.Stat(localPath); !os.IsNotExist(statErr) {
		t.Errorf("corrupt local package %q still exists (stat err = %v)", localPath, statErr)
	}
	if _, statErr := os.Stat(filepath.Join(download.ExtractDir(localPath), scriptName)); !os.IsNotExist(statErr) {
		t.Errorf("tampered verify script was extracted (stat err = %v)", statErr)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Errorf("tampered verify script executed and wrote %q (stat err = %v)", marker, statErr)
	}
}

func TestCommandRedownloadMissingMetadata(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skipf("goolib.Exec does not support %s", runtime.GOOS)
	}
	scriptName, _ := verifyScriptForOS()
	downloader := newTestDownloader(t)

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	tests := []struct {
		name        string
		downloadURL string
		checksum    string
		wantErr     error
	}{
		{
			name:        "empty_checksum_missing_cache",
			downloadURL: srv.URL + "/foo.noarch.1.0.0@1.goo",
			checksum:    "",
			wantErr:     errMissingChecksum,
		},
		{
			name:        "empty_download_url",
			downloadURL: "",
			checksum:    "deadbeef",
			wantErr:     errMissingDownloadURL,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requests.Store(0)
			ps := newTestPackageState(
				filepath.Join(t.TempDir(), "foo.noarch.1.0.0@1.goo"),
				tc.downloadURL,
				tc.checksum,
				scriptName,
			)
			ok, err := Command(t.Context(), ps, downloader)
			if ok || !errors.Is(err, tc.wantErr) {
				t.Fatalf("Command(%s) = (%t, %v), want (false, %v)", tc.name, ok, err, tc.wantErr)
			}
			if got := requests.Load(); got != 0 {
				t.Errorf("Command(%s) HTTP requests = %d, want 0", tc.name, got)
			}
		})
	}
}

func TestCommandLocalInstallEmptyChecksum(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skipf("goolib.Exec does not support %s", runtime.GOOS)
	}
	scriptName, scriptBody := verifyScriptForOS()
	var pkg bytes.Buffer
	testutil.WritePackage(t, &pkg, goolib.CompressionGzip, []testutil.File{
		{Name: scriptName, Mode: 0755, Body: []byte(scriptBody)},
	})
	localPath := filepath.Join(t.TempDir(), "foo.noarch.1.0.0@1.goo")
	if err := os.WriteFile(localPath, pkg.Bytes(), 0644); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", localPath, err)
	}
	ps := newTestPackageState(localPath, "", "", scriptName)
	ok, err := Command(t.Context(), ps, nil)
	if !ok || err != nil {
		t.Fatalf("Command() on local install = (%t, %v), want (true, nil)", ok, err)
	}
}

func TestCommandCacheParentBlockedByFile(t *testing.T) {
	downloader := newTestDownloader(t)
	blocker := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(blocker, []byte("x"), 0644); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", blocker, err)
	}
	ps := newTestPackageState(
		filepath.Join(blocker, "nested", "foo.noarch.1.0.0@1.goo"),
		"http://127.0.0.1:1/foo.goo",
		"deadbeef",
		"verify.sh",
	)
	if ok, err := Command(t.Context(), ps, downloader); ok || err == nil {
		t.Errorf("Command() with blocked cache parent = (%t, %v), want (false, error)", ok, err)
	}
}

func TestCommandUnreadableCachedFile(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs non-root Unix permission enforcement")
	}
	downloader := newTestDownloader(t)
	localPath := filepath.Join(t.TempDir(), "foo.noarch.1.0.0@1.goo")
	if err := os.WriteFile(localPath, []byte("locked"), 0644); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", localPath, err)
	}
	t.Cleanup(func() { os.Chmod(localPath, 0644) })
	if err := os.Chmod(localPath, 0000); err != nil {
		t.Fatalf("os.Chmod(%q, 0000) failed: %v", localPath, err)
	}
	ps := newTestPackageState(localPath, "http://127.0.0.1:1/foo.goo", "deadbeef", "verify.sh")
	if ok, err := Command(t.Context(), ps, downloader); ok || !errors.Is(err, os.ErrPermission) {
		t.Errorf("Command() on 0000 cached file = (%t, %v), want (false, %v)", ok, err, os.ErrPermission)
	}
}

func TestCommandUnwritableCacheParent(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs non-root Unix permission enforcement")
	}
	downloader := newTestDownloader(t)
	parent := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(parent, 0755); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", parent, err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0755) })
	if err := os.Chmod(parent, 0555); err != nil {
		t.Fatalf("os.Chmod(%q, 0555) failed: %v", parent, err)
	}
	ps := newTestPackageState(
		filepath.Join(parent, "sub", "foo.noarch.1.0.0@1.goo"),
		"http://127.0.0.1:1/foo.goo",
		"deadbeef",
		"verify.sh",
	)
	if ok, err := Command(t.Context(), ps, downloader); ok || !errors.Is(err, os.ErrPermission) {
		t.Errorf("Command() with 0555 cache parent = (%t, %v), want (false, %v)", ok, err, os.ErrPermission)
	}
}

func TestCommandCreatesMissingCacheDir(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skipf("goolib.Exec does not support %s", runtime.GOOS)
	}
	scriptName, scriptBody := verifyScriptForOS()
	var pkg bytes.Buffer
	testutil.WritePackage(t, &pkg, goolib.CompressionGzip, []testutil.File{
		{Name: scriptName, Mode: 0755, Body: []byte(scriptBody)},
	})
	srv, gets := testutil.ServeBytes(t, pkg.Bytes())
	downloader := newTestDownloader(t)

	localPath := filepath.Join(t.TempDir(), "nested", "cache", "foo.noarch.1.0.0@1.goo")
	ps := newTestPackageState(
		localPath,
		srv.URL+"/foo.noarch.1.0.0@1.goo",
		goolib.Checksum(bytes.NewReader(pkg.Bytes())),
		scriptName,
	)

	ok, err := Command(t.Context(), ps, downloader)
	if !ok || err != nil {
		t.Fatalf("Command() with missing cache parent dir = (%t, %v), want (true, nil)", ok, err)
	}
	if got := gets.Load(); got != 1 {
		t.Errorf("GET requests = %d, want 1", got)
	}
	if _, err := os.Stat(localPath); err != nil {
		t.Errorf("cached package %q not saved: %v", localPath, err)
	}
}

func TestCommandRetryFromFullPackageSingleDownload(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skipf("goolib.Exec does not support %s", runtime.GOOS)
	}
	scriptName := "verify.sh"
	scriptBody := "#!/bin/sh\n[ -f \"$(dirname \"$0\")/helper.txt\" ]\n"
	if runtime.GOOS == "windows" {
		scriptName = "verify.cmd"
		scriptBody = "@if exist \"%~dp0helper.txt\" (exit /b 0) else (exit /b 1)\r\n"
	}

	// Store verify script with read-only 0555 mode in the tar archive so full
	// extraction must cleanly overwrite the previously extracted script.
	var pkg bytes.Buffer
	testutil.WritePackage(t, &pkg, goolib.CompressionGzip, []testutil.File{
		{Name: scriptName, Mode: 0555, Body: []byte(scriptBody)},
		{Name: "helper.txt", Mode: 0444, Body: []byte("helper")},
	})
	srv, gets := testutil.ServeBytes(t, pkg.Bytes())
	downloader := newTestDownloader(t)

	tempDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("filepath.EvalSymlinks() failed: %v", err)
	}
	localPath := filepath.Join(tempDir, "foo.noarch.1.0.0@1.goo")
	ps := newTestPackageState(
		localPath,
		srv.URL+"/foo.noarch.1.0.0@1.goo",
		goolib.Checksum(bytes.NewReader(pkg.Bytes())),
		scriptName,
	)

	ok, err := Command(t.Context(), ps, downloader)
	if !ok || err != nil {
		t.Fatalf("Command() with retryFromFullPackage = (%t, %v), want (true, nil)", ok, err)
	}
	if got := gets.Load(); got != 1 {
		t.Errorf("GET requests across retryFromFullPackage = %d, want 1", got)
	}
	if n, supported := openHandles(localPath); supported && n != 0 {
		t.Errorf("open handles to %q after Command = %d, want 0", localPath, n)
	}
	if err := os.Remove(localPath); err != nil {
		t.Errorf("os.Remove(%q) after Command failed: %v", localPath, err)
	}
}

func TestCommandReleasesHandlesOnExtractError(t *testing.T) {
	var pkg bytes.Buffer
	testutil.WritePackage(t, &pkg, goolib.CompressionGzip, []testutil.File{
		{Name: "other.txt", Mode: 0644, Body: []byte("no verify script")},
	})
	downloader := newTestDownloader(t)

	tests := []struct {
		name     string
		preCache bool
	}{
		{name: "cached_package", preCache: true},
		{name: "redownloaded_package", preCache: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := testutil.ServeBytes(t, pkg.Bytes())
			tempDir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("filepath.EvalSymlinks() failed: %v", err)
			}
			localPath := filepath.Join(tempDir, "foo.noarch.1.0.0@1.goo")
			if tc.preCache {
				if err := os.WriteFile(localPath, pkg.Bytes(), 0644); err != nil {
					t.Fatalf("os.WriteFile(%q) failed: %v", localPath, err)
				}
			}
			ps := newTestPackageState(
				localPath,
				srv.URL+"/foo.noarch.1.0.0@1.goo",
				goolib.Checksum(bytes.NewReader(pkg.Bytes())),
				"missing.sh",
			)
			ok, err := Command(t.Context(), ps, downloader)
			if ok || err == nil {
				t.Fatalf("Command() with missing verify script = (%t, %v), want (false, error)", ok, err)
			}
			if n, supported := openHandles(localPath); supported && n != 0 {
				t.Errorf("open handles to %q after extract error = %d, want 0", localPath, n)
			}
			if err := os.Remove(localPath); err != nil {
				t.Errorf("os.Remove(%q) after extract error failed: %v", localPath, err)
			}
		})
	}
}

func TestCommandRedownloadHTTPStatusErrors(t *testing.T) {
	t.Parallel()
	downloader := newTestDownloader(t)

	tests := []struct {
		name     string
		status   int
		wantAuth bool
	}{
		{name: "permanent_404", status: http.StatusNotFound, wantAuth: false},
		{name: "auth_401", status: http.StatusUnauthorized, wantAuth: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var gets atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					gets.Add(1)
				}
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(srv.Close)

			ps := newTestPackageState(
				filepath.Join(t.TempDir(), "foo.noarch.1.0.0@1.goo"),
				srv.URL+"/foo.noarch.1.0.0@1.goo",
				"deadbeef",
				"verify.sh",
			)
			_, err := Command(t.Context(), ps, downloader)
			if !download.IsPermanent(err) {
				t.Errorf("Command(status=%d) download.IsPermanent(%v) = false, want true", tc.status, err)
			}
			if got := download.IsAuthFailure(err); got != tc.wantAuth {
				t.Errorf("Command(status=%d) download.IsAuthFailure(%v) = %t, want %t", tc.status, err, got, tc.wantAuth)
			}
			if got := gets.Load(); got != 1 {
				t.Errorf("Command(status=%d) GET requests = %d, want 1", tc.status, got)
			}
		})
	}
}

func TestCommandRedownloadCanceledContext(t *testing.T) {
	t.Parallel()
	downloader := newTestDownloader(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ps := newTestPackageState(
		filepath.Join(t.TempDir(), "foo.noarch.1.0.0@1.goo"),
		srv.URL+"/foo.noarch.1.0.0@1.goo",
		"deadbeef",
		"verify.sh",
	)
	if _, err := Command(ctx, ps, downloader); !errors.Is(err, context.Canceled) {
		t.Errorf("Command(canceled) error = %v, want %v", err, context.Canceled)
	}
}

func TestCommandRedownloadStalledDownload(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "100")
			return
		}
		w.Header().Set("Content-Length", "100")
		w.Write([]byte("part"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	stallDL := &client.Downloader{
		HTTPClient:   &http.Client{},
		StallTimeout: 50 * time.Millisecond,
	}
	ps := newTestPackageState(
		filepath.Join(t.TempDir(), "foo.noarch.1.0.0@1.goo"),
		srv.URL+"/foo.noarch.1.0.0@1.goo",
		"deadbeef",
		"verify.sh",
	)
	if _, err := Command(t.Context(), ps, stallDL); !errors.Is(err, client.ErrStalled) {
		t.Errorf("Command(stalled) error = %v, want %v", err, client.ErrStalled)
	}
}

func TestCommandSmallCorruptCacheRangeResume(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skipf("goolib.Exec does not support %s", runtime.GOOS)
	}
	t.Parallel()

	scriptName, scriptBody := verifyScriptForOS()
	var pkg bytes.Buffer
	testutil.WritePackage(t, &pkg, goolib.CompressionGzip, []testutil.File{
		{Name: scriptName, Mode: 0755, Body: []byte(scriptBody)},
	})
	payload := pkg.Bytes()

	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			return
		}
		gets.Add(1)
		if rng := r.Header.Get("Range"); rng != "" {
			start, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-"))
			if err == nil && start < len(payload) {
				part := payload[start:]
				w.Header().Set("Content-Length", strconv.Itoa(len(part)))
				w.WriteHeader(http.StatusPartialContent)
				w.Write(part)
				return
			}
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Write(payload)
	}))
	t.Cleanup(srv.Close)

	downloader := newTestDownloader(t)

	// A small corrupt cached file triggers a Range-resume checksum mismatch on
	// attempt 1, which deletes the corrupt file and succeeds on attempt 2.
	localPath := filepath.Join(t.TempDir(), "foo.noarch.1.0.0@1.goo")
	if err := os.WriteFile(localPath, []byte("corrupt"), 0644); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", localPath, err)
	}
	ps := newTestPackageState(
		localPath,
		srv.URL+"/foo.noarch.1.0.0@1.goo",
		goolib.Checksum(bytes.NewReader(payload)),
		scriptName,
	)

	ok, err := Command(t.Context(), ps, downloader)
	if !ok || err != nil {
		t.Fatalf("Command() recovering from small corrupt cache = (%t, %v), want (true, nil)", ok, err)
	}
	if got := gets.Load(); got != 2 {
		t.Errorf("GET requests for small corrupt cache against range server = %d, want 2", got)
	}
	if got, err := os.ReadFile(localPath); err != nil || !bytes.Equal(got, payload) {
		t.Errorf("recovered cache file len = %d (err = %v), want %d matching payload", len(got), err, len(payload))
	}
}
