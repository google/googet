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
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/go-cmp/cmp"
	"github.com/google/googet/v2/client"
	"github.com/google/googet/v2/download"
	"github.com/google/googet/v2/goolib"
	"github.com/google/googet/v2/priority"
	"github.com/google/googet/v2/testutil"
	"github.com/google/logger"
)

func TestMain(m *testing.M) {
	logger.Init("test", false, false, io.Discard)
	os.Exit(m.Run())
}

func TestRunSyncMixedCompression(t *testing.T) {
	// t.TempDir cleanup fails on Windows if runSync leaves package files open.
	root := t.TempDir()
	pkgDir := filepath.Join(root, "packages")
	if err := os.MkdirAll(pkgDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Use fewer workers than packages so the concurrency limit is exercised.
	defer func(n int) { syncConcurrency = n }(syncConcurrency)
	syncConcurrency = 2
	var open inFlight
	origOpen := openPackage
	defer func() { openPackage = origOpen }()
	openPackage = func(ctx context.Context, client *storage.Client, rootLoc, packageLoc, pkgPath string) (io.ReadCloser, error) {
		r, err := getReader(ctx, client, rootLoc, packageLoc, pkgPath)
		if err != nil {
			return nil, err
		}
		open.inc()
		// Hold the package open briefly so that reads overlap if the limit
		// isn't applied.
		time.Sleep(10 * time.Millisecond)
		return &countedReader{ReadCloser: r, open: &open}, nil
	}
	formats := goolib.CompressionFormats()
	var want []goolib.RepoSpec
	for i := 0; i < 8; i++ {
		format := formats[i%len(formats)]
		ps := goolib.PkgSpec{Name: fmt.Sprintf("pkg%d", i), Version: "1.0.0@1", Arch: "noarch"}
		rs := testutil.GenGooCompressed(t, pkgDir, t.TempDir(), ps, format)
		// Clients download packageLoc/<file> from the repo URL's parent.
		rs.Source = "packages/" + rs.Source
		want = append(want, rs)
	}

	if err := runSync(context.Background(), root, "packages"); err != nil {
		t.Fatalf("runSync: %v", err)
	}
	got := repoContents.rs
	sort.Slice(got, func(i, j int) bool { return got[i].Source < got[j].Source })
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("indexed packages mismatch (-want +got):\n%s", diff)
	}
	if peak := open.peakValue(); peak > syncConcurrency {
		t.Errorf("runSync had %d packages open at once, want at most %d", peak, syncConcurrency)
	}
}

func TestIndexSource(t *testing.T) {
	absRoot := filepath.Join(string(filepath.Separator)+"srv", "repo")
	type testCase struct {
		name       string
		rootLoc    string
		packageLoc string
		pkgPath    string
		want       string
	}
	tests := []testCase{
		{name: "AbsoluteRoot", rootLoc: absRoot, packageLoc: "packages", pkgPath: filepath.Join(absRoot, "packages", "a.goo"), want: "packages/a.goo"},
		{name: "RelativeRoot", rootLoc: "repo", packageLoc: "packages", pkgPath: filepath.Join("repo", "packages", "a.goo"), want: "packages/a.goo"},
		{name: "NestedJoined", rootLoc: absRoot, packageLoc: filepath.Join("a", "b"), pkgPath: filepath.Join(absRoot, "a", "b", "a.goo"), want: "a/b/a.goo"},
		{name: "NestedSlash", rootLoc: absRoot, packageLoc: "a/b", pkgPath: filepath.Join(absRoot, "a", "b", "a.goo"), want: "a/b/a.goo"},
		{name: "EmptyPackageLoc", rootLoc: absRoot, packageLoc: "", pkgPath: filepath.Join(absRoot, "a.goo"), want: "a.goo"},
	}
	if runtime.GOOS == "windows" {
		tests = append(tests, testCase{name: "WindowsBackslashes", rootLoc: `C:\srv\repo`, packageLoc: `a\b`, pkgPath: `C:\srv\repo\a\b\a.goo`, want: "a/b/a.goo"})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := indexSource(tc.rootLoc, tc.packageLoc, tc.pkgPath)
			if err != nil || got != tc.want {
				t.Errorf("indexSource(%q, %q, %q) = %q, %v, want %q", tc.rootLoc, tc.packageLoc, tc.pkgPath, got, err, tc.want)
			}
		})
	}
}

// TestIndexSourceGCS checks the Source recorded for packages under a GCS root,
// and that the URL a client builds from it, the way download.FromRepo does,
// names the package's object. main writes the index for -repo_name myrepo to
// <root>/myrepo/index, so clients use <root>/myrepo as the repo URL.
func TestIndexSourceGCS(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rootLoc    string
		packageLoc string
		object     string
		want       string
	}{
		{name: "Folder", rootLoc: "gs://my-bucket/goorepos", packageLoc: "packages", object: "goorepos/packages/a.goo", want: "packages/a.goo"},
		{name: "NestedFolder", rootLoc: "gs://my-bucket/a/b", packageLoc: "packages", object: "a/b/packages/a.goo", want: "packages/a.goo"},
		{name: "FolderTrailingSlash", rootLoc: "gs://my-bucket/goorepos/", packageLoc: "packages", object: "goorepos/packages/a.goo", want: "packages/a.goo"},
		{name: "FolderNestedPackageLoc", rootLoc: "gs://my-bucket/goorepos", packageLoc: "a/b", object: "goorepos/a/b/a.goo", want: "a/b/a.goo"},
		{name: "FolderEmptyPackageLoc", rootLoc: "gs://my-bucket/goorepos", packageLoc: "", object: "goorepos/a.goo", want: "a.goo"},
		{name: "FolderHTTPS", rootLoc: "https://storage.googleapis.com/my-bucket/goorepos", packageLoc: "packages", object: "goorepos/packages/a.goo", want: "packages/a.goo"},
		{name: "BucketOnly", rootLoc: "gs://my-bucket", packageLoc: "packages", object: "packages/a.goo", want: "packages/a.goo"},
		{name: "BucketOnlyTrailingSlash", rootLoc: "gs://my-bucket/", packageLoc: "packages", object: "packages/a.goo", want: "packages/a.goo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := indexSource(tc.rootLoc, tc.packageLoc, tc.object)
			if err != nil || got != tc.want {
				t.Fatalf("indexSource(%q, %q, %q) = %q, %v, want %q", tc.rootLoc, tc.packageLoc, tc.object, got, err, tc.want)
			}
			repo := strings.TrimRight(tc.rootLoc, "/") + "/myrepo"
			pkgURL, err := url.JoinPath(repo, "..", got)
			if err != nil {
				t.Fatal(err)
			}
			if isGCSURL, bucket, object := goolib.SplitGCSUrl(pkgURL); !isGCSURL || bucket != "my-bucket" || object != tc.object {
				t.Errorf("client download URL %q names bucket %q, object %q, want bucket %q, object %q", pkgURL, bucket, object, "my-bucket", tc.object)
			}
		})
	}
}

// TestIndexSourceGCSOutsideFolder checks that a GCS object outside the root
// folder gets no Source, such as one under a sibling folder that the listing
// for an empty packageLoc includes.
func TestIndexSourceGCSOutsideFolder(t *testing.T) {
	for _, object := range []string{"goorepos_old/a.goo", "other/a.goo", "goorepos/"} {
		if got, err := indexSource("gs://my-bucket/goorepos", "", object); err == nil {
			t.Errorf("indexSource(%q, %q, %q) = %q, want an error", "gs://my-bucket/goorepos", "", object, got)
		}
	}
}

// TestGCSListPrefix checks the GCS prefixes runSync lists.
func TestGCSListPrefix(t *testing.T) {
	for _, tc := range []struct{ folder, packageLoc, want string }{
		{"repo", "packages", "repo/packages/"},
		{"repo", "a/b", "repo/a/b/"},
		{"repo", "", "repo"},
		{"", "packages", "packages/"},
		{"", "a/b", "a/b/"},
		{"", "", ""},
	} {
		if got := gcsListPrefix(tc.folder, tc.packageLoc); got != tc.want {
			t.Errorf("gcsListPrefix(%q, %q) = %q, want %q", tc.folder, tc.packageLoc, got, tc.want)
		}
	}
}

// TestNormalizePackagePath checks the package paths main accepts.
func TestNormalizePackagePath(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"packages", "packages"},
		{"packages/", "packages"},
		{"/packages", "packages"},
		{"./packages", "packages"},
		{"a//b/", "a/b"},
		{filepath.Join("a", "b"), "a/b"},
		{"", ""},
		{".", ""},
		{"/", ""},
		{"..", ""},
		{"../pkgs", "pkgs"},
	} {
		if got := normalizePackagePath(tc.in); got != tc.want {
			t.Errorf("normalizePackagePath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestPackagePathMoved checks which package paths main warns about.
func TestPackagePathMoved(t *testing.T) {
	type testCase struct {
		in   string
		want bool
	}
	tests := []testCase{
		{"packages", false},
		{"packages/", false},
		{"./packages", false},
		{"a//b/", false},
		{"a/../b", false},
		{filepath.Join("a", "b"), false},
		{"", false},
		{".", false},
		{"/packages", true},
		{"/", true},
		{"..", true},
		{"../pkgs", true},
		{"a/../../b", true},
	}
	if runtime.GOOS == "windows" {
		tests = append(tests,
			testCase{`a\b`, false},
			testCase{`\packages`, true},
			testCase{`C:\packages`, true},
			testCase{`C:packages`, true},
			testCase{`\\server\share\packages`, true},
		)
	}
	for _, tc := range tests {
		if got := packagePathMoved(tc.in); got != tc.want {
			t.Errorf("packagePathMoved(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestRunSyncIndexDownloads serves the index that runSync builds with
// newMux, the handler main serves, and checks that a client downloads every
// package from it.
func TestRunSyncIndexDownloads(t *testing.T) {
	for _, tc := range []struct {
		name       string
		packageLoc string
		relative   bool
	}{
		{name: "AbsoluteRoot", packageLoc: "packages"},
		{name: "RelativeRoot", packageLoc: "packages", relative: true},
		{name: "NestedPackageLoc", packageLoc: "a/b"},
		{name: "TrailingSlash", packageLoc: "packages/"},
		{name: "DotPrefix", packageLoc: "./packages"},
		{name: "PackagesAtRoot", packageLoc: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "srv")
			if tc.relative {
				t.Chdir(base)
				root = "srv"
			}
			pkgDir := filepath.Join(base, "srv", filepath.FromSlash(tc.packageLoc))
			if err := os.MkdirAll(pkgDir, 0755); err != nil {
				t.Fatal(err)
			}
			want := map[string]goolib.RepoSpec{}
			for i, format := range goolib.CompressionFormats() {
				ps := goolib.PkgSpec{Name: fmt.Sprintf("pkg%d", i), Version: "1.0.0@1", Arch: "noarch"}
				want[ps.Name] = testutil.GenGooCompressed(t, pkgDir, t.TempDir(), ps, format)
			}
			packageLoc := normalizePackagePath(tc.packageLoc)
			if err := runSync(context.Background(), root, packageLoc); err != nil {
				t.Fatalf("runSync: %v", err)
			}
			srv := httptest.NewServer(newMux("repo", root, packageLoc))
			defer srv.Close()

			d, err := client.NewDownloader("")
			if err != nil {
				t.Fatal(err)
			}
			repo := srv.URL + "/repo"
			rm := d.AvailableVersions(context.Background(), map[string]priority.Value{repo: priority.Default}, t.TempDir(), 0)
			got := rm[repo].Packages
			if len(got) != len(want) {
				t.Fatalf("served index has %d packages, want %d: %+v", len(got), len(want), got)
			}
			dst := t.TempDir()
			for _, rs := range got {
				w, ok := want[rs.PackageSpec.Name]
				if !ok {
					t.Errorf("served index has unexpected package %q", rs.PackageSpec.Name)
					continue
				}
				file, pkgURL, err := download.FromRepo(context.Background(), rs, repo, dst, d)
				if err != nil {
					t.Errorf("download.FromRepo(Source %q): %v", rs.Source, err)
					continue
				}
				if wantURL := srv.URL + "/" + path.Join(packageLoc, w.Source); pkgURL != wantURL {
					t.Errorf("download URL for Source %q = %q, want %q", rs.Source, pkgURL, wantURL)
				}
				gotBytes, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				wantBytes, err := os.ReadFile(filepath.Join(pkgDir, w.Source))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(gotBytes, wantBytes) {
					t.Errorf("downloaded %s differs from %s", file, w.Source)
				}
				if rs.Checksum != w.Checksum {
					t.Errorf("index checksum for %s = %s, want %s", w.Source, rs.Checksum, w.Checksum)
				}
			}
		})
	}
}

// inFlight counts open packages and records the most open at once.
type inFlight struct {
	mu        sync.Mutex
	cur, peak int
}

func (f *inFlight) inc() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cur++
	f.peak = max(f.peak, f.cur)
}

func (f *inFlight) dec() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cur--
}

func (f *inFlight) peakValue() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.peak
}

// countedReader decrements its inFlight count when closed.
type countedReader struct {
	io.ReadCloser
	open *inFlight
}

func (r *countedReader) Close() error {
	r.open.dec()
	return r.ReadCloser.Close()
}
