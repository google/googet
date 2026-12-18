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

package client

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"io/ioutil"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/go-cmp/cmp"
	"github.com/google/googet/v3/goolib"
	"github.com/google/googet/v3/oswrap"
	"github.com/google/googet/v3/priority"
	"github.com/google/googet/v3/testutil"
	"github.com/google/logger"
	"google.golang.org/api/googleapi"
)

const (
	cacheLife   = 1 * time.Minute
	proxyServer = ""
)

func init() {
	logger.Init("test", true, false, ioutil.Discard)
}

func TestAppend(t *testing.T) {
	s := &GooGetState{}
	s.Add(PackageState{SourceRepo: "test"})
	want := &GooGetState{PackageState{SourceRepo: "test"}}
	if !reflect.DeepEqual(want, s) {
		t.Errorf("Append did not produce expected result, want %+v, got: %+v", want, s)
	}
}

func TestRemove(t *testing.T) {
	s := &GooGetState{
		PackageState{PackageSpec: &goolib.PkgSpec{Name: "test"}},
		PackageState{PackageSpec: &goolib.PkgSpec{Name: "test2"}},
	}
	if err := s.Remove(goolib.PackageInfo{Name: "test", Arch: "", Ver: ""}); err != nil {
		t.Errorf("error running Remove: %v", err)
	}
	if len(*s) != 1 {
		t.Errorf("Remove did not remove anything, want: len of 1, got: len of %d", len(*s))
	}
}

func TestRemoveNoMatch(t *testing.T) {
	s := &GooGetState{PackageState{PackageSpec: &goolib.PkgSpec{Name: "test2"}}}
	if err := s.Remove(goolib.PackageInfo{Name: "test", Arch: "", Ver: ""}); err == nil {
		t.Error("did not get expected error when running Remove")
	}
}

func TestGetPackageState(t *testing.T) {
	want := PackageState{PackageSpec: &goolib.PkgSpec{Name: "test"}}
	s := &GooGetState{
		want,
		PackageState{PackageSpec: &goolib.PkgSpec{Name: "test2"}},
	}
	got, err := s.GetPackageState(goolib.PackageInfo{Name: "test", Arch: "", Ver: ""})
	if err != nil {
		t.Errorf("error running GetPackageState: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("GetPackageState did not return expected result, want: %+v, got: %+v", got, want)
	}
}

func TestGetPackageStateNoMatch(t *testing.T) {
	s := &GooGetState{PackageState{PackageSpec: &goolib.PkgSpec{Name: "test2"}}}
	if _, err := s.GetPackageState(goolib.PackageInfo{Name: "test", Arch: "", Ver: ""}); err == nil {
		t.Error("did not get expected error when running GetPackageState")
	}
}

func TestPackageMap(t *testing.T) {
	s := &GooGetState{
		PackageState{PackageSpec: &goolib.PkgSpec{Name: "foo", Version: "1.2.3@4", Arch: "noarch"}},
		PackageState{PackageSpec: &goolib.PkgSpec{Name: "bar", Version: "0.1.0@1", Arch: "noarch"}},
	}
	want := PackageMap{"foo.noarch": "1.2.3@4", "bar.noarch": "0.1.0@1"}
	got := s.PackageMap()
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("PackageMap unexpected diff (-want +got):\n%v", diff)
	}
}

func TestWhatRepo(t *testing.T) {
	rm := RepoMap{
		"foo_repo": Repo{
			Packages: []goolib.RepoSpec{
				{
					PackageSpec: &goolib.PkgSpec{
						Name:    "foo_pkg",
						Version: "1.2.3@4",
						Arch:    "noarch",
					},
				},
			},
		},
	}

	got, err := WhatRepo(goolib.PackageInfo{Name: "foo_pkg", Arch: "noarch", Ver: "1.2.3@4"}, rm)
	if err != nil {
		t.Fatalf("error running WhatRepo: %v", err)
	}
	if got != "foo_repo" {
		t.Errorf("returned repo does not match expected repo: got %q, want %q", got, "foo_repo")
	}
}

func TestFindRepoLatest(t *testing.T) {
	for _, tt := range []struct {
		desc        string
		pi          goolib.PackageInfo
		archs       []string
		rm          RepoMap
		wantVersion string
		wantArch    string
		wantRepo    string
		wantErr     bool
	}{
		{
			desc:  "name and arch",
			pi:    goolib.PackageInfo{Name: "foo_pkg", Arch: "noarch"},
			archs: []string{"noarch", "x86_64", "arm64"},
			rm: RepoMap{
				"foo_repo": Repo{Packages: []goolib.RepoSpec{
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.2.3@4", Arch: "noarch"}},
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "2.0.0@1", Arch: "x86_64"}},
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "noarch"}},
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "3.0.0@1", Arch: "arm64"}},
					{PackageSpec: &goolib.PkgSpec{Name: "bar_pkg", Version: "2.3.0@1", Arch: "noarch"}},
				}},
			},
			wantVersion: "1.2.3@4",
			wantArch:    "noarch",
			wantRepo:    "foo_repo",
		},
		{
			desc:  "name only",
			pi:    goolib.PackageInfo{Name: "foo_pkg"},
			archs: []string{"noarch", "x86_64", "arm64"},
			rm: RepoMap{
				"foo_repo": Repo{Packages: []goolib.RepoSpec{
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.2.3@4", Arch: "noarch"}},
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "2.0.0@1", Arch: "x86_64"}},
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "noarch"}},
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "3.0.0@1", Arch: "arm64"}},
					{PackageSpec: &goolib.PkgSpec{Name: "bar_pkg", Version: "2.3.0@1", Arch: "noarch"}},
				}},
			},
			wantVersion: "3.0.0@1",
			wantArch:    "arm64",
			wantRepo:    "foo_repo",
		},
		{
			desc:  "specified arch not present",
			pi:    goolib.PackageInfo{Name: "foo_pkg", Arch: "x86_64"},
			archs: []string{"noarch", "x86_64", "arm64"},
			rm: RepoMap{
				"foo_repo": Repo{Packages: []goolib.RepoSpec{
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.2.3@4", Arch: "noarch"}},
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "noarch"}},
					{PackageSpec: &goolib.PkgSpec{Name: "bar_pkg", Version: "2.3.0@1", Arch: "noarch"}},
				}},
			},
			wantErr: true,
		},
		{
			desc:  "multiple repos with same priority",
			pi:    goolib.PackageInfo{Name: "foo_pkg", Arch: "noarch"},
			archs: []string{"noarch", "x86_64", "arm64"},
			rm: RepoMap{
				"foo_repo": Repo{
					Priority: 500,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.2.3@4", Arch: "noarch"}},
					},
				},
				"bar_repo": Repo{
					Priority: 500,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "2.4.5@1", Arch: "noarch"}},
					},
				},
			},
			wantVersion: "2.4.5@1",
			wantArch:    "noarch",
			wantRepo:    "bar_repo",
		},
		{
			desc:  "multiple repos with different priority",
			pi:    goolib.PackageInfo{Name: "foo_pkg", Arch: "noarch"},
			archs: []string{"noarch", "x86_64", "arm64"},
			rm: RepoMap{
				"high_priority_repo": Repo{
					Priority: 1500,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.2.3@4", Arch: "noarch"}},
					},
				},
				"low_priority_repo": Repo{
					Priority: 500,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "2.4.5@1", Arch: "noarch"}},
					},
				},
			},
			wantVersion: "1.2.3@4",
			wantArch:    "noarch",
			wantRepo:    "high_priority_repo",
		},
		{
			desc:  "version priority over arch",
			pi:    goolib.PackageInfo{Name: "foo_pkg"},
			archs: []string{"noarch", "x86_64"},
			rm: RepoMap{
				"foo_repo": Repo{Packages: []goolib.RepoSpec{
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "noarch"}},
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "2.0.0@1", Arch: "x86_64"}},
				}},
			},
			wantVersion: "2.0.0@1",
			wantArch:    "x86_64",
			wantRepo:    "foo_repo",
		},
		{
			desc:  "priority wins over version",
			pi:    goolib.PackageInfo{Name: "foo_pkg"},
			archs: []string{"noarch"},
			rm: RepoMap{
				"high_pri": Repo{
					Priority: 1000,
					Packages: []goolib.RepoSpec{{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "noarch"}}},
				},
				"low_pri": Repo{
					Priority: 500,
					Packages: []goolib.RepoSpec{{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "2.0.0@1", Arch: "noarch"}}},
				},
			},
			wantVersion: "1.0.0@1",
			wantArch:    "noarch",
			wantRepo:    "high_pri",
		},
		{
			desc:  "version wins over arch",
			pi:    goolib.PackageInfo{Name: "foo_pkg"},
			archs: []string{"x86_64", "x86_32"},
			rm: RepoMap{
				"repo": Repo{
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "x86_64"}},
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "2.0.0@1", Arch: "x86_32"}},
					},
				},
			},
			wantVersion: "2.0.0@1",
			wantArch:    "x86_32",
			wantRepo:    "repo",
		},
		{
			desc:  "arch wins tie",
			pi:    goolib.PackageInfo{Name: "foo_pkg"},
			archs: []string{"x86_64", "x86_32"},
			rm: RepoMap{
				"repo": Repo{
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "x86_64"}},
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "x86_32"}},
					},
				},
			},
			wantVersion: "1.0.0@1",
			wantArch:    "x86_64",
			wantRepo:    "repo",
		},
		{
			desc:  "cross arch upgrade",
			pi:    goolib.PackageInfo{Name: "foo_pkg"},
			archs: []string{"x86_32", "x86_64"}, // Prefer 32-bit
			rm: RepoMap{
				"repo": Repo{
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "x86_32"}},
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "2.0.0@1", Arch: "x86_64"}},
					},
				},
			},
			wantVersion: "2.0.0@1",
			wantArch:    "x86_64",
			wantRepo:    "repo",
		},
		{
			desc:  "complex mix",
			pi:    goolib.PackageInfo{Name: "foo_pkg"},
			archs: []string{"x86_64", "x86_32"},
			rm: RepoMap{
				"high_pri": Repo{
					Priority: 1000,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "x86_64"}},
					},
				},
				"med_pri": Repo{
					Priority: 500,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "3.0.0@1", Arch: "x86_64"}},
					},
				},
				"low_pri": Repo{ // Should win if version was primary
					Priority: 100,
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "4.0.0@1", Arch: "x86_64"}},
					},
				},
			},
			wantVersion: "1.0.0@1",
			wantArch:    "x86_64",
			wantRepo:    "high_pri",
		},
		{
			desc:  "system_windows amd64 default preference",
			pi:    goolib.PackageInfo{Name: "foo_pkg"},
			archs: []string{"x86_64", "x86_32", "noarch"},
			rm: RepoMap{
				"repo": Repo{
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "noarch"}},
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "x86_64"}},
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "x86_32"}},
					},
				},
			},
			wantVersion: "1.0.0@1",
			wantArch:    "x86_64",
			wantRepo:    "repo",
		},
		{
			desc:  "system_windows amd64 version override",
			pi:    goolib.PackageInfo{Name: "foo_pkg"},
			archs: []string{"x86_64", "x86_32", "noarch"},
			rm: RepoMap{
				"repo": Repo{
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "noarch"}},
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "x86_64"}},
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "2.0.0@1", Arch: "x86_32"}},
					},
				},
			},
			wantVersion: "2.0.0@1",
			wantArch:    "x86_32",
			wantRepo:    "repo",
		},
		{
			desc:  "system_windows arm64 default preference",
			pi:    goolib.PackageInfo{Name: "foo_pkg"},
			archs: []string{"arm64", "x86_64", "x86_32", "noarch"},
			rm: RepoMap{
				"repo": Repo{
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "arm64"}},
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "x86_64"}},
					},
				},
			},
			wantVersion: "1.0.0@1",
			wantArch:    "arm64",
			wantRepo:    "repo",
		},
		{
			desc:  "system_windows arm64 version override",
			pi:    goolib.PackageInfo{Name: "foo_pkg"},
			archs: []string{"arm64", "x86_64", "x86_32", "noarch"},
			rm: RepoMap{
				"repo": Repo{
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "arm64"}},
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "2.0.0@1", Arch: "x86_64"}},
					},
				},
			},
			wantVersion: "2.0.0@1",
			wantArch:    "x86_64",
			wantRepo:    "repo",
		},
		{
			desc:  "system_windows 386 default preference",
			pi:    goolib.PackageInfo{Name: "foo_pkg"},
			archs: []string{"x86_32", "noarch"},
			rm: RepoMap{
				"repo": Repo{
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "noarch"}},
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "x86_32"}},
					},
				},
			},
			wantVersion: "1.0.0@1",
			wantArch:    "x86_32",
			wantRepo:    "repo",
		},
		{
			desc:  "system_windows 386 version override",
			pi:    goolib.PackageInfo{Name: "foo_pkg"},
			archs: []string{"x86_32", "noarch"},
			rm: RepoMap{
				"repo": Repo{
					Packages: []goolib.RepoSpec{
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0@1", Arch: "noarch"}},
						{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "2.0.0@1", Arch: "x86_32"}},
					},
				},
			},
			wantVersion: "2.0.0@1",
			wantArch:    "x86_32",
			wantRepo:    "repo",
		},
	} {
		t.Run(tt.desc, func(t *testing.T) {
			gotSpec, gotRepo, gotArch, err := FindRepoLatest(tt.pi, tt.rm, tt.archs, "", false)
			if err != nil && !tt.wantErr {
				t.Fatalf("FindRepoLatest(%v, %v, %v) failed: %v", tt.pi, tt.rm, tt.archs, err)
			} else if err == nil && tt.wantErr {
				t.Fatalf("FindRepoLatest(%v, %v, %v) got nil error, wanted non-nil", tt.pi, tt.rm, tt.archs)
			}
			if err != nil {
				return
			}
			if gotSpec.Version != tt.wantVersion {
				t.Errorf("FindRepoLatest(%v, %v, %v) got version: %q, want %q", tt.pi, tt.rm, tt.archs, gotSpec.Version, tt.wantVersion)
			}
			if gotArch != tt.wantArch {
				t.Errorf("FindRepoLatest(%v, %v, %v) got arch: %q, want %q", tt.pi, tt.rm, tt.archs, gotArch, tt.wantArch)
			}
			if gotRepo != tt.wantRepo {
				t.Errorf("FindRepoLatest(%v, %v, %v) got repo: %q, want %q", tt.pi, tt.rm, tt.archs, gotRepo, tt.wantRepo)
			}
		})
	}
}

func TestUnmarshalRepoPackagesJSON(t *testing.T) {
	tempDir, err := ioutil.TempDir("", "")
	if err != nil {
		t.Fatalf("Failed to create temp directory: %v", err)
	}
	defer oswrap.RemoveAll(tempDir)

	want := []goolib.RepoSpec{
		{Source: "foo"},
		{Source: "bar"},
	}
	j, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("Error marshalling json: %v", err)
	}
	br := bytes.NewReader(j)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.String() == "/index" {
			w.Header().Set("Content-Type", "application/json")
			io.Copy(w, br)
		} else {
			w.WriteHeader(404)
		}
	}))
	defer ts.Close()

	d, err := NewDownloader(proxyServer)
	if err != nil {
		t.Fatalf("NewDownloader(%s): %v", proxyServer, err)
	}
	got, err := d.unmarshalRepoPackages(context.Background(), ts.URL, tempDir, cacheLife)
	if err != nil {
		t.Fatalf("Error running unmarshalRepoPackages: %v", err)
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("unmarshalRepoPackages did not return expected content, got: %+v, want: %+v", got, want)
	}
}

func TestUnmarshalRepoPackagesGzip(t *testing.T) {
	tempDir, err := ioutil.TempDir("", "")
	if err != nil {
		t.Fatalf("Failed to create temp directory: %v", err)
	}
	defer oswrap.RemoveAll(tempDir)

	want := []goolib.RepoSpec{
		{Source: "foo"},
		{Source: "bar"},
	}
	j, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("Error marshalling json: %v", err)
	}

	var b bytes.Buffer
	gw := gzip.NewWriter(&b)
	if _, err := gw.Write(j); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("Error closing gzip writer: %v", err)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.String() == "/index.gz" {
			w.Header().Set("Content-Type", "application/gzip")
			io.Copy(w, &b)
		} else {
			w.WriteHeader(404)
		}
	}))
	defer ts.Close()

	d, err := NewDownloader(proxyServer)
	if err != nil {
		t.Fatalf("NewDownloader(%s): %v", proxyServer, err)
	}
	got, err := d.unmarshalRepoPackages(context.Background(), ts.URL, tempDir, cacheLife)
	if err != nil {
		t.Fatalf("Error running unmarshalRepoPackages: %v", err)
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("unmarshalRepoPackages did not return expected content, got: %+v, want: %+v", got, want)
	}
}

func TestUnmarshalRepoPackagesCache(t *testing.T) {
	tempDir, err := ioutil.TempDir("", "")
	if err != nil {
		t.Fatalf("Failed to create temp directory: %v", err)
	}
	defer oswrap.RemoveAll(tempDir)

	want := []goolib.RepoSpec{
		{Source: "foo"},
		{Source: "bar"},
	}
	j, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("Error marshalling json: %v", err)
	}
	url := "http://localhost/test-repo"
	f, err := oswrap.Create(filepath.Join(tempDir, fmt.Sprintf("%x.rs", sha256.Sum256([]byte(url)))))
	if err != nil {
		t.Fatalf("Error creating cache file: %v", err)
	}
	if _, err := f.Write(j); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Error closing file writer: %v", err)
	}

	// No http server as this should use the cached content.
	d, err := NewDownloader(proxyServer)
	if err != nil {
		t.Fatalf("NewDownloader(%s): %v", proxyServer, err)
	}
	got, err := d.unmarshalRepoPackages(context.Background(), url, tempDir, cacheLife)
	if err != nil {
		t.Fatalf("Error running unmarshalRepoPackages: %v", err)
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("unmarshalRepoPackages did not return expected content, got: %+v, want: %+v", got, want)
	}
}

// indexServer serves specs as a JSON repo index at /index and counts the
// index requests.
func indexServer(t *testing.T, specs []goolib.RepoSpec) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	j, err := json.Marshal(specs)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/index" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write(j)
	}))
	t.Cleanup(ts.Close)
	return ts, &requests
}

// dirNames returns the names of the entries in dir, in sorted order.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %q: %v", dir, err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// TestUnmarshalRepoPackagesBadFreshCacheRefetched checks that a fresh cache
// entry that is empty or can't be decoded, as left by a crashed or torn
// write, is a cache miss: the index is fetched again and the entry replaced,
// rather than the repo being reported empty or failing.
func TestUnmarshalRepoPackagesBadFreshCacheRefetched(t *testing.T) {
	for _, tc := range []struct {
		desc, content string
	}{
		{desc: "empty", content: ""},
		{desc: "whitespace", content: " \n\t\r\n"},
		{desc: "truncated", content: `[{"Source":"fo`},
		{desc: "not json", content: "garbage"},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			want := []goolib.RepoSpec{{Source: "fetched"}}
			ts, requests := indexServer(t, want)
			cacheDir := t.TempDir()
			cf := repoCacheFile(cacheDir, ts.URL)
			if err := os.WriteFile(cf, []byte(tc.content), 0644); err != nil {
				t.Fatal(err)
			}

			d, err := NewDownloader(proxyServer)
			if err != nil {
				t.Fatalf("NewDownloader: %v", err)
			}
			got, err := d.unmarshalRepoPackages(context.Background(), ts.URL, cacheDir, cacheLife)
			if err != nil {
				t.Fatalf("unmarshalRepoPackages with a %s fresh cache entry: %v", tc.desc, err)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("unmarshalRepoPackages with a %s fresh cache entry diff (-want +got):\n%s", tc.desc, diff)
			}
			if n := requests.Load(); n != 1 {
				t.Errorf("index requests = %d, want 1", n)
			}
			b, err := os.ReadFile(cf)
			if err != nil {
				t.Fatalf("reading cache file: %v", err)
			}
			var cached []goolib.RepoSpec
			if err := json.Unmarshal(b, &cached); err != nil {
				t.Fatalf("cache file after refetch holds %q: %v", b, err)
			}
			if diff := cmp.Diff(want, cached); diff != "" {
				t.Errorf("cache file after refetch diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestIsGCSNotFound(t *testing.T) {
	for _, tc := range []struct {
		desc string
		err  error
		want bool
	}{
		{"object not found", storage.ErrObjectNotExist, true},
		{"wrapped object not found", fmt.Errorf("%w: %w", ErrStalled, storage.ErrObjectNotExist), true},
		{"bucket not found", storage.ErrBucketNotExist, false},
		{"googleapi 404", &googleapi.Error{Code: http.StatusNotFound}, true},
		{"wrapped googleapi 404", fmt.Errorf("open: %w", &googleapi.Error{Code: http.StatusNotFound}), true},
		{"googleapi 403", &googleapi.Error{Code: http.StatusForbidden}, false},
		{"stall", ErrStalled, false},
		{"other", errors.New("boom"), false},
		{"nil", nil, false},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			if got := IsGCSNotFound(tc.err); got != tc.want {
				t.Errorf("IsGCSNotFound(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestUnmarshalRepoPackagesCacheRefreshFiles checks that refreshing a stale
// cache entry leaves exactly the .rs file and its .url sidecar, which holds
// the repo URL, in the cache directory.
func TestUnmarshalRepoPackagesCacheRefreshFiles(t *testing.T) {
	ts, _ := indexServer(t, []goolib.RepoSpec{{Source: "fresh"}})
	cacheDir := t.TempDir()
	cf := writeRepoCache(t, cacheDir, ts.URL, []goolib.RepoSpec{{Source: "stale"}}, 2*cacheLife)

	d, err := NewDownloader(proxyServer)
	if err != nil {
		t.Fatalf("NewDownloader: %v", err)
	}
	if _, err := d.unmarshalRepoPackages(context.Background(), ts.URL, cacheDir, cacheLife); err != nil {
		t.Fatalf("unmarshalRepoPackages: %v", err)
	}
	urlFile := strings.TrimSuffix(cf, ".rs") + ".url"
	if b, err := os.ReadFile(urlFile); err != nil || string(b) != ts.URL {
		t.Errorf(".url file holds %q (error %v), want %q", b, err, ts.URL)
	}
	want := []string{filepath.Base(cf), filepath.Base(urlFile)}
	sort.Strings(want)
	if diff := cmp.Diff(want, dirNames(t, cacheDir)); diff != "" {
		t.Errorf("cache directory entries after refresh diff (-want +got):\n%s", diff)
	}
}

// TestUnmarshalRepoPackagesCacheWriteFailureIgnored checks that a fetched
// index is returned even when the cache file can't be written.
func TestUnmarshalRepoPackagesCacheWriteFailureIgnored(t *testing.T) {
	want := []goolib.RepoSpec{{Source: "fetched"}}
	ts, requests := indexServer(t, want)
	cacheDir := t.TempDir()
	cf := repoCacheFile(cacheDir, ts.URL)
	// A stale directory where the cache file belongs makes the cache write
	// fail after the fetch succeeds.
	if err := os.Mkdir(cf, 0755); err != nil {
		t.Fatal(err)
	}
	mtime := time.Now().Add(-2 * cacheLife)
	if err := os.Chtimes(cf, mtime, mtime); err != nil {
		t.Fatal(err)
	}

	d, err := NewDownloader(proxyServer)
	if err != nil {
		t.Fatalf("NewDownloader: %v", err)
	}
	got, err := d.unmarshalRepoPackages(context.Background(), ts.URL, cacheDir, cacheLife)
	if err != nil {
		t.Fatalf("unmarshalRepoPackages with an unwritable cache: %v", err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("unmarshalRepoPackages with an unwritable cache diff (-want +got):\n%s", diff)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("index requests = %d, want 1", n)
	}
}

func TestFindRepoSpec(t *testing.T) {
	want := goolib.RepoSpec{PackageSpec: &goolib.PkgSpec{Name: "test"}}
	repo := Repo{Packages: []goolib.RepoSpec{
		want,
		{PackageSpec: &goolib.PkgSpec{Name: "test2"}},
	}}

	got, err := FindRepoSpec(goolib.PackageInfo{Name: "test", Arch: "", Ver: ""}, repo)
	if err != nil {
		t.Errorf("error running FindRepoSpec: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("FindRepoSpec did not return expected result, want: %+v, got: %+v", got, want)
	}
}

func TestFindRepoSpecNoMatch(t *testing.T) {
	repo := Repo{Packages: []goolib.RepoSpec{{PackageSpec: &goolib.PkgSpec{Name: "test2"}}}}

	if _, err := FindRepoSpec(goolib.PackageInfo{Name: "test", Arch: "", Ver: ""}, repo); err == nil {
		t.Error("did not get expected error when running FindRepoSpec")
	}
}

func TestFindRepoLatest_Provides(t *testing.T) {
	rm := RepoMap{
		"repo1": Repo{
			Priority: priority.Value(500),
			Packages: []goolib.RepoSpec{
				{
					PackageSpec: &goolib.PkgSpec{
						Name:    "real_pkg",
						Version: "2.0.0",
						Arch:    "noarch",
						Provides: []string{
							"virtual_pkg",
							"virtual_versioned=1.0.0",
						},
					},
				},
				{
					PackageSpec: &goolib.PkgSpec{
						Name:    "real_pkg_old",
						Version: "1.0.0",
						Arch:    "noarch",
						Provides: []string{
							"virtual_pkg",
						},
					},
				},
				{
					PackageSpec: &goolib.PkgSpec{
						Name:    "other_pkg",
						Version: "1.0.0",
						Arch:    "noarch",
					},
				},
			},
		},
	}

	tests := []struct {
		name      string
		pi        goolib.PackageInfo
		wantName  string
		wantVer   string
		wantError bool
	}{
		{
			name:     "Direct match",
			pi:       goolib.PackageInfo{Name: "other_pkg", Arch: "noarch"},
			wantName: "other_pkg",
			wantVer:  "1.0.0",
		},
		{
			name:     "Provider match unversioned",
			pi:       goolib.PackageInfo{Name: "virtual_pkg", Arch: "noarch"},
			wantName: "real_pkg",
			wantVer:  "2.0.0", // latest real_pkg
		},
		{
			name:     "Provider match matched version",
			pi:       goolib.PackageInfo{Name: "virtual_versioned", Ver: "1.0.0", Arch: "noarch"},
			wantName: "real_pkg",
			wantVer:  "2.0.0",
		},
		{
			name:      "Provider match unsatisfied version",
			pi:        goolib.PackageInfo{Name: "virtual_versioned", Ver: "2.0.0", Arch: "noarch"},
			wantError: true,
		},
		{
			name:      "No match",
			pi:        goolib.PackageInfo{Name: "missing_pkg", Arch: "noarch"},
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, _, _, err := FindRepoLatest(tt.pi, rm, []string{"noarch"}, "", false)
			if tt.wantError {
				if err == nil {
					t.Errorf("FindRepoLatest(%v) wanted error, got nil", tt.pi)
				}
				return
			}
			if err != nil {
				t.Fatalf("FindRepoLatest(%v) unexpected error: %v", tt.pi, err)
			}
			if spec.Name != tt.wantName {
				t.Errorf("FindRepoLatest(%v) name = %q, want %q", tt.pi, spec.Name, tt.wantName)
			}
			if spec.Version != tt.wantVer { // Simplified check, assumes simple version strings in test
				t.Errorf("FindRepoLatest(%v) version = %q, want %q", tt.pi, spec.Version, tt.wantVer)
			}
		})
	}
}

func TestFindRepoLatest_Priority(t *testing.T) {
	// Setup repo with both direct match and provider.
	// direct match: version 1.0.0
	// provider: version 2.0.0 (provides it)
	// direct match should win despite lower version.

	rm := RepoMap{
		"repo1": Repo{
			Priority: priority.Value(500),
			Packages: []goolib.RepoSpec{
				{
					PackageSpec: &goolib.PkgSpec{
						Name:    "real_pkg",
						Version: "1.0.0",
						Arch:    "noarch",
					},
				},
				{
					PackageSpec: &goolib.PkgSpec{
						Name:    "provider_pkg",
						Version: "2.0.0",
						Arch:    "noarch",
						Provides: []string{
							"real_pkg",
						},
					},
				},
			},
		},
	}

	pi := goolib.PackageInfo{Name: "real_pkg", Arch: "noarch"}
	spec, _, _, err := FindRepoLatest(pi, rm, []string{"noarch"}, "", false)
	if err != nil {
		t.Fatalf("FindRepoLatest failed: %v", err)
	}

	if spec.Name != "real_pkg" {
		t.Errorf("Expected direct match 'real_pkg', got '%s'", spec.Name)
	}
	if spec.Version != "1.0.0" {
		t.Errorf("Expected version '1.0.0', got '%s'", spec.Version)
	}
}

func TestFindRepoLatest_LockArch(t *testing.T) {
	tests := []struct {
		name          string
		installedArch string
		isLocked      bool
		rm            RepoMap
		wantVersion   string
		wantArch      string
	}{
		{
			name:          "locked, ignore newer locked cross-arch",
			installedArch: "noarch",
			isLocked:      true,
			rm: RepoMap{
				"repo1": Repo{Packages: []goolib.RepoSpec{
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "2.0.0", Arch: "x86_64", LockArch: true}},
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0", Arch: "noarch"}},
				}},
			},
			wantVersion: "1.0.0",
			wantArch:    "noarch",
		},
		{
			name:          "locked, accept newer unlocked cross-arch",
			installedArch: "noarch",
			isLocked:      true,
			rm: RepoMap{
				"repo1": Repo{Packages: []goolib.RepoSpec{
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "2.0.0", Arch: "x86_64", LockArch: true}},
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "3.0.0", Arch: "x86_64", LockArch: false}},
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0", Arch: "noarch"}},
				}},
			},
			wantVersion: "3.0.0",
			wantArch:    "x86_64",
		},
		{
			name:          "unlocked, take newest",
			installedArch: "noarch",
			isLocked:      false,
			rm: RepoMap{
				"repo1": Repo{Packages: []goolib.RepoSpec{
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "2.0.0", Arch: "x86_64", LockArch: true}},
					{PackageSpec: &goolib.PkgSpec{Name: "foo_pkg", Version: "1.0.0", Arch: "noarch"}},
				}},
			},
			wantVersion: "2.0.0",
			wantArch:    "x86_64",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, _, _, err := FindRepoLatest(goolib.PackageInfo{Name: "foo_pkg"}, tt.rm, []string{"noarch", "x86_64"}, tt.installedArch, tt.isLocked)
			if err != nil {
				t.Fatalf("FindRepoLatest failed: %v", err)
			}
			if spec.Version != tt.wantVersion {
				t.Errorf("got version %q, want %q", spec.Version, tt.wantVersion)
			}
			if spec.Arch != tt.wantArch {
				t.Errorf("got arch %q, want %q", spec.Arch, tt.wantArch)
			}
		})
	}
}

func TestNewDownloaderDoesNotModifyDefaultClient(t *testing.T) {
	defaultClient, defaultTransport := http.DefaultClient, http.DefaultClient.Transport
	t.Cleanup(func() {
		http.DefaultClient = defaultClient
		defaultClient.Transport = defaultTransport
	})
	const proxyURL = "http://proxy.example:3128"
	var clients []*http.Client
	for _, proxy := range []string{"", proxyURL} {
		d, err := NewDownloader(proxy)
		if err != nil {
			t.Fatalf("NewDownloader(%q) failed: %v", proxy, err)
		}
		if http.DefaultClient != defaultClient || http.DefaultClient.Transport != defaultTransport {
			t.Errorf("NewDownloader(%q) modified http.DefaultClient", proxy)
		}
		if d.HTTPClient == http.DefaultClient {
			t.Errorf("NewDownloader(%q).HTTPClient is http.DefaultClient", proxy)
		}
		clients = append(clients, d.HTTPClient)
	}
	if clients[0] == clients[1] {
		t.Error("two Downloaders share an http.Client")
	}
	req, err := http.NewRequest(http.MethodGet, "http://repo.example/index", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := unwrapTransport(t, clients[1].Transport).Proxy(req); err != nil || got.String() != proxyURL {
		t.Errorf("Proxy() = %v, %v, want %s, nil", got, err, proxyURL)
	}
}

// unwrapTransport follows Unwrap() http.RoundTripper links until it reaches
// the underlying *http.Transport.
func unwrapTransport(t *testing.T, rt http.RoundTripper) *http.Transport {
	t.Helper()
	for depth := range 16 {
		if isNilRoundTripper(rt) {
			t.Fatalf("transport at unwrap depth %d is nil (%T)", depth, rt)
		}
		if tr, ok := rt.(*http.Transport); ok {
			return tr
		}
		u, ok := rt.(interface{ Unwrap() http.RoundTripper })
		if !ok {
			t.Fatalf("transport at unwrap depth %d has type %T, want *http.Transport or Unwrap() http.RoundTripper", depth, rt)
		}
		rt = u.Unwrap()
	}
	t.Fatalf("transport unwrap depth exceeded; last type %T", rt)
	return nil
}

type wrappingRoundTripper struct {
	base http.RoundTripper
}

func (w *wrappingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return w.base.RoundTrip(req)
}

func (w *wrappingRoundTripper) Unwrap() http.RoundTripper {
	return w.base
}

func TestNewDownloaderWrapTransport(t *testing.T) {
	t.Run("wraps_and_unwraps_nested_transport", func(t *testing.T) {
		prev := wrapTransport
		t.Cleanup(func() {
			wrapTransport = prev
		})
		var receivedBase *http.Transport
		var wantTransport http.RoundTripper
		wrapTransport = func(base *http.Transport) http.RoundTripper {
			receivedBase = base
			wantTransport = &wrappingRoundTripper{base: &wrappingRoundTripper{base: base}}
			return wantTransport
		}

		const proxyURL = "http://proxy.example:3128"
		d, err := NewDownloader(proxyURL)
		if err != nil {
			t.Fatalf("NewDownloader(%q) failed: %v", proxyURL, err)
		}
		if receivedBase == nil {
			t.Fatalf("wrapTransport was not called by NewDownloader(%q)", proxyURL)
		}
		if d.HTTPClient.Transport != wantTransport {
			t.Fatalf("NewDownloader(%q).HTTPClient.Transport = %#v, want %#v", proxyURL, d.HTTPClient.Transport, wantTransport)
		}
		gotBase := unwrapTransport(t, d.HTTPClient.Transport)
		if gotBase != receivedBase {
			t.Errorf("unwrapTransport(d.HTTPClient.Transport) = %p, want %p", gotBase, receivedBase)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://repo.example/index", nil)
		if err != nil {
			t.Fatalf("http.NewRequestWithContext() failed: %v", err)
		}
		if got, err := gotBase.Proxy(req); err != nil || got == nil || got.String() != proxyURL {
			t.Errorf("unwrapped Proxy(%q) = (%v, %v), want (%s, nil)", req.URL, got, err, proxyURL)
		}
	})

	nilCases := []struct {
		name string
		wrap func(*http.Transport) http.RoundTripper
	}{
		{
			name: "untyped_nil_fails_closed",
			wrap: func(*http.Transport) http.RoundTripper { return nil },
		},
		{
			name: "typed_nil_transport_fails_closed",
			wrap: func(*http.Transport) http.RoundTripper {
				var tr *http.Transport
				return tr
			},
		},
		{
			name: "typed_nil_wrapper_fails_closed",
			wrap: func(*http.Transport) http.RoundTripper {
				var w *wrappingRoundTripper
				return w
			},
		},
	}
	for _, tc := range nilCases {
		t.Run(tc.name, func(t *testing.T) {
			prev := wrapTransport
			t.Cleanup(func() {
				wrapTransport = prev
			})
			wrapTransport = tc.wrap

			d, err := NewDownloader("http://proxy.example:3128")
			if err == nil {
				t.Fatalf("NewDownloader() with nil wrapTransport return = (%v, nil), want error", d)
			}
			if d != nil {
				t.Errorf("NewDownloader() with nil wrapTransport return returned non-nil Downloader %v", d)
			}
		})
	}
}

// trackedBody records whether a response body was closed.
type trackedBody struct {
	io.ReadCloser
	closed atomic.Bool
}

func (b *trackedBody) Close() error {
	b.closed.Store(true)
	return b.ReadCloser.Close()
}

// countingTransport counts round trips and wraps response bodies in a
// trackedBody.
type countingTransport struct {
	base   http.RoundTripper
	trips  atomic.Int32
	mu     sync.Mutex
	bodies []*trackedBody
}

func (c *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.trips.Add(1)
	resp, err := c.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	b := &trackedBody{ReadCloser: resp.Body}
	resp.Body = b
	c.mu.Lock()
	c.bodies = append(c.bodies, b)
	c.mu.Unlock()
	return resp, nil
}

func TestUnmarshalRepoPackagesHTTPClosesBodies(t *testing.T) {
	for _, tc := range []struct {
		desc        string
		indexExists bool
		wantErr     bool
	}{
		{"index.gz missing", true, false},
		{"index.gz and index missing", false, true},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/index" && tc.indexExists {
					w.Write([]byte("[]"))
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()
			ct := &countingTransport{base: &http.Transport{}}
			d := &Downloader{HTTPClient: &http.Client{Transport: ct}, StallTimeout: 5 * time.Second}
			_, err := d.unmarshalRepoPackagesHTTP(context.Background(), srv.URL)
			if (err != nil) != tc.wantErr {
				t.Errorf("unmarshalRepoPackagesHTTP() = %v, want error %t", err, tc.wantErr)
			}
			if len(ct.bodies) != 2 {
				t.Fatalf("unmarshalRepoPackagesHTTP() made %d requests, want 2", len(ct.bodies))
			}
			for i, b := range ct.bodies {
				if !b.closed.Load() {
					t.Errorf("response %d body not closed", i)
				}
			}
		})
	}
}

func TestGetRetry(t *testing.T) {
	stall := func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	for _, tc := range []struct {
		desc      string
		handler   func(first bool, w http.ResponseWriter, r *http.Request)
		cancel    bool
		wantTrips int32
		wantErr   error
	}{
		{
			desc:      "header timeout is not retried",
			handler:   func(_ bool, w http.ResponseWriter, r *http.Request) { stall(w, r) },
			wantTrips: 1,
		},
		{
			desc: "dropped connection is retried",
			handler: func(first bool, w http.ResponseWriter, r *http.Request) {
				if !first {
					w.Write([]byte("ok"))
					return
				}
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Errorf("Hijack() failed: %v", err)
					return
				}
				conn.Close()
			},
			wantTrips: 2,
		},
		{
			desc:      "canceled context is not retried",
			handler:   func(_ bool, w http.ResponseWriter, r *http.Request) { stall(w, r) },
			cancel:    true,
			wantTrips: 1,
			wantErr:   context.Canceled,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var reqs atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				first := reqs.Add(1) == 1
				if tc.cancel {
					cancel()
				}
				tc.handler(first, w, r)
			}))
			defer srv.Close()
			ct := &countingTransport{base: &http.Transport{ResponseHeaderTimeout: 100 * time.Millisecond}}
			d := &Downloader{HTTPClient: &http.Client{Transport: ct}}
			resp, err := d.Get(ctx, srv.URL)
			if err == nil {
				resp.Body.Close()
			}
			if got := ct.trips.Load(); got != tc.wantTrips {
				t.Errorf("Get() made %d requests, want %d", got, tc.wantTrips)
			}
			if wantOK := tc.wantTrips == 2; (err == nil) != wantOK {
				t.Errorf("Get() = %v, want success %t", err, wantOK)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("Get() = %v, want it to wrap %v", err, tc.wantErr)
			}
		})
	}
}

func TestShouldRetry(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancel := context.WithDeadline(context.Background(), time.Now())
	defer cancel()
	reset := &url.Error{Op: "Get", URL: "http://repo", Err: errors.New("connection reset by peer")}
	dialTimeout := &url.Error{Op: "Get", URL: "http://repo", Err: &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}}
	for _, tc := range []struct {
		desc string
		ctx  context.Context
		err  error
		want bool
	}{
		{"connection reset", context.Background(), reset, true},
		{"EOF", context.Background(), &url.Error{Op: "Get", URL: "http://repo", Err: io.EOF}, true},
		{"canceled context", canceled, reset, false},
		{"expired context", expired, reset, false},
		{"dial timeout", context.Background(), dialTimeout, false},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			if got := shouldRetry(tc.ctx, tc.err); got != tc.want {
				t.Errorf("shouldRetry(ctx, %v) with ctx.Err() = %v = %t, want %t", tc.err, tc.ctx.Err(), got, tc.want)
			}
		})
	}
}

func TestNewRequestOauthUsesHTTPClient(t *testing.T) {
	// The token endpoint is only reachable through the Downloader's proxy.
	var tokenReqs atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "token.invalid" {
			http.NotFound(w, r)
			return
		}
		tokenReqs.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"access_token": "token", "token_type": "Bearer", "expires_in": 3600}`))
	}))
	defer proxy.Close()
	creds := filepath.Join(t.TempDir(), "creds.json")
	if err := os.WriteFile(creds, []byte(`{"type": "authorized_user", "client_id": "id", "client_secret": "secret", "refresh_token": "refresh", "token_uri": "http://token.invalid/token"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", creds)

	d, err := NewDownloader(proxy.URL)
	if err != nil {
		t.Fatalf("NewDownloader(%q) failed: %v", proxy.URL, err)
	}
	req, err := d.NewRequest(context.Background(), http.MethodGet, "oauth-http://repo.invalid/index", nil)
	if err != nil {
		t.Fatalf("NewRequest() failed: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer token" {
		t.Errorf("Authorization header = %q, want %q", got, "Bearer token")
	}
	if got := tokenReqs.Load(); got != 1 {
		t.Errorf("got %d token requests through the proxy, want 1", got)
	}
}

// writeRepoCache writes specs as the cache entry for url in cacheDir, with
// the given age, and returns the cache file path.
func writeRepoCache(t *testing.T, cacheDir, url string, specs []goolib.RepoSpec, age time.Duration) string {
	t.Helper()
	cf := repoCacheFile(cacheDir, url)
	j, err := json.Marshal(specs)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if err := os.WriteFile(cf, j, 0644); err != nil {
		t.Fatalf("writing cache file: %v", err)
	}
	mtime := time.Now().Add(-age)
	if err := os.Chtimes(cf, mtime, mtime); err != nil {
		t.Fatalf("setting cache file time: %v", err)
	}
	return cf
}

func TestUnmarshalRepoPackagesGCSWithProxySkipped(t *testing.T) {
	for _, url := range []string{"gs://bkt/obj", "oauth-gs://bkt/obj"} {
		t.Run(url, func(t *testing.T) {
			cacheDir := t.TempDir()
			d := &Downloader{UsingProxyServer: true}
			got, err := d.unmarshalRepoPackages(context.Background(), url, cacheDir, cacheLife)
			if err != nil {
				t.Fatalf("unmarshalRepoPackages(%q) with a proxy: %v", url, err)
			}
			if len(got) != 0 {
				t.Errorf("unmarshalRepoPackages(%q) with a proxy = %v, want no packages", url, got)
			}
			entries, err := os.ReadDir(cacheDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Errorf("cache dir holds %d entries after a skipped gs:// repo, want none", len(entries))
			}
		})
	}
}

func TestUnmarshalRepoPackagesCacheClosedAfterRead(t *testing.T) {
	cacheDir := t.TempDir()
	url := "http://localhost/test-repo"
	want := []goolib.RepoSpec{{Source: "foo"}}
	cf := writeRepoCache(t, cacheDir, url, want, 0)

	d, err := NewDownloader(proxyServer)
	if err != nil {
		t.Fatalf("NewDownloader(%s): %v", proxyServer, err)
	}
	got, err := d.unmarshalRepoPackages(context.Background(), url, cacheDir, cacheLife)
	if err != nil {
		t.Fatalf("unmarshalRepoPackages: %v", err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("unmarshalRepoPackages diff (-want +got):\n%s", diff)
	}
	// A handle that shares delete access doesn't block rename or remove, so
	// check for any open handle directly.
	assertNoOpenHandle(t, cf)
}

// TestUnmarshalRepoPackagesReadOnlyCache checks that a Downloader with
// ReadOnlyCache uses a fresh cache entry without any network request, fetches
// a stale, missing, empty or truncated entry into memory, and never changes
// the cache directory: no file is written, replaced or created, and a missing
// directory isn't created. A writable Downloader is the control: it writes
// the fetched index into the cache, or, when the directory is missing, logs
// the failed write, returns the fetched index and creates nothing.
func TestUnmarshalRepoPackagesReadOnlyCache(t *testing.T) {
	cached := []goolib.RepoSpec{{Source: "cached"}}
	served := []goolib.RepoSpec{{Source: "served"}}
	servedJSON, err := json.Marshal(served)
	if err != nil {
		t.Fatal(err)
	}
	cachedJSON, err := json.Marshal(cached)
	if err != nil {
		t.Fatal(err)
	}
	for _, transport := range []string{"http", "gcs"} {
		for _, tc := range []struct {
			desc      string
			content   []byte // nil means no cache file.
			age       time.Duration
			noDir     bool
			wantSpecs []goolib.RepoSpec
			wantHits  int32
		}{
			{desc: "fresh", content: cachedJSON, wantSpecs: cached, wantHits: 0},
			{desc: "stale", content: cachedJSON, age: 2 * cacheLife, wantSpecs: served, wantHits: 1},
			{desc: "missing", wantSpecs: served, wantHits: 1},
			{desc: "empty", content: []byte{}, wantSpecs: served, wantHits: 1},
			{desc: "truncated", content: cachedJSON[:len(cachedJSON)/2], wantSpecs: served, wantHits: 1},
			{desc: "missing directory", noDir: true, wantSpecs: served, wantHits: 1},
		} {
			for _, readOnly := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/ReadOnlyCache=%v", transport, tc.desc, readOnly), func(t *testing.T) {
					var hits atomic.Int32
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						// HTTP repos and the GCS emulator both ask for an
						// object named index.gz first, then index.
						if filepath.Base(r.URL.Path) != "index" {
							http.NotFound(w, r)
							return
						}
						hits.Add(1)
						w.Header().Set("Content-Type", "application/json")
						w.Write(servedJSON)
					}))
					defer srv.Close()
					repo := srv.URL
					if transport == "gcs" {
						t.Setenv("STORAGE_EMULATOR_HOST", srv.URL)
						repo = "gs://bkt"
					}
					cacheDir := filepath.Join(t.TempDir(), "cache")
					if !tc.noDir {
						if err := os.Mkdir(cacheDir, 0755); err != nil {
							t.Fatal(err)
						}
					}
					cf := repoCacheFile(cacheDir, repo)
					if tc.content != nil {
						if err := os.WriteFile(cf, tc.content, 0644); err != nil {
							t.Fatal(err)
						}
						mtime := time.Now().Add(-tc.age)
						if err := os.Chtimes(cf, mtime, mtime); err != nil {
							t.Fatal(err)
						}
					}
					before := testutil.TreeSnapshot(t, cacheDir)

					d, err := NewDownloader(proxyServer)
					if err != nil {
						t.Fatalf("NewDownloader: %v", err)
					}
					d.ReadOnlyCache = readOnly
					got, err := d.unmarshalRepoPackages(context.Background(), repo, cacheDir, cacheLife)
					if err != nil {
						t.Fatalf("unmarshalRepoPackages: %v", err)
					}
					if diff := cmp.Diff(tc.wantSpecs, got); diff != "" {
						t.Errorf("unmarshalRepoPackages diff (-want +got):\n%s", diff)
					}
					if n := hits.Load(); n != tc.wantHits {
						t.Errorf("index requests = %d, want %d", n, tc.wantHits)
					}
					after := testutil.TreeSnapshot(t, cacheDir)
					if readOnly || tc.wantHits == 0 || tc.noDir {
						if diff := cmp.Diff(before, after); diff != "" {
							t.Errorf("cache directory changed (-before +after):\n%s", diff)
						}
						return
					}
					b, err := os.ReadFile(cf)
					if err != nil || !bytes.Equal(b, servedJSON) {
						t.Errorf("writable control: cache file holds %q (error %v), want %q", b, err, servedJSON)
					}
				})
			}
		}
	}
}

// TestNewDownloaderWritesCache checks that a Downloader from NewDownloader,
// whose ReadOnlyCache is the zero value, still writes the cache, as library
// users expect.
func TestNewDownloaderWritesCache(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/index" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[{"Source":"served"}]`))
	}))
	defer ts.Close()
	cacheDir := t.TempDir()
	d, err := NewDownloader(proxyServer)
	if err != nil {
		t.Fatalf("NewDownloader: %v", err)
	}
	if d.ReadOnlyCache {
		t.Error("NewDownloader().ReadOnlyCache = true, want false")
	}
	if _, err := d.unmarshalRepoPackages(context.Background(), ts.URL, cacheDir, cacheLife); err != nil {
		t.Fatalf("unmarshalRepoPackages: %v", err)
	}
	if _, err := os.Stat(repoCacheFile(cacheDir, ts.URL)); err != nil {
		t.Errorf("NewDownloader's Downloader didn't write the cache: %v", err)
	}
}

func TestUnmarshalRepoPackagesStaleCacheRefetched(t *testing.T) {
	cacheDir := t.TempDir()
	want := []goolib.RepoSpec{{Source: "fresh"}}
	j, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/index" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write(j)
	}))
	defer ts.Close()
	cf := writeRepoCache(t, cacheDir, ts.URL, []goolib.RepoSpec{{Source: "stale"}}, 2*cacheLife)

	d, err := NewDownloader(proxyServer)
	if err != nil {
		t.Fatalf("NewDownloader(%s): %v", proxyServer, err)
	}
	got, err := d.unmarshalRepoPackages(context.Background(), ts.URL, cacheDir, cacheLife)
	if err != nil {
		t.Fatalf("unmarshalRepoPackages: %v", err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("unmarshalRepoPackages with a stale cache diff (-want +got):\n%s", diff)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("index requests = %d, want 1", n)
	}
	var cached []goolib.RepoSpec
	b, err := os.ReadFile(cf)
	if err != nil {
		t.Fatalf("reading cache file: %v", err)
	}
	if err := json.Unmarshal(b, &cached); err != nil {
		t.Fatalf("decoding cache file %q: %v", b, err)
	}
	if diff := cmp.Diff(want, cached); diff != "" {
		t.Errorf("cache file after refetch diff (-want +got):\n%s", diff)
	}
}

func TestIsCacheMiss(t *testing.T) {
	for _, tc := range []struct {
		desc string
		err  error
		want bool
	}{
		{"bad cache", errBadCache, true},
		{"wrapped bad cache", fmt.Errorf("%w: unexpected EOF", errBadCache), true},
		{"not exist", &os.PathError{Op: "open", Path: "x", Err: os.ErrNotExist}, true},
		{"permission", &os.PathError{Op: "open", Path: "x", Err: os.ErrPermission}, false},
		{"other", errors.New("disk on fire"), false},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			if got := isCacheMiss(tc.err); got != tc.want {
				t.Errorf("isCacheMiss(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestUnmarshalRepoPackagesUnreadableCache checks that a fresh cache entry
// the caller can't read counts as a miss with ReadOnlyCache, so the index is
// fetched into memory and the cache left alone, and stays an error without
// it.
func TestUnmarshalRepoPackagesUnreadableCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes don't restrict reading on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can read files whatever their mode")
	}
	served := []goolib.RepoSpec{{Source: "served"}}
	for _, readOnly := range []bool{true, false} {
		t.Run(fmt.Sprintf("ReadOnlyCache=%v", readOnly), func(t *testing.T) {
			ts, requests := indexServer(t, served)
			cacheDir := t.TempDir()
			repo := ts.URL
			cf := repoCacheFile(cacheDir, repo)
			if err := os.WriteFile(cf, []byte(`[{"Source":"cached"}]`), 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(cf, 0644) })
			before := dirNames(t, cacheDir)
			d := &Downloader{HTTPClient: ts.Client(), ReadOnlyCache: readOnly}
			got, err := d.unmarshalRepoPackages(context.Background(), repo, cacheDir, time.Hour)
			if !readOnly {
				if err == nil || !errors.Is(err, fs.ErrPermission) {
					t.Errorf("unmarshalRepoPackages with an unreadable cache = %v, %v; want a permission error", got, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unmarshalRepoPackages with an unreadable cache: %v", err)
			}
			if diff := cmp.Diff(served, got); diff != "" {
				t.Errorf("unmarshalRepoPackages mismatch (-want +got):\n%s", diff)
			}
			if n := requests.Load(); n != 1 {
				t.Errorf("index requests = %d, want 1", n)
			}
			if diff := cmp.Diff(before, dirNames(t, cacheDir)); diff != "" {
				t.Errorf("cache directory changed (-before +after):\n%s", diff)
			}
		})
	}
}
